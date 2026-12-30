package main

import (
	"testing"

	"oc-manager/model"
	"oc-manager/service/workspace"
)

// TestWorkspaceCallLocalAndManagementRouting 验证统一调用入口的路由规则：
//   - 本机工作区调用走本地分发器；
//   - 工作区管理方法无论当前工作区 ID 是什么都在本机执行；
//   - 不存在的远端工作区返回错误；
//   - 参数 JSON 非法时报错。
func TestWorkspaceCallLocalAndManagementRouting(t *testing.T) {
	a := NewApp()
	// 注入临时目录的管理器，避免读写真实用户配置
	a.workspaceMgr = workspace.NewManager(workspace.Options{StoreDir: t.TempDir()})

	out, err := a.WorkspaceCall("local", "GetCommands", "[]")
	if err != nil || out == nil {
		t.Fatalf("本机 GetCommands 调用失败: out=%v err=%v", out, err)
	}

	if _, err := a.WorkspaceCall("local", "GetCommands", "not-json"); err == nil {
		t.Fatal("非法参数 JSON 应返回错误")
	}

	// 工作区管理方法 ListWorkspaces 即使传入不存在的 workspaceID 也应在本机执行
	list, err := a.WorkspaceCall("ws_not_exist", "ListWorkspaces", "[]")
	if err != nil {
		t.Fatalf("ListWorkspaces 应走本机执行: %v", err)
	}
	items, ok := list.([]model.WorkspaceInfo)
	if !ok || len(items) != 1 || items[0].ID != "local" {
		t.Fatalf("ListWorkspaces 结果不符: %#v", list)
	}

	// 本地用户/系统交互方法必须是本机执行（使用不存在的远端 workspaceID 也不应报“工作区不存在”）
	for _, tc := range []struct{ method, args string }{
		{"OpenURL", `["https://example.com"]`},
		{"OpenFileBrowserWindow", `["/tmp",false]`},
	} {
		if _, err := a.WorkspaceCall("ws_not_exist", tc.method, tc.args); err != nil {
			t.Fatalf("%s 应在本机执行，不应路由到远端: %v", tc.method, err)
		}
	}

	// 非本机固定方法 + 不存在的远端工作区应报错
	if _, err := a.WorkspaceCall("ws_not_exist", "GetCommands", "[]"); err == nil {
		t.Fatal("不存在的远端工作区应返回错误")
	}
}
