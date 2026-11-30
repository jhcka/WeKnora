package service

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/Tencent/WeKnora/internal/application/access"
	"github.com/Tencent/WeKnora/internal/application/repository"
	filesvc "github.com/Tencent/WeKnora/internal/application/service/file"
	"github.com/Tencent/WeKnora/internal/infrastructure/docparser"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
)

type officePython312Bundle struct {
	Originals map[string]officePython312Original `json:"originals"`
	Records   []officePython312Record            `json:"records"`
}

type officePython312Original struct {
	InputBase64 string `json:"input_base64"`
	SHA256      string `json:"sha256"`
	MD5         string `json:"md5"`
	Bytes       int    `json:"bytes"`
}

type officePython312Record struct {
	OriginalFile   string                       `json:"original_file"`
	UploadType     string                       `json:"upload_type"`
	ParserEngine   string                       `json:"parser_engine"`
	InputSHA256    string                       `json:"input_sha256"`
	InputMD5       string                       `json:"input_md5"`
	InputBytes     int                          `json:"input_bytes"`
	Content        string                       `json:"content"`
	SourceBlocks   []officePython312BlockDTO    `json:"source_blocks"`
	WireBlockCount int                          `json:"wire_block_count"`
	ImageRefs      []officePython312ImageRefDTO `json:"image_refs,omitempty"`
}

type officePython312ImageRefDTO struct {
	Filename    string `json:"filename"`
	OriginalRef string `json:"original_ref"`
	MimeType    string `json:"mime_type"`
	StorageKey  string `json:"storage_key"`
	ImageBase64 string `json:"image_base64"`
}

type officePython312BlockDTO struct {
	Start   int                 `json:"start"`
	End     int                 `json:"end"`
	Locator types.SourceLocator `json:"locator"`
}

type officeFixtureDocReader struct {
	interfaces.DocumentReader
	mu       sync.Mutex
	handler  func(req *types.ReadRequest) (*types.ReadResult, error)
	requests []*types.ReadRequest
}

func (r *officeFixtureDocReader) IsConnected() bool { return true }
func (r *officeFixtureDocReader) Kind() string      { return "remote" }

func (r *officeFixtureDocReader) Read(_ context.Context, req *types.ReadRequest) (*types.ReadResult, error) {
	r.mu.Lock()
	copied := *req
	copied.FileContent = append([]byte(nil), req.FileContent...)
	r.requests = append(r.requests, &copied)
	fn := r.handler
	r.mu.Unlock()
	if fn == nil {
		return nil, fmt.Errorf("unexpected Read call without handler")
	}
	return fn(&copied)
}

type officeQueueCapture struct {
	mu    sync.Mutex
	tasks []*asynq.Task
}

func (q *officeQueueCapture) Enqueue(task *asynq.Task, _ ...asynq.Option) (*asynq.TaskInfo, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tasks = append(q.tasks, task)
	return &asynq.TaskInfo{ID: fmt.Sprintf("task-%d", len(q.tasks)), Queue: types.QueueDefault}, nil
}

func (q *officeQueueCapture) takeDocumentProcessTasks() []*asynq.Task {
	return q.takeTasksByType(types.TypeDocumentProcess)
}

func (q *officeQueueCapture) takeImageMultimodalTasks() []*asynq.Task {
	return q.takeTasksByType(types.TypeImageMultimodal)
}

func (q *officeQueueCapture) takeTasksByType(taskType string) []*asynq.Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	var matched, rest []*asynq.Task
	for _, t := range q.tasks {
		if t.Type() == taskType {
			matched = append(matched, t)
		} else {
			rest = append(rest, t)
		}
	}
	q.tasks = rest
	return matched
}

type officeKBService struct {
	interfaces.KnowledgeBaseService
	db *gorm.DB
}

func (s *officeKBService) GetKnowledgeBaseByID(ctx context.Context, id string) (*types.KnowledgeBase, error) {
	var kb types.KnowledgeBase
	if err := s.db.WithContext(ctx).Where("id = ?", id).First(&kb).Error; err != nil {
		return nil, err
	}
	return &kb, nil
}

type officeGraphRepo struct {
	interfaces.RetrieveGraphRepository
}

