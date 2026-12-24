package ui

// LayoutParams 是群聊主视图按窗口宽度计算的纯布局参数，不依赖 mygo。
type LayoutParams struct {
	Width            int
	Narrow           bool
	DetailMode       string // "drawer" 或 "page"
	BubbleMaxWidth   int
	ShowMemberStrip  bool
	InputPlaceholder string
}

const queuedPlaceholder = "任务进行中，暂不支持追加排队；请等本轮结束后发送"
const idlePlaceholder = "输入下一轮指令或补充说明（Enter 发送）"

// ComputeLayout 根据窗口宽度与运行状态计算布局参数与输入框提示文案。
func ComputeLayout(width int, running bool) LayoutParams {
	if width <= 0 {
		width = 1024
	}
	narrow := width < 900
	detailMode := "drawer"
	bubbleMax := width * 3 / 5
	if narrow {
		detailMode = "page"
		bubbleMax = width * 85 / 100
	}
	placeholder := idlePlaceholder
	if running {
		placeholder = queuedPlaceholder
	}
	return LayoutParams{
		Width:            width,
		Narrow:           narrow,
		DetailMode:       detailMode,
		BubbleMaxWidth:   bubbleMax,
		ShowMemberStrip:  !narrow,
		InputPlaceholder: placeholder,
	}
}
