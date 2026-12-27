package broadsheet

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kelchm/broadsheet/internal/archive"
	"github.com/kelchm/broadsheet/internal/imgops"
	"github.com/kelchm/broadsheet/internal/source"
)

// fakeImageRasterizer implements both Rasterizer and ImageRasterizer so tests
// can observe in-memory thumbnail renders and synchronize on live priority.
type fakeImageRasterizer struct {
	fileCalls  atomic.Int64
	imageCalls atomic.Int64
	width      int
	height     int
	onFile     func()
	onImage    func()
}

func (f *fakeImageRasterizer) makePage(width int) *image.Gray {
	w := f.width
	if w <= 0 {
		w = width
	}
	h := f.height
	if h <= 0 {
		h = w * 3 / 2
	}
	g := imgops.NewGray(w, h, 255)
	// Draw a dark central content box so ContentTrim produces a real crop.
	for y := h / 5; y < h*4/5; y++ {
		for x := w / 5; x < w*4/5; x++ {
			g.Pix[y*g.Stride+x] = 30
		}
	}
	return g
}

func (f *fakeImageRasterizer) Rasterize(_ context.Context, _, pngPath string, width int) error {
	f.fileCalls.Add(1)
	if f.onFile != nil {
		f.onFile()
	}
	return imgops.SavePNG(f.makePage(width), pngPath)
}

func (f *fakeImageRasterizer) RasterizeImage(_ context.Context, _ string, width int) (*image.Gray, error) {
	f.imageCalls.Add(1)
	if f.onImage != nil {
		f.onImage()
	}
	return f.makePage(width), nil
}

func TestNew_RejectsInvalidSourceIDAndThumbsOverlap(t *testing.T) {
	if _, err := New(Config{
		DataDir: t.TempDir(),
		Sources: []Source{{ID: "Bad_ID", DisplayName: "Bad"}},
	}); err == nil {
		t.Fatal("New accepted invalid Source.ID, want error")
	}

	dataDir := t.TempDir()
	if _, err := New(Config{
		DataDir:  dataDir,
		CacheDir: filepath.Join(dataDir, "thumbs"),
		Sources:  []Source{{ID: "a", DisplayName: "A"}},
	}); err == nil {
		t.Fatal("New accepted CacheDir overlapping thumbsDir, want error")
	}

	// A thumbs symlink pointing to archive must be rejected so thumbnail
	// cleanup can never overlap the durable archive.
	symlinkData := t.TempDir()
	if err := os.MkdirAll(filepath.Join(symlinkData, "archive"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(symlinkData, "archive"), filepath.Join(symlinkData, "thumbs")); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{
		DataDir: symlinkData,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	}); err == nil {
		t.Fatal("New accepted thumbsDir symlinked to archiveDir, want error")
	}
}

func TestParseThumbFileName_RejectsArchivedJPEGs(t *testing.T) {
	if day, mtime, hash, ok := parseThumbFileName("20260630.1719705600000000000.0123456789abcdef.jpg"); !ok ||
		day != "20260630" || mtime != 1719705600000000000 || hash != "0123456789abcdef" {
		t.Errorf("valid thumb rejected: (%q, %d, %q, %v)", day, mtime, hash, ok)
	}
	if _, mtime, _, ok := parseThumbFileName("20260630.-1000.0123456789abcdef.jpg"); !ok || mtime != -1000 {
		t.Errorf("negative mtime thumb rejected: (%d, %v)", mtime, ok)
	}
	for _, nonThumb := range []string{
		"20260630.jpg",
		"20260630.12345.jpg",
		"20260630.12345-1.jpg",
		"20260630.12345.ABCDEF0123456789.jpg",
		"20260630.12345.short.jpg",
		"notes.jpg",
	} {
		if _, _, _, ok := parseThumbFileName(nonThumb); ok {
			t.Errorf("parseThumbFileName(%q) = true, want false", nonThumb)
		}
	}
}

