package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo"
)

// m3WorkspacePickerDefaultPath 供原生目录选择器的 DefaultPath：trim 后仅在非空且真实存在为目录时
// 返回 filepath.Clean(current)，否则空串；不创建目录、不探测 Git。
func m3WorkspacePickerDefaultPath(current string) string {
	current = strings.TrimSpace(current)
	if current == "" {
		return ""
	}
	info, err := os.Stat(current)
	if err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Clean(current)
}

// m3WorkspaceDialogOptions 构造原生“选择文件夹”目录选择选项：仅设置目录选择所需字段，不启用
// 创建目录/隐藏文件等无关选项；Message 明确只选本机 Git 仓库且 Coagents 不会代为 git init。
func m3WorkspaceDialogOptions(current string) mygo.OpenDialogOptions {
	return mygo.OpenDialogOptions{
		Directory:   true,
		Multiple:    false,
		Title:       "选择 Git 工作区文件夹",
		ButtonLabel: "打开工作区",
		Message:     "选择本机 Git 仓库文件夹作为工作区；Coagents 不会代为执行 git init，非 Git 目录不会被打开。",
		DefaultPath: m3WorkspacePickerDefaultPath(current),
	}
}

// m3PickWorkspaceFolder 调用注入的 native opener：error→真实 Notice（含底层错误）并返回 false；
// 取消/空结果/首项空白→返回 false 且不记 Notice；成功→返回首项原样路径与 true。任何路径都不直接
// 发 Engine 命令，后续由 OpenWorkspace 走既有校验；open 参数供测试注入，生产使用 mygo.Dialog.Open。
func m3PickWorkspaceFolder(c *M3Controller, current string, open func(mygo.OpenDialogOptions) ([]string, error)) (path string, ok bool) {
	paths, err := open(m3WorkspaceDialogOptions(current))
	if err != nil {
		_ = c.recordNotice(fmt.Errorf("选择工作区文件夹失败：%w", err))
		return "", false
	}
	if len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
		return "", false
	}
	return paths[0], true
}
