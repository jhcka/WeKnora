package sourceloc

import (
	"bytes"
	"html"
	"strings"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/types"
)

// AlignHTML maps the markdown a converter produced back onto the HTML
// source file: block-level visible text becomes units whose text locators
// point at the original source's rune ranges, covering the raw bytes with
// entities intact. script/style/head contents never become units, so text
// that only appears there cannot steal a citation. Failures to align cost
// locators only; the parse itself is never at risk.
func AlignHTML(data []byte, markdown string) ([]types.SourceBlock, error) {
	units := htmlTextUnits(data)
	return Align(markdown, units), nil
}

// htmlTextUnits walks the raw HTML source with a byte-exact scanner and
// returns one unit per block-level visible text run, with text locators
// that span the raw source bytes the text was decoded from.
func htmlTextUnits(data []byte) []Unit {
	var (
		units  []Unit
		cur    strings.Builder
		first  = -1 // byte start of the first text run of the current block
		last   = -1 // byte end of the last text run of the current block
		skip   int  // nesting depth inside script/style/head
		skipTag string
	)
	flush := func() {
		if first >= 0 {
			if s := strings.Join(strings.Fields(cur.String()), " "); s != "" {
				units = append(units, Unit{
					Text: s,
					Locator: types.SourceLocator{
						Type:    types.SourceLocatorText,
						Mapping: "exact",
						Start:   utf8.RuneCount(data[:first]),
						End:     utf8.RuneCount(data[:last]),
					},
				})
			}
		}
		cur.Reset()
		first, last = -1, -1
	}

	i := 0
	for i < len(data) {
		if skip > 0 {
			// Inside script/style/head: only look for the matching close tag.
			j := indexCloseTag(data, i, skipTag)
			if j < 0 {
				break
			}
			skip--
			i = j
			continue
		}
		switch {
		case bytes.HasPrefix(data[i:], []byte("<!--")):
			if j := bytes.Index(data[i+4:], []byte("-->")); j >= 0 {
				i += 4 + j + 3
				continue
			}
			i = len(data)
		case data[i] == '<':
			j := tagEnd(data, i)
			if j <= i {
				i++
				continue
			}
			tag := lowerTagName(data[i+1 : j])
			if tag == "script" || tag == "style" || tag == "head" {
				skip = 1
				skipTag = tag
				if tag == "head" {
					// head is skipped until </head> like any other skip
					// element; its close tag ends the skip below.
				}
				if isCloseTag(data[i+1:j]) {
					skip = 0
				}
				i = j
				continue
			}
			if isHTMLBlock(tag) {
				flush()
			}
			i = j
		default:
			end := bytes.IndexByte(data[i:], '<')
			if end < 0 {
				end = len(data) - i
			}
			raw := data[i : i+end]
			if first < 0 {
				first = i
			}
			last = i + end
			cur.WriteString(html.UnescapeString(string(raw)))
			cur.WriteByte(' ')
			i += end
		}
	}
	flush()
	return units
}

// tagEnd returns the byte offset just past the '>' that closes the tag
// starting at data[i] (data[i] == '<'), respecting quoted attribute values.
func tagEnd(data []byte, i int) int {
	var quote byte
	for j := i + 1; j < len(data); j++ {
		c := data[j]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '>':
			return j + 1
		case c == '\n' && j+1 < len(data) && data[j+1] == '<':
			// tolerate malformed input: a newline before the next tag
		}
	}
	return len(data)
}

// indexCloseTag finds the byte offset just past the closing tag for name
// (e.g. "</script") starting at or after i, or -1.
func indexCloseTag(data []byte, i int, name string) int {
	needle := []byte("</" + name)
	for {
		j := bytes.Index(data[i:], needle)
		if j < 0 {
			return -1
		}
		j += i + len(needle)
		if j >= len(data) {
			return -1
		}
		// Must be followed by whitespace, '>' or '/' to be the tag itself.
		c := data[j]
		if c == '>' || c == ' ' || c == '\t' || c == '\n' || c == '/' {
			if k := bytes.IndexByte(data[j:], '>'); k >= 0 {
				return j + k + 1
			}
			return len(data)
		}
		i = j
	}
}

// lowerTagName lowercases the first word of a tag's raw content, ignoring
// a leading '/' so closing tags report their element name.
func lowerTagName(b []byte) string {
	if len(b) > 0 && b[0] == '/' {
		b = b[1:]
	}
	end := bytes.IndexAny(b, " \t\n/>")
	if end < 0 {
		end = len(b)
	}
	return strings.ToLower(string(b[:end]))
}

// isCloseTag reports whether a tag's raw content is a closing tag.
func isCloseTag(b []byte) bool {
	return len(b) > 0 && b[0] == '/'
}
