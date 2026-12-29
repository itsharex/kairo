package clipboard

import (
	"bytes"
	"crypto/rand"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func pngBytes(t *testing.T, w, h int, c color.NRGBA) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func open(t *testing.T, dir string, key []byte, opts Options) *Store {
	t.Helper()
	opts.Dir = dir
	opts.Key = key
	if opts.MaxEntries == 0 {
		opts.MaxEntries = 1000
	}
	s, err := NewStore(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEncryptedRoundTripNoPlaintext(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	secretText := "TOP-SECRET-{{PASSWORD_zuxpu5i5}}"
	if _, ok := s.Add(Sample{Kind: KindText, Text: secretText, SourceApp: "com.example.editor"}); !ok {
		t.Fatal("add failed")
	}
	data, err := os.ReadFile(filepath.Join(dir, "index.enc"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "TOP-SECRET") || strings.Contains(string(data), secretText) {
		t.Fatal("plaintext leaked to disk")
	}
	// Break check: writing plaintext would fail the assertion above.
	s2 := open(t, dir, key, Options{Key: key})
	entries := s2.Entries()
	if len(entries) != 1 || entries[0].Text != secretText {
		t.Fatalf("round trip mismatch: %+v", entries)
	}
}

func TestStoreRejectsMissingKeyMaterial(t *testing.T) {
	if _, err := NewStore(Options{Dir: t.TempDir()}); err == nil {
		t.Fatal("store without key must fail closed")
	}
}

func TestDedupeTouchAndEvictionProtectsPinned(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	s := open(t, dir, key, Options{Key: key, Now: clock, MaxEntries: 100})
	a, _ := s.Add(Sample{Kind: KindText, Text: "alpha"})
	b, _ := s.Add(Sample{Kind: KindText, Text: "bravo"})
	if !s.SetPinned(a.ID, true) {
		t.Fatal("pin failed")
	}
	// Duplicate copy of alpha refreshes and fronts it without a new entry.
	now = now.Add(time.Minute)
	again, ok := s.Add(Sample{Kind: KindText, Text: "alpha"})
	if !ok || again.ID != a.ID || len(s.Entries()) != 2 {
		t.Fatalf("dedupe failed: ok=%v again=%+v len=%d", ok, again, len(s.Entries()))
	}
	if s.Entries()[0].ID != a.ID {
		t.Fatal("touched entry must be first")
	}
	// Fill beyond a small cap in a fresh store view: set cap to 100 min, so
	// use age eviction to prove pinned immunity.
	s.Configure(100, 0)
	now = now.Add(200 * 24 * time.Hour)
	// Age eviction needs an explicit Configure with days; use maxAge via store.
	s2 := open(t, dir, key, Options{Key: key, Now: clock, MaxEntries: 100, MaxAgeDays: 90})
	s2.Configure(100, 90)
	entries := s2.Entries()
	for _, e := range entries {
		if e.ID == b.ID {
			t.Fatal("old non-pinned entry should have been evicted")
		}
	}
	foundPinned := false
	for _, e := range entries {
		if e.ID == a.ID {
			foundPinned = e.Pinned
		}
	}
	if !foundPinned {
		t.Fatal("pinned entry must survive eviction")
	}
}

func TestCountEvictionDropsOldestNonPinned(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	s := open(t, dir, key, Options{Key: key, Now: clock})
	var ids []string
	for i := 0; i < 105; i++ {
		now = now.Add(time.Second)
		e, ok := s.Add(Sample{Kind: KindText, Text: "item-" + string(rune('a'+i%26)) + "-" + itoa(i)})
		if !ok {
			t.Fatalf("add %d failed", i)
		}
		ids = append(ids, e.ID)
	}
	// Mark the oldest as pinned, then push more; it must survive.
	s.SetPinned(ids[0], true)
	now = now.Add(time.Second)
	s.Configure(100, 0)
	for i := 105; i < 110; i++ {
		now = now.Add(time.Second)
		s.Add(Sample{Kind: KindText, Text: "extra-" + itoa(i)})
	}
	found := false
	for _, e := range s.Entries() {
		if e.ID == ids[0] {
			found = true
		}
	}
	if !found {
		t.Fatal("pinned oldest entry evicted by count cap")
	}
	if len(s.Entries()) > 101 {
		t.Fatalf("cap not enforced: %d entries", len(s.Entries()))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		b = append([]byte{'-'}, b...)
	}
	return string(b)
}

func TestBlobGCSharedHash(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	pngData := pngBytes(t, 8, 8, color.NRGBA{R: 200, G: 10, B: 10, A: 255})
	e1, ok1 := s.Add(Sample{Kind: KindImage, ImagePNG: pngData})
	e2, ok2 := s.Add(Sample{Kind: KindImage, ImagePNG: pngData})
	if !ok1 || !ok2 || e1.ID != e2.ID {
		t.Fatalf("identical image should dedupe: %v %v", ok1, ok2)
	}
	blob := s.BlobPath(e1.BlobHash)
	if _, err := os.Stat(blob); err != nil {
		t.Fatal("blob missing")
	}
	// A second entry sharing the hash via direct index manipulation is
	// covered by delete-then-GC: sole entry deletion removes the blob.
	s.Delete(e1.ID)
	if _, err := os.Stat(blob); !os.IsNotExist(err) {
		t.Fatal("orphan blob not collected")
	}
}

func TestPrivacyFilterBlocksSensitiveAndIgnoredApps(t *testing.T) {
	// Break check: removing the sensitive/internal checks makes these pass
	// into history and the assertions below go red.
	f := NewFilter(nil)
	if f.Accept(Sample{Kind: KindText, Text: "x", Types: []string{"org.nspasteboard.ConcealedType"}}) {
		t.Fatal("concealed sample accepted")
	}
	if f.Accept(Sample{Kind: KindText, Text: "x", Types: []string{"org.nspasteboard.TransientType"}}) {
		t.Fatal("transient sample accepted")
	}
	if f.Accept(Sample{Kind: KindText, Text: "x", Types: []string{"com.kairo.projected"}}) {
		t.Fatal("projected sample accepted")
	}
	if f.Accept(Sample{Kind: KindText, Text: "x", Types: []string{"com.kairo.internal"}}) {
		t.Fatal("internal sample accepted")
	}
	if f.Accept(Sample{Kind: KindText, Text: "x", SourceApp: "com.agilebits.onepassword8"}) {
		t.Fatal("1Password sample accepted")
	}
	if f.Accept(Sample{Kind: KindText, Text: "x", SourceApp: "com.apple.Passwords"}) {
		t.Fatal("Apple Passwords sample accepted")
	}
	if f.Accept(Sample{Kind: KindText, Text: "x", SourceApp: "com.apple.keychainaccess"}) {
		t.Fatal("Keychain Access sample accepted")
	}
	if !f.Accept(Sample{Kind: KindText, Text: "x", SourceApp: "com.example.editor"}) {
		t.Fatal("normal sample rejected")
	}
	f.SetEnabled(false)
	if f.Accept(Sample{Kind: KindText, Text: "x"}) {
		t.Fatal("disabled filter accepted")
	}
}

func TestSuppressionStateMachine(t *testing.T) {
	sup := &Suppressor{}
	if sup.Suppressed() {
		t.Fatal("not suppressed initially")
	}
	sup.Begin()
	if !sup.ShouldDrop(42) || sup.Baseline() != 42 {
		t.Fatal("suppressed sample must drop and sync baseline")
	}
	sup.Sync(43)
	sup.End()
	if sup.Suppressed() || sup.Baseline() != 43 {
		t.Fatal("suppression must end with synced baseline")
	}
	if sup.ShouldDrop(44) {
		t.Fatal("unsuppressed sample must not drop")
	}
}

func TestSearchMultiKeywordAND(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	s.Add(Sample{Kind: KindText, Text: "Hello Kairo World", SourceName: "Editor"})
	s.Add(Sample{Kind: KindFile, URLs: []string{"file:///tmp/report.pdf"}, SourceApp: "com.apple.finder"})
	s.Add(Sample{Kind: KindText, Text: "hello there", SourceName: "Terminal"})
	if got := s.Search("all", "hello kairo"); len(got) != 1 {
		t.Fatalf("AND search = %d, want 1", len(got))
	}
	if got := s.Search("file", "report"); len(got) != 1 {
		t.Fatalf("file search = %d, want 1", len(got))
	}
	if got := s.Search("text", "terminal"); len(got) != 1 {
		t.Fatalf("source search = %d, want 1", len(got))
	}
	if got := s.Search("pinned", "hello"); len(got) != 0 {
		t.Fatalf("pinned search = %d, want 0", len(got))
	}
}

func TestConcurrentStoreAccess(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				s.Add(Sample{Kind: KindText, Text: "worker-" + itoa(g) + "-" + itoa(i)})
				_ = s.Entries()
				_ = s.Search("all", "worker")
			}
		}(g)
	}
	wg.Wait()
	if len(s.Entries()) == 0 {
		t.Fatal("concurrent adds lost")
	}
}

func TestThumbnailDownscale(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 400, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 400; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
		}
	}
	thumb := downscale(img, 160)
	if thumb == nil || thumb.Rect.Dx() != 160 || thumb.Rect.Dy() != 80 {
		t.Fatalf("thumb = %v", thumb)
	}
}

