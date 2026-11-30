package sourceloc

import (
	"html"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
)

// Unit is one structural piece of an original file (a paragraph, a slide
// shape, a sheet row) with the locator it should resolve to.
type Unit struct {
	Text    string
	Locator types.SourceLocator
}

// Skip units too short to place reliably.
const alignMinRunes = 2

// Align maps complete source units, never extending a hit through unmatched
// content. Unknown gaps must stay unknown: assigning them to the preceding
// block can point a citation at an entirely different page. A unit whose
// text only survives in a displaced spot (a caption, a summary, a table the
// renderer moved) must not orphan the units after it either: matching it
// there would jump the cursor past their only occurrences, so one bad
// match would cascade into a whole section losing its locators. Such a
// unit is skipped instead and the units after it still align.
func Align(markdown string, units []Unit) []types.SourceBlock {
	norm := normalizeMarkdown(markdown)
	runes := []rune(markdown)
	var blocks []types.SourceBlock
	cursor, floor := 0, 0
	counts := make(map[string]int)
	for _, u := range units {
		counts[normalizeKey(u.Text)]++
	}
	matches := indexNormalizedMatches(norm.text, counts)
	// lastOccurrence[i] is the last normalized offset at which unit i's
	// text occurs, or -1 when the unit cannot be placed at all (too short,
	// absent, or ambiguous). suffixMinLast[i] is the earliest such offset
	// among the placeable units from i on.
	lastOccurrence := make([]int, len(units))
	for i, u := range units {
		key := normalizeKey(u.Text)
		lastOccurrence[i] = -1
		if utf8.RuneCountInString(key) < alignMinRunes {
			continue
		}
		positions := matches[key]
		if len(positions) != counts[key] {
			continue
		}
		lastOccurrence[i] = positions[len(positions)-1]
	}
	suffixMinLast := make([]int, len(units)+1)
	suffixMinLast[len(units)] = -1
	for i := len(units) - 1; i >= 0; i-- {
		m := suffixMinLast[i+1]
		if lastOccurrence[i] >= 0 && (m < 0 || lastOccurrence[i] < m) {
			m = lastOccurrence[i]
		}
		suffixMinLast[i] = m
	}
	for i, u := range units {
		key := normalizeKey(u.Text)
		if utf8.RuneCountInString(key) < alignMinRunes {
			continue
		}
		// A unit may only be placed when every occurrence of its text in the
		// document is accounted for by a source unit (not a TOC or an omitted
		// block). The occurrence index is built in one pass over the document.
		positions := matches[key]
		if len(positions) != counts[key] {
			continue
		}
		matchIndex := sort.SearchInts(positions, cursor)
		if matchIndex == len(positions) {
			continue
		}
		at := positions[matchIndex]
		endByte := at + len(key)
		// If a later unit's text only occurs before this match ends, it
		// could still be placed now but never after the cursor jumps, so
		// this match is a displaced copy, not the unit's own occurrence.
		// Skip the unit instead of orphaning the rest of the section.
		if next := suffixMinLast[i+1]; next >= cursor && next < endByte {
			continue
		}
		start := lineLeadStart(runes, norm.pos[at], floor)
		end := norm.end[endByte-1]
		// Include trailing markup/URLs on the matched line and blank or
		// non-image decorative lines, stopping before the next visible text's
		// line or any unaligned image syntax (on the same line or later lines).
		limit := trailingLimit(runes, end, len(runes))
		if endByte < len(norm.text) {
			limit = trailingLimit(runes, end, norm.pos[endByte])
		}
		end = trailingUnitEnd(runes, end, limit)
		loc := u.Locator
		loc.Mapping = "exact"
		blocks = append(blocks, types.SourceBlock{Start: start, End: end, Locator: loc})
		cursor, floor = endByte, end
	}
	return blocks
}

// trailingLimit returns the start of the line holding next when that line
// begins at or after end, or end itself when next shares end's line.
func trailingLimit(runes []rune, end, next int) int {
	if next >= len(runes) {
		return len(runes)
	}
	lead := next
	for lead > 0 && runes[lead-1] != '\n' {
		lead--
	}
	if lead >= end {
		return lead
	}
	return end
}

// trailingUnitEnd advances from end to the end of its matched line and through
// subsequent blank or decorative lines up to limit, stopping before any
// unaligned Markdown or HTML image syntax (on the matched line or later lines).
func trailingUnitEnd(runes []rune, end, limit int) int {
	pos := end
	for pos < limit {
		lineEnd := pos
		for lineEnd < limit && runes[lineEnd] != '\n' {
			lineEnd++
		}
		if imgAt := findFirstImageSyntax(runes[pos:lineEnd]); imgAt >= 0 {
			return pos + imgAt
		}
		pos = lineEnd
		if pos < limit && runes[pos] == '\n' {
			pos++
		}
	}
	return pos
}

