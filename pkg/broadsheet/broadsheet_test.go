package broadsheet

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kelchm/broadsheet/internal/archive"
	"github.com/kelchm/broadsheet/internal/catalog"
	"github.com/kelchm/broadsheet/internal/imgops"
	"github.com/kelchm/broadsheet/internal/source"
	"github.com/kelchm/broadsheet/internal/store"
)

func TestMemCursors_AdvancePerDevice(t *testing.T) {
	c := newMemCursors()

	// One device cycles through the sources and wraps.
	got := []int{
		c.Next("a", 3), c.Next("a", 3), c.Next("a", 3), c.Next("a", 3),
	}
	want := []int{0, 1, 2, 0}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("device a sequence = %v, want %v", got, want)
		}
	}

	// A different device has an independent cursor.
	if i := c.Next("b", 3); i != 0 {
		t.Errorf("device b first index = %d, want 0 (independent)", i)
	}

	// n == 0 is guarded.
	if i := c.Next("a", 0); i != 0 {
		t.Errorf("Next with n=0 = %d, want 0", i)
	}
}

func TestCompose_Dimensions(t *testing.T) {
	page := imgops.NewGray(400, 600, 128) // a portrait "page"
	const master = 400

	// Both w and h: output is exactly that canvas, for contain and cover.
	contain := compose(page, RenderOptions{OutputWidth: 300, OutputHeight: 500, Fit: FitContain}, master)
	if contain.Bounds().Dx() != 300 || contain.Bounds().Dy() != 500 {
		t.Errorf("contain w&h = %dx%d, want 300x500", contain.Bounds().Dx(), contain.Bounds().Dy())
	}
	if out := compose(page, RenderOptions{OutputWidth: 500, OutputHeight: 300, Fit: FitCover}, master); out.Bounds().Dx() != 500 || out.Bounds().Dy() != 300 {
		t.Errorf("cover w&h = %dx%d, want 500x300", out.Bounds().Dx(), out.Bounds().Dy())
	}

	// Width only: width matches; height follows the page aspect (no margin here).
	if out := compose(page, RenderOptions{OutputWidth: 200, MarginPct: -1}, master); out.Bounds().Dx() != 200 || out.Bounds().Dy() != 300 {
		t.Errorf("width-only = %dx%d, want 200x300", out.Bounds().Dx(), out.Bounds().Dy())
	}

	// contain (portrait page into a taller canvas) leaves a white margin — the
	// corner is background, not page ink.
	if r, g, b, _ := contain.At(2, 2).RGBA(); r>>8 < 250 || g>>8 < 250 || b>>8 < 250 {
		t.Errorf("expected white margin at corner, got r=%d g=%d b=%d", r>>8, g>>8, b>>8)
	}
}

// borderedPNG returns a white w x h page with a solid black content block in
// [x0,x1)×[y0,y1) — i.e. wide whitespace margins for ContentTrim to remove.
func borderedPNG(t *testing.T, w, h, x0, y0, x1, y1 int) []byte {
	t.Helper()
	img := imgops.NewGray(w, h, 255)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			img.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	var buf bytes.Buffer
	if err := imgops.EncodePNG(&buf, img); err != nil {
		t.Fatalf("encode bordered png: %v", err)
	}
	return buf.Bytes()
}

// TestServe_AppliesCrop drives the full serve path: a page with whitespace
// margins is trimmed when crop is on and served whole when DisableCrop is set,
// with a different ETag either way.
func TestServe_AppliesCrop(t *testing.T) {
	dir := t.TempDir()
	date := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)
	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	// Content block rows 60..240 of a 300-tall page => ~40% is trimmable margin.
	page := borderedPNG(t, 200, 300, 40, 60, 160, 240)
	if _, err := arch.Put("a", source.Edition{Date: date, Media: source.MediaImage, Data: page}); err != nil {
		t.Fatalf("archive.Put: %v", err)
	}
	opts := RenderOptions{MarginPct: -1} // no framing margin: output size == cropped page

	on, err := New(Config{DataDir: dir, Width: 200, Sources: []Source{{ID: "a"}}})
	if err != nil {
		t.Fatalf("New (crop on): %v", err)
	}
	rOn, err := on.RenderFor(context.Background(), "a", opts)
	if err != nil {
		t.Fatalf("RenderFor (crop on): %v", err)
	}
	_ = on.Close()
	if rOn.Crop.IsEffectivelyFull() {
		t.Fatal("expected a crop to be applied, got none")
	}
	if rOn.Height >= 300 {
		t.Fatalf("cropped height = %d, want < 300 (top/bottom margin trimmed)", rOn.Height)
	}

	off, err := New(Config{DataDir: dir, Width: 200, DisableCrop: true, Sources: []Source{{ID: "a"}}})
	if err != nil {
		t.Fatalf("New (crop off): %v", err)
	}
	defer func() { _ = off.Close() }()
	rOff, err := off.RenderFor(context.Background(), "a", opts)
	if err != nil {
		t.Fatalf("RenderFor (crop off): %v", err)
	}
	if !rOff.Crop.IsEffectivelyFull() {
		t.Fatal("crop-disabled engine should apply no crop")
	}
	if rOff.Height <= rOn.Height {
		t.Fatalf("uncropped height %d should exceed cropped height %d", rOff.Height, rOn.Height)
	}
	if rOn.ETag == rOff.ETag {
		t.Fatalf("crop on/off must differ in ETag, both = %s", rOn.ETag)
	}
}

// uniformPNG returns PNG bytes for a small fixture image of the given gray level.
func uniformPNG(t *testing.T, level uint8) []byte {
	t.Helper()
	img := imgops.NewGray(32, 48, level)
	var buf bytes.Buffer
	if err := imgops.EncodePNG(&buf, img); err != nil {
		t.Fatalf("encode fixture png: %v", err)
	}
	return buf.Bytes()
}

