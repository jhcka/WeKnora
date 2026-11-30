package sourceloc

import (
	"archive/zip"
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Tencent/WeKnora/internal/types"
)

type python312FixtureBundle struct {
	ProducerCommit      string                       `json:"producer_commit"`
	Runtime             string                       `json:"runtime"`
	ParserArchiveSHA256 string                       `json:"parser_archive_sha256"`
	Originals           map[string]python312Original `json:"originals"`
	Records             []python312Record            `json:"records"`
}

type python312Original struct {
	InputBase64 string `json:"input_base64"`
	SHA256      string `json:"sha256"`
	MD5         string `json:"md5"`
	Bytes       int    `json:"bytes"`
}

type python312Record struct {
	OriginalFile   string                `json:"original_file"`
	UploadType     string                `json:"upload_type"`
	ParserEngine   string                `json:"parser_engine"`
	InputSHA256    string                `json:"input_sha256"`
	InputMD5       string                `json:"input_md5"`
	InputBytes     int                   `json:"input_bytes"`
	Content        string                `json:"content"`
	SourceBlocks   []python312SourceItem `json:"source_blocks"`
	WireBlockCount int                   `json:"wire_block_count"`
}

type python312SourceItem struct {
	Start   int                 `json:"start"`
	End     int                 `json:"end"`
	Locator types.SourceLocator `json:"locator"`
}

func loadPython312Fixtures(t *testing.T) python312FixtureBundle {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "office_python312.json"))
	require.NoError(t, err)
	var bundle python312FixtureBundle
	require.NoError(t, json.Unmarshal(raw, &bundle))
	require.Len(t, bundle.Originals, 5)
	require.Len(t, bundle.Records, 16)
	return bundle
}

func decodeAndVerifyOriginal(t *testing.T, orig python312Original) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(orig.InputBase64)
	require.NoError(t, err)
	require.Len(t, raw, orig.Bytes)
	sum256 := sha256.Sum256(raw)
	require.Equal(t, orig.SHA256, hex.EncodeToString(sum256[:]))
	sumMD5 := md5.Sum(raw)
	require.Equal(t, orig.MD5, hex.EncodeToString(sumMD5[:]))
	return raw
}

func toSourceBlocks(items []python312SourceItem, sourceHash string) []types.SourceBlock {
	blocks := make([]types.SourceBlock, len(items))
	for i, item := range items {
		loc := item.Locator
		loc.SourceHash = sourceHash
		blocks[i] = types.SourceBlock{
			Start:   item.Start,
			End:     item.End,
			Locator: loc,
		}
	}
	return blocks
}