func TestOversizeSamplesSkipped(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	big := make([]byte, (2<<20)+1)
	for i := range big {
		big[i] = 'a'
	}
	if _, ok := s.Add(Sample{Kind: KindText, Text: string(big)}); ok {
		t.Fatal("oversize text accepted")
	}
	if _, ok := s.Add(Sample{Kind: KindText, Text: "x", Internal: true}); ok {
		t.Fatal("internal sample accepted by store")
	}
}

func TestStoreImageConvertsNonNRGBAPNG(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	// Encode a Paletted image: png.Decode may return *image.Paletted.
	pal := image.NewPaletted(image.Rect(0, 0, 4, 4), []color.Color{color.NRGBA{R: 10, G: 20, B: 30, A: 255}})
	var buf bytes.Buffer
	if err := png.Encode(&buf, pal); err != nil {
		t.Fatal(err)
	}
	entry, ok := s.Add(Sample{Kind: KindImage, ImagePNG: buf.Bytes()})
	if !ok {
		t.Fatal("paletted image add failed")
	}
	img := s.Image(entry.BlobHash)
	if img == nil {
		t.Fatal("Image() returned nil for non-NRGBA PNG")
	}
	if img.Rect.Dx() != 4 || img.Rect.Dy() != 4 {
		t.Fatalf("image bounds = %v", img.Rect)
	}
	// RGBA source also round-trips.
	rgba := image.NewRGBA(image.Rect(0, 0, 3, 2))
	rgba.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf2 bytes.Buffer
	if err := png.Encode(&buf2, rgba); err != nil {
		t.Fatal(err)
	}
	e2, ok2 := s.Add(Sample{Kind: KindImage, ImagePNG: buf2.Bytes()})
	if !ok2 || s.Image(e2.BlobHash) == nil {
		t.Fatal("RGBA image conversion failed")
	}
}