func (officeGraphRepo) DelGraph(context.Context, []types.NameSpace) error { return nil }

type officeHarness struct {
	t         *testing.T
	db        *gorm.DB
	tenant    *types.Tenant
	kb        *types.KnowledgeBase
	svc       *knowledgeService
	chunkRepo interfaces.ChunkRepository
	queue     *officeQueueCapture
	docReader *officeFixtureDocReader
}

func newOfficeServiceHarness(t *testing.T) *officeHarness {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared",
		strings.NewReplacer("/", "_", " ", "_").Replace(t.Name()))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	require.NoError(t, db.AutoMigrate(
		&types.Tenant{},
		&types.KnowledgeBase{},
		&types.Knowledge{},
		&types.KnowledgeTag{},
		&types.KnowledgeTagRelation{},
		&types.Chunk{},
		&types.ChunkRevision{},
		&types.StoredResource{},
		&types.ResourceBinding{},
		&types.ResourceAccessGrant{},
	))
	require.NoError(t, db.Exec(spanTrackerTestDDL).Error)

	tenant := &types.Tenant{ID: 11, Name: "office-unit2"}
	require.NoError(t, db.Create(tenant).Error)

	kb := &types.KnowledgeBase{
		ID:               "kb-office-unit2",
		TenantID:         tenant.ID,
		Name:             "Office Unit2 KB",
		Type:             types.KnowledgeBaseTypeDocument,
		IndexingStrategy: types.IndexingStrategy{VectorEnabled: false},
		ChunkingConfig:   types.ChunkingConfig{ChunkSize: 512, ChunkOverlap: 0},
	}
	require.NoError(t, db.Create(kb).Error)

	knowledgeRepo := repository.NewKnowledgeRepository(db)
	chunkRepo := repository.NewChunkRepository(db)
	tenantRepo := repository.NewTenantRepository(db)
	catalog := NewResourceCatalog(repository.NewResourceRepository(db))
	fileSvc := filesvc.NewResourceCatalogFileService(filesvc.NewLocalFileService(t.TempDir(), ""), catalog)
	queue := &officeQueueCapture{}
	docReader := &officeFixtureDocReader{}
	tracker := NewSpanTracker(repository.NewKnowledgeSpanRepository(db), db)

	svc := &knowledgeService{
		repo:            knowledgeRepo,
		kbService:       &officeKBService{db: db},
		chunkRepo:       chunkRepo,
		chunkService:    &chunkService{chunkRepository: chunkRepo},
		tenantRepo:      tenantRepo,
		tenantService:   &inlineImageTenantService{},
		graphEngine:     officeGraphRepo{},
		fileSvc:         fileSvc,
		imageResolver:   docparser.NewImageResolver(),
		resourceCatalog: catalog,
		documentReader:  docReader,
		task:            queue,
		spanTracker:     tracker,
	}

	return &officeHarness{
		t:         t,
		db:        db,
		tenant:    tenant,
		kb:        kb,
		svc:       svc,
		chunkRepo: chunkRepo,
		queue:     queue,
		docReader: docReader,
	}
}

func (h *officeHarness) writeCtx() context.Context {
	var freshTenant types.Tenant
	require.NoError(h.t, h.db.Where("id = ?", h.tenant.ID).First(&freshTenant).Error)
	var freshKB types.KnowledgeBase
	require.NoError(h.t, h.db.Where("id = ?", h.kb.ID).First(&freshKB).Error)

	ctx := types.WithExecutionTenant(context.Background(), freshTenant.ID)
	ctx = context.WithValue(ctx, types.TenantIDContextKey, freshTenant.ID)
	ctx = context.WithValue(ctx, types.TenantInfoContextKey, &freshTenant)
	ctx, err := access.WithKBTaskWrite(ctx, &freshKB, freshTenant.ID)
	require.NoError(h.t, err)
	return ctx
}

func loadOfficePython312Bundle(t *testing.T) officePython312Bundle {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "sourceloc", "testdata", "office_python312.json"))
	require.NoError(t, err)
	var bundle officePython312Bundle
	require.NoError(t, json.Unmarshal(raw, &bundle))
	require.Len(t, bundle.Originals, 6)
	require.Len(t, bundle.Records, 18)
	return bundle
}