func matchMarkdownImageAt(runes []rune, i int) (closeBracket, closeParen int, ok bool) {
	if i+1 >= len(runes) || runes[i] != '!' || runes[i+1] != '[' {
		return 0, 0, false
	}
	cb := indexRune(runes, ']', i+2, 4096)
	if cb <= 0 || cb+1 >= len(runes) || runes[cb+1] != '(' {
		return 0, 0, false
	}
	cp := indexRune(runes, ')', cb+2, 1<<20)
	if cp <= 0 {
		return 0, 0, false
	}
	return cb, cp, true
}

func matchHTMLImgTagAt(runes []rune, i int) (closeAngle int, ok bool) {
	if i+4 > len(runes) || !strings.EqualFold(string(runes[i:i+4]), "<img") {
		return 0, false
	}
	if i+4 < len(runes) {
		after := runes[i+4]
		if after != '>' && after != '/' && after != ' ' && after != '\t' && after != '\r' && after != '\n' {
			return 0, false
		}
	}
	end := indexRune(runes, '>', i+4, 4096)
	if end <= 0 {
		return 0, false
	}
	return end, true
}

func findFirstImageSyntax(runes []rune) int {
	for i := 0; i < len(runes); i++ {
		if _, _, ok := matchMarkdownImageAt(runes, i); ok {
			return i
		}
		if _, ok := matchHTMLImgTagAt(runes, i); ok {
			return i
		}
	}
	return -1
}

// alignIndexPrefixBytes bounds the prefix used to bucket patterns. Long unit
// keys in tables and office documents usually diverge in their first few
// cells, so a fixed prefix gives an O(1) candidate lookup per document
// position while keeping the full key comparison as the correctness check.
const alignIndexPrefixBytes = 32

// indexNormalizedMatches finds every occurrence of the requested normalized
// keys in one pass. Align used to call normalizedMatches once per distinct
// unit, so a table with one unit per row scanned the whole document once per
// row. Long keys are bucketed by a fixed byte prefix; short keys are grouped
// by their first rune and checked directly.
func indexNormalizedMatches(text string, counts map[string]int) map[string][]int {
	long := make(map[string][]string)
	short := make(map[rune][]string)
	for key := range counts {
		if utf8.RuneCountInString(key) < alignMinRunes {
			continue
		}
		if len(key) >= alignIndexPrefixBytes {
			long[key[:alignIndexPrefixBytes]] = append(long[key[:alignIndexPrefixBytes]], key)
			continue
		}
		first, _ := utf8.DecodeRuneInString(key)
		short[first] = append(short[first], key)
	}

	matches := make(map[string][]int)
	for at := 0; at < len(text); {
		first, size := utf8.DecodeRuneInString(text[at:])
		for _, key := range short[first] {
			if strings.HasPrefix(text[at:], key) && normalizedBoundaryOK(text, at, key) {
				matches[key] = append(matches[key], at)
			}
		}
		if end := at + alignIndexPrefixBytes; end <= len(text) {
			for _, key := range long[text[at:end]] {
				if strings.HasPrefix(text[at:], key) && normalizedBoundaryOK(text, at, key) {
					matches[key] = append(matches[key], at)
				}
			}
		}
		at += size
	}
	return matches
}

// normalizedBoundaryOK rejects a key embedded in a different numeric value.
func normalizedBoundaryOK(text string, at int, key string) bool {
	first, _ := utf8.DecodeRuneInString(key)
	last, _ := utf8.DecodeLastRuneInString(key)
	before, _ := utf8.DecodeLastRuneInString(text[:at])
	after, _ := utf8.DecodeRuneInString(text[at+len(key):])
	left := unicode.IsDigit(first) && (unicode.IsDigit(before) || strings.ContainsRune(".,:/+−-", before))
	right := unicode.IsDigit(last) && (unicode.IsDigit(after) || strings.ContainsRune(".,:/%‰", after))
	return !left && !right
}

// lineLeadStart moves pos back to the start of its line when everything
// before it on the line is markup or numbering ("## ", "| ", "1. ", "(2) "),
// which belongs to the unit but was not part of its text. It never crosses
// floor.
func lineLeadStart(runes []rune, pos, floor int) int {
	const maxLead = 16
	start := pos
	for start > floor && runes[start-1] != '\n' {
		if pos-start >= maxLead || unicode.IsLetter(runes[start-1]) {
			return pos
		}
		start--
	}
	return start
}

// normalized retains letters, digits and numeric symbols: text holds the
// kept runes, pos[b] the rune offset in the source of the rune starting at
// byte b of text.
type normalized struct {
	text string
	pos  []int
	end  []int
}

// semanticToken is one unit of an image-aware whole-document projection:
// either a normalized visible rune or an opaque image structural anchor.
type semanticToken struct {
	isImage bool
	r       rune
	start   int
	end     int
}

// normalizeMarkdown projects markdown onto its letters and digits, skipping
// link and image destinations and HTML tags, whose URLs and attributes are
// not text of the document.
func normalizeMarkdown(markdown string) normalized {
	var b strings.Builder
	b.Grow(len(markdown))
	pos := make([]int, 0, len(markdown))
	ends := make([]int, 0, len(markdown))
	scanMarkdownRunes([]rune(markdown), 0, false, func(tok semanticToken) {
		if tok.isImage {
			return
		}
		before := b.Len()
		b.WriteRune(tok.r)
		for k := before; k < b.Len(); k++ {
			pos = append(pos, tok.start)
			ends = append(ends, tok.end)
		}
	})
	return normalized{text: b.String(), pos: pos, end: ends}
}