func TestSupportsStructureOfficeBoundaries(t *testing.T) {
	bundle := loadPython312Fixtures(t)
	oleMagic := []byte{0xD0, 0xCF, 0x11, 0xE0, 0xA1, 0xB1, 0x1A, 0xE1}
	zipMagic := []byte{'P', 'K', 0x03, 0x04}

	for _, ft := range []string{"docx", ".DOCX", "docm", "pptx", "pptm", "xlsx", "xlsm", "csv", "epub"} {
		assert.True(t, SupportsStructure(ft), "expected SupportsStructure(%q)=true", ft)
	}
	for _, ft := range []string{"doc", ".doc", "ppt", ".PPT", "pdf", "md", "txt", ""} {
		assert.False(t, SupportsStructure(ft), "expected SupportsStructure(%q)=false", ft)
	}

	docBytes := decodeAndVerifyOriginal(t, bundle.Originals["control.doc"])
	pptBytes := decodeAndVerifyOriginal(t, bundle.Originals["control.ppt"])
	docxBytes := decodeAndVerifyOriginal(t, bundle.Originals["control.docx"])
	pptxBytes := decodeAndVerifyOriginal(t, bundle.Originals["control.pptx"])
	complexBytes := decodeAndVerifyOriginal(t, bundle.Originals["complex.docx"])

	assert.True(t, bytes.HasPrefix(docBytes, oleMagic))
	assert.True(t, bytes.HasPrefix(pptBytes, oleMagic))
	assert.True(t, bytes.HasPrefix(docxBytes, zipMagic))
	assert.True(t, bytes.HasPrefix(pptxBytes, zipMagic))
	assert.True(t, bytes.HasPrefix(complexBytes, zipMagic))

	// Legacy binary extensions are not directly readable by Go StructureUnits.
	for _, tc := range []struct {
		fileType string
		data     []byte
		md       string
	}{
		{"doc", docBytes, "# Weku Office 控制样本"},
		{"ppt", pptBytes, "第一页标题"},
		{"ppt", pptxBytes, "第一页标题"},
	} {
		units, err := StructureUnits(tc.fileType, tc.data)
		assert.NoError(t, err)
		assert.Nil(t, units)
		blocks, err := AlignStructure(tc.fileType, tc.data, tc.md)
		assert.NoError(t, err)
		assert.Nil(t, blocks)
	}

	// OLE bytes mislabeled with OOXML extensions fail cleanly without panicking or fabricating blocks.
	for _, tc := range []struct {
		fileType string
		data     []byte
	}{
		{"docx", docBytes},
		{"pptx", pptBytes},
	} {
		origCopy := append([]byte(nil), tc.data...)
		units, err := StructureUnits(tc.fileType, tc.data)
		assert.ErrorIs(t, err, zip.ErrFormat)
		assert.Nil(t, units)
		blocks, err := AlignStructure(tc.fileType, tc.data, "正文内容")
		assert.ErrorIs(t, err, zip.ErrFormat)
		assert.Nil(t, blocks)
		assert.Equal(t, origCopy, tc.data)
	}

	// Bad/truncated zip input with OOXML extension fails cleanly without panicking or fabricating blocks.
	for _, ft := range []string{"docx", "pptx"} {
		badInput := []byte("PK\x03\x04corrupted-office-payload")
		units, err := StructureUnits(ft, badInput)
		assert.Error(t, err)
		assert.Nil(t, units)
		blocks, err := AlignStructure(ft, badInput, "corrupted fallback")
		assert.Error(t, err)
		assert.Nil(t, blocks)
	}

	// Real OOXML fixtures align directly via StructureUnits/AlignStructure.
	docxUnitsRes, err := StructureUnits("docx", docxBytes)
	require.NoError(t, err)
	require.NotEmpty(t, docxUnitsRes)
	assert.Equal(t, types.SourceLocatorDocx, docxUnitsRes[0].Locator.Type)

	pptxUnitsRes, err := StructureUnits("pptx", pptxBytes)
	require.NoError(t, err)
	require.NotEmpty(t, pptxUnitsRes)
	assert.Equal(t, types.SourceLocatorSlide, pptxUnitsRes[0].Locator.Type)

	complexUnits, err := StructureUnits("docx", complexBytes)
	require.NoError(t, err)
	require.Len(t, complexUnits, 4)
	assert.Equal(t, 1, complexUnits[0].Locator.Block)
	assert.Equal(t, 2, complexUnits[1].Locator.Block)
	assert.Equal(t, 3, complexUnits[2].Locator.Block)
	assert.Equal(t, 3, complexUnits[3].Locator.Block)
}

