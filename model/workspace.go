package model

// WorkspaceInfo 是一个工作区（本机或远端 OC）的对外信息；不包含远端访问密码。
type WorkspaceInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"` // local / remote
	URL         string `json:"url,omitempty"`
	HasPassword bool   `json:"hasPassword,omitempty"`
	Status      string `json:"status"` // online / connecting / unauthenticated / offline
	Error       string `json:"error,omitempty"`
	LatencyMs   int64  `json:"latencyMs,omitempty"`
}

// RemoteWorkspaceInput 是新增或编辑远端工作区的输入参数。
type RemoteWorkspaceInput struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Password string `json:"password"`
}

// WorkspaceTestResult 是测试远端工作区连接的结果。
type WorkspaceTestResult struct {
	OK        bool   `json:"ok"`
	Message   string `json:"message"`
	Status    string `json:"status"`
	LatencyMs int64  `json:"latencyMs,omitempty"`
}