func TestThumbnails_GenerateOpenReuseAndInvalidateOnOverwrite(t *testing.T) {
	dataDir := t.TempDir()
	cacheDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d1 := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 6, 29, 0, 0, 0, 0, time.UTC)

	for _, d := range []time.Time{d1, d2} {
		if _, err := arch.Put("ny-nyt", source.Edition{
			Date: d, Media: source.MediaPDF, Data: []byte("%PDF-1.7-v1"),
		}); err != nil {
			t.Fatal(err)
		}
	}

	p, err := New(Config{
		DataDir:  dataDir,
		CacheDir: cacheDir,
		Width:    800,
		Sources:  []Source{{ID: "ny-nyt", DisplayName: "The New York Times"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	fake := &fakeImageRasterizer{}
	p.renderer.Rasterizer = fake

	// Cold OpenThumbnail must return ErrThumbnailPending without invoking MuPDF.
	if af, err := p.OpenThumbnail("ny-nyt", d1); !errors.Is(err, ErrThumbnailPending) {
		if af != nil {
			_ = af.File.Close()
		}
		t.Fatalf("cold OpenThumbnail = (%v, %v), want ErrThumbnailPending", af, err)
	}
	if fake.fileCalls.Load() != 0 || fake.imageCalls.Load() != 0 {
		t.Fatalf("cold OpenThumbnail invoked rasterizer (file=%d, image=%d)", fake.fileCalls.Load(), fake.imageCalls.Load())
	}

	// GenerateThumbnail uses RasterizeImage in memory and does NOT write a master PNG into CacheDir.
	if err := p.GenerateThumbnail(context.Background(), "ny-nyt", d1); err != nil {
		t.Fatalf("GenerateThumbnail: %v", err)
	}
	if fake.imageCalls.Load() != 1 || fake.fileCalls.Load() != 0 {
		t.Errorf("rasterizer calls = (image=%d, file=%d), want (1, 0)", fake.imageCalls.Load(), fake.fileCalls.Load())
	}
	if matches, _ := filepath.Glob(filepath.Join(cacheDir, "ny-nyt", "*.png")); len(matches) != 0 {
		t.Errorf("GenerateThumbnail polluted CacheDir with master PNGs: %v", matches)
	}

	// OpenThumbnail now returns a valid cropped grayscale JPEG <= 320px wide.
	af, err := p.OpenThumbnail("ny-nyt", d1)
	if err != nil {
		t.Fatalf("warm OpenThumbnail: %v", err)
	}
	raw, err := io.ReadAll(af.File)
	_ = af.File.Close()
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	if img.Bounds().Dx() != thumbWidth {
		t.Errorf("thumbnail width = %d, want %d", img.Bounds().Dx(), thumbWidth)
	}
	if af.ETag == "" {
		t.Error("thumbnail missing ETag")
	}

	// OpenLatestThumbnail resolves d1 cleanly.
	latest, err := p.OpenLatestThumbnail("ny-nyt")
	if err != nil {
		t.Fatalf("OpenLatestThumbnail: %v", err)
	}
	_ = latest.File.Close()
	if latest.ETag != af.ETag {
		t.Errorf("latest ETag = %s, want %s", latest.ETag, af.ETag)
	}

	// If the master PNG for d2 is already warm in CacheDir, GenerateThumbnail
	// decodes it without calling RasterizeImage again.
	if _, err := p.RenderEdition(context.Background(), "ny-nyt", d2); err != nil {
		t.Fatalf("RenderEdition(d2): %v", err)
	}
	beforeImg := fake.imageCalls.Load()
	if err := p.GenerateThumbnail(context.Background(), "ny-nyt", d2); err != nil {
		t.Fatalf("GenerateThumbnail(d2): %v", err)
	}
	if fake.imageCalls.Load() != beforeImg {
		t.Errorf("GenerateThumbnail re-rasterized d2 despite warm master PNG in CacheDir")
	}

	// Overwriting d1 advances its archive mtime: OpenThumbnail must miss,
	// regenerate cleanly, mint a new ETag, and remove the stale sibling file.
	if _, err := arch.Put("ny-nyt", source.Edition{
		Date: d1, Media: source.MediaPDF, Data: []byte("%PDF-1.7-v2"),
	}); err != nil {
		t.Fatal(err)
	}
	if stale, err := p.OpenThumbnail("ny-nyt", d1); !errors.Is(err, ErrThumbnailPending) {
		if stale != nil {
			_ = stale.File.Close()
		}
		t.Fatalf("OpenThumbnail after overwrite = (%v, %v), want ErrThumbnailPending", stale, err)
	}
	if err := p.GenerateThumbnail(context.Background(), "ny-nyt", d1); err != nil {
		t.Fatalf("regenerate d1: %v", err)
	}
	af2, err := p.OpenThumbnail("ny-nyt", d1)
	if err != nil {
		t.Fatalf("OpenThumbnail after regen: %v", err)
	}
	_ = af2.File.Close()
	if af2.ETag == af.ETag {
		t.Errorf("thumbnail ETag did not change after archive overwrite (%s)", af2.ETag)
	}
	thumbs, err := filepath.Glob(filepath.Join(dataDir, "thumbs", "ny-nyt", "20260630.*.jpg"))
	if err != nil || len(thumbs) != 1 {
		t.Errorf("expected stale sibling thumbnail cleaned up (1 file), got %v (err %v)", thumbs, err)
	}
}

func TestThumbnails_BackgroundWorkerYieldsToLiveDisplayRender(t *testing.T) {
	dataDir := t.TempDir()
	cacheDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}

	// Seed 4 editions: worker starts backfilling newest first (d4, d3, d2, d1).
	// While d4's thumbnail is mid-raster, a live display requests d1.
	// d1's live display render MUST run before d3/d2 thumbnails.
	dates := []time.Time{
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC),
	}
	for _, d := range dates {
		if _, err := arch.Put("a", source.Edition{
			Date: d, Media: source.MediaPDF, Data: []byte("%PDF-" + d.Format("20060102")),
		}); err != nil {
			t.Fatal(err)
		}
	}

	p, err := New(Config{
		DataDir:  dataDir,
		CacheDir: cacheDir,
		Width:    400,
		Sources:  []Source{{ID: "a", DisplayName: "Paper A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	p.thumbBackfillDelay = 0

	firstThumbStarted := make(chan struct{})
	releaseFirstThumb := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirstThumb) }) }
	defer release()

	var (
		eventsMu sync.Mutex
		events   []string
	)
	record := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	var fake *fakeImageRasterizer
	fake = &fakeImageRasterizer{
		onFile: func() {
			record("live")
		},
		onImage: func() {
			record("thumb")
			if fake.imageCalls.Load() == 1 {
				close(firstThumbStarted)
				<-releaseFirstThumb
			}
		},
	}
	p.renderer.Rasterizer = fake

	ctx, cancel := context.WithCancel(context.Background())
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		p.runThumbWorker(ctx)
	}()
	defer func() {
		cancel()
		<-workerDone
	}()

	// Wait until thumbnail #1 holds renderSem.
	<-firstThumbStarted

	// Launch a live display render while thumbnail #1 holds renderSem.
	liveErr := make(chan error, 1)
	go func() {
		_, err := p.RenderEdition(context.Background(), "a", dates[0])
		liveErr <- err
	}()

	// Wait until the live render has registered itself as waiting.
	deadline := time.Now().Add(2 * time.Second)
	for !p.hasLiveRender() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !p.hasLiveRender() {
		t.Fatal("live render did not register priority flag")
	}

	// Unblock thumbnail #1; live display MUST beat thumbnail #2.
	release()
	if err := <-liveErr; err != nil {
		t.Fatalf("live RenderEdition: %v", err)
	}

	// Wait for remaining thumbnails to finish (d4, d3, d2 via RenderImage; d1 reuses cached master).
	deadline = time.Now().Add(5 * time.Second)
	for fake.imageCalls.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	eventsMu.Lock()
	gotEvents := append([]string(nil), events...)
	eventsMu.Unlock()
	if len(gotEvents) < 2 || gotEvents[0] != "thumb" || gotEvents[1] != "live" {
		t.Fatalf("raster order = %v, want [thumb live ...] (background worker cut ahead of live display)", gotEvents)
	}
}