func TestPython312RealFixturesRemapAndAssign(t *testing.T) {
	bundle := loadPython312Fixtures(t)

	for _, orig := range bundle.Originals {
		_ = decodeAndVerifyOriginal(t, orig)
	}

	for _, rec := range bundle.Records {
		name := rec.OriginalFile + "/upload=" + rec.UploadType + "/engine=" + rec.ParserEngine
		if rec.ParserEngine == "" {
			name = rec.OriginalFile + "/upload=" + rec.UploadType + "/engine=default"
		}
		t.Run(name, func(t *testing.T) {
			orig, ok := bundle.Originals[rec.OriginalFile]
			require.True(t, ok)
			require.Equal(t, orig.SHA256, rec.InputSHA256)
			require.Equal(t, orig.MD5, rec.InputMD5)
			require.Equal(t, orig.Bytes, rec.InputBytes)
			require.Equal(t, rec.WireBlockCount, len(rec.SourceBlocks))
			require.NotEmpty(t, rec.SourceBlocks)

			blocks := toSourceBlocks(rec.SourceBlocks, rec.InputMD5)
			contentRunes := []rune(rec.Content)
			for _, b := range blocks {
				require.GreaterOrEqual(t, b.Start, 0)
				require.Greater(t, b.End, b.Start)
				require.LessOrEqual(t, b.End, len(contentRunes))
			}

			// Direct indexing without rewrite.
			directIdx := NewIndex(rec.Content, blocks)
			require.NotNil(t, directIdx)
			directLocs := directIdx.Locators(0, len(contentRunes))
			require.NotEmpty(t, directLocs)
			for _, loc := range directLocs {
				assert.Equal(t, rec.InputMD5, loc.SourceHash)
				assert.Equal(t, "exact", loc.Mapping)
				assert.False(t, loc.Partial)
			}

			// Simulate CRLF->LF + image URL rewrite, then RemapBlocks -> NewIndex -> Locators.
			parsedWithCRLF := strings.ReplaceAll(rec.Content, "\n", "\r\n")
			blocksForCRLF := make([]types.SourceBlock, len(blocks))
			for i, b := range blocks {
				b.Start += strings.Count(string(contentRunes[:b.Start]), "\n")
				b.End += strings.Count(string(contentRunes[:b.End]), "\n")
				blocksForCRLF[i] = b
			}
			rewritten := rec.Content
			if strings.Contains(rewritten, "images/") {
				idxImg := strings.Index(rewritten, "images/")
				endImg := strings.Index(rewritten[idxImg:], ")")
				require.Greater(t, endImg, 0)
				rewritten = rewritten[:idxImg] + "local://tenant-1/rewritten-image.png" + rewritten[idxImg+endImg:]
			}

			remapped := RemapBlocks(blocksForCRLF, parsedWithCRLF, rewritten)
			require.Len(t, remapped, len(blocks))
			remapIdx := NewIndex(rewritten, remapped)
			require.NotNil(t, remapIdx)
			locs := remapIdx.Locators(0, utf8.RuneCountInString(rewritten))
			require.NotEmpty(t, locs)

			for _, loc := range locs {
				assert.Equal(t, rec.InputMD5, loc.SourceHash)
				assert.Equal(t, "exact", loc.Mapping)
				assert.False(t, loc.Partial)
			}

			switch rec.OriginalFile {
			case "control.doc", "control.docx":
				for i, loc := range locs {
					assert.Equal(t, types.SourceLocatorDocx, loc.Type)
					assert.GreaterOrEqual(t, loc.Block, 1)
					assert.LessOrEqual(t, loc.Block, 4)
					if i == 0 {
						assert.Contains(t, loc.Quote, "Weku Office 控制样本")
					}
				}
				assert.Contains(t, joinedQuotes(locs), "网络预约出租汽车平台应当建立安全管理制度")
				assert.Contains(t, joinedQuotes(locs), "1234567.89")
				assert.Contains(t, joinedQuotes(locs), "三级")
			case "control.ppt", "control.pptx":
				require.Len(t, locs, 2)
				assert.Equal(t, types.SourceLocatorSlide, locs[0].Type)
				assert.Equal(t, 1, locs[0].Slide)
				assert.Contains(t, locs[0].Quote, "第一页标题")
				assert.Contains(t, locs[0].Quote, "中文正文第一页")
				assert.Equal(t, types.SourceLocatorSlide, locs[1].Type)
				assert.Equal(t, 2, locs[1].Slide)
				assert.Contains(t, locs[1].Quote, "第二页标题")
				assert.Contains(t, locs[1].Quote, "WL-20261130-0001")
			case "complex.docx":
				require.GreaterOrEqual(t, len(locs), 3)
				assert.Equal(t, types.SourceLocatorDocx, locs[0].Type)
				assert.Equal(t, 1, locs[0].Block)
				assert.Contains(t, locs[0].Quote, "😀 第一章 & 总则")
				assert.Equal(t, 2, locs[1].Block)
				assert.Contains(t, locs[1].Quote, "正文实体 A & B；数字边界 13% 与 -5%。")
				assert.Equal(t, 3, locs[2].Block)
				allQuotes := joinedQuotes(locs)
				assert.Contains(t, allQuotes, "Control")
				assert.Contains(t, allQuotes, "Reference")
				assert.Contains(t, allQuotes, "13%")
				assert.NotContains(t, allQuotes, "local://")
				assert.NotContains(t, allQuotes, "images/")
			}

			// Per-block subrange queries resolve cleanly to the exact single unit/slide.
			for i, b := range remapped {
				sub := remapIdx.Locators(b.Start, b.End)
				require.Len(t, sub, 1, "block %d should resolve to a single locator", i)
				assert.Equal(t, b.Locator.Type, sub[0].Type)
				assert.Equal(t, b.Locator.Block, sub[0].Block)
				assert.Equal(t, b.Locator.Slide, sub[0].Slide)
				assert.Equal(t, rec.InputMD5, sub[0].SourceHash)
				assert.False(t, sub[0].Partial)
			}
		})
	}
}