// projectSemantic projects markdown onto normalized visible runes interleaved
// with opaque image structural anchors carrying their original rune spans.
func projectSemantic(markdown string) []semanticToken {
	tokens := make([]semanticToken, 0, len(markdown))
	scanMarkdownRunes([]rune(markdown), 0, true, func(tok semanticToken) {
		tokens = append(tokens, tok)
	})
	return tokens
}

func scanMarkdownRunes(runes []rune, offset int, emitImages bool, emit func(semanticToken)) {
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if emitImages {
			if cb, cp, ok := matchMarkdownImageAt(runes, i); ok {
				scanMarkdownRunes(runes[i+2:cb], offset+i+2, true, emit)
				emit(semanticToken{isImage: true, start: offset + i, end: offset + cp + 1})
				i = cp
				continue
			}
		}
		switch {
		case r == '<' && i+1 < len(runes) && (isASCIILetter(runes[i+1]) || runes[i+1] == '/' || runes[i+1] == '!'):
			if end := indexRune(runes, '>', i+1, 4096); end > 0 {
				if emitImages {
					if imgEnd, ok := matchHTMLImgTagAt(runes, i); ok && imgEnd == end {
						emit(semanticToken{isImage: true, start: offset + i, end: offset + end + 1})
					}
				}
				i = end
				continue
			}
		case r == ']' && i+1 < len(runes) && runes[i+1] == '(':
			if end := indexRune(runes, ')', i+2, 1<<20); end > 0 {
				i = end
				continue
			}
		}
		if r == '&' {
			if end := indexRune(runes, ';', i+1, 32); end > 0 {
				raw := string(runes[i : end+1])
				if decoded := html.UnescapeString(raw); decoded != raw {
					context := []rune{' '}
					if i > 0 {
						context[0] = runes[i-1]
					}
					context = append(context, []rune(decoded)...)
					context = append(context, ' ')
					if end+1 < len(runes) {
						context[len(context)-1] = runes[end+1]
					}
					for j := 1; j+1 < len(context); j++ {
						if nr, ok := matchRune(context, j); ok {
							emit(semanticToken{r: nr, start: offset + i, end: offset + end + 1})
						}
					}
					i = end
					continue
				}
			}
		}
		if nr, ok := matchRune(runes, i); ok {
			emit(semanticToken{r: nr, start: offset + i, end: offset + i + 1})
		}
	}
}

// normalizeKey projects plain text onto its letters and digits.
func normalizeKey(text string) string {
	var b strings.Builder
	runes := []rune(text)
	for i := range runes {
		if r, ok := matchRune(runes, i); ok {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Preserve distinctions such as 1.5/15, -5/5, 5%/5 and <5/>5.
func matchRune(rs []rune, i int) (rune, bool) {
	r := rs[i]
	if r >= 0xFF01 && r <= 0xFF5E {
		r -= 0xFEE0
	}
	if !strings.ContainsRune(".,:/+−-%‰<>=≤≥≠", r) {
		return foldRune(r)
	}
	before, after := i-1, i+1
	for before >= 0 && (rs[before] == ' ' || rs[before] == '\t') {
		before--
	}
	for after < len(rs) && (rs[after] == ' ' || rs[after] == '\t') {
		after++
	}
	prevDigit := before >= 0 && unicode.IsDigit(rs[before])
	nextDigit := after < len(rs) && unicode.IsDigit(rs[after])
	if ((r == '.' || r == ',' || r == '/' || r == ':') && prevDigit && nextDigit) ||
		((r == '-' || r == '+' || r == '−') && nextDigit) ||
		((r == '%' || r == '‰') && prevDigit) || strings.ContainsRune("<>=≤≥≠", r) {
		if r == '−' {
			r = '-'
		}
		return r, true
	}
	return foldRune(r)
}

// foldRune keeps letters and digits, lower-cased and with full-width ASCII
// folded to its half-width form.
func foldRune(r rune) (rune, bool) {
	if r >= 0xFF01 && r <= 0xFF5E {
		r -= 0xFEE0
	}
	if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
		return 0, false
	}
	return unicode.ToLower(r), true
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

// indexRune finds r in runes[from:], giving up after limit runes or at a
// blank line.
func indexRune(runes []rune, r rune, from, limit int) int {
	end := min(len(runes), from+limit)
	for i := from; i < end; i++ {
		if runes[i] == r {
			return i
		}
		if runes[i] == '\n' && i+1 < len(runes) && runes[i+1] == '\n' {
			return -1
		}
	}
	return -1
}

// SortBlocks orders blocks by start offset.
func SortBlocks(blocks []types.SourceBlock) {
	sort.SliceStable(blocks, func(i, j int) bool { return blocks[i].Start < blocks[j].Start })
}
