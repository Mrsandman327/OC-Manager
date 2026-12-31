package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"oc-manager/model"
	"oc-manager/service/opencode"
	"oc-manager/service/tunnel"
	"oc-manager/service/web"
	"oc-manager/service/workspace"
)

// workspaceLocalMethods 是始终在当前本机执行的接口集合（无论当前激活哪个工作区）：
//   - 工作区管理方法（管理对象是当前端自身的工作区配置）；
//   - 当前本机页面 Web 服务与远程访问相关方法（远端 Web 服务也禁用了这些方法）；
//   - 本机局域网 IPv4 查询（本机 Web 服务配置与二维码使用）。
var workspaceLocalMethods = map[string]bool{
	"ListWorkspaces":           true,
	"AddRemoteWorkspace":       true,
	"UpdateRemoteWorkspace":    true,
	"RemoveRemoteWorkspace":    true,
	"TestRemoteWorkspace":      true,
	"LoginRemoteWorkspace":     true,
	"ReconnectRemoteWorkspace": true,
	"StartFrontendWeb":         true,
	"StopFrontendWeb":          true,
	"GetFrontendWebStatus":     true,
	"SetFrontendWebPassword":   true,
	"StartRemoteAccess":        true,
	"StopRemoteAccess":         true,
	"GetRemoteAccessStatus":    true,
	"ResetRemoteAccess":        true,
	"GetLanIPv4":               true,
	// 本机用户/系统交互类方法：外部链接用本机浏览器打开、附件对话框选本机文件、
	// 终端按钮在本地拉起（远端工作区下按钮已隐藏，此处兜底避免误发到远端）
	"OpenURL":               true,
	"OpenFilesDialog":       true,
	"LaunchWindowsTerminal": true,
	// 独立文件浏览器窗口由本机 Wails 创建（窗口内会恢复当前工作区并加载对应节点文件）
	"OpenFileBrowserWindow": true,
}

// getWorkspaceManager 返回工作区管理器（惰性创建并启动后台探测）。
func (a *App) getWorkspaceManager() *workspace.Manager {
	a.workspaceMu.Lock()
	defer a.workspaceMu.Unlock()
	if a.workspaceMgr == nil {
		a.workspaceMgr = workspace.NewManager(workspace.Options{
			SelfAddresses: a.selfWorkspaceAddresses,
			OnEvent: func(workspaceID, eventName, data string) {
				// 只转发 OpenCode 常规事件，避免把工作区事件再次转发造成反馈放大
				switch eventName {
				case "oc-event", "oc-event-error", "sse-lagged", "oc-web-status", "oc-update-status", "oc-network-config-changed":
				default:
					return
				}
				// 远端事件统一包装后经现有事件通道转发给桌面端与浏览器端；
				// 前端按 workspaceId 只处理当前激活工作区的事件。
				payload, err := json.Marshal(map[string]string{
					"workspaceId": workspaceID,
					"name":        eventName,
					"data":        data,
				})
				if err != nil {
					return
				}
				opencode.BroadcastFrontendEvent("oc-workspace-event", string(payload))
			},
			OnStatus: func(info model.WorkspaceInfo) {
				// 远端节点在线/离线/未认证状态变化时实时推送给前端（不含密码）
				payload, err := json.Marshal(info)
				if err != nil {
					return
				}
				opencode.BroadcastFrontendEvent("oc-workspace-status", string(payload))
			},
		})
		a.workspaceMgr.Start(context.Background())
	}
	return a.workspaceMgr
}

// stopWorkspaceManager 关闭工作区管理器（停止远端连接与事件订阅）。
func (a *App) stopWorkspaceManager() {
	a.workspaceMu.Lock()
	m := a.workspaceMgr
	a.workspaceMgr = nil
	a.workspaceMu.Unlock()
	if m != nil {
		m.Close()
	}
}

