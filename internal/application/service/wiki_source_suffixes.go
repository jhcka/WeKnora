package service

import (
	"regexp"
	"strings"
)

var (
	wikiIdentifierSuffix   = regexp.MustCompile(`\b([[:alnum:]]+(?:[-_.][[:alnum:]]+)+)([ \t]+(?i:rev(?:ision)?)[.]?[ \t]*[0-9]+(?:[.][0-9]+)*|[ \t]+[a-z]{1,3}[ \t]*[。；，、！？）])`)
	wikiShortChineseSuffix = regexp.MustCompile(`\p{Han}([a-z]{1,3})[。；，、！？）]`)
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
	source = strings.Join(strings.Fields(source), " ")
	sourceRevisions := make(map[string]bool)
	for _, match := range wikiIdentifierSuffix.FindAllString(source, -1) {
		sourceRevisions[strings.ToLower(match)] = true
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
		suffix := content[match[4]:match[5]]
		word := wikiASCIIWord.FindString(suffix)
		if strings.HasPrefix(strings.ToLower(word), "rev") && len(word) >= 3 {
			phrase := strings.ToLower(strings.Join(strings.Fields(identifier+suffix), " "))
			if !sourceRevisions[phrase] {
				remove(match[4], match[5])
			}
		} else if !sourceWords[word] {
			// The expression consumes punctuation. Retain it in the prose.
			punctuation := strings.LastIndexAny(suffix, "。；，、！？）")
			if punctuation >= 0 {
				remove(match[4], match[4]+punctuation)
			}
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