// newTestEngine builds an engine over a temp DataDir with one MediaImage
// edition archived for source "a". Providers are nil: these tests never poll.
func newTestEngine(t *testing.T, srcIDs ...string) (*Engine, *archive.Store, time.Time) {
	t.Helper()
	const width = 64
	dir := t.TempDir()
	date := time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC)

	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	if _, err := arch.Put("a", source.Edition{
		Date: date, Media: source.MediaImage, Data: uniformPNG(t, 0), // black
	}); err != nil {
		t.Fatalf("archive.Put: %v", err)
	}

	srcs := make([]Source, 0, len(srcIDs))
	for _, id := range srcIDs {
		srcs = append(srcs, Source{ID: id, DisplayName: id})
	}
	p, err := New(Config{DataDir: dir, Width: width, Sources: srcs})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p, arch, date
}

func TestKnownSource_ArchivedHistoryOutlivesCatalog(t *testing.T) {
	// No configured sources, but "a" has an archived edition — the shape of a
	// paper dropped from the catalog whose archive hasn't yet aged out. Catalog
	// membership and archive retention are independent, so "a" stays addressable
	// (listable + renderable); an id with neither a config row nor an archive is
	// genuinely unknown.
	p, arch, date := newTestEngine(t) // archives "a", configures nothing
	// "a" archived under its real name while it was active — the archive is
	// self-describing, so its identity survives leaving the catalog.
	if err := arch.SetName("a", "The A Paper"); err != nil {
		t.Fatalf("SetName: %v", err)
	}

	if !p.knownSource("a") {
		t.Fatal("archived-but-unconfigured source should stay known")
	}
	eds, err := p.ListEditions("a")
	if err != nil || len(eds) != 1 || !eds[0].Equal(date) {
		t.Fatalf("ListEditions(a) = %v, %v; want the one archived date", eds, err)
	}
	if _, err := p.RenderEdition(context.Background(), "a", date); err != nil {
		t.Fatalf("RenderEdition(a) must render archived history: %v", err)
	}
	// Its history is labeled with the real name, not a bare id — sourced from the
	// archive itself, since no catalog row remains.
	if got := p.ArchiveName("a"); got != "The A Paper" {
		t.Errorf("ArchiveName(a) = %q, want the archived label 'The A Paper'", got)
	}
	if p.knownSource("z") {
		t.Error("an id with no config row and no archive must be unknown")
	}
}

func TestBackfillArchiveLabels_LabelsExistingArchivesAtStartup(t *testing.T) {
	// An existing deploy: a catalog paper ("ny-nyt") already has an archive
	// written before self-describing metadata existed — no label. Booting the
	// store-backed engine must backfill the label from the catalog name, so the
	// paper's history keeps its name if it's later dropped (and disabled papers,
	// which never re-archive, are covered the same way).
	dir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	if _, err := arch.Put("ny-nyt", source.Edition{
		Date:  time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC),
		Media: source.MediaImage, Data: uniformPNG(t, 0),
	}); err != nil {
		t.Fatalf("archive.Put: %v", err)
	}
	if got := arch.Name("ny-nyt"); got != "" {
		t.Fatalf("precondition: archive should be unlabeled, got %q", got)
	}

	p, err := New(Config{DataDir: dir}) // store-backed: seeds the embedded catalog
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := p.ArchiveName("ny-nyt"); got != "The New York Times" {
		t.Errorf("ArchiveName after backfill = %q, want the catalog name", got)
	}
}

func TestLoadSources_LabelsDroppedPaperBeforePruning(t *testing.T) {
	// The ordering guarantee: a paper present in an existing install's store but
	// NOT in the current catalog (dropped in this release), with an unlabeled
	// archive, must have its name stamped onto the archive BEFORE the reconcile
	// prune deletes its row — so its history keeps its real name, not a bare id.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "broadsheet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := st.SeedSources([]store.SourceRow{{
		ID: "gone-paper", DisplayName: "The Gone Gazette",
		ProviderType: "freedomforum", ProviderConfig: json.RawMessage(`{"prefix":"X"}`),
	}}, true); err != nil {
		t.Fatalf("seed pre-existing row: %v", err)
	}
	_ = st.Close()

	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	if _, err := arch.Put("gone-paper", source.Edition{
		Date:  time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC),
		Media: source.MediaImage, Data: uniformPNG(t, 0),
	}); err != nil {
		t.Fatalf("archive.Put: %v", err)
	}

	// New() reconciles the embedded catalog (which has no "gone-paper"), so its
	// row is pruned — but its archive was labeled first.
	p, err := New(Config{DataDir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := p.ArchiveName("gone-paper"); got != "The Gone Gazette" {
		t.Errorf("ArchiveName = %q, want the name preserved before the prune", got)
	}
	if !p.knownSource("gone-paper") {
		t.Error("dropped-but-archived paper should still be addressable via its archive")
	}
}

func TestArchive_PortableDropIn(t *testing.T) {
	// The portability property: a self-describing archive directory transplanted
	// into an install — an id in no catalog and no store — is browsable,
	// renderable, and shows its real name from its own metadata. Startup labeling
	// must NOT clobber the transplanted label with a blank.
	dir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	if _, err := arch.Put("foreign", source.Edition{
		Date:  time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC),
		Media: source.MediaImage, Data: uniformPNG(t, 0),
	}); err != nil {
		t.Fatalf("archive.Put: %v", err)
	}
	if err := arch.SetName("foreign", "Le Journal"); err != nil {
		t.Fatalf("SetName: %v", err)
	}

	p, err := New(Config{DataDir: dir}) // seeds the embedded catalog; "foreign" is not in it
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !p.knownSource("foreign") {
		t.Error("transplanted archive should be addressable")
	}
	if got := p.ArchiveName("foreign"); got != "Le Journal" {
		t.Errorf("ArchiveName = %q, want the transplanted self-describing label", got)
	}
	if _, ok := p.ArchiveIndex()["foreign"]; !ok {
		t.Error("transplanted archive should appear in the archive index")
	}
}

