package acp

import (
	"encoding/json"
	"fmt"
	"strings"

	"coagents/internal/agent/outboxroot"
)

// readOnlyOutboxPermissionNote 在角色提示词与任务 prompt 之间插入只读成员 outbox 交付说明。
// 与 DSH 的 cwd=outbox 模式不同，ACP restricted 只允许 cwd 内读取，因此 cwd 保持仓库根；
// 写入不靠 cwd 移动，而靠 Host 的逐次白名单 edit 批准（见 allowReadOnlyOutboxPermission）。
func readOnlyOutboxPermissionNote(root *outboxroot.Root) string {
	var b strings.Builder
	b.WriteString("【只读成员 outbox 交付（必须遵守）】\n")
	fmt.Fprintf(&b, "- 当前工作目录仍是仓库根 %s；仓库内容可读，但本步骤是只读角色，不能修改仓库其它文件。\n", root.Repo)
	files := root.AllowedFiles()
	paths := root.AllowedPaths()
	if len(files) == 0 {
		b.WriteString("- 本步骤角色没有 outbox 白名单文件；不要写任何文件。\n")
		b.WriteString("- 只输出最终答案，不得尝试修改仓库或创建文件。")
		return b.String()
	}
	fmt.Fprintf(&b, "- 本步骤唯一允许写入的成员 outbox 白名单文件：%s。\n", strings.Join(paths, "、"))
	fmt.Fprintf(&b, "- 角色模板中写的 outbox/<name> 在本步骤对应写为上述绝对路径（即 .coagents/outbox/<member>/%s）；不要写到仓库根下的 outbox/ 或其它目录。\n", strings.Join(files, "、.coagents/outbox/<member>/"))
	b.WriteString("- 写入必须使用 Write/Edit 文件编辑工具；每次写入都会经过受限权限检查，只自动批准上述白名单文件的单次编辑，其它写入（越界/仓库其它文件/未列出的 outbox 文件）会被拒绝。\n")
	b.WriteString("- 不要使用 shell/终端工具；只交付白名单内的 outbox 文件，仓库其余文件保持只读。")
	return b.String()
}

// allowReadOnlyOutboxPermission 是 Driver 在只读 outbox 模式下交给 Host 的窄覆盖：仅当
// session/request_permission 是 edit、rawInput.file_path 与全部 locations 都精确命中本成员
// outbox 白名单文件时才允许选 allow_once；其它请求/路径/缺少位置信息一律返回 false，由原有
// never/ask 逻辑拒绝。该覆盖不改变 Capability/Approval 语义，也不批准 allow_always。
func allowReadOnlyOutboxPermission(params json.RawMessage, root *outboxroot.Root, repoCwd string) bool {
	var req permRequest
	if json.Unmarshal(params, &req) != nil {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(req.ToolCall.Kind), "edit") {
		return false
	}
	var raw struct {
		FilePath string `json:"file_path"`
	}
	if json.Unmarshal(req.ToolCall.RawInput, &raw) != nil || strings.TrimSpace(raw.FilePath) == "" {
		return false
	}
	if len(req.ToolCall.Locations) == 0 {
		return false
	}
	for _, loc := range req.ToolCall.Locations {
		if !root.Allows(loc.Path, repoCwd) {
			return false
		}
	}
	return root.Allows(raw.FilePath, repoCwd)
}