func decodeOfficeOriginal(t *testing.T, orig officePython312Original) []byte {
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

func newOfficeMultipartHeader(t *testing.T, fileName string, raw []byte) *multipart.FileHeader {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", fileName)
	require.NoError(t, err)
	_, err = part.Write(raw)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	_, fh, err := req.FormFile("file")
	require.NoError(t, err)
	return fh
}

func extractZipMember(t *testing.T, archive []byte, member string) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	require.NoError(t, err)
	for _, f := range zr.File {
		if f.Name == member {
			rc, err := f.Open()
			require.NoError(t, err)
			defer rc.Close()
			data, err := io.ReadAll(rc)
			require.NoError(t, err)
			return data
		}
	}
	t.Fatalf("zip member %q not found", member)
	return nil
}

func dtoToSourceBlocks(items []officePython312BlockDTO) []types.SourceBlock {
	blocks := make([]types.SourceBlock, len(items))
	for i, item := range items {
		blocks[i] = types.SourceBlock{
			Start:   item.Start,
			End:     item.End,
			Locator: item.Locator,
		}
	}
	return blocks
}

func dtoToImageRefs(t *testing.T, items []officePython312ImageRefDTO) []types.ImageRef {
	t.Helper()
	if len(items) == 0 {
		return nil
	}
	refs := make([]types.ImageRef, len(items))
	for i, item := range items {
		raw, err := base64.StdEncoding.DecodeString(item.ImageBase64)
		require.NoError(t, err)
		refs[i] = types.ImageRef{
			Filename:    item.Filename,
			OriginalRef: item.OriginalRef,
			MimeType:    item.MimeType,
			StorageKey:  item.StorageKey,
			ImageData:   raw,
		}
	}
	return refs
}

var imageRefRe = regexp.MustCompile(`!\[\]\((images/[^)]+)\)`)

