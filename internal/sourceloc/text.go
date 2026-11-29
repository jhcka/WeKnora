package sourceloc

import "github.com/Tencent/WeKnora/internal/types"

// TextBlocks splits a plain-text original (Markdown, TXT) that the parser
// passed through unchanged into paragraph blocks whose text locators point at
// the same rune ranges of the original file.
func TextBlocks(content string) []types.SourceBlock {
	var blocks []types.SourceBlock
	start := -1 // rune offset where the current paragraph starts
	pos := 0
	blankRun := 0
	emit := func(end int) {
		if start >= 0 && end > start {
			blocks = append(blocks, types.SourceBlock{
				Start: start, End: end,
				Locator: types.SourceLocator{Type: types.SourceLocatorText, Mapping: "exact", Start: start, End: end},
			})
		}
		start = -1
	}
	lineHasText := false
	lineStart := 0
	for _, r := range content {
		switch r {
		case '\n':
			if !lineHasText {
				blankRun++
				if blankRun == 1 {
					emit(lineStart)
				}
			} else {
				blankRun = 0
			}
			lineHasText = false
			lineStart = pos + 1
		case ' ', '\t', '\r':
		default:
			if !lineHasText && start < 0 {
				start = lineStart
			}
			lineHasText = true
		}
		pos++
	}
	emit(pos)
	return blocks
}

// AlignText maps a plain-text original (Markdown, TXT) back onto itself
// when the parser rewrote it: the original's paragraphs become units whose
// locators point at the original file, and Align places them in the parsed
// markdown. Verbatim output should keep using the cheaper TextBlocks path.
func AlignText(original, markdown string) ([]types.SourceBlock, error) {
	runes := []rune(original)
	units := make([]Unit, 0, 8)
	for _, b := range TextBlocks(original) {
		if b.Start < 0 || b.End > len(runes) || b.Start >= b.End {
			continue
		}
		units = append(units, Unit{Text: string(runes[b.Start:b.End]), Locator: b.Locator})
	}
	return Align(markdown, units), nil
}