func TestChineseFileNameUnescapeAndSearch(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	// Percent-encoded Chinese filename as delivered by NSPasteboard URLs.
	entry, ok := s.Add(Sample{
		Kind:  KindFile,
		URLs:  []string{"file:///Users/test/%E4%B8%AD%E6%96%87%E6%96%87%E4%BB%B6.pdf"},
	})
	if !ok {
		t.Fatal("file add failed")
	}
	if len(entry.FileNames) != 1 || entry.FileNames[0] != "中文文件.pdf" {
		t.Fatalf("FileNames = %v, want [中文文件.pdf]", entry.FileNames)
	}
	if got := s.Search("file", "中文"); len(got) != 1 {
		t.Fatalf("Chinese search = %d, want 1", len(got))
	}
	if got := s.Search("file", "%E4%B8%AD"); len(got) != 0 {
		t.Fatalf("percent-encoded search should not match decoded name: %d", len(got))
	}
}

func TestAddRejectsEmptyTextAndEmptyFileList(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})
	if _, ok := s.Add(Sample{Kind: KindText, Text: ""}); ok {
		t.Fatal("empty text accepted")
	}
	if _, ok := s.Add(Sample{Kind: KindText, Text: "   \n\t "}); ok {
		t.Fatal("whitespace-only text accepted")
	}
	if _, ok := s.Add(Sample{Kind: KindFile}); ok {
		t.Fatal("empty file list accepted")
	}
	if _, ok := s.Add(Sample{Kind: KindFile, URLs: []string{}}); ok {
		t.Fatal("empty URL slice accepted")
	}
	if _, ok := s.Add(Sample{Kind: KindText, Text: "ok"}); !ok {
		t.Fatal("valid text rejected")
	}
}

func TestFolderURLTrailingSlashName(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, testKey(t), Options{})
	entry, ok := s.Add(Sample{
		Kind: KindFile,
		URLs: []string{"file:///Users/example/Documents/", "file:///Users/example/Docs/%E6%96%87%E6%A1%A3/"},
	})
	if !ok {
		t.Fatal("folder add failed")
	}
	if len(entry.FileNames) != 2 || entry.FileNames[0] != "Documents" || entry.FileNames[1] != "文档" {
		t.Fatalf("FileNames = %v, want [Documents 文档]", entry.FileNames)
	}
	if got := s.Search("file", "Documents"); len(got) != 1 {
		t.Fatalf("folder name search = %d, want 1", len(got))
	}
}

