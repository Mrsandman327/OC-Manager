package skillhub

// client.go：在线技能市场客户端。
// 只使用公开接口，不需要 API key：搜索、详情、SKILL.md 正文、压缩包下载。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	baseURL         = "https://www.modelscope.cn"
	maxJSONBytes    = 4 << 20
	maxArchiveBytes = 64 << 20
	queryTimeout    = 20 * time.Second
	downloadTimeout = 120 * time.Second
)

// Client 是技能市场客户端。
type Client struct {
	http *http.Client
}

// NewClient 创建默认客户端。
func NewClient() *Client {
	return &Client{http: &http.Client{Timeout: downloadTimeout}}
}

var idPattern = regexp.MustCompile(`^@?[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}/[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}$`)

// NormalizeID 校验并规范化技能 id（形如 作者/技能名 或 @作者/技能名）。
func NormalizeID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if !idPattern.MatchString(id) {
		return "", errors.New("技能 id 不合法（应为 作者/技能名）")
	}
	return id, nil
}

var revisionPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// SkillItem 是搜索结果里的精简条目。
type SkillItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Developer     string `json:"developer"`
	Category      string `json:"category"`
	License       string `json:"license"`
	URL           string `json:"url"`
	SourceURL     string `json:"source_url,omitempty"`
	LogoURL       string `json:"logo_url,omitempty"`
	ViewCount     int    `json:"view_count"`
	DownloadCount int    `json:"download_count"`
	Installed     bool   `json:"installed"`
}

// SearchResult 是搜索接口的返回结构。
type SearchResult struct {
	Total      int         `json:"total"`
	PageNumber int         `json:"page_number"`
	PageSize   int         `json:"page_size"`
	Items      []SkillItem `json:"items"`
}