func TestThumbnails_PruneRemovesOrphansAndOldTemps(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	dKeep := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	dGone := time.Date(2026, 6, 20, 0, 0, 0, 0, time.UTC)

	if _, err := arch.Put("a", source.Edition{Date: dKeep, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
		t.Fatal(err)
	}
	if _, err := arch.Put("a", source.Edition{Date: dGone, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
		t.Fatal(err)
	}

	p, err := New(Config{
		DataDir: dataDir,
		Width:   128,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if err := p.GenerateThumbnail(context.Background(), "a", dKeep); err != nil {
		t.Fatal(err)
	}
	if err := p.GenerateThumbnail(context.Background(), "a", dGone); err != nil {
		t.Fatal(err)
	}

	// Plant a stale temp file.
	staleTmp := filepath.Join(p.thumbsDir, "a", ".thumb-old.tmp")
	if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(staleTmp, old, old)

	// Remove dGone from archive (simulating finite retention prune).
	if _, err := p.archive.Prune(5*24*time.Hour, dKeep); err != nil {
		t.Fatal(err)
	}

	removed, err := p.pruneThumbs(dKeep)
	if err != nil {
		t.Fatalf("pruneThumbs: %v", err)
	}
	if removed != 2 {
		t.Errorf("pruneThumbs removed = %d, want 2 (orphaned dGone thumb + stale temp)", removed)
	}
	if af, err := p.OpenThumbnail("a", dKeep); err != nil {
		t.Errorf("live thumbnail for dKeep was pruned: %v", err)
	} else {
		_ = af.File.Close()
	}
}

func TestArchivePage_PaginationFilterAndGaps(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	day := func(d int) time.Time { return time.Date(2026, 6, d, 0, 0, 0, 0, time.UTC) }

	// Paper "alpha" (enabled): June 1..5, missing June 3.
	for _, d := range []int{1, 2, 4, 5} {
		if _, err := arch.Put("alpha", source.Edition{Date: day(d), Media: source.MediaPDF, Data: []byte("%PDF")}); err != nil {
			t.Fatal(err)
		}
	}
	// Paper "beta" (enabled): started on June 3 (so June 1-2 must NOT flag beta as missing).
	for _, d := range []int{3, 4, 5} {
		if _, err := arch.Put("beta", source.Edition{Date: day(d), Media: source.MediaImage, Data: uniformPNG(t, 20)}); err != nil {
			t.Fatal(err)
		}
	}
	// Paper "retired" (not in live sources, archived June 2 only — must NOT flag missing on June 3-5).
	if _, err := arch.Put("retired", source.Edition{Date: day(2), Media: source.MediaPDF, Data: []byte("%PDF")}); err != nil {
		t.Fatal(err)
	}
	if err := arch.SetName("retired", "The Retired Herald"); err != nil {
		t.Fatal(err)
	}

	p, err := New(Config{
		DataDir: dataDir,
		Width:   128,
		Sources: []Source{
			{ID: "alpha", DisplayName: "Alpha Times"},
			{ID: "beta", DisplayName: "Beta Post"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// Page 1: limit 2 -> June 5, June 4.
	p1 := p.ArchivePage(ArchivePageRequest{Limit: 2})
	if p1.TotalEditions != 8 || p1.TotalDays != 5 {
		t.Fatalf("totals = (%d editions, %d days), want (8, 5)", p1.TotalEditions, p1.TotalDays)
	}
	if !p1.HasMore || !p1.NextBefore.Equal(day(4)) {
		t.Fatalf("page 1 cursor = (hasMore=%v, next=%v), want (true, June 4)", p1.HasMore, p1.NextBefore)
	}
	if len(p1.Days) != 2 || !p1.Days[0].Date.Equal(day(5)) || !p1.Days[1].Date.Equal(day(4)) {
		t.Fatalf("page 1 days = %+v", p1.Days)
	}
	if len(p1.Days[0].Missing) != 0 {
		t.Errorf("June 5 missing = %+v, want none (retired stopped on June 2)", p1.Days[0].Missing)
	}

	// Page 2: exclusive before June 4 -> June 3, June 2.
	p2 := p.ArchivePage(ArchivePageRequest{Before: p1.NextBefore, Limit: 2})
	if len(p2.Days) != 2 || !p2.Days[0].Date.Equal(day(3)) || !p2.Days[1].Date.Equal(day(2)) {
		t.Fatalf("page 2 days = %+v", p2.Days)
	}
	// June 3: alpha missed its edition, beta published -> alpha is flagged missing.
	if len(p2.Days[0].Missing) != 1 || p2.Days[0].Missing[0].ID != "alpha" {
		t.Errorf("June 3 missing = %+v, want [alpha]", p2.Days[0].Missing)
	}
	// June 2: beta hadn't started yet -> no missing sources; retired carries its sidecar name.
	if len(p2.Days[1].Missing) != 0 {
		t.Errorf("June 2 missing = %+v, want none", p2.Days[1].Missing)
	}
	foundRetired := false
	for _, ed := range p2.Days[1].Editions {
		if ed.SourceID == "retired" && ed.SourceName == "The Retired Herald" {
			foundRetired = true
		}
	}
	if !foundRetired {
		t.Errorf("June 2 editions missing retired paper with sidecar label: %+v", p2.Days[1].Editions)
	}

	// Inclusive date jump to June 3 starts AT June 3.
	jump := p.ArchivePage(ArchivePageRequest{Before: day(3), Inclusive: true, Limit: 10})
	if len(jump.Days) != 3 || !jump.Days[0].Date.Equal(day(3)) || jump.HasMore {
		t.Errorf("inclusive jump to June 3 = %d days (first=%v, hasMore=%v), want 3 days starting June 3",
			len(jump.Days), jump.Days[0].Date, jump.HasMore)
	}

	// Single-source filter returns only alpha's 4 dates, newest first, with no Missing list.
	only := p.ArchivePage(ArchivePageRequest{SourceID: "alpha", Limit: 10})
	if only.TotalEditions != 4 || len(only.Days) != 4 || !only.Days[0].Date.Equal(day(5)) || !only.Days[3].Date.Equal(day(1)) {
		t.Errorf("single-source filter = (%d total, %d days), want 4", only.TotalEditions, len(only.Days))
	}

	// Today (UTC) suppresses missing-edition gaps so papers in later timezones
	// aren't flagged before they publish.
	p.now = func() time.Time { return day(3).Add(8 * time.Hour) }
	onDay3 := p.ArchivePage(ArchivePageRequest{Before: day(3), Inclusive: true, Limit: 1})
	if len(onDay3.Days) != 1 || len(onDay3.Days[0].Missing) != 0 {
		t.Errorf("today (June 3) should suppress missing gaps, got %+v", onDay3.Days)
	}
}

func TestThumbnails_StaleRenderDoesNotDeleteNewerRevision(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)

	if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF-v1")}); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{
		DataDir: dataDir,
		Width:   400,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	v1Started := make(chan struct{})
	releaseV1 := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseV1) }) }
	defer release()

	p.renderer.Rasterizer = &fakeImageRasterizer{
		onImage: func() {
			close(v1Started)
			<-releaseV1
		},
	}

	v1Err := make(chan error, 1)
	go func() {
		v1Err <- p.GenerateThumbnail(context.Background(), "a", d)
	}()
	<-v1Started

	// While v1 is paused, replace archive with v2 and generate v2 via a warm master.
	if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF-v2")}); err != nil {
		t.Fatal(err)
	}
	// Pre-warm v2 master PNG directly so v2's thumbnail uses tryThumbFromCachedMaster
	// without colliding with v1's fakeImageRasterizer pause.
	v2Entry, _ := arch.Get("a", d)
	v2Info, _ := os.Stat(v2Entry.Path)
	v2Master := p.masterPNGPath(v2Entry, v2Info, WidthMaster(p.cfg))
	if err := os.MkdirAll(filepath.Dir(v2Master), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := imgops.SavePNG(imgops.NewGray(400, 600, 80), v2Master); err != nil {
		t.Fatal(err)
	}
	if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
		t.Fatalf("v2 GenerateThumbnail: %v", err)
	}

	// Release stale v1 render: v2 thumbnail MUST remain intact and readable.
	release()
	if err := <-v1Err; err != nil {
		t.Fatalf("v1 GenerateThumbnail: %v", err)
	}
	af, err := p.OpenThumbnail("a", d)
	if err != nil {
		t.Fatalf("v2 thumbnail lost after stale v1 completed: %v", err)
	}
	_ = af.File.Close()
}

func TestThumbnails_CancelDoesNotCacheUncroppedThumbnail(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF-1.7")}); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{
		DataDir: dataDir,
		Width:   400,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// Cancel engine shutdown right before crop detection: cropAndResizeThumb
	// must propagate cancellation and NEVER publish an uncropped JPEG.
	p.renderer.Rasterizer = &fakeImageRasterizer{
		onImage: func() {
			p.bgStopCancel()
		},
	}

	if err := p.GenerateThumbnail(context.Background(), "a", d); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled GenerateThumbnail err = %v, want context.Canceled", err)
	}
	if af, err := p.OpenThumbnail("a", d); !errors.Is(err, ErrThumbnailPending) {
		if af != nil {
			_ = af.File.Close()
		}
		t.Fatalf("canceled render wrote thumbnail (got %v, %v), want ErrThumbnailPending", af, err)
	}
}

func TestThumbnails_DirectCallerCancelDoesNotPoisonSharedWaiter(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF-1.7")}); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{
		DataDir: dataDir,
		Width:   400,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	started := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()

	p.renderer.Rasterizer = &fakeImageRasterizer{
		onImage: func() {
			close(started)
			<-release
		},
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	errA := make(chan error, 1)
	go func() { errA <- p.GenerateThumbnail(ctxA, "a", d) }()
	<-started

	errB := make(chan error, 1)
	go func() { errB <- p.GenerateThumbnail(context.Background(), "a", d) }()

	// Cancel caller A while caller B is sharing the flight; B must succeed.
	cancelA()
	if err := <-errA; !errors.Is(err, context.Canceled) {
		t.Fatalf("caller A err = %v, want context.Canceled", err)
	}
	unblock()
	if err := <-errB; err != nil {
		t.Fatalf("caller B failed after caller A canceled: %v", err)
	}
}

func TestThumbnails_ZeroByteThumbNotReadyAndInPlaceTruncateHeals(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)

	if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
		t.Fatal(err)
	}
	ePDF, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF-1.7")})
	if err != nil {
		t.Fatal(err)
	}

	p, err := New(Config{
		DataDir: dataDir,
		Width:   400,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	p.renderer.Rasterizer = &fakeImageRasterizer{}

	// Warm the archive index, generate the PDF thumbnail, then truncate the
	// thumbnail to 0 bytes: ArchivePage must report HasThumb=false.
	if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(p.thumbsDir, "a", "*.jpg"))
	if len(matches) != 1 {
		t.Fatalf("expected 1 thumbnail, got %v", matches)
	}
	if err := os.Truncate(matches[0], 0); err != nil {
		t.Fatal(err)
	}
	pg := p.ArchivePage(ArchivePageRequest{Limit: 10})
	if len(pg.Days) != 1 || len(pg.Days[0].Editions) != 1 || pg.Days[0].Editions[0].HasThumb {
		t.Fatalf("truncated 0-byte thumbnail reported ready: %+v", pg.Days)
	}

	// Now truncate the preferred .pdf in place (dir mtime unchanged) while the
	// valid .png sibling exists: ArchivePage must fall back cleanly to PNG.
	if err := os.Truncate(ePDF.Path, 0); err != nil {
		t.Fatal(err)
	}
	pg2 := p.ArchivePage(ArchivePageRequest{Limit: 10})
	if len(pg2.Days) != 1 || len(pg2.Days[0].Editions) != 1 || pg2.Days[0].Editions[0].Media != source.MediaImage {
		t.Fatalf("ArchivePage after in-place PDF truncation = %+v, want fallback to MediaImage", pg2.Days)
	}
}

func TestMasterPNGPath_CaseSensitiveArtifactIdentity(t *testing.T) {
	p := &Engine{cacheDir: "/cache"}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	lower := filepath.Join(dir, "20260630.pdf")
	if err := os.WriteFile(lower, []byte("%PDF-1.7"), 0o600); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(lower)
	if err != nil {
		t.Fatal(err)
	}
	pLower := p.masterPNGPath(archive.Entry{SourceID: "a", Date: d, Path: "/arch/a/20260630.pdf"}, fi, 400)
	pUpper := p.masterPNGPath(archive.Entry{SourceID: "a", Date: d, Path: "/arch/a/20260630.PDF"}, fi, 400)
	if pLower == pUpper {
		t.Errorf("masterPNGPath collapsed .pdf and .PDF to %q", pLower)
	}
}

func TestThumbnails_SameMtimeExtensionSwitchInvalidatesCaches(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)

	ePNG, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 50)})
	if err != nil {
		t.Fatal(err)
	}
	pngInfo, err := os.Stat(ePNG.Path)
	if err != nil {
		t.Fatal(err)
	}

	p, err := New(Config{
		DataDir: dataDir,
		Width:   400,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	fake := &fakeImageRasterizer{}
	p.renderer.Rasterizer = fake

	if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
		t.Fatal(err)
	}
	af1, err := p.OpenThumbnail("a", d)
	if err != nil {
		t.Fatal(err)
	}
	_ = af1.File.Close()

	// Import a preferred same-day PDF stamped with the exact same mtime.
	pdfPath := filepath.Join(arch.Root, "a", "20260630.pdf")
	if err := os.WriteFile(pdfPath, []byte("%PDF-1.7-same-mtime"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pdfPath, pngInfo.ModTime(), pngInfo.ModTime()); err != nil {
		t.Fatal(err)
	}

	// OpenThumbnail must miss the old PNG thumbnail, and GenerateThumbnail must
	// rasterize the PDF and mint a new ETag.
	if stale, err := p.OpenThumbnail("a", d); !errors.Is(err, ErrThumbnailPending) {
		if stale != nil {
			_ = stale.File.Close()
		}
		t.Fatalf("after same-mtime .pdf import, OpenThumbnail = (%v, %v), want ErrThumbnailPending", stale, err)
	}
	if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
		t.Fatal(err)
	}
	if fake.imageCalls.Load() != 1 {
		t.Errorf("PDF rasterize calls = %d, want 1", fake.imageCalls.Load())
	}
	af2, err := p.OpenThumbnail("a", d)
	if err != nil {
		t.Fatal(err)
	}
	_ = af2.File.Close()
	if af2.ETag == af1.ETag {
		t.Errorf("thumbnail ETag stayed %s across same-mtime extension switch", af2.ETag)
	}
}

