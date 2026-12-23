// Command coagents 启动 Coagents 原生桌面主窗口（默认 M3 群聊工作台，mygo-antdesign v2）。
package main

import (
	"flag"
	"log"

	"coagents/internal/ui"
)

func main() {
	dir := flag.String("dir", "", "启动后自动打开的 Git 工作区目录（可选）")
	scan := flag.Bool("scan", true, "首次无 agents.json 缓存时自动扫描本地 agent 驱动")
	m1 := flag.Bool("m1", false, "使用旧版 M1 单页视图（默认启动 M3 群聊视图）")
	flag.Parse()

	eng := ui.NewLocalEngine(ui.LocalEngineOptions{AutoScan: *scan})
	eng.Start()
	ctrl := ui.NewController(eng)
	if *dir != "" {
		_ = ctrl.OpenWorkspace(*dir)
	}
	if !*m1 {
		m3 := ui.NewM3Controller(eng)
		if err := ui.RunM3DesktopApp("Coagents — 多智能体群聊工作台", m3); err != nil {
			log.Fatalf("coagents M3 desktop exited: %v", err)
		}
		return
	}
	if err := ui.RunDesktopApp("Coagents — 多智能体工作台", ctrl); err != nil {
		log.Fatalf("coagents desktop exited: %v", err)
	}
}
