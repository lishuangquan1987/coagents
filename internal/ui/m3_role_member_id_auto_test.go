package ui

import (
	"encoding/json"
	"reflect"
	"testing"

	myui "github.com/egoist/mygo/ui"
)

// TestRoleMembersWithDefaultLocalIDs 覆盖新增成员留空 localId 时的保存兜底：生成唯一 memberN、
// 大小写不敏感避开已有 ID、保留用户输入、不改入参。
func TestRoleMembersWithDefaultLocalIDs(t *testing.T) {
	cases := []struct {
		name string
		in   []RoleMemberDraft
		want []RoleMemberDraft
	}{
		{name: "nil", in: nil, want: nil},
		{
			name: "single blank gets member1",
			in:   []RoleMemberDraft{{AgentID: "dsh-a"}},
			want: []RoleMemberDraft{{LocalID: "member1", AgentID: "dsh-a"}},
		},
		{
			name: "skips existing member1",
			in:   []RoleMemberDraft{{LocalID: "member1", AgentID: "dsh-a"}, {AgentID: "dsh-b"}},
			want: []RoleMemberDraft{{LocalID: "member1", AgentID: "dsh-a"}, {LocalID: "member2", AgentID: "dsh-b"}},
		},
		{
			name: "case-insensitive collision",
			in:   []RoleMemberDraft{{LocalID: "Member1", AgentID: "dsh-a"}, {AgentID: "dsh-a"}},
			want: []RoleMemberDraft{{LocalID: "Member1", AgentID: "dsh-a"}, {LocalID: "member2", AgentID: "dsh-a"}},
		},
		{
			name: "other existing id uses lowest free member1",
			in:   []RoleMemberDraft{{LocalID: "dsh", AgentID: "dsh-a"}, {AgentID: "dsh-a"}},
			want: []RoleMemberDraft{{LocalID: "dsh", AgentID: "dsh-a"}, {LocalID: "member1", AgentID: "dsh-a"}},
		},
		{
			name: "multiple blanks and whitespace",
			in:   []RoleMemberDraft{{LocalID: "lead"}, {LocalID: "   "}, {}},
			want: []RoleMemberDraft{{LocalID: "lead"}, {LocalID: "member1"}, {LocalID: "member2"}},
		},
		{
			name: "preserve non-empty ids untouched",
			in:   []RoleMemberDraft{{LocalID: "C1-Main", AgentID: "dsh-a", Model: "model-a"}},
			want: []RoleMemberDraft{{LocalID: "C1-Main", AgentID: "dsh-a", Model: "model-a"}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := append([]RoleMemberDraft(nil), tc.in...)
			got := roleMembersWithDefaultLocalIDs(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("roleMembersWithDefaultLocalIDs() = %+v, want %+v", got, tc.want)
			}
			if !reflect.DeepEqual(tc.in, before) {
				t.Fatalf("helper must not mutate input: before=%+v after=%+v", before, tc.in)
			}
		})
	}
}

// TestM3BlankMemberIDsFilledWhenSaving 走真实 controller → fake 命令：给人机共用的内置角色成员
// 编辑添加两个留空 ID 的成员后直接保存，命令必须是合法 JSON 且自动得到 member1/member2；保存成功清草稿。
func TestM3BlankMemberIDsFilledWhenSaving(t *testing.T) {
	eng := &m3FakeEngine{proj: p7UIProjection(true)}
	c := NewM3Controller(eng)
	if err := c.OpenRoleEditor("coder"); err != nil {
		t.Fatalf("OpenRoleEditor: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := c.AddRoleMember(); err != nil {
			t.Fatalf("AddRoleMember #%d: %v", i+1, err)
		}
	}
	edit := c.View().RoleEdit
	if edit == nil || len(edit.Members) != 3 || edit.Members[1].LocalID != "" || edit.Members[2].LocalID != "" {
		t.Fatalf("保存前新增成员行应仍停留为空 localId（由保存时补全），got=%+v", edit)
	}

	if err := c.SaveRoleDraft(); err != nil {
		t.Fatalf("SaveRoleDraft(空白 localId): %v", err)
	}
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "set-role-members" {
		t.Fatalf("保存空白成员应只发 1 条 set-role-members：%+v", eng.cmds)
	}
	var members []roleMemberWire
	if err := json.Unmarshal([]byte(eng.cmds[0].Fields["members"]), &members); err != nil {
		t.Fatalf("members JSON 非法: %v", err)
	}
	want := []roleMemberWire{
		{LocalID: "c1", Agent: "dsh-a", Model: "model-a"},
		{LocalID: "member1", Agent: "dsh-a"},
		{LocalID: "member2", Agent: "dsh-a"},
	}
	if !reflect.DeepEqual(members, want) {
		t.Fatalf("保存成员不符：got=%+v want=%+v", members, want)
	}
	if v := c.View(); v.RoleEdit != nil {
		t.Fatalf("保存成功后应关闭草稿：%+v", v.RoleEdit)
	}
}