// SkillDetail 是详情接口的返回结构（含 SKILL.md 正文）。
type SkillDetail struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Description    string `json:"description"`
	Developer      string `json:"developer"`
	Category       string `json:"category"`
	License        string `json:"license"`
	URL            string `json:"url"`
	SourceURL      string `json:"source_url,omitempty"`
	LogoURL        string `json:"logo_url,omitempty"`
	ViewCount      int    `json:"view_count"`
	DownloadCount  int    `json:"download_count"`
	InstallCommand any    `json:"install_command,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	Content        string `json:"content"`
	Installed      bool   `json:"installed"`
	InstallDir     string `json:"install_dir,omitempty"`
}

// Search 搜索技能。
func (c *Client) Search(ctx context.Context, search string, page, size int) (*SearchResult, error) {
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 50 {
		size = 24
	}
	q := url.Values{}
	q.Set("page_number", strconv.Itoa(page))
	q.Set("page_size", strconv.Itoa(size))
	if s := strings.TrimSpace(search); s != "" {
		q.Set("search", s)
	}
	data, err := c.getData(ctx, "/openapi/v1/skills", q)
	if err != nil {
		return nil, err
	}
	rawList, _ := data["skills"].([]any)
	out := &SearchResult{
		Total:      firstInt(data, "total"),
		PageNumber: firstInt(data, "page_number"),
		PageSize:   firstInt(data, "page_size"),
		Items:      make([]SkillItem, 0, len(rawList)),
	}
	if out.PageNumber == 0 {
		out.PageNumber = page
	}
	if out.PageSize == 0 {
		out.PageSize = size
	}
	for _, r := range rawList {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		item := compactSkill(m)
		if item.ID == "" {
			continue
		}
		item.Installed = IsInstalled(item.ID)
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func compactSkill(m map[string]any) SkillItem {
	id := firstString(m, "id", "Id", "ID")
	name := firstString(m, "display_name", "name")
	if name == "" {
		if i := strings.LastIndex(id, "/"); i >= 0 {
			name = id[i+1:]
		} else {
			name = id
		}
	}
	return SkillItem{
		ID:            id,
		Name:          name,
		Description:   firstString(m, "description", "Description"),
		Developer:     firstString(m, "developer", "owner", "Developer"),
		Category:      firstString(m, "category", "Category"),
		License:       firstString(m, "license", "License"),
		URL:           baseURL + "/skills/" + id,
		SourceURL:     firstString(m, "source_url", "sourceUrl"),
		LogoURL:       firstString(m, "logo_url", "logoUrl"),
		ViewCount:     firstInt(m, "view_count", "viewCount"),
		DownloadCount: firstInt(m, "downloads", "download_count", "downloadCount"),
	}
}

// Detail 获取技能详情。
func (c *Client) Detail(ctx context.Context, id string) (*SkillDetail, error) {
	norm, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	data, err := c.getData(ctx, "/openapi/v1/skills/"+norm, nil)
	if err != nil {
		return nil, err
	}
	item := compactSkill(data)
	d := &SkillDetail{
		ID:             norm,
		Name:           item.Name,
		Description:    item.Description,
		Developer:      item.Developer,
		Category:       item.Category,
		License:        item.License,
		URL:            item.URL,
		SourceURL:      item.SourceURL,
		LogoURL:        item.LogoURL,
		ViewCount:      item.ViewCount,
		DownloadCount:  item.DownloadCount,
		InstallCommand: data["install_command"],
		UpdatedAt:      firstString(data, "last_modified"),
		Installed:      IsInstalled(norm),
	}
	if d.Installed {
		d.InstallDir = InstallDir(norm)
	}
	return d, nil
}

// SkillContent 读取 SKILL.md 正文。
func (c *Client) SkillContent(ctx context.Context, id string) (string, error) {
	norm, err := NormalizeID(id)
	if err != nil {
		return "", err
	}
	env, err := c.getJSON(ctx, "/api/v1/skills/"+norm+"/repo/raw", url.Values{"FilePath": {"SKILL.md"}})
	if err != nil {
		return "", err
	}
	if content := firstString(env, "Content", "content"); content != "" {
		return content, nil
	}
	if data, ok := env["Data"].(map[string]any); ok {
		return firstString(data, "Content", "content"), nil
	}
	return "", nil
}

// DownloadArchive 下载技能压缩包（默认 master 版本）。
func (c *Client) DownloadArchive(ctx context.Context, id, revision string) ([]byte, error) {
	norm, err := NormalizeID(id)
	if err != nil {
		return nil, err
	}
	rev := strings.TrimSpace(revision)
	if rev == "" {
		rev = "master"
	}
	if !revisionPattern.MatchString(rev) {
		return nil, errors.New("版本名不合法")
	}
	u := baseURL + "/skills/" + norm + "/archive/zip/" + url.PathEscape(rev)
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "oc-manager-skillhub/1.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载技能压缩包失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, errors.New("技能市场接口限流，请稍后再试")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载技能压缩包失败：HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取技能压缩包失败：%w", err)
	}
	if len(data) > maxArchiveBytes {
		return nil, errors.New("技能压缩包超过 64MB 限制")
	}
	if len(data) == 0 {
		return nil, errors.New("技能压缩包为空")
	}
	return data, nil
}

func (c *Client) getJSON(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	u := baseURL + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "oc-manager-skillhub/1.0")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求技能市场接口失败：%w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJSONBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取技能市场响应失败：%w", err)
	}
	if len(body) > maxJSONBytes {
		return nil, errors.New("技能市场响应超过大小限制")
	}
	var env map[string]any
	if err := json.Unmarshal(body, &env); err != nil {
		if resp.StatusCode == http.StatusTooManyRequests {
			return nil, errors.New("技能市场接口限流，请稍后再试")
		}
		return nil, fmt.Errorf("解析技能市场响应失败：%w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, errors.New("技能市场接口限流，请稍后再试")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if msg := firstString(env, "message", "Message"); msg != "" {
			return nil, fmt.Errorf("技能市场接口错误：%s", msg)
		}
		return nil, fmt.Errorf("技能市场接口返回 HTTP %d", resp.StatusCode)
	}
	return env, nil
}

func (c *Client) getData(ctx context.Context, path string, query url.Values) (map[string]any, error) {
	env, err := c.getJSON(ctx, path, query)
	if err != nil {
		return nil, err
	}
	if data, ok := env["data"].(map[string]any); ok {
		return data, nil
	}
	if data, ok := env["Data"].(map[string]any); ok {
		return data, nil
	}
	return env, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func firstInt(m map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		case json.Number:
			n, _ := v.Int64()
			return int(n)
		}
	}
	return 0
}