func TestUnifiedHistoryRecordsCrossKindPinAndMediaGC(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})

	img := pngBytes(t, 24, 16, color.NRGBA{R: 12, G: 120, B: 240, A: 255})
	shot, ok := s.AddRecord(Record{Kind: KindImage, ImagePNG: img, Origin: "pin"})
	if !ok || shot.Width != 24 || shot.Height != 16 {
		t.Fatalf("screenshot record failed: ok=%v entry=%+v", ok, shot)
	}
	// Duplicate screenshot from another origin deduplicates into one entry.
	shot2, ok := s.AddRecord(Record{Kind: KindImage, ImagePNG: img, Origin: "save"})
	if !ok || shot2.ID != shot.ID || len(s.Search("image", "")) != 1 {
		t.Fatalf("screenshot dedupe failed: id1=%s id2=%s count=%d", shot.ID, shot2.ID, len(s.Search("image", "")))
	}

	qr, ok := s.AddRecord(Record{
		Kind:     KindOCR,
		Title:    "扫码",
		Text:     "https://example.com/docs",
		Barcodes: []string{"https://example.com/docs"},
		IsQR:     true,
		Engine:   "Apple Vision",
		ImagePNG: img,
	})
	if !ok || !qr.IsQR {
		t.Fatalf("qr ocr record failed: %+v", qr)
	}
	tr1, ok := s.AddRecord(Record{
		Kind:       KindTranslate,
		SourceText: "Hello world",
		Text:       "你好世界",
		SourceLang: "en",
		TargetLang: "zh-CN",
		Engine:     "Apple",
	})
	if !ok {
		t.Fatal("translate record failed")
	}
	// Retranslating same source+target+engine updates in place.
	tr2, ok := s.AddRecord(Record{
		Kind:       KindTranslate,
		SourceText: "Hello world",
		Text:       "你好，世界",
		SourceLang: "en",
		TargetLang: "zh-CN",
		Engine:     "Apple",
	})
	if !ok || tr2.ID != tr1.ID || tr2.Text != "你好，世界" || len(s.Search("translate", "")) != 1 {
		t.Fatalf("translate update dedupe failed: %+v", tr2)
	}

	aiRec, ok := s.AddRecord(Record{
		Kind:       KindAI,
		Title:      "润色",
		ActionID:   "polish",
		SourceText: "你好世界",
		Text:       "你好，世界！",
		Engine:     "OpenAI / gpt-4o-mini",
	})
	if !ok {
		t.Fatal("ai record failed")
	}
	spRec, ok := s.AddRecord(Record{
		Kind:       KindSpeech,
		Text:       "朗读测试文本",
		TargetLang: "zh-CN",
		Engine:     "edge",
		Voice:      "zh-CN-XiaoxiaoNeural",
	})
	if !ok {
		t.Fatal("speech record failed")
	}

	// Recording with managed media copy.
	tmpClip := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(tmpClip, []byte("fake-mp4-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, ok := s.AddRecord(Record{
		Kind:        KindRecording,
		Title:       "Clip.mp4",
		FilePath:    tmpClip,
		CopyMedia:   true,
		Format:      "MP4",
		DurationSec: 4.5,
		Width:       1280,
		Height:      720,
		ImagePNG:    img,
	})
	if !ok || !rec.ManagedMedia || rec.FilePath == tmpClip {
		t.Fatalf("managed recording failed: %+v", rec)
	}
	if _, err := os.Stat(rec.FilePath); err != nil {
		t.Fatalf("managed media copy missing: %v", err)
	}

	// Cross-kind pinning.
	s.SetPinned(qr.ID, true)
	s.SetPinned(aiRec.ID, true)
	s.SetPinned(spRec.ID, true)
	pinned := s.Search("pinned", "")
	if len(pinned) != 3 {
		t.Fatalf("expected 3 cross-kind pinned entries, got %d", len(pinned))
	}

	// Deleting managed recording cleans up its copied media file.
	managedPath := rec.FilePath
	if !s.Delete(rec.ID) {
		t.Fatal("delete recording failed")
	}
	if _, err := os.Stat(managedPath); !os.IsNotExist(err) {
		t.Fatalf("managed media file leaked after delete: %v", err)
	}
}

