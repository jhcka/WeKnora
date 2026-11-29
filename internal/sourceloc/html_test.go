package sourceloc

import (
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
)

func TestAlignHTMLBlocksAndEntities(t *testing.T) {
	htmlDoc := []byte(`<html><head><title>T</title></head><body>
<h1>标题</h1><p>第一条 正文。</p>
<ul><li>项目甲</li><li>项目乙</li></ul>
<table><tr><td>甲 &amp; 乙</td></tr></table>
<script>var x = "第一条 正文。";</script></body></html>`)
	markdown := "标题\n\n第一条 正文。\n\n* 项目甲\n* 项目乙\n\n| 甲 & 乙 |"
	blocks, err := AlignHTML(htmlDoc, markdown)
	if err != nil {
		t.Fatalf("AlignHTML: %v", err)
	}
	if len(blocks) < 3 {
		t.Fatalf("want >= 3 aligned blocks, got %d", len(blocks))
	}
	body := []rune(string(htmlDoc))
	firstCount := 0
	for _, b := range blocks {
		if b.Locator.Type != types.SourceLocatorText {
			t.Fatalf("block locator type %q, want text", b.Locator.Type)
		}
		if b.Locator.Start < 0 || b.Locator.End > len(body) || b.Locator.Start >= b.Locator.End {
			t.Fatalf("locator offsets %d:%d out of range", b.Locator.Start, b.Locator.End)
		}
		raw := string(body[b.Locator.Start:b.Locator.End])
		if strings.Contains(raw, "<") {
			t.Errorf("block raw slice %q contains a tag", raw)
		}
		if strings.Contains(raw, "var x") {
			t.Errorf("block raw slice %q came from the script element", raw)
		}
		if strings.Contains(raw, "第一条") {
			firstCount++
		}
	}
	if firstCount != 1 {
		t.Errorf("want exactly one block from the paragraph text, got %d", firstCount)
	}
}

func TestAlignHTMLUppercaseHiddenClose(t *testing.T) {
	blocks, err := AlignHTML([]byte(`<HEAD><title>隐藏</title></HEAD><SCRIPT>隐藏</SCRIPT><p>可见正文</p>`), "可见正文")
	if err != nil || len(blocks) != 1 {
		t.Fatalf("uppercase close dropped body: blocks=%v err=%v", blocks, err)
	}
}

func TestAlignHTMLOmittedHeadCloseAndLiteralLessThan(t *testing.T) {
	for _, input := range []string{
		`<html><head><title>标题</title><body><p>可见正文</p></body></html>`,
		`<p>甲 < 乙，丙 > 丁。</p>`,
	} {
		markdown := "可见正文"
		if strings.Contains(input, "甲") {
			markdown = "甲 < 乙，丙 > 丁。"
		}
		blocks, err := AlignHTML([]byte(input), markdown)
		if err != nil || len(blocks) != 1 {
			t.Fatalf("lost visible body in %q: blocks=%v err=%v", input, blocks, err)
		}
	}
}

func TestAlignHTMLDoesNotLoseVisibleHeadingWhenParserPrependsTitle(t *testing.T) {
	original := []byte(`<html><head><title>测试数据管理办法</title></head><body><h1>测试数据管理办法</h1><p>独立正文段落。</p></body></html>`)
	markdown := "测试数据管理办法\n\n# 测试数据管理办法\n\n独立正文段落。"
	blocks, err := AlignHTML(original, markdown)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, b := range blocks {
		text := string([]rune(string(original))[b.Locator.Start:b.Locator.End])
		if text == "测试数据管理办法" {
			found = true
			if b.Start < len([]rune("测试数据管理办法\n\n")) {
				t.Fatal("metadata title must not steal the body heading")
			}
		}
	}
	if !found {
		t.Fatal("visible body heading lost its locator")
	}
}

func TestHTMLDecorativeTailCannotCitePrecedingText(t *testing.T) {
	markdown := "微信\n\n*◆* ◆\n\n下一段正文"
	blocks, err := AlignHTML([]byte(`<p>微信</p><p>◆ ◆</p><p>下一段正文</p>`), markdown)
	if err != nil {
		t.Fatal(err)
	}
	start := runeIndex(markdown, "*◆*")
	end := runeIndex(markdown, "下一段")
	if got := NewIndex(markdown, blocks).Locators(start, end); len(got) != 0 {
		t.Fatalf("decorative-only tail cited preceding text: %+v", got)
	}
}
