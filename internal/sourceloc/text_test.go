package sourceloc

import (
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestAlignTextRewrittenTable(t *testing.T) {
	original := "第一条 引言。\n\n| 情形 | 要求 |\n| --- | --- |\n| 重要数据 | 评估 |\n\n第二条 正文。"
	rewritten := "第一条 引言。\n\n| 情形 | 要求 |\n|:---|:---|\n| 重要数据 | 评估 |\n\n第二条 正文。"
	blocks, err := AlignText(original, rewritten)
	if err != nil {
		t.Fatalf("AlignText: %v", err)
	}
	runes := []rune(original)
	var got []string
	for _, b := range blocks {
		got = append(got, string(runes[b.Start:b.End]))
		if b.Locator.Type != types.SourceLocatorText || b.Locator.Mapping != "exact" {
			t.Fatalf("block %v has locator %+v, want text/exact", string(runes[b.Start:b.End]), b.Locator)
		}
	}
	if len(got) < 2 {
		t.Fatalf("want >= 2 aligned blocks, got %d: %q", len(got), got)
	}
	joined := strings.Join(got, " ")
	for _, want := range []string{"第一条", "第二条"} {
		if !strings.Contains(joined, want) {
			t.Errorf("aligned blocks %q missing %q", got, want)
		}
	}
}