func TestOfficePython312FixturesProcessAndPersistLocators(t *testing.T) {
	bundle := loadOfficePython312Bundle(t)

	for idx, rec := range bundle.Records {
		engineLabel := rec.ParserEngine
		if engineLabel == "" {
			engineLabel = "default"
		}
		caseName := fmt.Sprintf("%02d_%s_as_%s_%s", idx, rec.OriginalFile, rec.UploadType, engineLabel)

		t.Run(caseName, func(t *testing.T) {
			h := newOfficeServiceHarness(t)
			ctx := h.writeCtx()

			orig, ok := bundle.Originals[rec.OriginalFile]
			require.True(t, ok)
			origBytes := decodeOfficeOriginal(t, orig)

			uploadName := fmt.Sprintf("sample-%02d.%s", idx, rec.UploadType)
			fh := newOfficeMultipartHeader(t, uploadName, origBytes)

			h.docReader.handler = func(req *types.ReadRequest) (*types.ReadResult, error) {
				require.Equal(t, rec.UploadType, req.FileType)
				require.Equal(t, rec.ParserEngine, req.ParserEngine)
				got256 := sha256.Sum256(req.FileContent)
				require.Equal(t, orig.SHA256, hex.EncodeToString(got256[:]))

				return &types.ReadResult{
					MarkdownContent: rec.Content,
					SourceBlocks:    dtoToSourceBlocks(rec.SourceBlocks),
					ImageRefs:       dtoToImageRefs(t, rec.ImageRefs),
				}, nil
			}

			overrides := &types.KnowledgeProcessOverrides{
				ParserEngineRules: []types.ParserEngineRule{{
					FileTypes: []string{rec.UploadType},
					Engine:    rec.ParserEngine,
				}},
			}
			if rec.OriginalFile == "complex-image64.docx" {
				enableMM := true
				overrides.EnableMultimodel = &enableMM
				overrides.VLMConfig = &types.VLMConfig{Enabled: true, ModelID: "vlm-unit2"}
			}

			knowledge, err := h.svc.CreateKnowledgeFromFile(
				ctx, h.kb.ID, fh, nil, nil, "", nil, "", overrides,
			)
			require.NoError(t, err)
			require.Equal(t, orig.MD5, knowledge.FileHash, "Knowledge.FileHash must remain original MD5")
			require.NotEqual(t, orig.SHA256, knowledge.FileHash)
			if rec.OriginalFile == "complex-image64.docx" {
				useLiteCounter(t, knowledge.ID)
			}

			tasks := h.queue.takeDocumentProcessTasks()
			require.Len(t, tasks, 1)
			require.NoError(t, h.svc.ProcessDocument(context.Background(), tasks[0]))

			var refreshed types.Knowledge
			require.NoError(t, h.db.First(&refreshed, "id = ?", knowledge.ID).Error)
			require.Equal(t, orig.MD5, refreshed.FileHash)
			require.NotEqual(t, types.ParseStatusFailed, refreshed.ParseStatus)

			chunks, err := h.chunkRepo.ListChunksByKnowledgeID(ctx, h.tenant.ID, knowledge.ID)
			require.NoError(t, err)
			require.NotEmpty(t, chunks)

			var combinedLocs types.SourceLocators
			var combinedContent strings.Builder
			for _, c := range chunks {
				require.NotEmpty(t, c.SourceLocators, "persisted chunk must carry source locators")
				combinedContent.WriteString(c.Content)
				for _, loc := range c.SourceLocators {
					assert.Equal(t, refreshed.FileHash, loc.SourceHash, "SourceHash must equal Knowledge.FileHash MD5")
					assert.Equal(t, "exact", loc.Mapping)
					assert.False(t, loc.Partial)
					combinedLocs = append(combinedLocs, loc)
				}
			}

			quotes := joinLocatorQuotes(combinedLocs)
			switch rec.OriginalFile {
			case "control.doc":
				require.Len(t, combinedLocs, 4)
				assert.Equal(t, []types.SourceLocator{
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 1, Quote: "# Weku Office 控制样本"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 2, Quote: "中文段落：网络预约出租汽车平台应当建立安全管理制度。"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "数字核对：1234567.89"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 4, Quote: "字段数值等级三级"},
				}, []types.SourceLocator(combinedLocs))
			case "control.docx":
				require.Len(t, combinedLocs, 5)
				assert.Equal(t, []types.SourceLocator{
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 1, Quote: "# Weku Office 控制样本"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 2, Quote: "中文段落：网络预约出租汽车平台应当建立安全管理制度。"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "数字核对：1234567.89"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 4, Quote: "| 字段 | 数值 |"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 4, Quote: "| 等级 | 三级 |"},
				}, []types.SourceLocator(combinedLocs))
			case "control.ppt":
				assert.Equal(t, []types.SourceLocator{
					{Type: types.SourceLocatorSlide, Mapping: "exact", SourceHash: orig.MD5, Slide: 1, Quote: "第一页标题 中文正文第一页"},
					{Type: types.SourceLocatorSlide, Mapping: "exact", SourceHash: orig.MD5, Slide: 2, Quote: "第二页标题 | 字段 | 数值 | | 编号 | WL-20261130-0001 |"},
				}, []types.SourceLocator(combinedLocs))
			case "control.pptx":
				assert.Equal(t, []types.SourceLocator{
					{Type: types.SourceLocatorSlide, Mapping: "exact", SourceHash: orig.MD5, Slide: 1, Quote: "# 第一页标题 中文正文第一页"},
					{Type: types.SourceLocatorSlide, Mapping: "exact", SourceHash: orig.MD5, Slide: 2, Quote: "# 第二页标题 | 字段 | 数值 | | 编号 | WL-20261130-0001 |"},
				}, []types.SourceLocator(combinedLocs))
			case "complex.docx":
				// Fixture records 14-15 carry no wire image_refs, so Content is unchanged
				// and RemapBlocks preserves exact Python block ranges.
				assert.Equal(t, []types.SourceLocator{
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 1, Quote: "# 😀 第一章 & 总则"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 2, Quote: "正文实体 A & B；数字边界 13% 与 -5%。"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "| Control | Value |"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "| Reference | 13% |"},
				}, []types.SourceLocator(combinedLocs))
				assert.NotContains(t, quotes, "images/")
			case "complex-image64.docx":
				require.Len(t, rec.ImageRefs, 1)
				wireImgRef := rec.ImageRefs[0].OriginalRef
				embeddedPNG := extractZipMember(t, origBytes, "word/media/image1.png")
				decodedWirePNG, err := base64.StdEncoding.DecodeString(rec.ImageRefs[0].ImageBase64)
				require.NoError(t, err)
				assert.Equal(t, embeddedPNG, decodedWirePNG)

				assert.NotContains(t, combinedContent.String(), wireImgRef, "real 64x64 image URL should be rewritten by ImageResolver")
				assert.Contains(t, combinedContent.String(), "resource://", "rewritten resource URL should appear in chunk content")
				assert.Equal(t, []types.SourceLocator{
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 1, Quote: "# 😀 第一章 & 总则"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 2, Quote: "正文实体 A & B；数字边界 13% 与 -5%。"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "| Control | Value | | --- | --- |"},
					{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "| Reference | 13% |"},
				}, []types.SourceLocator(combinedLocs))
				assert.NotContains(t, quotes, "resource://")
				assert.NotContains(t, quotes, "images/")

				mmTasks := h.queue.takeImageMultimodalTasks()
				require.Len(t, mmTasks, 1, "expected multimodal image task for real 64x64 image")
				var mmPayload types.ImageMultimodalPayload
				require.NoError(t, json.Unmarshal(mmTasks[0].Payload(), &mmPayload))
				assert.Contains(t, mmPayload.ImageURL, "resource://")
				assert.Empty(t, mmPayload.SourceLocators, "standalone image excluded by real Python producer must not inherit preceding table block after URL rewrite")
			}

			// Verify original /download path returns exact original bytes (SHA256 unchanged).
			rc, downloadName, err := h.svc.GetKnowledgeFile(ctx, knowledge.ID)
			require.NoError(t, err)
			defer rc.Close()
			downloaded, err := io.ReadAll(rc)
			require.NoError(t, err)
			assert.Equal(t, uploadName, downloadName)
			assert.Len(t, downloaded, orig.Bytes)
			dl256 := sha256.Sum256(downloaded)
			assert.Equal(t, orig.SHA256, hex.EncodeToString(dl256[:]))
		})
	}
}