// TestM3RoleCreateTesterBlankMemberIDsAutoFilled 用 1584×1067 Tester 走用户真实路径：新建自定义角色，
// 只填必填角色字段和保留默认成员/实例，添加第二个成员也不填 localId，直接点“创建角色”。
// 之前这会由后端拒绝为非法 localId；现在应一次成功，命令成员自动为 member1/member2 且界面出现新角色。
func TestM3RoleCreateTesterBlankMemberIDsAutoFilled(t *testing.T) {
	eng := &m3RoleCreateFake{m3FakeEngine: &m3FakeEngine{proj: m3RoleCreateProjection(true)}}
	c := NewM3Controller(eng)
	rev := myui.NewSignal(0)
	tt := myui.NewTester(func() {
		renderM3Root(c.View(), c, defaultM3Actions(c, M3Actions{}), rev)
	}, 1584, 1067)
	defer tt.Close()
	tt.Frame()
	bump := func() {
		rev.Update(func(n int) int { return n + 1 })
		tt.Frame()
	}

	m3RoleCreateClick(t, tt, bump, "新建自定义角色")
	m3RoleCreateType(t, tt, bump, "小写 ID，如 security", "security")
	m3RoleCreateType(t, tt, bump, "角色名称", "安全审阅")
	m3RoleCreateType(t, tt, bump, "该角色的提示词（必填）", "你是安全审阅者。只报告，不修改。")
	m3RoleCreateClick(t, tt, bump, "添加成员")
	if edit := c.View().RoleEdit; edit == nil || len(edit.Members) != 2 || edit.Members[0].LocalID != "" || edit.Members[1].LocalID != "" {
		t.Fatalf("添加成员后应保留空 localId（由保存时补全）：%+v", edit)
	}
	if !tt.HasText("成员 ID 可留空，保存时会自动生成（如 member1）；也可按需改成易读的短 ID。") {
		t.Fatalf("成员编辑区应提示可留空自动生成；texts=%v", tt.Texts())
	}

	m3RoleCreateClick(t, tt, bump, "创建角色")
	if len(eng.cmds) != 1 || eng.cmds[0].Kind != "save-role-template" {
		t.Fatalf("点击创建应只发 1 条 save-role-template（不得先被本地 localId 拦住或发多条）：%+v", eng.cmds)
	}
	fields := eng.cmds[0].Fields
	var members []roleMemberWire
	if err := json.Unmarshal([]byte(fields["members"]), &members); err != nil {
		t.Fatalf("创建命令 members JSON 非法: %v", err)
	}
	wantMembers := []roleMemberWire{
		{LocalID: "member1", Agent: "dsh-a"},
		{LocalID: "member2", Agent: "dsh-a"},
	}
	if !reflect.DeepEqual(members, wantMembers) {
		t.Fatalf("Tester 创建命令成员不符：got=%+v want=%+v", members, wantMembers)
	}
	v := c.View()
	if v.RoleEdit != nil {
		t.Fatalf("创建成功后表单应关闭：%+v", v.RoleEdit)
	}
	if !p7UIHasRole(v.RoleTemplates, "security") {
		t.Fatalf("保存刷新后角色团队应出现 security：%+v", v.RoleTemplates)
	}
	if !tt.HasText("安全审阅（security）") {
		t.Fatalf("Tester 刷新后页面应出现新角色行；texts=%v", tt.Texts())
	}
	for _, want := range []string{"security.member1", "security.member2"} {
		if !tt.HasText(want) {
			t.Fatalf("Tester 刷新后应显示自动成员 ID %q；texts=%v（提示应说明自动生成）", want, tt.Texts())
		}
	}
	found := false
	for _, opt := range v.RoleOptions {
		if opt == "security" {
			found = true
		}
	}
	if !found {
		t.Fatalf("保存刷新后默认角色选项应出现 security：%v", v.RoleOptions)
	}
}
