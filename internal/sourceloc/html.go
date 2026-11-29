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
	units := htmlTextUnits(data)
	offset := 0
	// The HTML converter prepends <title> before an identical body H1.
	// Exclude only that known metadata paragraph from alignment; otherwise
	// the duplicate makes the real visible heading look ambiguous.
	title := htmlDocumentTitle(data)
	if split := strings.Index(markdown, "\n\n"); split >= 0 && len(units) > 0 && title != "" {
		rest := markdown[split+2:]
		heading := strings.SplitN(rest, "\n\n", 2)[0]
		key := normalizeKey(title)
		if normalizeMarkdown(markdown[:split]).text == key &&
			strings.HasPrefix(strings.TrimSpace(heading), "# ") &&
			normalizeMarkdown(heading).text == key && normalizeKey(units[0].Text) == key {
			offset = utf8.RuneCountInString(markdown[:split+2])
			markdown = rest
		}
	}
	blocks := Align(markdown, units)
	for i := range blocks {
		blocks[i].Start += offset
		blocks[i].End += offset
	}
	return blocks, nil
}

func htmlDocumentTitle(data []byte) string {
	tokenizer := html.NewTokenizer(bytes.NewReader(data))
	inTitle := false
	var title strings.Builder
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			return ""
		}
		token := tokenizer.Token()
		if kind == html.StartTagToken && token.Data == "title" {
			inTitle = true
		}
		if kind == html.EndTagToken && token.Data == "title" {
			return title.String()
		}
		if kind == html.StartTagToken && token.Data == "body" {
			return ""
		}
		if kind == html.TextToken && inTitle {
			title.WriteString(token.Data)
		}
	}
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
