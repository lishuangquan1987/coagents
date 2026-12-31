package ui

import (
	"encoding/json"
	"fmt"
)

// m3FooterActionsSignature 汇总 footer 动作区渲染读取的全部视图数据：只含 Cancel/Finish 两个详情动作
// 按钮的 Present 与全部字段，不含草稿文本（DraftInput/promptSig）或无关进度文本。footer 禁用原因与
// 取消/完成按钮的 ui.DynamicOn 仅在签名变化时重建，周期 rev 刷新不再替换 ant.Button 节点，跨 tick 的
// 按压/抬起仍能触发 OnClick（O-4）。代码上节点不再随 tick 重建；UIA 元素 id 在真窗保持稳定为推断——
// 本轮只实跑 MyGo Tester，未重跑真实窗口/CUA（R98 真窗旧版每 tick 重建/id 变化为历史事实）。
func m3FooterActionsSignature(v M3View) string {
	type footerButton struct {
		Present bool
		Button  ActionButton
	}
	cancel, cancelOK := detailActionButton(v.Buttons, DetailActionCancel)
	finish, finishOK := detailActionButton(v.Buttons, DetailActionFinish)
	payload := struct {
		Cancel footerButton
		Finish footerButton
	}{
		Cancel: footerButton{Present: cancelOK, Button: cancel},
		Finish: footerButton{Present: finishOK, Button: finish},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// 这些字段都是普通数据，实际不可达；未来若出现不可序列化字段，回退到包含 Present 与全部值的保守字符串。
		return fmt.Sprintf("!marshal:%v|cancel:%t %+v|finish:%t %+v", err, cancelOK, cancel, finishOK, finish)
	}
	return string(raw)
}