func TestThumbnails_WorkerRecoversPanicAndBacksOff(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF-corrupt")}); err != nil {
		t.Fatal(err)
	}
	p, err := New(Config{
		DataDir: dataDir,
		Width:   400,
		Sources: []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	p.thumbBackfillDelay = 0

	fake := &fakeImageRasterizer{
		onImage: func() {
			panic("simulated codec crash")
		},
	}
	p.renderer.Rasterizer = fake

	// First backfill pass recovers the panic and records backoff.
	p.runThumbBackfillPass(context.Background())
	if fake.imageCalls.Load() != 1 {
		t.Fatalf("calls after first pass = %d, want 1", fake.imageCalls.Load())
	}
	// Second pass immediately after must skip the backed-off edition.
	p.runThumbBackfillPass(context.Background())
	if fake.imageCalls.Load() != 1 {
		t.Errorf("calls after second pass = %d, want still 1 (backed off)", fake.imageCalls.Load())
	}
}

type noopProvider struct{}

func (noopProvider) Poll(_ context.Context, _ source.Deps, seen map[string]string, _ time.Time) ([]source.Edition, map[string]string, error) {
	return nil, seen, nil
}

func TestThumbnails_PruneSkipsUnreadableOrEmptyArchive(t *testing.T) {
	t.Run("unreadable source directory", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0000 is not enforced for root or on Windows")
		}
		dataDir := t.TempDir()
		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
		if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
			t.Fatal(err)
		}
		if _, err := arch.Put("b", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
			t.Fatal(err)
		}
		p, err := New(Config{
			DataDir: dataDir,
			Width:   128,
			Sources: []Source{
				{ID: "a", DisplayName: "A"},
				{ID: "b", DisplayName: "B"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
			t.Fatal(err)
		}
		// Make archive/a unreadable while archive/b stays valid: pruneThumbs
		// must NOT delete a's thumbnail.
		dirA := filepath.Join(arch.Root, "a")
		if err := os.Chmod(dirA, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(dirA, 0o700) }() //nolint:gosec // G302: restoring temp directory execute bit for cleanup

		removed, err := p.pruneThumbs(d.Add(48 * time.Hour))
		if err != nil {
			t.Fatalf("pruneThumbs(unreadable source): %v", err)
		}
		if removed != 0 {
			t.Errorf("pruneThumbs(unreadable source) removed = %d, want 0", removed)
		}
		matches, _ := filepath.Glob(filepath.Join(p.thumbsDir, "a", "*.jpg"))
		if len(matches) != 1 {
			t.Errorf("thumbnail wiped when source dir unreadable: got %v", matches)
		}
	})

	t.Run("non-executable source directory (EACCES on stat)", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("chmod 0400 is not enforced for root or on Windows")
		}
		dataDir := t.TempDir()
		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
		if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
			t.Fatal(err)
		}
		if _, err := arch.Put("b", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
			t.Fatal(err)
		}
		p, err := New(Config{
			DataDir: dataDir,
			Width:   128,
			Sources: []Source{
				{ID: "a", DisplayName: "A"},
				{ID: "b", DisplayName: "B"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
			t.Fatal(err)
		}
		// Mode 0400 lets ReadDir succeed while os.Stat on child files returns EACCES.
		dirA := filepath.Join(arch.Root, "a")
		if err := os.Chmod(dirA, 0o400); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(dirA, 0o700) }() //nolint:gosec // G302: restoring temp directory execute bit for cleanup

		removed, err := p.pruneThumbs(d.Add(48 * time.Hour))
		if err != nil {
			t.Fatalf("pruneThumbs(mode 0400): %v", err)
		}
		if removed != 0 {
			t.Errorf("pruneThumbs(mode 0400) removed = %d, want 0", removed)
		}
		matches, _ := filepath.Glob(filepath.Join(p.thumbsDir, "a", "*.jpg"))
		if len(matches) != 1 {
			t.Errorf("thumbnail wiped when child stat returned EACCES: got %v", matches)
		}
	})

	t.Run("empty archive root", func(t *testing.T) {
		dataDir := t.TempDir()
		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		d := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
		if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaImage, Data: uniformPNG(t, 40)}); err != nil {
			t.Fatal(err)
		}
		p, err := New(Config{
			DataDir: dataDir,
			Width:   128,
			Sources: []Source{{ID: "a", DisplayName: "A"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		if err := p.GenerateThumbnail(context.Background(), "a", d); err != nil {
			t.Fatal(err)
		}
		// Empty the archive (simulating an unmounted archive volume): pruneThumbs
		// must refuse to wipe all thumbnails.
		if err := os.RemoveAll(filepath.Join(arch.Root, "a")); err != nil {
			t.Fatal(err)
		}
		removed, err := p.pruneThumbs(d.Add(48 * time.Hour))
		if err != nil {
			t.Fatalf("pruneThumbs(empty): %v", err)
		}
		if removed != 0 {
			t.Errorf("pruneThumbs(empty) removed = %d, want 0", removed)
		}
		matches, _ := filepath.Glob(filepath.Join(p.thumbsDir, "a", "*.jpg"))
		if len(matches) != 1 {
			t.Errorf("thumbnail wiped on empty archive: got %v", matches)
		}
	})
}

func TestNew_MigratesLegacyBraPeJdcArchiveDir(t *testing.T) {
	dataDir := t.TempDir()
	legacyDir := filepath.Join(dataDir, "archive", "bra^pe-jdc")
	if err := os.MkdirAll(legacyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyDir, "20260710.pdf"), []byte("%PDF-legacy"), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := New(Config{DataDir: dataDir, Width: 128})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	idx := p.ArchiveIndex()
	if len(idx["bra-pe-jdc"]) != 1 {
		t.Errorf("migrated bra-pe-jdc editions = %v, want 1", idx["bra-pe-jdc"])
	}
	if _, err := os.Stat(legacyDir); !os.IsNotExist(err) {
		t.Errorf("legacy bra^pe-jdc dir still exists: %v", err)
	}
}

func TestClose_StopsActiveBackfillCleanly(t *testing.T) {
	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	for i := 1; i <= 5; i++ {
		d := time.Date(2026, 6, i, 0, 0, 0, 0, time.UTC)
		if _, err := arch.Put("a", source.Edition{Date: d, Media: source.MediaPDF, Data: []byte("%PDF")}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := New(Config{
		DataDir: dataDir,
		Width:   128,
		Sources: []Source{{ID: "a", DisplayName: "A", Provider: noopProvider{}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var finished atomic.Bool
	var once sync.Once
	p.renderer.Rasterizer = &fakeImageRasterizer{
		onImage: func() {
			once.Do(func() { close(started) })
			<-release
			finished.Store(true)
		},
	}
	p.thumbBackfillDelay = 0
	p.StartReconciler(context.Background())
	<-started

	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()

	// Close must not return while the in-flight DoChan rasterizer is still running.
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned (%v) before in-flight thumbnail render finished", err)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	if err := <-closeDone; err != nil {
		t.Fatalf("Close during active backfill: %v", err)
	}
	if !finished.Load() {
		t.Fatal("Close returned before rasterizer goroutine exited")
	}
}