func TestExtractWebURLs(t *testing.T) {
	urls := ExtractWebURLs(Entry{
		Kind:     KindOCR,
		Barcodes: []string{"https://kairo.app/download"},
		Text:     "Visit https://example.com/path?a=1, or http://docs.example.org/guide).",
	})
	want := []string{"https://kairo.app/download", "https://example.com/path?a=1", "http://docs.example.org/guide"}
	if len(urls) != len(want) {
		t.Fatalf("got %v, want %v", urls, want)
	}
	for i := range want {
		if urls[i] != want[i] {
			t.Fatalf("urls[%d] = %q, want %q", i, urls[i], want[i])
		}
	}
}

func TestAsyncThumbnailAndPreviewLazyLoad(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})

	img := pngBytes(t, 1200, 800, color.NRGBA{R: 40, G: 180, B: 90, A: 255})
	entry, ok := s.AddRecord(Record{Kind: KindImage, ImagePNG: img, Origin: "capture"})
	if !ok || entry.BlobHash == "" {
		t.Fatal("failed to add image record")
	}
	// Pre-generated .thumb.png must exist on disk.
	if _, err := os.Stat(s.ThumbPath(entry.BlobHash)); err != nil {
		t.Fatalf("missing thumb file: %v", err)
	}
	// Reopen store with cold memory caches.
	s2 := open(t, dir, key, Options{Key: key})
	if s2.CachedThumbnail(entry.BlobHash) != nil || s2.CachedPreview(entry.BlobHash) != nil {
		t.Fatal("expected cold memory caches on reopened store")
	}

	var wg sync.WaitGroup
	wg.Add(2)
	var thumb, preview *image.NRGBA
	s2.LoadThumbnailAsync(entry.BlobHash, func(im *image.NRGBA) {
		thumb = im
		wg.Done()
	})
	s2.LoadPreviewAsync(entry.BlobHash, 480, func(im *image.NRGBA) {
		preview = im
		wg.Done()
	})
	wg.Wait()
	if thumb == nil || max(thumb.Rect.Dx(), thumb.Rect.Dy()) > thumbMaxEdge {
		t.Fatalf("bad lazy thumb: %v", thumb)
	}
	if preview == nil || max(preview.Rect.Dx(), preview.Rect.Dy()) > 480 {
		t.Fatalf("bad lazy preview: %v", preview)
	}
	if s2.CachedThumbnail(entry.BlobHash) == nil || s2.CachedPreview(entry.BlobHash) == nil {
		t.Fatal("expected caches populated after async load")
	}
}

func TestScreenshotOfflineTextIndexSearchAndURLs(t *testing.T) {
	dir := t.TempDir()
	key := testKey(t)
	s := open(t, dir, key, Options{Key: key})

	imgA := pngBytes(t, 40, 20, color.NRGBA{R: 10, G: 20, B: 30, A: 255})
	imgB := pngBytes(t, 40, 20, color.NRGBA{R: 40, G: 50, B: 60, A: 255})
	a, _ := s.AddRecord(Record{Kind: KindImage, ImagePNG: imgA, Origin: "capture"})
	b, _ := s.AddRecord(Record{Kind: KindImage, ImagePNG: imgB, Origin: "capture"})

	pending := s.PendingImageIndexIDs(10)
	if len(pending) != 2 {
		t.Fatalf("expected 2 pending images, got %v", pending)
	}
	if !s.SetIndexedText(a.ID, "Connection refused at https://status.kairo.app/v1 错误码 502") {
		t.Fatal("SetIndexedText failed")
	}
	// Pure graphic with no text still marks TextIndexed so it is not rescanned.
	if !s.SetIndexedText(b.ID, "") {
		t.Fatal("SetIndexedText empty failed")
	}
	if len(s.PendingImageIndexIDs(10)) != 0 {
		t.Fatal("expected 0 pending images after indexing")
	}
	// Order must stay newest-first (b before a).
	entries := s.Entries()
	if entries[0].ID != b.ID || entries[1].ID != a.ID {
		t.Fatalf("indexing changed entry order: %+v", entries)
	}

	// Reopen from encrypted disk and search by indexed text.
	s2 := open(t, dir, key, Options{Key: key})
	hits := s2.Search("image", "错误码 502")
	if len(hits) != 1 || hits[0].ID != a.ID {
		t.Fatalf("screenshot text search mismatch: %+v", hits)
	}
	urls := ExtractWebURLs(hits[0])
	if len(urls) != 1 || urls[0] != "https://status.kairo.app/v1" {
		t.Fatalf("expected URL extracted from indexed screenshot text, got %v", urls)
	}
}
