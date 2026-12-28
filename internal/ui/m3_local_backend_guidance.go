package ui

import "strings"

const (
	m3EngineLaunchBaseCommand = "coagents -backend engine"
	m3LocalBackendTitle       = "当前为本地只读后端（LocalEngine）"
	m3LocalBackendCapability  = "可打开工作区与本地使用，但不支持配置角色、为角色添加多个本机 CLI 实例或运行 engine 后端的多角色协同。"
	m3LocalBackendHowTo       = "完整协作请退出本窗口后，在终端用 engine 后端启动（需要已校准的可用本机 CLI）。"
	m3LocalBackendCopyLabel   = "复制启动命令"
)

// m3EngineLaunchCommand 是本地只读后端引导中展示/复制的精确 engine 启动命令：仅 BackendKind=="local"
// 返回命令，engine/未知/空保持空。非空 workspace 原样放进双引号（不 Clean、不 trim、不转义反斜杠），
// 以保留空格与路径原文；若路径含双引号或 CR/LF 则安全回退为仅基础命令，绝不输出坏命令。
func m3EngineLaunchCommand(v M3View) string {
	if v.BackendKind != "local" {
		return ""
	}
	if strings.TrimSpace(v.Workspace) == "" || strings.ContainsAny(v.Workspace, "\"\r\n") {
		return m3EngineLaunchBaseCommand
	}
	return m3EngineLaunchBaseCommand + ` -dir "` + v.Workspace + `"`
}
