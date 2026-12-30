package workspace

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"oc-manager/model"
)

// fakeRemote 是模拟远端 OC Manager Web 服务的测试服务器。
type fakeRemote struct {
	srv             *httptest.Server
	mu              sync.Mutex
	password        string
	gotCalls        []string
	rejectAll       bool // 模拟会话失效：/api/app-call 一律返回 401
	rejectNextCalls int  // 仅接下来 N 次 /api/app-call 返回 401（验证自动重新登录后重试成功）
	events          chan string
}

func newFakeRemote(t *testing.T, password string) *fakeRemote {
	t.Helper()
	fr := &fakeRemote{password: password, events: make(chan string, 4)}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Password string `json:"password"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		fr.mu.Lock()
		want := fr.password
		fr.mu.Unlock()
		if p.Password != want {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"访问密码错误"}`))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "oc_session", Value: "ok", Path: "/"})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true}`))
	})
	mux.HandleFunc("/api/app-call", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("oc_session"); err != nil || c.Value != "ok" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"未登录或登录已过期"}`))
			return
		}
		fr.mu.Lock()
		reject := fr.rejectAll
		if fr.rejectNextCalls > 0 {
			fr.rejectNextCalls--
			reject = true
		}
		fr.mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"未登录或登录已过期"}`))
			return
		}
		var p struct {
			Method string            `json:"method"`
			Args   []json.RawMessage `json:"args"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		fr.mu.Lock()
		fr.gotCalls = append(fr.gotCalls, p.Method)
		fr.mu.Unlock()
		switch p.Method {
		case "GetCommands":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"title":"CLI"}]`))
		case "Echo":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"args": p.Args})
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"unsupported method"}`))
		}
	})
	mux.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie("oc_session"); err != nil || c.Value != "ok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
		for {
			select {
			case data := <-fr.events:
				_, _ = w.Write([]byte("event: oc-event\ndata: " + data + "\n\n"))
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	fr.srv = httptest.NewServer(mux)
	t.Cleanup(fr.srv.Close)
	return fr
}

func TestNormalizeRemoteURL(t *testing.T) {
	okCases := map[string]string{
		"https://Example.com/":          "https://example.com",
		"http://127.0.0.1:8081":         "http://127.0.0.1:8081",
		"https://[::1]:8443/":           "https://[::1]:8443",
		"https://x.opentunnel.example/": "https://x.opentunnel.example",
	}
	for in, want := range okCases {
		got, err := normalizeRemoteURL(in)
		if err != nil || got != want {
			t.Fatalf("normalizeRemoteURL(%q) = %q, %v；期望 %q", in, got, err, want)
		}
	}
	badCases := []string{"", "ftp://example.com", "https://example.com/path", "https://user@example.com", "not-a-url"}
	for _, in := range badCases {
		if got, err := normalizeRemoteURL(in); err == nil {
			t.Fatalf("normalizeRemoteURL(%q) 应失败，实际返回 %q", in, got)
		}
	}
}

func TestManagerRemoteLifecycle(t *testing.T) {
	fr := newFakeRemote(t, "secret-pass")
	var eventMu sync.Mutex
	type gotEvent struct{ id, name, data string }
	events := make(chan gotEvent, 4)
	selfAddresses := []string{"http://127.0.0.1:8081", "http://localhost:8081", "https://self.example.com"}
	storeDir := t.TempDir()
	ctx := context.Background()

	m := NewManager(Options{
		StoreDir: storeDir,
		SelfAddresses: func() []string {
			return selfAddresses
		},
		OnEvent: func(workspaceID, name, data string) {
			eventMu.Lock()
			defer eventMu.Unlock()
			events <- gotEvent{workspaceID, name, data}
		},
	})
	m.Start(ctx)
	t.Cleanup(m.Close)

	// 1. 不能添加当前本机 Web 服务的本地/远程访问地址
	for _, selfURL := range []string{"http://127.0.0.1:8081", "http://localhost:8081", "https://self.example.com"} {
		res := m.Test(ctx, model.RemoteWorkspaceInput{Name: "本机", URL: selfURL, Password: "secret-pass"})
		if res.OK || !strings.Contains(res.Message, "不能添加") {
			t.Fatalf("本机地址 %s 应被拒绝，实际 %+v", selfURL, res)
		}
	}
	// 其它本机端口允许（不是当前本机 Web 服务地址）：8082 没有真实服务，
	// 只断言不会被「不能添加本机地址」校验拒绝（应因连接失败返回其它错误）
	if res := m.Test(ctx, model.RemoteWorkspaceInput{Name: "另一个实例", URL: "http://127.0.0.1:8082", Password: "secret-pass"}); strings.Contains(res.Message, "不能添加") {
		t.Fatalf("其它本机端口不应被当作当前本机 Web 服务拒绝: %+v", res)
	}

	// 2. 密码错误时测试/添加失败
	if res := m.Test(ctx, model.RemoteWorkspaceInput{Name: "远程", URL: fr.srv.URL, Password: "wrong"}); res.OK || res.Status != StatusUnauthenticated {
		t.Fatalf("密码错误应返回 unauthenticated，实际 %+v", res)
	}
	if _, err := m.Add(ctx, model.RemoteWorkspaceInput{Name: "远程", URL: fr.srv.URL, Password: "wrong"}); err == nil {
		t.Fatal("密码错误时 Add 应失败")
	}
	if _, err := m.Add(ctx, model.RemoteWorkspaceInput{Name: "本机", URL: "http://127.0.0.1:8081", Password: "secret-pass"}); err == nil {
		t.Fatal("本机 Web 服务地址 Add 应失败")
	}

	// 3. 测试与添加成功
	res := m.Test(ctx, model.RemoteWorkspaceInput{Name: "远程", URL: fr.srv.URL, Password: "secret-pass"})
	if !res.OK || res.Status != StatusOnline {
		t.Fatalf("测试连接应成功，实际 %+v", res)
	}
	info, err := m.Add(ctx, model.RemoteWorkspaceInput{Name: "远程", URL: fr.srv.URL, Password: "secret-pass"})
	if err != nil {
		t.Fatalf("Add 失败: %v", err)
	}
	if info.Type != "remote" || !info.HasPassword || info.ID == "" || info.Status != StatusOnline {
		t.Fatalf("Add 返回信息不符: %+v", info)
	}
	list := m.List()
	if len(list) != 2 || list[0].ID != localWorkspaceID || list[0].Type != "local" || list[1].ID != info.ID {
		t.Fatalf("List 结果不符: %+v", list)
	}
	if list[1].HasPassword != true {
		t.Fatal("List 应包含 hasPassword 标记")
	}

	// 4. 统一调用透传参数与返回值
	out, err := m.Call(ctx, info.ID, "Echo", []json.RawMessage{json.RawMessage(`"hello"`), json.RawMessage(`123`)})
	if err != nil {
		t.Fatalf("Call 失败: %v", err)
	}
	obj, ok := out.(map[string]interface{})
	if !ok {
		t.Fatalf("Call 返回类型不符: %T", out)
	}
	args, ok := obj["args"].([]interface{})
	if !ok || len(args) != 2 || args[0] != "hello" || args[1] != json.Number("123") {
		t.Fatalf("Call 参数透传/返回不符: %+v", obj)
	}

	// 5. 远端事件转发
	fr.events <- `{"type":"test-event"}`
	select {
	case ev := <-events:
		if ev.id != info.ID || ev.name != "oc-event" || ev.data != `{"type":"test-event"}` {
			t.Fatalf("事件转发不符: %+v", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待远端事件超时")
	}

	// 6. 编辑名称（密码留空沿用旧密码）
	updated, err := m.Update(ctx, info.ID, model.RemoteWorkspaceInput{Name: "远程2", URL: fr.srv.URL})
	if err != nil {
		t.Fatalf("Update 失败: %v", err)
	}
	if updated.Name != "远程2" || !updated.HasPassword {
		t.Fatalf("Update 结果不符: %+v", updated)
	}

	// 7. 重新登录：错误密码失败，正确密码成功
	if _, err := m.Login(ctx, info.ID, "bad"); err == nil {
		t.Fatal("Login 错误密码应失败")
	}
	if info2, err := m.Login(ctx, info.ID, "secret-pass"); err != nil || info2.Status != StatusOnline {
		t.Fatalf("Login 正确密码应成功: info=%+v err=%v", info2, err)
	}

	// 8. 持久化：重建管理器仍能读回节点（密码与地址）
	m2 := NewManager(Options{StoreDir: storeDir})
	list2 := m2.List()
	if len(list2) != 2 || list2[1].Name != "远程2" || !list2[1].HasPassword {
		t.Fatalf("持久化读取不符: %+v", list2)
	}

	// 9a. 单次 401（会话过期）：Call 自动重新登录一次后重试成功
	fr.mu.Lock()
	fr.rejectNextCalls = 1
	fr.mu.Unlock()
	if _, err := m.Call(ctx, info.ID, "Echo", []json.RawMessage{json.RawMessage(`"y"`)}); err != nil {
		t.Fatalf("401 自动重新登录后应重试成功: %v", err)
	}
	waitNodeStatus(t, m, info.ID, StatusOnline)

	// 9. 远端会话失效：Call 自动重登一次后仍失败 → 标记未认证
	fr.mu.Lock()
	fr.rejectAll = true
	fr.mu.Unlock()
	if _, err := m.Call(ctx, info.ID, "Echo", []json.RawMessage{json.RawMessage(`"x"`)}); err == nil {
		t.Fatal("远端会话失效时 Call 应返回错误")
	}
	fr.mu.Lock()
	fr.rejectAll = false
	fr.mu.Unlock()
	waitNodeStatus(t, m, info.ID, StatusUnauthenticated)

	// 10. 删除远端工作区
	if err := m.Remove(info.ID); err != nil {
		t.Fatalf("Remove 失败: %v", err)
	}
	if list := m.List(); len(list) != 1 || list[0].ID != localWorkspaceID {
		t.Fatalf("Remove 后列表不符: %+v", list)
	}
}

// waitNodeStatus 等待指定远端节点进入指定状态（最多 2 秒）。
func waitNodeStatus(t *testing.T, m *Manager, id, status string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, w := range m.List() {
			if w.ID == id {
				if w.Status == status {
					return
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("节点 %s 未在限定时间内进入状态 %s", id, status)
}
