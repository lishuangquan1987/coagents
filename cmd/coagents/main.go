// Command coagents 启动 Coagents M1 原生桌面主窗口（mygo-antdesign v2）。
package main

import (
	"flag"
	"log"

	"coagents/internal/ui"
)

func main() {
	dir := flag.String("dir", "", "启动后自动打开的 Git 工作区目录（可选）")
	scan := flag.Bool("scan", true, "首次无 agents.json 缓存时自动扫描本地 agent 驱动")
	flag.Parse()

	eng := ui.NewLocalEngine(ui.LocalEngineOptions{AutoScan: *scan})
	eng.Start()
	ctrl := ui.NewController(eng)
	if *dir != "" {
		_ = ctrl.OpenWorkspace(*dir)
	}
	if err := ui.RunDesktopApp("Coagents — 多智能体工作台", ctrl); err != nil {
		log.Fatalf("coagents desktop exited: %v", err)
	}
}