// TestOfficeBuildSourceIndexDoesNotInventIndependentImageBlock reproduces
// F1 directly at buildSourceIndex using the authoritative complex-image64.docx
// default Python fixture: URL rewriting must not assign block 3 to the
// standalone drawing that Python excluded from source_blocks.
func TestOfficeBuildSourceIndexDoesNotInventIndependentImageBlock(t *testing.T) {
	bundle := loadOfficePython312Bundle(t)
	for _, rec := range bundle.Records {
		if rec.OriginalFile != "complex-image64.docx" || rec.ParserEngine != "" {
			continue
		}
		require.Len(t, rec.ImageRefs, 1)
		blocks := dtoToSourceBlocks(rec.SourceBlocks)
		for i := range blocks {
			blocks[i].Locator.SourceHash = rec.InputMD5
		}
		const url = "resource://tenant-1/rewritten-image.png"
		final := strings.ReplaceAll(rec.Content, rec.ImageRefs[0].OriginalRef, url)
		images := []docparser.StoredImage{{ServingURL: url}}
		idx := buildSourceIndex(rec.Content, blocks, final, images)
		require.NotNil(t, idx)
		assert.Empty(t, images[0].SourceLocators, "standalone image excluded by real Python producer must not inherit preceding table block after URL rewrite")
		return
	}
	t.Fatal("missing authoritative complex-image64 fixture")
}

