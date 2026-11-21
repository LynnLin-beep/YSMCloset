package main

// CLI 组命令的纯逻辑用例：只覆盖本文件自己写的分支（参数拆分与文本渲染）。
//
// 有意不测的部分：
//   - merge/split/rename 的规则（校验顺序、409、group_locked、审计）属于用例层，
//     已有 internal/app/groups_test.go 与 tests/acceptance 覆盖；CLI 只是转发，
//     在这里再断一遍等于把同一套规则写成两份；
//   - 主体解析（resolveCLIPrincipal）需要真库，由 T11 的 CLI 冒烟（临时库 +
//     真实管理员）验证，见任务报告。

import (
	"testing"
)

func TestGroupsParseAllowsFlagsAfterPositionals(t *testing.T) {
	// 运维很自然会写 `ymm groups merge mg-1 mdl-a --db-dsn …`：
	// 若照搬 flag 包（遇位置参数即停），--db-dsn 会被当成一个 modelId。
	g := newGroupsFlags("groups merge", false)
	pos, err := g.parse([]string{"mg-1", "mdl-a", "--db-dsn", "/tmp/x.db", "--as", "admin"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(pos) != 2 || pos[0] != "mg-1" || pos[1] != "mdl-a" {
		t.Fatalf("位置参数 = %v, want [mg-1 mdl-a]", pos)
	}
	if *g.dbDSN != "/tmp/x.db" {
		t.Fatalf("dbDSN = %q, want /tmp/x.db（flag 在位置参数之后也应被解析）", *g.dbDSN)
	}
	if *g.as != "admin" {
		t.Fatalf("as = %q, want admin", *g.as)
	}
}

func TestGroupsParseBoolFlagTakesNoValue(t *testing.T) {
	g := newGroupsFlags("groups list", true)
	pos, err := g.parse([]string{"--json"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(pos) != 0 {
		t.Fatalf("位置参数 = %v, want 空", pos)
	}
	if !*g.asJSON {
		t.Fatal("--json 应为 true，且不得把后面的 token 吞成它的值")
	}
}

func TestGroupsParseDoubleDashStopsFlagParsing(t *testing.T) {
	// 以 `-` 开头的标题/模型 ID 必须能表达：`--` 之后一律当位置参数。
	g := newGroupsFlags("groups rename", false)
	pos, err := g.parse([]string{"mg-1", "--", "-2.0 修复"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(pos) != 2 || pos[0] != "mg-1" || pos[1] != "-2.0 修复" {
		t.Fatalf("位置参数 = %v, want [mg-1 -2.0 修复]", pos)
	}
}

func TestMemberVersionsRendersUnlabeledAndEmpty(t *testing.T) {
	if got := memberVersions(nil); got != "—（空组）" {
		t.Fatalf("空组成员 = %q, want —（空组）", got)
	}
	got := memberVersions([]groupMemberView{
		{ModelID: "mdl-b", VersionLabel: "2.0"},
		{ModelID: "mdl-a", VersionLabel: ""},
	})
	want := "2.0 [mdl-b] · 未标版本 [mdl-a]"
	if got != want {
		t.Fatalf("memberVersions = %q, want %q", got, want)
	}
}

func TestGroupTitleMarksManual(t *testing.T) {
	if got := groupTitle(groupView{Title: "初音未来"}); got != "初音未来" {
		t.Fatalf("自动组标题 = %q, want 初音未来", got)
	}
	if got := groupTitle(groupView{Title: "初音未来", Manual: true}); got != "初音未来（人工）" {
		t.Fatalf("人工组标题 = %q, want 初音未来（人工）", got)
	}
}
