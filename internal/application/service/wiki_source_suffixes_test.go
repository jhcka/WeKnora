package service

import "testing"

func TestCleanWikiSourceSuffixes(t *testing.T) {
	const source = "唯一标记：WEKU-SAMPLE-DOCX-2B91。\n保留单位 ms。\nEnglish paragraph: The quick brown fox jumps over the lazy dog."
	for _, tc := range []struct {
		name, text, evidence, want string
	}{
		{"invented revision", "标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2，用于核对。", source,
			"标记为 WEKU-SAMPLE-DOCX-2B91，用于核对。"},
		{"another revision form", "标记为 WEKU-SAMPLE-DOCX-2B91 revision 2.1。", source,
			"标记为 WEKU-SAMPLE-DOCX-2B91。"},
		{"revision is in the source", "标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。", source + " WEKU-SAMPLE-DOCX-2B91 Rev.2。",
			"标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。"},
		{"revision prefix is not equivalent", "标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。", source + " WEKU-SAMPLE-DOCX-2B91 Rev.20。",
			"标记为 WEKU-SAMPLE-DOCX-2B91。"},
		{"grounded revision with different formatting", "标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。", source + " WEKU-SAMPLE-DOCX-2B91 Revision 2。",
			"标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。"},
		{"grounded revision wrapped in the source", "标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。", source + " WEKU-SAMPLE-DOCX-2B91\nRev.2。",
			"标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。"},
		{"revision from another paragraph does not qualify", "标记为 WEKU-SAMPLE-DOCX-2B91 Rev.2。", source + " WEKU-SAMPLE-DOCX-2B91\n\nRev.2。",
			"标记为 WEKU-SAMPLE-DOCX-2B91。"},
		{"short rev suffix retains punctuation", "唯一标记为 WEKU-SAMPLE-DOCX-2B91 rev。", source,
			"唯一标记为 WEKU-SAMPLE-DOCX-2B91。"},
		{"letters attached to Chinese punctuation", "数字核对项sr。", source, "数字核对项。"},
		{"letters attached to a literal", "唯一标记为 WEKU-SAMPLE-DOCX-2B91 gn；下一项。", source,
			"唯一标记为 WEKU-SAMPLE-DOCX-2B91；下一项。"},
		{"source units and English quote", "保留单位 ms。\nEnglish paragraph: The quick brown fox jumps over the lazy dog.", source,
			"保留单位 ms。\nEnglish paragraph: The quick brown fox jumps over the lazy dog."},
		{"Markdown examples and wiki links", "语法：`核对项sr。` [[topic/example-sr|核对项sr。]]", source,
			"语法：`核对项sr。` [[topic/example-sr|核对项sr。]]"},
		{"English output", "Control ID WEKU-SAMPLE-DOCX-2B91 Rev.2.", source,
			"Control ID WEKU-SAMPLE-DOCX-2B91."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanWikiSourceSuffixes(tc.text, tc.evidence); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