func TestComplexDocxEntityAndHTMLTableRewriteRemap(t *testing.T) {
	bundle := loadPython312Fixtures(t)
	var complexRec python312Record
	var found bool
	for _, r := range bundle.Records {
		if r.OriginalFile == "complex.docx" && r.ParserEngine == "" {
			complexRec = r
			found = true
			break
		}
	}
	require.True(t, found)

	// Verify HTML-escaped entity and HTML table markup rewrite preserve block mapping.
	parsedHTML := strings.Replace(
		complexRec.Content,
		"| Control | Value |\n| --- | --- |\n| Reference | 13% |",
		"<table><tr><th>Control</th><th>Value</th></tr><tr><td>Reference</td><td>13%</td></tr></table>",
		1,
	)
	parsedHTML = strings.Replace(parsedHTML, "A & B", "A &amp; B", 1)

	blocks := Align(parsedHTML, []Unit{
		{Text: "😀 第一章 & 总则", Locator: types.SourceLocator{Type: types.SourceLocatorDocx, Block: 1, SourceHash: complexRec.InputMD5}},
		{Text: "正文实体 A & B；数字边界 13% 与 -5%。", Locator: types.SourceLocator{Type: types.SourceLocatorDocx, Block: 2, SourceHash: complexRec.InputMD5}},
		{Text: "Control Value", Locator: types.SourceLocator{Type: types.SourceLocatorDocx, Block: 3, SourceHash: complexRec.InputMD5}},
		{Text: "Reference 13%", Locator: types.SourceLocator{Type: types.SourceLocatorDocx, Block: 3, SourceHash: complexRec.InputMD5}},
	})
	require.Len(t, blocks, 4)

	finalGFM := strings.Replace(complexRec.Content, "images/", "local://tenant-1/", 1)
	remapped := RemapBlocks(blocks, parsedHTML, finalGFM)
	require.Len(t, remapped, 4)

	idx := NewIndex(finalGFM, remapped)
	require.NotNil(t, idx)
	locs := idx.Locators(0, utf8.RuneCountInString(finalGFM))
	require.NotEmpty(t, locs)
	for _, loc := range locs {
		assert.Equal(t, complexRec.InputMD5, loc.SourceHash)
		assert.False(t, loc.Partial)
	}
	assert.Contains(t, locs[0].Quote, "😀 第一章 & 总则")
	assert.Contains(t, locs[1].Quote, "正文实体 A & B；数字边界 13% 与 -5%。")
	assert.Contains(t, joinedQuotes(locs), "Reference")
	assert.Contains(t, joinedQuotes(locs), "13%")
}

func TestEmptySourceBlocksNeverFabricatesLocators(t *testing.T) {
	assert.Nil(t, NewIndex("antiword plain text", nil))
	assert.Nil(t, RemapBlocks(nil, "a", "b"))
	var nilIdx *Index
	assert.Nil(t, nilIdx.Locators(0, 10))
	assert.Nil(t, nilIdx.LocatorsAt(0))
}

func joinedQuotes(locs types.SourceLocators) string {
	parts := make([]string, len(locs))
	for i, loc := range locs {
		parts[i] = loc.Quote
	}
	return strings.Join(parts, " ")
}
