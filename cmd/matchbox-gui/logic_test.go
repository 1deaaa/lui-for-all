//go:build gui

package main

import (
	"testing"

	"lui-for-all/backend/internal/llm"
	"lui-for-all/backend/internal/matchbox"
)

func TestFormatTokens(t *testing.T) {
	cases := map[int64]string{
		0:         "0",
		999:       "999",
		1000:      "1.000K",
		1_500_000: "1.500M",
	}
	for in, want := range cases {
		if got := formatTokens(in); got != want {
			t.Errorf("formatTokens(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestUsageCellAndProbeFilter(t *testing.T) {
	row := matchbox.UserUsageRow{
		UserID: "u1", Requests: 3, TotalTokens: 2500,
		PromptTokens: 1500, CompletionTokens: 1000,
		SysPaidTokens: 2000, SelfPaidTokens: 500, Errors: 1,
	}
	if usageCell(row, 0) != "u1" || usageCell(row, 2) != "2.500K" || usageCell(row, 7) != "1" {
		t.Fatalf("用户总览单元格格式化错误: %+v", row)
	}
	ui := &UI{
		probeCache: map[string][]llm.ProbedModel{},
		probed: []llm.ProbedModel{
			{ID: "gpt-4o", MaxContextTokens: 128000},
			{ID: "text-embedding-3", MaxContextTokens: 8192},
		},
	}
	ui.filter = "embed"
	filtered := ui.filteredProbed()
	if len(filtered) != 1 || filtered[0].ID != "text-embedding-3" {
		t.Fatalf("探测结果筛选失败: %+v", filtered)
	}
	ui.filter = ""
	if len(ui.filteredProbed()) != 2 {
		t.Fatal("清除筛选后应恢复全部结果")
	}
}

func TestTruncateText(t *testing.T) {
	if got := truncateText("abc", 10); got != "abc" {
		t.Fatalf("短文本不应截断: %q", got)
	}
	if got := truncateText("abcdef", 3); got == "abcdef" {
		t.Fatal("长文本应截断")
	}
}
