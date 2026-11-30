package service

import (
	"regexp"
	"strings"
)

var (
	wikiIdentifierSuffix   = regexp.MustCompile(`\b([[:alnum:]]+(?:[-_.][[:alnum:]]+)+)(?:[ \t]+(?i:rev(?:ision)?)[.]?[ \t]*([0-9]+(?:[.][0-9]+)*)|[ \t]+([a-z]{1,3})[ \t]*([。；，、！？）]))`)
	wikiShortChineseSuffix = regexp.MustCompile(`\p{Han}([a-z]{1,3})[。；，、！？）]`)
	wikiEvidenceBoundary   = regexp.MustCompile(`\r?\n[ \t]*\r?\n`)
	wikiASCIIWord          = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_]*`)
)

// cleanWikiSourceSuffixes removes unsupported revision markers and stray
// lowercase suffixes from generated prose. Genuine source tokens and Markdown
// link or code syntax are preserved. This is a narrow check for model artifacts,
// not a semantic validation of the page.
func cleanWikiSourceSuffixes(content, source string) string {
	if content == "" || strings.TrimSpace(source) == "" {
		return content
	}
	protected := markdownCodeSpans(content)
	for _, link := range markdownWikiLinks(content) {
		protected = append(protected, span{link.start, link.end})
	}
	isProtected := func(start, end int) bool {
		for _, r := range protected {
			if start < r.end && r.start < end {
				return true
			}
		}
		return false
	}
	sourceRevisions := make(map[string]bool)
	for _, paragraph := range wikiEvidenceBoundary.Split(source, -1) {
		normalized := strings.Join(strings.Fields(paragraph), " ")
		for _, match := range wikiIdentifierSuffix.FindAllStringSubmatch(normalized, -1) {
			if match[2] != "" {
				sourceRevisions[strings.ToLower(match[1])+"\x00"+match[2]] = true
			}
		}
	}
	sourceWords := make(map[string]bool)
	for _, token := range wikiASCIIWord.FindAllString(strings.ToLower(source), -1) {
		sourceWords[token] = true
	}
	var cleaned strings.Builder
	last := 0
	remove := func(start, end int) {
		if start >= last && !isProtected(start, end) {
			cleaned.WriteString(content[last:start])
			last = end
		}
	}
	// Process candidates in source order, so edits cannot shift protected spans.
	for _, match := range wikiIdentifierSuffix.FindAllStringSubmatchIndex(content, -1) {
		identifier := content[match[2]:match[3]]
		if !strings.ContainsAny(identifier, "0123456789") {
			continue
		}
		if match[4] >= 0 {
			revision := content[match[4]:match[5]]
			key := strings.ToLower(identifier) + "\x00" + revision
			if !sourceRevisions[key] {
				remove(match[3], match[1])
			}
		} else if !sourceWords[content[match[6]:match[7]]] {
			remove(match[3], match[8]) // Retain the punctuation.
		}
	}
	cleaned.WriteString(content[last:])
	content = cleaned.String()

	// Recompute protected offsets after the first pass changed the text.
	protected = markdownCodeSpans(content)
	for _, link := range markdownWikiLinks(content) {
		protected = append(protected, span{link.start, link.end})
	}
	cleaned.Reset()
	last = 0
	for _, match := range wikiShortChineseSuffix.FindAllStringSubmatchIndex(content, -1) {
		if !sourceWords[content[match[2]:match[3]]] {
			remove(match[2], match[3])
		}
	}
	cleaned.WriteString(content[last:])
	return cleaned.String()
}
