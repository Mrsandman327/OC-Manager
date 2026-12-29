package tunnel

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"regexp"
	"strconv"
	"strings"
)

// Route 命名与 SNI 解析：对齐 OpenTunnel 协议（spec/vectors/names.json、routes.json）。
// 隧道主机名形如 <id>.opentunnel.xyz，我们使用一条随机 route，访问地址为
// https://<route>.<id>.opentunnel.xyz；route 名是 URL 里唯一的秘密，尽量随机且不记日志。

// RootRoute 表示直接使用隧道主机名（不带子域）。
const RootRoute = "@"

// routeLabelPattern 是合法的非 @ route 名（同时用于 profile 名）：一个小写 DNS label。
var routeLabelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// routeAlphabet 是生成随机 route 使用的字符集（小写字母 + 数字）。
const routeAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// routeRandomLength 随机 route 名的长度（协议/README 默认 16 位）。
const routeRandomLength = 16

// IsValidRoute 判断 route 名是否合法：@ 或一个小写 DNS label。
func IsValidRoute(value string) bool {
	return value == RootRoute || routeLabelPattern.MatchString(value)
}

// PublicHostname 返回 route 的公开主机名：<route>.<hostname>（@ 时直接用 hostname）。
func PublicHostname(route, hostname string) string {
	if route == RootRoute {
		return hostname
	}
	return route + "." + hostname
}

// PublicURL 返回 route 的公开 HTTPS 地址。
func PublicURL(route, hostname string) string {
	return "https://" + PublicHostname(route, hostname)
}

// RouteForSNI 根据 TLS SNI 解析 route 名；不匹配返回空串。
// 规则（对齐 spec/vectors/routes.json）：
//   - sni 等于隧道主机名（忽略大小写）→ @
//   - sni 为 <label>.<hostname> → label（必须是一个合法 DNS label，不允许多级或前缀匹配）
//   - 其它 → 空串
func RouteForSNI(sni, hostname string) string {
	name := strings.ToLower(strings.TrimSpace(sni))
	host := strings.ToLower(strings.TrimSpace(hostname))
	if name == "" || host == "" {
		return ""
	}
	if name == host {
		return RootRoute
	}
	suffix := "." + host
	if !strings.HasSuffix(name, suffix) {
		return ""
	}
	route := strings.TrimSuffix(name, suffix)
	if !routeLabelPattern.MatchString(route) {
		return ""
	}
	return route
}

// Target 是 route 在本机的转发目标（host:port）。
type Target struct {
	Host string
	Port int
}

// Addr 返回 net.Dial 使用的地址（IPv6 会正确加方括号）。
func (t Target) Addr() string {
	return net.JoinHostPort(t.Host, strconv.Itoa(t.Port))
}

// ParseTarget 校验并解析 host:port 形式的转发目标。
// 规则对齐 spec/vectors/names.json 的 target 用例：
//   - 必须带端口号（1-65535）
//   - 支持 [IPv6]:port
//   - 不允许带 scheme 或路径
func ParseTarget(value string) (Target, error) {
	separator := strings.LastIndex(value, ":")
	if separator == -1 {
		return Target{}, fmt.Errorf("无效的隧道转发目标 %q：缺少端口号", value)
	}
	portText := value[separator+1:]
	if len(portText) < 1 || len(portText) > 5 {
		return Target{}, fmt.Errorf("无效的隧道转发目标 %q：端口号格式错误", value)
	}
	for i := 0; i < len(portText); i++ {
		if portText[i] < '0' || portText[i] > '9' {
			return Target{}, fmt.Errorf("无效的隧道转发目标 %q：端口号格式错误", value)
		}
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return Target{}, fmt.Errorf("无效的隧道转发目标 %q：端口超出范围", value)
	}
	host := value[:separator]
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") {
			return Target{}, fmt.Errorf("无效的隧道转发目标 %q：IPv6 地址缺少右括号", value)
		}
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return Target{}, fmt.Errorf("无效的隧道转发目标 %q：缺少主机名", value)
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '-' || c == '_' || c == ':'
		if !valid {
			return Target{}, fmt.Errorf("无效的隧道转发目标 %q：主机名包含非法字符", value)
		}
	}
	return Target{Host: host, Port: port}, nil
}

// RandomRoute 用 crypto/rand 生成一个 16 位小写字母数字的随机 route 名。
func RandomRoute() (string, error) {
	buf := make([]byte, routeRandomLength)
	max := big.NewInt(int64(len(routeAlphabet)))
	for i := range buf {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("生成随机 route 失败: %w", err)
		}
		buf[i] = routeAlphabet[n.Int64()]
	}
	return string(buf), nil
}