// TestOffice2x2EmbeddedImageIconSkippedWithDefaultIsOriginal verifies that
// passing the real 2x2 PNG embedded in complex.docx without forcing IsOriginal
// follows production ImageResolver icon filtering (no resource:// rewrite)
// while still persisting the authentic Python source locators.
func TestOffice2x2EmbeddedImageIconSkippedWithDefaultIsOriginal(t *testing.T) {
	bundle := loadOfficePython312Bundle(t)
	orig := bundle.Originals["complex.docx"]
	origBytes := decodeOfficeOriginal(t, orig)
	embedded2x2 := extractZipMember(t, origBytes, "word/media/image1.png")

	var complexRec officePython312Record
	var found bool
	for _, r := range bundle.Records {
		if r.OriginalFile == "complex.docx" && r.ParserEngine == "" {
			complexRec = r
			found = true
			break
		}
	}
	require.True(t, found)

	m := imageRefRe.FindStringSubmatch(complexRec.Content)
	require.Len(t, m, 2)
	imgRef := m[1]

	h := newOfficeServiceHarness(t)
	ctx := h.writeCtx()
	fh := newOfficeMultipartHeader(t, "complex-2x2-default.docx", origBytes)

	h.docReader.handler = func(_ *types.ReadRequest) (*types.ReadResult, error) {
		return &types.ReadResult{
			MarkdownContent: complexRec.Content,
			SourceBlocks:    dtoToSourceBlocks(complexRec.SourceBlocks),
			ImageRefs: []types.ImageRef{{
				Filename:    "image1.png",
				OriginalRef: imgRef,
				MimeType:    "image/png",
				ImageData:   embedded2x2,
			}},
		}, nil
	}

	knowledge, err := h.svc.CreateKnowledgeFromFile(ctx, h.kb.ID, fh, nil, nil, "", nil, "", nil)
	require.NoError(t, err)
	require.Equal(t, orig.MD5, knowledge.FileHash)

	tasks := h.queue.takeDocumentProcessTasks()
	require.Len(t, tasks, 1)
	require.NoError(t, h.svc.ProcessDocument(context.Background(), tasks[0]))

	chunks, err := h.chunkRepo.ListChunksByKnowledgeID(ctx, h.tenant.ID, knowledge.ID)
	require.NoError(t, err)
	require.NotEmpty(t, chunks)

	var combinedContent strings.Builder
	var locs types.SourceLocators
	for _, c := range chunks {
		combinedContent.WriteString(c.Content)
		locs = append(locs, c.SourceLocators...)
	}
	assert.Contains(t, combinedContent.String(), imgRef)
	assert.NotContains(t, combinedContent.String(), "resource://")
	assert.Equal(t, []types.SourceLocator{
		{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 1, Quote: "# 😀 第一章 & 总则"},
		{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 2, Quote: "正文实体 A & B；数字边界 13% 与 -5%。"},
		{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "| Control | Value |"},
		{Type: types.SourceLocatorDocx, Mapping: "exact", SourceHash: orig.MD5, Block: 3, Quote: "| Reference | 13% |"},
	}, []types.SourceLocator(locs))
}