// selfWorkspaceAddresses 返回当前本机 OC Manager 自身 Web 服务的访问地址
// （本地访问地址集合 + 当前/已保存的远程访问地址）。
// 新增/编辑远端工作区时用于拒绝把当前本机服务添加为远端工作区；
// 其它本机/局域网地址（例如另一个端口上的另一套 OC Manager）不会被拒绝。
func (a *App) selfWorkspaceAddresses() []string {
	var out []string
	if host, port, running := web.FrontendWebListen(); running && port > 0 {
		hosts := make(map[string]struct{})
		wildcard := host == "" || host == "0.0.0.0" || host == "::" || host == "[::]"
		if wildcard {
			// 监听通配地址时，本机可通过回环地址、局域网 IP、主机名访问该服务
			for _, h := range []string{"127.0.0.1", "localhost", "::1", "::", "0.0.0.0"} {
				hosts[h] = struct{}{}
			}
			if ip := web.GetLanIPv4(); ip != "" {
				hosts[ip] = struct{}{}
			}
			if hostname, err := os.Hostname(); err == nil {
				if h := strings.TrimSpace(hostname); h != "" {
					hosts[h] = struct{}{}
				}
			}
		} else {
			// 只绑定具体地址时仅加入该地址（同端口的回环别名由 isSelfAddress 兜底判断）
			hosts[host] = struct{}{}
		}
		for h := range hosts {
			out = append(out, "http://"+net.JoinHostPort(h, strconv.Itoa(port)))
		}
	}
	// 当前正在运行的远程访问地址
	if st := a.getRemoteTunnel().Status(); st.URL != "" {
		out = append(out, st.URL)
	}
	// 已保存但当前未开启的隧道身份地址
	if stored := tunnel.StoredPublicURL(); stored != "" {
		out = append(out, stored)
	}
	return out
}

// ListWorkspaces 返回工作区列表与连接状态（本机 + 远端，不含远端访问密码）。
func (a *App) ListWorkspaces() []model.WorkspaceInfo {
	return a.getWorkspaceManager().List()
}

// TestRemoteWorkspace 测试远端 OC 地址与访问密码是否可用（不保存配置）。
func (a *App) TestRemoteWorkspace(input model.RemoteWorkspaceInput) model.WorkspaceTestResult {
	return a.getWorkspaceManager().Test(context.Background(), input)
}

// AddRemoteWorkspace 新增远端工作区：校验地址（不能是当前本机 Web 服务地址）并测试登录成功后才保存。
func (a *App) AddRemoteWorkspace(input model.RemoteWorkspaceInput) (model.WorkspaceInfo, error) {
	return a.getWorkspaceManager().Add(context.Background(), input)
}

// UpdateRemoteWorkspace 编辑远端工作区（密码留空时沿用原密码）。
func (a *App) UpdateRemoteWorkspace(id string, input model.RemoteWorkspaceInput) (model.WorkspaceInfo, error) {
	return a.getWorkspaceManager().Update(context.Background(), id, input)
}

// RemoveRemoteWorkspace 删除远端工作区配置（不影响远端 OC 本身）。
func (a *App) RemoveRemoteWorkspace(id string) error {
	return a.getWorkspaceManager().Remove(id)
}

// LoginRemoteWorkspace 用新的访问密码重新登录远端节点。
func (a *App) LoginRemoteWorkspace(id, password string) (model.WorkspaceInfo, error) {
	return a.getWorkspaceManager().Login(context.Background(), id, password)
}

// ReconnectRemoteWorkspace 重新连接远端节点。
func (a *App) ReconnectRemoteWorkspace(id string) (model.WorkspaceInfo, error) {
	return a.getWorkspaceManager().Reconnect(context.Background(), id)
}

// WorkspaceCall 是所有前端接口调用的统一入口：按工作区把调用路由到本机或远端节点。
// 本机工作区与工作区管理方法在本机执行；远端工作区转发到远端 OC Manager 的 Web 服务 /api/app-call。
// argsJSON 是 JSON 数组字符串（例如 "[arg0,arg1]"），用于统一 Wails 绑定与 HTTP 两端的参数传递。
func (a *App) WorkspaceCall(workspaceID, method, argsJSON string) (interface{}, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	args, err := parseWorkspaceCallArgs(argsJSON)
	if err != nil {
		return nil, err
	}
	if workspaceID == "" || workspaceID == "local" || workspaceLocalMethods[method] {
		return a.callFrontendMethod(method, args)
	}
	return a.getWorkspaceManager().Call(context.Background(), workspaceID, method, args)
}

// parseWorkspaceCallArgs 解析前端传来的 JSON 参数数组；空串或 null 视为无参数。
func parseWorkspaceCallArgs(argsJSON string) ([]json.RawMessage, error) {
	trimmed := strings.TrimSpace(argsJSON)
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var args []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &args); err != nil {
		return nil, fmt.Errorf("解析调用参数失败: %w", err)
	}
	return args, nil
}