func TestServe_CacheInvalidatesOnArchiveOverwrite(t *testing.T) {
	p, arch, date := newTestEngine(t, "a")

	res, err := p.RenderFor(context.Background(), "a")
	if err != nil {
		t.Fatalf("RenderFor: %v", err)
	}
	if lum := centerLuminance(t, res.Image); lum > 40 {
		t.Fatalf("first render luminance = %d, want dark (black source)", lum)
	}

	// A corrected edition is re-posted: same day, different pixels. Bump the
	// artifact's mtime well past the cached PNG's so freshness is unambiguous.
	if _, err := arch.Put("a", source.Edition{
		Date: date, Media: source.MediaImage, Data: uniformPNG(t, 255), // white
	}); err != nil {
		t.Fatalf("archive.Put overwrite: %v", err)
	}
	entry, _ := arch.Newest("a")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(entry.Path, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	res, err = p.RenderFor(context.Background(), "a")
	if err != nil {
		t.Fatalf("RenderFor after overwrite: %v", err)
	}
	if lum := centerLuminance(t, res.Image); lum < 200 {
		t.Fatalf("post-overwrite luminance = %d, want bright: stale cache served after archive overwrite", lum)
	}
}

func TestServe_CacheKeyIncludesMasterWidth(t *testing.T) {
	p, _, _ := newTestEngine(t, "a")
	if _, err := p.RenderFor(context.Background(), "a"); err != nil {
		t.Fatalf("RenderFor: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(p.cacheDir, "a", "*.w64.png"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("cache glob *.w64.png = %v (err %v), want exactly one width-keyed PNG", matches, err)
	}
}

// centerLuminance decodes PNG bytes and returns the red channel of the center
// pixel (the image is grayscale, so R==G==B).
func centerLuminance(t *testing.T, png []byte) uint32 {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(png))
	if err != nil {
		t.Fatalf("decode result: %v", err)
	}
	b := img.Bounds()
	r, _, _, _ := img.At((b.Min.X+b.Max.X)/2, (b.Min.Y+b.Max.Y)/2).RGBA()
	return r >> 8
}

// fakeRasterizer stands in for MuPDF: it counts invocations, dawdles long
// enough for concurrent callers to pile into the singleflight, records the ctx
// state it ran under, and writes a small valid PNG.
type fakeRasterizer struct {
	mu       sync.Mutex
	calls    int
	delay    time.Duration
	ctxError error
}

func (f *fakeRasterizer) Rasterize(ctx context.Context, _, pngPath string, width int) error {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	f.ctxError = ctx.Err()
	f.mu.Unlock()
	return imgops.SavePNG(imgops.NewGray(width, width, 128), pngPath)
}

// newPDFTestEngine archives one MediaPDF edition for source "a" and swaps in
// the given fake rasterizer.
func newPDFTestEngine(t *testing.T, fake *fakeRasterizer) *Engine {
	t.Helper()
	dir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	if _, err := arch.Put("a", source.Edition{
		Date:  time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC),
		Media: source.MediaPDF, Data: []byte("%PDF-fake"),
	}); err != nil {
		t.Fatalf("archive.Put: %v", err)
	}
	p, err := New(Config{DataDir: dir, Width: 64, Sources: []Source{{ID: "a", DisplayName: "A"}}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p.renderer.Rasterizer = fake
	return p
}

func TestServe_SingleflightCollapsesConcurrentRenders(t *testing.T) {
	fake := &fakeRasterizer{delay: 150 * time.Millisecond}
	p := newPDFTestEngine(t, fake)

	const n = 5
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = p.RenderFor(context.Background(), "a")
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: %v", i, err)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.calls != 1 {
		t.Errorf("rasterizer ran %d times for %d concurrent requests, want 1 (singleflight)", fake.calls, n)
	}
}

func TestServe_RenderDetachedFromCallerContext(t *testing.T) {
	// A canceled caller (client disconnect) must not abort the SHARED
	// cache-fill render — its output serves other waiters and the cache. The
	// caller's own per-request compose may honor the cancellation; what
	// matters is that the render completed detached and is reused.
	fake := &fakeRasterizer{}
	p := newPDFTestEngine(t, fake)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = p.RenderFor(ctx, "a") // canceled caller: response may fail...

	fake.mu.Lock()
	if fake.ctxError != nil {
		t.Errorf("rasterizer saw ctx error %v, want detached (nil)", fake.ctxError)
	}
	calls := fake.calls
	fake.mu.Unlock()
	if calls != 1 {
		t.Fatalf("rasterizer calls = %d, want 1", calls)
	}

	// ...but the detached render was preserved: a live caller succeeds
	// without re-rendering.
	if _, err := p.RenderFor(context.Background(), "a"); err != nil {
		t.Fatalf("RenderFor after canceled caller: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.calls != 1 {
		t.Errorf("rasterizer re-ran (%d calls); the detached render should have been reused", fake.calls)
	}
}

func TestNew_SeedsCatalogAndLoadsDefaults(t *testing.T) {
	dir := t.TempDir()
	p, err := New(Config{DataDir: dir}) // no Config.Sources -> store-backed
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	entries, err := catalog.All()
	if err != nil {
		t.Fatalf("catalog.All: %v", err)
	}
	wantDefaults := 0
	for _, e := range entries {
		if e.Default {
			wantDefaults++
		}
	}

	srcs := p.ListSources()
	if len(srcs) != wantDefaults {
		t.Fatalf("got %d enabled sources, want exactly the %d catalog defaults", len(srcs), wantDefaults)
	}
	ids := map[string]bool{}
	for _, s := range srcs {
		ids[s.ID] = true
		if s.Provider == nil {
			t.Errorf("source %s decoded without a provider", s.ID)
		}
	}
	if !ids["ny-nyt"] {
		t.Error("catalog default ny-nyt missing from enabled set")
	}
	if ids["usat"] {
		t.Error("non-default usat must not be enabled on a fresh install")
	}
	if _, err := os.Stat(filepath.Join(dir, "broadsheet.db")); err != nil {
		t.Errorf("store file not created: %v", err)
	}

	// A second engine over the same DataDir reuses the seeded store.
	p2, err := New(Config{DataDir: dir})
	if err != nil {
		t.Fatalf("New (reopen): %v", err)
	}
	if len(p2.ListSources()) != len(srcs) {
		t.Errorf("reopen changed the enabled set: %d vs %d", len(p2.ListSources()), len(srcs))
	}
}

func TestNew_ImportsLegacyStateJSON(t *testing.T) {
	dir := t.TempDir()
	legacy := `{
	  "sources": {"ny-nyt": {"last_fetch_ok": "2026-06-29T05:00:00Z",
	                          "last_fetch_err": "2026-06-28T05:00:00Z",
	                          "last_error_msg": ""}},
	  "versions": {"ny-nyt": {"url30": "e30"}}
	}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := New(Config{DataDir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if v := p.store.Versions("ny-nyt"); v["url30"] != "e30" {
		t.Errorf("imported versions = %v, want url30=e30", v)
	}
	h := p.HealthSnapshot()
	if h.Sources["ny-nyt"].LastFetchOK == nil {
		t.Error("imported health missing LastFetchOK")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json.imported")); err != nil {
		t.Errorf("legacy file not set aside: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(err) {
		t.Error("legacy state.json should be gone after import")
	}
}

// trackingRasterizer records the maximum number of rasterizations running at
// once — the global bound the archive grid relies on to not OOM small hosts.
type trackingRasterizer struct {
	mu      sync.Mutex
	current int
	max     int
}

func (f *trackingRasterizer) Rasterize(_ context.Context, _, pngPath string, width int) error {
	f.mu.Lock()
	f.current++
	if f.current > f.max {
		f.max = f.current
	}
	f.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	f.mu.Lock()
	f.current--
	f.mu.Unlock()
	return imgops.SavePNG(imgops.NewGray(width, width, 128), pngPath)
}

func TestServe_RasterizationsAreGloballyBounded(t *testing.T) {
	// Many DIFFERENT cold editions at once (the archive-grid shape):
	// singleflight can't collapse them, so the global semaphore must queue
	// them — each concurrent rasterization holds ~150MB+.
	dir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	ids := []string{"a", "b", "c", "d", "e", "f"}
	var srcs []Source
	for _, id := range ids {
		if _, err := arch.Put(id, source.Edition{
			Date:  time.Date(2026, 6, 30, 0, 0, 0, 0, time.UTC),
			Media: source.MediaPDF, Data: []byte("%PDF-fake"),
		}); err != nil {
			t.Fatal(err)
		}
		srcs = append(srcs, Source{ID: id, DisplayName: id})
	}
	p, err := New(Config{DataDir: dir, Width: 64, Sources: srcs})
	if err != nil {
		t.Fatal(err)
	}
	fake := &trackingRasterizer{}
	p.renderer.Rasterizer = fake

	var wg sync.WaitGroup
	errs := make([]error, len(ids))
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = p.RenderFor(context.Background(), id)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("source %s: %v", ids[i], err)
		}
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.max > 1 {
		t.Errorf("max concurrent rasterizations = %d, want 1 (global bound)", fake.max)
	}
}

func TestServe_VariantCacheSkipsMasterDecode(t *testing.T) {
	p, arch, _ := newTestEngine(t, "a")

	first, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 48})
	if err != nil {
		t.Fatalf("first render: %v", err)
	}

	// Corrupt the cached master while preserving its stamped mtime: only a
	// variant-cache hit (same ETag) can serve this request now.
	entry, _ := arch.Newest("a")
	matches, _ := filepath.Glob(filepath.Join(p.cacheDir, "a", "*.png"))
	if len(matches) != 1 {
		t.Fatalf("expected one cached master, got %v", matches)
	}
	fi, err := os.Stat(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(matches[0], []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(matches[0], fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	_ = entry

	second, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 48})
	if err != nil {
		t.Fatalf("second render should hit the variant cache: %v", err)
	}
	if second.ETag != first.ETag {
		t.Errorf("ETag changed across cache hit: %q vs %q", second.ETag, first.ETag)
	}
	// Different params miss the cache and now fail on the corrupted master —
	// proving the hit above really came from the memo, not the file.
	if _, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 52}); err == nil {
		t.Error("differently-sized render should have missed the cache and failed on the corrupt master")
	}
}

func TestVariantCache_BoundedAndSizeCapped(t *testing.T) {
	c := newVariantCache(2, 100)
	big := &Result{Image: make([]byte, 200), ETag: "big"}
	c.put("big", big)
	if _, ok := c.get("big"); ok {
		t.Error("oversized entries must not be cached")
	}
	c.put("a", &Result{Image: []byte("1"), ETag: "a"})
	c.put("b", &Result{Image: []byte("2"), ETag: "b"})
	c.put("c", &Result{Image: []byte("3"), ETag: "c"}) // evicts a
	if _, ok := c.get("a"); ok {
		t.Error("capacity eviction failed")
	}
	if _, ok := c.get("c"); !ok {
		t.Error("newest entry missing")
	}
}

func TestNew_RetentionValidationAndDecoupling(t *testing.T) {
	t.Run("defaults keep archive forever with bounded cache and events", func(t *testing.T) {
		dir := t.TempDir()
		p, err := New(Config{DataDir: dir, Sources: []Source{}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()
		if p.reconciler.ArchiveRetention != 0 {
			t.Errorf("ArchiveRetention = %v, want 0 (keep forever by default)", p.reconciler.ArchiveRetention)
		}
		if p.diskCache.maxBytes != DefaultCacheMaxBytes {
			t.Errorf("CacheMaxBytes = %d, want %d", p.diskCache.maxBytes, DefaultCacheMaxBytes)
		}
		if p.reconciler.EventRetention != 30*24*time.Hour {
			t.Errorf("EventRetention = %v, want 30d", p.reconciler.EventRetention)
		}
	})

	t.Run("infinite archive keeps PDFs while cleaning temp files and bounding events", func(t *testing.T) {
		dataDir := t.TempDir()
		cacheDir := t.TempDir()
		oldDate := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)

		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		if _, err := arch.Put("a", source.Edition{
			Date: oldDate, Media: source.MediaImage, Data: uniformPNG(t, 0),
		}); err != nil {
			t.Fatal(err)
		}

		p, err := New(Config{
			DataDir:  dataDir,
			CacheDir: cacheDir,
			Width:    64,
			Sources:  []Source{{ID: "a", DisplayName: "A"}},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer func() { _ = p.Close() }()

		// Render writes the master PNG into the separate CacheDir (not DataDir/cache).
		if _, err := p.RenderEdition(context.Background(), "a", oldDate); err != nil {
			t.Fatalf("RenderEdition: %v", err)
		}
		cachedMatches, err := filepath.Glob(filepath.Join(cacheDir, "a", "20200115.*.w64.png"))
		if err != nil || len(cachedMatches) != 1 {
			t.Fatalf("expected 1 render in custom CacheDir, got %v (err %v)", cachedMatches, err)
		}
		cachedPNG := cachedMatches[0]
		if _, err := os.Stat(filepath.Join(dataDir, "cache")); !os.IsNotExist(err) {
			t.Errorf("default DataDir/cache should not be created when CacheDir is set")
		}

		// Plant a day-old orphaned temp file in CacheDir, plus old & current fetch_events.
		now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
		orphanTmp := filepath.Join(cacheDir, "a", ".png-orphan.tmp")
		if err := os.WriteFile(orphanTmp, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
		stale := now.Add(-48 * time.Hour)
		if err := os.Chtimes(orphanTmp, stale, stale); err != nil {
			t.Fatal(err)
		}
		if err := p.store.RecordPoll("a", now.AddDate(0, 0, -60)); err != nil {
			t.Fatal(err)
		}
		if err := p.store.RecordPoll("a", now.AddDate(0, 0, -20)); err != nil {
			t.Fatal(err)
		}
		if err := p.store.RecordPoll("a", now); err != nil {
			t.Fatal(err)
		}
		p.reconciler.SourcesFn = func() []source.Source { return nil }
		p.reconciler.Now = func() time.Time { return now }
		p.Poll(context.Background())

		if !arch.Has("a", oldDate) {
			t.Error("archived edition must survive infinite retention")
		}
		// Under byte-budget cache eviction, an old-edition PNG under budget stays warm!
		if _, err := os.Stat(cachedPNG); err != nil {
			t.Errorf("recently rendered historical PNG under byte budget should remain cached: %v", err)
		}
		if _, err := os.Stat(orphanTmp); !os.IsNotExist(err) {
			t.Error("stale orphaned .tmp file in CacheDir should be cleaned on reconcile")
		}
		if n, err := p.store.PruneFetchEvents(30*24*time.Hour, now); err != nil || n != 0 {
			t.Errorf("fetch_events should stay bounded at 30d; remaining prunable = %d, err = %v", n, err)
		}
		if n, err := p.store.PruneFetchEvents(14*24*time.Hour, now); err != nil || n != 1 {
			t.Errorf("20-day-old poll should have survived 30d prune; prunable at 14d = %d, err = %v", n, err)
		}
	})

	t.Run("finite retention opt-in and max bound accepted", func(t *testing.T) {
		p, err := New(Config{
			DataDir:       t.TempDir(),
			ArchiveDays:   MaxRetentionDays,
			CacheMaxBytes: 1 << 20,
			Sources:       []Source{},
		})
		if err != nil {
			t.Fatalf("New(MaxRetentionDays): %v", err)
		}
		defer func() { _ = p.Close() }()
		if p.reconciler.ArchiveRetention <= 0 {
			t.Errorf("ArchiveRetention = %v, want positive", p.reconciler.ArchiveRetention)
		}
		if p.diskCache.maxBytes != 1<<20 {
			t.Errorf("CacheMaxBytes = %d, want 1MiB", p.diskCache.maxBytes)
		}
	})

	t.Run("invalid and overflowing values rejected", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  Config
		}{
			{"archive negative -1", Config{ArchiveDays: -1}},
			{"archive negative -14", Config{ArchiveDays: -14}},
			{"archive overflow", Config{ArchiveDays: MaxRetentionDays + 1}},
			{"cache max bytes negative", Config{CacheMaxBytes: -1}},
		}
		for _, tc := range cases {
			tc.cfg.DataDir = t.TempDir()
			tc.cfg.Sources = []Source{}
			p, err := New(tc.cfg)
			if err == nil {
				_ = p.Close()
				t.Errorf("%s: New succeeded, want error", tc.name)
			}
		}
	})
}

func TestDiskCache_LRUEvictionTempCleanupAndVariantFastPath(t *testing.T) {
	t.Run("evicts least-recently-used PNGs, respects pins, preserves non-PNG", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, "ny-nyt")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)

		write := func(name string, size int, mod time.Time) string {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, mod, mod); err != nil {
				t.Fatal(err)
			}
			return p
		}

		p1 := write("20260601.w1600.png", 100, now.Add(-3*time.Hour))
		p2 := write("20260602.w1600.png", 100, now.Add(-2*time.Hour))
		p3 := write("20260603.w1600.png", 100, now.Add(-1*time.Hour))
		nonPNG := write("20260601.pdf", 500, now.Add(-10*time.Hour))
		freshTmp := write(".png-live.tmp", 100, now.Add(-1*time.Hour))
		staleTmp := write(".png-orphan.tmp", 100, now.Add(-48*time.Hour))

		// Budget holds 2 PNGs (200 bytes). Touch p1 so it is NEWER in LRU than p2;
		// p2 must be evicted instead of p1, even though p1's file mtime is older.
		c := newRenderCache(root, 200)
		c.touch(p1, now.Add(-10*time.Minute))
		c.pin(p3)

		removed, err := c.evict(now)
		if err != nil {
			t.Fatalf("evict: %v", err)
		}
		if removed != 2 { // staleTmp + p2
			t.Errorf("removed = %d, want 2", removed)
		}
		if _, err := os.Stat(p2); !os.IsNotExist(err) {
			t.Error("least-recently-used PNG p2 should have been evicted")
		}
		if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
			t.Error("stale temp file should have been removed")
		}
		for _, keep := range []string{p1, p3, nonPNG, freshTmp} {
			if _, err := os.Stat(keep); err != nil {
				t.Errorf("%s should have survived eviction: %v", filepath.Base(keep), err)
			}
		}

		// Even when a single file exceeds maxBytes, a pinned path is never evicted.
		cTiny := newRenderCache(root, 10)
		cTiny.pin(p3)
		if _, err := cTiny.evict(now); err != nil {
			t.Fatalf("evict pinned: %v", err)
		}
		if _, err := os.Stat(p3); err != nil {
			t.Errorf("pinned path must never be evicted: %v", err)
		}
		if _, err := os.Stat(p1); !os.IsNotExist(err) {
			t.Error("p1 should have been evicted under tiny budget")
		}
		cTiny.unpin(p3)
		if _, err := cTiny.evict(now); err != nil {
			t.Fatalf("evict after unpin: %v", err)
		}
		if _, err := os.Stat(p3); !os.IsNotExist(err) {
			t.Error("p3 should be evicted once unpinned under tiny budget")
		}
	})

	t.Run("enforces byte budget on write and variant cache survives master eviction", func(t *testing.T) {
		dataDir := t.TempDir()
		cacheDir := t.TempDir()
		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		dates := []time.Time{
			time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
			time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC),
		}
		for _, d := range dates {
			if _, err := arch.Put("a", source.Edition{
				Date: d, Media: source.MediaPDF, Data: []byte("%PDF-fake"),
			}); err != nil {
				t.Fatal(err)
			}
		}

		// First measure the exact rendered master size via a tiny engine, then
		// budget for 1 master so rendering a 2nd/3rd immediately evicts older ones.
		p, err := New(Config{
			DataDir:       dataDir,
			CacheDir:      cacheDir,
			Width:         64,
			CacheMaxBytes: 1, // keeps only the currently pinned master during write eviction
			Sources:       []Source{{ID: "a", DisplayName: "A"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()
		fake := &fakeRasterizer{}
		p.renderer.Rasterizer = fake

		// Render day 1 at thumbnail width (populates disk master + variantCache).
		if _, err := p.RenderEdition(context.Background(), "a", dates[0], RenderOptions{OutputWidth: 32}); err != nil {
			t.Fatalf("render day 1: %v", err)
		}
		m1, err := filepath.Glob(filepath.Join(cacheDir, "a", "20260601.*.w64.png"))
		if err != nil || len(m1) != 1 {
			t.Fatalf("day 1 master should exist right after render, got %v (err %v)", m1, err)
		}
		master1 := m1[0]

		// Render day 2: write-time eviction immediately removes day 1's unpinned master PNG.
		if _, err := p.RenderEdition(context.Background(), "a", dates[1], RenderOptions{OutputWidth: 32}); err != nil {
			t.Fatalf("render day 2: %v", err)
		}
		if _, err := os.Stat(master1); !os.IsNotExist(err) {
			t.Error("day 1 master should have been evicted on day 2 write")
		}
		m2, err := filepath.Glob(filepath.Join(cacheDir, "a", "20260602.*.w64.png"))
		if err != nil || len(m2) != 1 {
			t.Fatalf("day 2 pinned master should survive write eviction, got %v (err %v)", m2, err)
		}

		// Re-requesting day 1's thumbnail hits variantCache via PDF stat WITHOUT
		// re-rasterizing day 1's evicted master PNG.
		callsBefore := fake.calls
		if _, err := p.RenderEdition(context.Background(), "a", dates[0], RenderOptions{OutputWidth: 32}); err != nil {
			t.Fatalf("variant cache fast-path for evicted master: %v", err)
		}
		if fake.calls != callsBefore {
			t.Errorf("rasterizer calls = %d -> %d; expected variantCache hit without re-rendering", callsBefore, fake.calls)
		}
	})
}

func TestNew_RejectsOverlappingCacheDir(t *testing.T) {
	dataDir := t.TempDir()
	archiveDir := filepath.Join(dataDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o750); err != nil {
		t.Fatal(err)
	}
	symlinkToArchive := filepath.Join(t.TempDir(), "cache-link")
	if err := os.Symlink(archiveDir, symlinkToArchive); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		dataDir  string
		cacheDir string
	}{
		{"same as archive", dataDir, archiveDir},
		{"parent DataDir", dataDir, dataDir},
		{"inside archive", dataDir, filepath.Join(archiveDir, "renders")},
		{"symlink to archive", dataDir, symlinkToArchive},
	}

	// Fresh install: dangling symlink pointing to the not-yet-created archive
	// directory (and a child path beneath that symlink) must be caught once
	// archiveDir is created, before CacheDir is created or used.
	freshData := t.TempDir()
	freshArchive := filepath.Join(freshData, "archive")
	danglingLink := filepath.Join(t.TempDir(), "dangling-cache")
	if err := os.Symlink(freshArchive, danglingLink); err != nil {
		t.Fatal(err)
	}
	cases = append(cases,
		struct {
			name     string
			dataDir  string
			cacheDir string
		}{"dangling symlink to archive", freshData, danglingLink},
		struct {
			name     string
			dataDir  string
			cacheDir string
		}{"child of dangling symlink to archive", freshData, filepath.Join(danglingLink, "renders")},
	)

	// On case-insensitive filesystems (e.g. macOS APFS), case-only aliases of
	// archive/ or DataDir refer to the same inode and must also be rejected.
	if info1, err1 := os.Stat(archiveDir); err1 == nil {
		if info2, err2 := os.Stat(filepath.Join(dataDir, "ARCHIVE")); err2 == nil && os.SameFile(info1, info2) {
			cases = append(cases,
				struct {
					name     string
					dataDir  string
					cacheDir string
				}{"case-only alias of archive", dataDir, filepath.Join(dataDir, "ARCHIVE")},
				struct {
					name     string
					dataDir  string
					cacheDir string
				}{"child of case-only alias of archive", dataDir, filepath.Join(dataDir, "ARCHIVE", "renders")},
			)
		}
	}

	for _, tc := range cases {
		p, err := New(Config{DataDir: tc.dataDir, CacheDir: tc.cacheDir, Sources: []Source{}})
		if err == nil {
			_ = p.Close()
			t.Errorf("%s (%s): New succeeded, want overlap error", tc.name, tc.cacheDir)
		}
	}
	// Verify the child-of-dangling-symlink case never created a directory inside freshArchive.
	if _, err := os.Stat(filepath.Join(freshArchive, "renders")); !os.IsNotExist(err) {
		t.Errorf("overlapping CacheDir created subdirectory inside archive: stat err = %v", err)
	}
}

// evictOnceRasterizer simulates a concurrent cache eviction removing a freshly
// rendered PNG right before serve() opens it on the first attempt, then leaving
// the file intact on retry.
type evictOnceRasterizer struct {
	mu    sync.Mutex
	calls int
}

func (f *evictOnceRasterizer) Rasterize(_ context.Context, _, pngPath string, width int) error {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	if err := imgops.SavePNG(imgops.NewGray(width, width, 128), pngPath); err != nil {
		return err
	}
	if n == 1 {
		_ = os.Remove(pngPath)
	}
	return nil
}

func TestServe_SurvivesConcurrentCacheEviction(t *testing.T) {
	t.Run("retries once when evicted between render and open", func(t *testing.T) {
		oldDate := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
		dataDir := t.TempDir()
		cacheDir := t.TempDir()
		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		if _, err := arch.Put("a", source.Edition{
			Date: oldDate, Media: source.MediaPDF, Data: []byte("%PDF-old"),
		}); err != nil {
			t.Fatal(err)
		}
		p, err := New(Config{
			DataDir:  dataDir,
			CacheDir: cacheDir,
			Width:    64,
			Sources:  []Source{{ID: "a", DisplayName: "A"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		fake := &evictOnceRasterizer{}
		p.renderer.Rasterizer = fake

		res, err := p.RenderEdition(context.Background(), "a", oldDate)
		if err != nil {
			t.Fatalf("RenderEdition should retry once after cache eviction: %v", err)
		}
		if len(res.Image) == 0 {
			t.Fatal("expected non-empty rendered PNG")
		}
		fake.mu.Lock()
		calls := fake.calls
		fake.mu.Unlock()
		if calls != 2 {
			t.Errorf("rasterizer calls = %d, want 2 (initial render + single retry)", calls)
		}
	})

	t.Run("open descriptor survives cache eviction during compose wait", func(t *testing.T) {
		oldDate := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
		dataDir := t.TempDir()
		cacheDir := t.TempDir()
		arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
		if _, err := arch.Put("a", source.Edition{
			Date: oldDate, Media: source.MediaImage, Data: uniformPNG(t, 0),
		}); err != nil {
			t.Fatal(err)
		}
		// CacheMaxBytes: 1 keeps oldDate's master pinned during openCachedMaster,
		// then a background Poll eviction removes it after unpin while serve()
		// waits on composeSem.
		p, err := New(Config{
			DataDir:       dataDir,
			CacheDir:      cacheDir,
			Width:         64,
			CacheMaxBytes: 1,
			Sources:       []Source{{ID: "a", DisplayName: "A"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		// Saturate composeSem so RenderEdition renders and opens the cached PNG,
		// then blocks before reading it. onMasterOpen fires right after
		// openCachedMaster returns the open fd.
		for range cap(p.composeSem) {
			p.composeSem <- struct{}{}
		}
		opened := make(chan struct{})
		p.onMasterOpen = func() { close(opened) }

		type result struct {
			res *Result
			err error
		}
		done := make(chan result, 1)
		go func() {
			res, err := p.RenderEdition(context.Background(), "a", oldDate)
			done <- result{res, err}
		}()

		select {
		case <-opened:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for serve() to open cached PNG")
		}

		// Background Poll runs pruneDiskCache and evicts the now-unpinned master PNG.
		p.reconciler.SourcesFn = func() []source.Source { return nil }
		p.reconciler.Now = func() time.Time { return time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC) }
		p.Poll(context.Background())

		if left, err := filepath.Glob(filepath.Join(cacheDir, "a", "20200115.*.w64.png")); err != nil || len(left) != 0 {
			t.Fatalf("expected Poll to evict over-budget cached PNG, got %v (err %v)", left, err)
		}

		// Release composeSem: serve() must finish cleanly from its open fd.
		for range cap(p.composeSem) {
			<-p.composeSem
		}

		got := <-done
		if got.err != nil {
			t.Fatalf("RenderEdition failed under concurrent cache eviction: %v", got.err)
		}
		if len(got.res.Image) == 0 {
			t.Fatal("expected non-empty rendered PNG")
		}
		if !arch.Has("a", oldDate) {
			t.Fatal("archived edition must remain intact")
		}
	})
}

func TestServe_ImmediateArchiveOverwriteInvalidatesCaches(t *testing.T) {
	// Replacing an edition immediately (without manual Chtimes) must advance the
	// archived file's mtime so both the variantCache fast-path and disk cache
	// serve the updated bytes rather than stale cached output.
	p, arch, date := newTestEngine(t, "a")

	first, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 32})
	if err != nil {
		t.Fatalf("first RenderFor: %v", err)
	}
	if lum := centerLuminance(t, first.Image); lum > 40 {
		t.Fatalf("first luminance = %d, want dark", lum)
	}

	if _, err := arch.Put("a", source.Edition{
		Date: date, Media: source.MediaImage, Data: uniformPNG(t, 255),
	}); err != nil {
		t.Fatalf("archive.Put overwrite: %v", err)
	}

	second, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 32})
	if err != nil {
		t.Fatalf("second RenderFor: %v", err)
	}
	if lum := centerLuminance(t, second.Image); lum < 200 {
		t.Fatalf("post-overwrite luminance = %d, want bright (stale variant/disk cache served)", lum)
	}
	if second.ETag == first.ETag {
		t.Errorf("ETag stayed %s after immediate overwrite", second.ETag)
	}
}

func TestNew_NormalizesCacheDirWithSymlinkParent(t *testing.T) {
	// If CacheDir contains <symlink>/../cache, New must normalize it once so
	// MkdirAll, serve(), and diskCache.evict() all address the same directory.
	base := t.TempDir()
	srvDir := filepath.Join(base, "srv")
	mntChild := filepath.Join(base, "mnt", "child")
	if err := os.MkdirAll(srvDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mntChild, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(mntChild, filepath.Join(srvDir, "alias")); err != nil {
		t.Fatal(err)
	}

	dataDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	d1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	d2 := time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	for _, d := range []time.Time{d1, d2} {
		if _, err := arch.Put("a", source.Edition{
			Date: d, Media: source.MediaImage, Data: uniformPNG(t, 0),
		}); err != nil {
			t.Fatal(err)
		}
	}

	rawCacheDir := filepath.Join(srvDir, "alias") + string(filepath.Separator) + ".." + string(filepath.Separator) + "cache"
	p, err := New(Config{
		DataDir:       dataDir,
		CacheDir:      rawCacheDir,
		CacheMaxBytes: 1,
		Width:         64,
		Sources:       []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := p.RenderEdition(context.Background(), "a", d1); err != nil {
		t.Fatalf("render d1: %v", err)
	}
	if _, err := p.RenderEdition(context.Background(), "a", d2); err != nil {
		t.Fatalf("render d2: %v", err)
	}
	// Eviction must see the same directory serve() wrote to, so d1 is gone and d2 remains.
	if m1, err := filepath.Glob(filepath.Join(srvDir, "cache", "a", "20260601.*.w64.png")); err != nil || len(m1) != 0 {
		t.Errorf("d1 master in normalized cache dir should have been evicted; got %v (err %v)", m1, err)
	}
	if m2, err := filepath.Glob(filepath.Join(srvDir, "cache", "a", "20260602.*.w64.png")); err != nil || len(m2) != 1 {
		t.Errorf("d2 master should exist in normalized cache dir; got %v (err %v)", m2, err)
	}
}

func TestServe_CoarseCacheFilesystemTimestampDoesNotBreakHitsOrETags(t *testing.T) {
	// Freshness and ETag identity come from the archive mtime encoded in the
	// cache filename, never from the cache PNG's own filesystem mtime. Truncating
	// the cached PNG's mtime (simulating a coarser cache filesystem) must neither
	// cause repeated re-rasterization nor collapse sub-second archive corrections
	// onto the same ETag/variant.
	p, arch, date := newTestEngine(t, "a")
	fake := &fakeRasterizer{}
	p.renderer.Rasterizer = fake

	// Overwrite with a PDF so fakeRasterizer handles rendering.
	if _, err := arch.Put("a", source.Edition{
		Date: date, Media: source.MediaPDF, Data: []byte("%PDF-v1"),
	}); err != nil {
		t.Fatal(err)
	}
	// Remove the initial .png so Get/Newest resolves the .pdf unambiguously.
	_ = os.Remove(filepath.Join(arch.Root, "a", date.Format("20060102")+".png"))

	r1, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 32})
	if err != nil {
		t.Fatalf("first render: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("rasterizer calls = %d, want 1", fake.calls)
	}

	// Simulate a coarse cache filesystem truncating the PNG mtime far behind
	// the archived PDF's nanosecond mtime.
	matches, err := filepath.Glob(filepath.Join(p.cacheDir, "a", "*.w64.png"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 cached master, got %v (err %v)", matches, err)
	}
	coarse := time.Unix(1, 0).UTC()
	if err := os.Chtimes(matches[0], coarse, coarse); err != nil {
		t.Fatal(err)
	}

	// A different output width misses variantCache and hits the disk master:
	// must NOT re-rasterize despite png.ModTime() << src.ModTime().
	if _, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 40}); err != nil {
		t.Fatalf("second render: %v", err)
	}
	if fake.calls != 1 {
		t.Errorf("rasterizer calls = %d, want 1 (coarse cache mtime must not trigger re-render)", fake.calls)
	}

	// Sub-second archive correction: must miss both caches and produce a new ETag.
	if _, err := arch.Put("a", source.Edition{
		Date: date, Media: source.MediaPDF, Data: []byte("%PDF-v2"),
	}); err != nil {
		t.Fatal(err)
	}
	r2, err := p.RenderFor(context.Background(), "a", RenderOptions{OutputWidth: 32})
	if err != nil {
		t.Fatalf("post-correction render: %v", err)
	}
	if fake.calls != 2 {
		t.Errorf("rasterizer calls after correction = %d, want 2", fake.calls)
	}
	if r2.ETag == r1.ETag {
		t.Errorf("ETag stayed %s across sub-second correction", r2.ETag)
	}
}

func TestServe_PinnedMastersSurviveConcurrentEvictionUnderTinyBudget(t *testing.T) {
	// Multiple concurrent renders of different editions (plus singleflight
	// waiters) under CacheMaxBytes: 1 must all open their rendered master
	// cleanly because each caller pins its path until os.Open succeeds.
	dataDir := t.TempDir()
	cacheDir := t.TempDir()
	arch := &archive.Store{Root: filepath.Join(dataDir, "archive")}
	dates := []time.Time{
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 4, 0, 0, 0, 0, time.UTC),
	}
	for _, d := range dates {
		if _, err := arch.Put("a", source.Edition{
			Date: d, Media: source.MediaPDF, Data: []byte("%PDF-fake"),
		}); err != nil {
			t.Fatal(err)
		}
	}
	p, err := New(Config{
		DataDir:       dataDir,
		CacheDir:      cacheDir,
		CacheMaxBytes: 1,
		Width:         64,
		Sources:       []Source{{ID: "a", DisplayName: "A"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	p.renderer.Rasterizer = &fakeRasterizer{delay: 10 * time.Millisecond}

	var wg sync.WaitGroup
	errs := make(chan error, len(dates)*3)
	for _, d := range dates {
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := p.RenderEdition(context.Background(), "a", d)
				if err != nil {
					errs <- err
					return
				}
				if len(res.Image) == 0 {
					errs <- os.ErrInvalid
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent render under tiny budget failed: %v", err)
	}
}