func TestOfficeEmptySourceBlocksAndOLEFallbackDoNotFabricateOrBreakOriginal(t *testing.T) {
	bundle := loadOfficePython312Bundle(t)

	cases := []struct {
		name       string
		origKey    string
		uploadType string
		rawBytes   []byte
		markdown   string
	}{
		{
			name:       "doc_antiword_empty_blocks",
			origKey:    "control.doc",
			uploadType: "doc",
			markdown:   "antiword fallback plain text without blocks",
		},
		{
			name:       "ppt_empty_blocks",
			origKey:    "control.ppt",
			uploadType: "ppt",
			markdown:   "ppt fallback text without blocks",
		},
		{
			name:       "ole_doc_uploaded_as_docx_empty_blocks",
			origKey:    "control.doc",
			uploadType: "docx",
			markdown:   "ole mislabeled as docx fallback text",
		},
		{
			name:       "ole_ppt_uploaded_as_pptx_empty_blocks",
			origKey:    "control.ppt",
			uploadType: "pptx",
			markdown:   "ole mislabeled as pptx fallback text",
		},
		{
			name:       "zip_pptx_uploaded_as_ppt_empty_blocks",
			origKey:    "control.pptx",
			uploadType: "ppt",
			markdown:   "zip mislabeled as ppt fallback text",
		},
		{
			name:       "corrupt_bad_docx_empty_blocks",
			uploadType: "docx",
			rawBytes:   []byte("PK\x03\x04not-a-valid-zip-archive"),
			markdown:   "corrupted docx fallback text",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newOfficeServiceHarness(t)
			ctx := h.writeCtx()

			var origBytes []byte
			var wantMD5, wantSHA256 string
			if tc.origKey != "" {
				orig := bundle.Originals[tc.origKey]
				origBytes = decodeOfficeOriginal(t, orig)
				wantMD5 = orig.MD5
				wantSHA256 = orig.SHA256
			} else {
				origBytes = tc.rawBytes
				sumMD5 := md5.Sum(origBytes)
				wantMD5 = hex.EncodeToString(sumMD5[:])
				sum256 := sha256.Sum256(origBytes)
				wantSHA256 = hex.EncodeToString(sum256[:])
			}
			fileName := tc.name + "." + tc.uploadType
			fh := newOfficeMultipartHeader(t, fileName, origBytes)

			h.docReader.handler = func(_ *types.ReadRequest) (*types.ReadResult, error) {
				return &types.ReadResult{
					MarkdownContent: tc.markdown,
					SourceBlocks:    nil,
				}, nil
			}

			knowledge, err := h.svc.CreateKnowledgeFromFile(ctx, h.kb.ID, fh, nil, nil, "", nil, "", nil)
			require.NoError(t, err)
			require.Equal(t, wantMD5, knowledge.FileHash)

			tasks := h.queue.takeDocumentProcessTasks()
			require.Len(t, tasks, 1)
			require.NoError(t, h.svc.ProcessDocument(context.Background(), tasks[0]))

			var refreshed types.Knowledge
			require.NoError(t, h.db.First(&refreshed, "id = ?", knowledge.ID).Error)
			assert.NotEqual(t, types.ParseStatusFailed, refreshed.ParseStatus)

			chunks, err := h.chunkRepo.ListChunksByKnowledgeID(ctx, h.tenant.ID, knowledge.ID)
			require.NoError(t, err)
			require.NotEmpty(t, chunks)
			for _, c := range chunks {
				assert.Empty(t, c.SourceLocators, "must not fabricate source locators when docreader returned empty blocks")
			}

			// Original file remains downloadable and SHA256-identical.
			rc, dlName, err := h.svc.GetKnowledgeFile(ctx, knowledge.ID)
			require.NoError(t, err)
			defer rc.Close()
			dlBytes, err := io.ReadAll(rc)
			require.NoError(t, err)
			assert.Equal(t, fileName, dlName)
			dl256 := sha256.Sum256(dlBytes)
			assert.Equal(t, wantSHA256, hex.EncodeToString(dl256[:]))
		})
	}
}

