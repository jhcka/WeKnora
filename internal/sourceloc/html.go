package sourceloc

import (
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
	"golang.org/x/net/html"
)

// AlignHTML maps converter output to code-point ranges in the original HTML.
func AlignHTML(data []byte, markdown string) ([]types.SourceBlock, error) {
	return Align(markdown, htmlTextUnits(data)), nil
}

func htmlTextUnits(data []byte) []Unit {
	var units []Unit
	var text strings.Builder
	first, last, offset := -1, -1, 0
	inHead, hidden := false, ""
	flush := func() {
		if value := strings.Join(strings.Fields(text.String()), " "); first >= 0 && value != "" {
			units = append(units, Unit{Text: value, Locator: types.SourceLocator{
				Type: types.SourceLocatorText, Mapping: "exact",
				Start: utf8.RuneCount(data[:first]), End: utf8.RuneCount(data[:last]),
			}})
		}
		text.Reset()
		first, last = -1, -1
	}
	tokenizer := html.NewTokenizer(bytes.NewReader(data))
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			break
		}
		start := offset
		offset += len(tokenizer.Raw())
		token := tokenizer.Token()
		tag := token.Data
		if hidden != "" {
			if kind == html.EndTagToken && tag == hidden {
				hidden = ""
			}
			continue
		}
		switch kind {
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			if tag == "head" {
				inHead = kind != html.EndTagToken
				continue
			}
			if inHead && kind != html.EndTagToken && !headElement(tag) {
				inHead = false // HTML permits </head> to be omitted.
			}
			if kind == html.StartTagToken && (tag == "script" || tag == "style" || tag == "title") {
				hidden = tag
				continue
			}
			if !inHead && isHTMLBlock(tag) {
				flush()
			}
		case html.TextToken:
			if inHead {
				if strings.TrimSpace(token.Data) == "" {
					continue
				}
				inHead = false
			}
			if first < 0 {
				first = start
			}
			last = offset
			text.WriteString(token.Data)
			text.WriteByte(' ')
		}
	}
	flush()
	return units
}

func headElement(tag string) bool {
	switch tag {
	case "html", "base", "basefont", "bgsound", "link", "meta", "title", "noscript", "noframes", "script", "style", "template":
		return true
	}
	return false
}