func TestOfficeMultiChunkSplitAssignsPerChunkLocators(t *testing.T) {
	bundle := loadOfficePython312Bundle(t)

	// Select one slide fixture and complex-image64.docx, force smaller chunks so
	// each chunk carries only the locators overlapping its own rune range.
	var pptRec, complexImg64Rec officePython312Record
	for _, r := range bundle.Records {
		if r.OriginalFile == "control.ppt" && r.ParserEngine == "" {
			pptRec = r
		}
		if r.OriginalFile == "complex-image64.docx" && r.ParserEngine == "" {
			complexImg64Rec = r
		}
	}
	require.NotEmpty(t, pptRec.Content)
	require.NotEmpty(t, complexImg64Rec.Content)

	t.Run("ppt_slides_split_across_chunks", func(t *testing.T) {
		h := newOfficeServiceHarness(t)
		require.NoError(t, h.db.Model(&types.KnowledgeBase{}).
			Where("id = ?", h.kb.ID).
			Update("chunking_config", types.ChunkingConfig{ChunkSize: 60, ChunkOverlap: 0}).Error)
		ctx := h.writeCtx()

		orig := bundle.Originals[pptRec.OriginalFile]
		origBytes := decodeOfficeOriginal(t, orig)
		fh := newOfficeMultipartHeader(t, "multi-slide.ppt", origBytes)
		h.docReader.handler = func(_ *types.ReadRequest) (*types.ReadResult, error) {
			return &types.ReadResult{
				MarkdownContent: pptRec.Content,
				SourceBlocks:    dtoToSourceBlocks(pptRec.SourceBlocks),
			}, nil
		}

		knowledge, err := h.svc.CreateKnowledgeFromFile(ctx, h.kb.ID, fh, nil, nil, "", nil, "", nil)
		require.NoError(t, err)
		tasks := h.queue.takeDocumentProcessTasks()
		require.Len(t, tasks, 1)
		require.NoError(t, h.svc.ProcessDocument(context.Background(), tasks[0]))

		chunks, err := h.chunkRepo.ListChunksByKnowledgeID(ctx, h.tenant.ID, knowledge.ID)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(chunks), 2)

		var sawSlide1Only, sawSlide2WithToken bool
		for _, c := range chunks {
			for _, loc := range c.SourceLocators {
				assert.Equal(t, types.SourceLocatorSlide, loc.Type)
				assert.Equal(t, orig.MD5, loc.SourceHash)
				assert.Equal(t, "exact", loc.Mapping)
			}
			if len(c.SourceLocators) == 1 && c.SourceLocators[0].Slide == 1 {
				sawSlide1Only = true
				assert.Contains(t, c.SourceLocators[0].Quote, "第一页标题")
			}
			if len(c.SourceLocators) == 1 && c.SourceLocators[0].Slide == 2 &&
				strings.Contains(c.Content, "WL-20261130-0001") {
				sawSlide2WithToken = true
				assert.Contains(t, c.SourceLocators[0].Quote, "WL-20261130-0001")
			}
		}
		assert.True(t, sawSlide1Only, "expected a chunk mapped exclusively to slide 1")
		assert.True(t, sawSlide2WithToken, "expected a slide-2 chunk with WL-20261130-0001 quote")
	})

	t.Run("complex_image64_docx_blocks_split_across_chunks", func(t *testing.T) {
		h := newOfficeServiceHarness(t)
		require.NoError(t, h.db.Model(&types.KnowledgeBase{}).
			Where("id = ?", h.kb.ID).
			Update("chunking_config", types.ChunkingConfig{ChunkSize: 45, ChunkOverlap: 0}).Error)
		ctx := h.writeCtx()

		orig := bundle.Originals[complexImg64Rec.OriginalFile]
		origBytes := decodeOfficeOriginal(t, orig)
		require.Len(t, complexImg64Rec.ImageRefs, 1)

		fh := newOfficeMultipartHeader(t, "multi-complex-image64.docx", origBytes)
		h.docReader.handler = func(_ *types.ReadRequest) (*types.ReadResult, error) {
			return &types.ReadResult{
				MarkdownContent: complexImg64Rec.Content,
				SourceBlocks:    dtoToSourceBlocks(complexImg64Rec.SourceBlocks),
				ImageRefs:       dtoToImageRefs(t, complexImg64Rec.ImageRefs),
			}, nil
		}

		knowledge, err := h.svc.CreateKnowledgeFromFile(ctx, h.kb.ID, fh, nil, nil, "", nil, "", nil)
		require.NoError(t, err)
		tasks := h.queue.takeDocumentProcessTasks()
		require.Len(t, tasks, 1)
		require.NoError(t, h.svc.ProcessDocument(context.Background(), tasks[0]))

		chunks, err := h.chunkRepo.ListChunksByKnowledgeID(ctx, h.tenant.ID, knowledge.ID)
		require.NoError(t, err)
		require.GreaterOrEqual(t, len(chunks), 2)

		seenBlocks := map[int]bool{}
		var sawRewrittenImage bool
		for _, c := range chunks {
			if strings.Contains(c.Content, "resource://") {
				sawRewrittenImage = true
			}
			for _, loc := range c.SourceLocators {
				assert.Equal(t, types.SourceLocatorDocx, loc.Type)
				assert.Equal(t, orig.MD5, loc.SourceHash)
				assert.Equal(t, "exact", loc.Mapping)
				seenBlocks[loc.Block] = true
			}
		}
		assert.True(t, sawRewrittenImage, "expected rewritten resource:// image URL in split chunks")
		assert.True(t, seenBlocks[1])
		assert.True(t, seenBlocks[2])
		assert.True(t, seenBlocks[3])
	})
}

func joinLocatorQuotes(locs types.SourceLocators) string {
	parts := make([]string, len(locs))
	for i, loc := range locs {
		parts[i] = loc.Quote
	}
	return strings.Join(parts, " ")
}
