// Package broadsheet is the public Go API for the broadsheet newspaper renderer.
//
// Most people will just run broadsheet-server or hit its HTTP endpoints. This
// package is for embedding the engine in another Go program — say, a custom
// TRMNL plugin or a Home Assistant integration.
//
// The engine is passive: it serves rendered front pages from a local archive.
// To keep that archive current, start the background reconciler explicitly with
// StartReconciler; embedders that only want to render existing editions can skip
// it.
//
// Basic usage:
//
//	p, err := broadsheet.New(broadsheet.Config{DataDir: "./data"})
//	if err != nil { ... }
//	p.StartReconciler(ctx)         // begin mirroring upstream in the background
//	res, err := p.RenderCurrent(ctx)
//	// res.Image is PNG bytes
package broadsheet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/png"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/kelchm/broadsheet/internal/archive"
	"github.com/kelchm/broadsheet/internal/buildinfo"
	"github.com/kelchm/broadsheet/internal/cache"
	"github.com/kelchm/broadsheet/internal/catalog"
	"github.com/kelchm/broadsheet/internal/crop"
	"github.com/kelchm/broadsheet/internal/imgops"
	"github.com/kelchm/broadsheet/internal/reconcile"
	"github.com/kelchm/broadsheet/internal/registry"
	"github.com/kelchm/broadsheet/internal/render"
	"github.com/kelchm/broadsheet/internal/source"
	"github.com/kelchm/broadsheet/internal/store"
)

// Source describes a newspaper feed. Alias of the internal canonical type.
type Source = source.Source

// CropHints carries per-source hints for the crop detector. Alias of the
// internal canonical type.
type CropHints = source.CropHints

// CropBox is the normalized crop rectangle applied to a page before framing.
// Alias of the internal canonical type; the zero value means "no crop".
type CropBox = crop.Box

// Version reports the broadsheet release version.
func Version() string { return buildinfo.Version }

// ErrNoneAvailable is returned when nothing has been archived yet (cold start).
var ErrNoneAvailable = errors.New("broadsheet: no editions available yet")

// ErrUnknownSource is returned when a source ID isn't configured — a caller
// error (HTTP 404-shaped), distinct from server-side render failures.
var ErrUnknownSource = errors.New("broadsheet: unknown source")

// ErrEditionNotFound is returned for a dated edition that is permanently
// absent (pruned, or never published) — 404-shaped, never retryable.
var ErrEditionNotFound = errors.New("broadsheet: edition not found")

const (
	// ArchiveForever disables archive pruning so archived source PDFs are kept
	// forever. It matches Go's zero value so minimal Config{DataDir: ...}
	// callers never delete archived editions unless a positive ArchiveDays is
	// explicitly configured.
	ArchiveForever = 0

	// MaxRetentionDays is the largest finite retention in days representable as
	// a time.Duration without overflowing int64 (~292 years).
	MaxRetentionDays = int(math.MaxInt64 / (24 * time.Hour))

	// DefaultCacheMaxBytes is the default soft byte budget for the on-disk
	// master render cache (512 MiB).
	DefaultCacheMaxBytes int64 = 512 << 20
)

const (
	defaultWidth     = 1600
	defaultPoll      = 30 * time.Minute
	defaultEventDays = 30
	defaultMarginPct = 3.0

	// renderTimeout bounds a cache-fill render. Renders run detached from the
	// requesting context (see serve), so this is their only deadline.
	renderTimeout = 2 * time.Minute
)

// Cursors tracks each device's position in the rotation. RenderCurrent advances
// a device's cursor on every call — that's "rotate on each load."
//
// The default implementation is in-memory (see Config.Cursors). If devices
// become first-class, configurable entities, provide a persistent implementation
// (e.g. SQLite-backed) and nothing else in the engine changes.
type Cursors interface {
	// Next returns the source index to serve for device now (in [0,n)) and
	// advances the device's position by one. n is the number of sources in the
	// rotation for this call.
	Next(device string, n int) int
}

type memCursors struct {
	mu sync.Mutex
	m  map[string]int
}

func newMemCursors() *memCursors { return &memCursors{m: make(map[string]int)} }

func (c *memCursors) Next(device string, n int) int {
	if n <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	i := c.m[device]
	c.m[device] = i + 1
	return i % n
}

// FitMode controls how the page is placed on a target canvas when both a width
// and height are given. Used by the PNG path for devices that consume a raw,
// exactly-sized image (no browser to do CSS); the HTML display page frames with
// CSS instead.
type FitMode string

const (
	// FitContain scales the page to fit inside the canvas, letterboxed with the
	// background color (a matted look — good for portrait panels).
	FitContain FitMode = "contain"
	// FitCover scales the page to fill the canvas, cropping the overflow.
	FitCover FitMode = "cover"
)

// Config holds runtime configuration for a Engine instance.
type Config struct {
	// DataDir is where the durable archive and broadsheet.db live (and the
	// default parent of CacheDir when CacheDir is empty). Required.
	DataDir string

	// CacheDir optionally overrides where disposable rendered PNGs are stored.
	// Defaults to filepath.Join(DataDir, "cache"). Setting a separate directory
	// lets deployments keep renders off backed-up storage (e.g. an emptyDir or
	// unbacked volume). Must not overlap the archive directory.
	CacheDir string

	// Width is the master render width in pixels (quality ceiling). Default 1600.
	Width int

	// PollInterval is the reconciler cadence. Default 30m.
	PollInterval time.Duration

	// ArchiveDays is how many days of archived editions to retain.
	// 0 (ArchiveForever, the default) disables archive pruning so source PDFs
	// are kept forever. A positive value (1..MaxRetentionDays) opts into
	// finite retention.
	ArchiveDays int

	// CacheMaxBytes is the soft byte budget for disposable master PNGs in
	// CacheDir. 0 uses DefaultCacheMaxBytes (512 MiB). Eviction runs
	// least-recently-used after cache writes and on reconcile cycles.
	CacheMaxBytes int64

	// Sources optionally bypasses the store entirely. When nil (the default),
	// the store is seeded from the embedded catalog and the user's enabled set
	// is loaded from it.
	Sources []Source

	// Cursors optionally overrides the per-device rotation store. Default is
	// in-memory (resets on restart); provide a persistent one to survive it.
	Cursors Cursors

	// DisableCrop turns off the crop stage. Crop is on by default: every served
	// page is trimmed to its content bounds (safe — whitespace/printer's-marks
	// only; see internal/crop.ContentTrim) before framing. Set true to serve the
	// full uncropped master.
	DisableCrop bool

	// Logger; if nil, slog.Default() is used.
	Logger *slog.Logger
}

// RenderOptions are per-call overrides.
//
// Framing (OutputHeight/Fit/MarginPct) is for the PNG path — devices that pull a
// raw, exactly-sized image and can't frame it themselves. The HTML display page
// ignores these and frames with CSS instead.
type RenderOptions struct {
	// OutputWidth / OutputHeight are the target canvas in pixels. If both are
	// set, the page is fit onto that exact canvas (see Fit). If only one is set,
	// the other follows the page's aspect ratio. The page is never upscaled past
	// its master resolution; a larger canvas just gets more background.
	OutputWidth  int
	OutputHeight int

	// Fit applies only when both dimensions are set. Default FitContain.
	Fit FitMode

	// MarginPct is the background border as a percent of the canvas's shorter
	// side. 0 means the default (defaultMarginPct); a negative value means no
	// margin.
	MarginPct float64

	// Sources and Device are the rotation policy for RenderCurrent (ignored by
	// RenderFor). Sources restricts and orders the rotation to a subset of source
	// IDs (empty = all). Device identifies the requester: each device advances
	// its own cursor on every call ("rotate on each load"). Empty is a valid
	// key (the default device); the server fills it from ?device= or client IP.
	Sources []string
	Device  string
}

// Result is what a render call returns.
type Result struct {
	Image     []byte    // rendered PNG bytes
	SourceID  string    // which source produced the image
	FetchedAt time.Time // edition date
	Stale     bool      // true if served as a cross-source fallback
	DaysOld   int       // 0 for today's edition, 1 for yesterday's, etc.
	Width     int       // actual pixel width of Image
	Height    int       // actual pixel height of Image
	ETag      string    // strong validator over (source, edition, artifact mtime, render params), pre-quoted for HTTP
	Crop      CropBox   // the normalized crop applied before framing (zero = none)
}

// Health describes the per-source health of the engine.
type Health struct {
	Sources map[string]SourceHealth
}

// SourceHealth is the per-source health record. LastPollOK proves upstream
// reachability (clean poll, even all-304); LastFetchOK is when an edition
// last stored.
type SourceHealth struct {
	LastPollOK     *time.Time
	LastFetchOK    *time.Time
	LastFetchError *time.Time
	LastError      string
}

// Engine is the engine. Construct one with New. Safe for concurrent use.
type Engine struct {
	cfg        Config
	archive    *archive.Store
	renderer   *render.Renderer
	store      *store.Store
	reconciler *reconcile.Reconciler
	cacheDir   string
	thumbsDir  string
	diskCache  *renderCache
	cursors    Cursors
	now        func() time.Time
	// onMasterOpen is an optional test hook called right after openCachedMaster
	// returns an open file handle, before serve() waits on composeSem.
	onMasterOpen func()

	// The active source set. Mutable at runtime (enable/disable via the API
	// reloads it from the store), so all readers take the lock and treat the
	// returned slice as an immutable snapshot. reloadMu serializes the whole
	// store-mutate-then-reload sequence so concurrent PATCHes can't leave the
	// live set missing a committed change.
	srcMu    sync.RWMutex
	reloadMu sync.Mutex
	sources  []source.Source

	// renderSF collapses concurrent cold-cache renders of the same PNG into a
	// single rasterization — each in-flight render can hold hundreds of MB.
	renderSF singleflight.Group
	// renderSem bounds rasterizations GLOBALLY: singleflight only collapses
	// same-edition requests, and a page fanning out many different cold
	// editions would otherwise run them all at once and OOM small hosts.
	// Renders queue instead.
	renderSem chan struct{}
	// composeSem bounds concurrent master decodes (~20MB of pixels each) —
	// kept tight so composes stacked on a running rasterization fit small hosts.
	composeSem chan struct{}
	// variants memoizes small rendered outputs by content identity (the ETag),
	// so thumbnail-heavy pages stop re-decoding masters on every image.
	variants *variantCache

	// liveMu/liveCount/liveIdle let background thumbnail generation yield
	// renderSem immediately whenever a live display render is queued or active.
	liveMu    sync.Mutex
	liveCount int
	liveIdle  chan struct{}

	// Background thumbnail generation state.
	thumbSF            singleflight.Group
	thumbMu            sync.Mutex
	thumbPending       []thumbKey
	thumbQueued        map[thumbKey]struct{}
	thumbFails         map[thumbFailKey]thumbFailState
	thumbNotify        chan struct{}
	thumbBackfillCh    chan struct{}
	thumbBackfillDelay time.Duration

	// Striped publication locks prevent an older thumbnail render from
	// overwriting or deleting a newer revision's thumbnail without unbounded
	// per-edition mutex retention.
	thumbPubLocks [64]sync.Mutex

	// Background goroutines started by StartReconciler, stopped cleanly on Close.
	bgMu         sync.Mutex
	bgClosed     bool
	bgStopCtx    context.Context
	bgStopCancel context.CancelFunc
	bgCancels    []context.CancelFunc
	bgWg         sync.WaitGroup

	// cropEnabled gates the crop stage; cropper is the auto top/side/bottom
	// detector applied to a decoded master before framing (a stored per-source
	// override in the DB takes precedence — see resolveCrop). Only the top edge
	// is a candidate for smarter detectors later; content-trim owns the rest.
	cropEnabled bool
	cropper     *crop.ContentTrim
}

// New constructs a Engine with the given config.
func New(cfg Config) (*Engine, error) {
	if cfg.DataDir == "" {
		return nil, fmt.Errorf("broadsheet: DataDir is required")
	}
	if cfg.Width == 0 {
		cfg.Width = defaultWidth
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPoll
	}
	archiveRetention, err := resolveArchiveRetention(cfg.ArchiveDays)
	if err != nil {
		return nil, err
	}
	if cfg.CacheMaxBytes < 0 {
		return nil, fmt.Errorf("broadsheet: CacheMaxBytes must be >= 0, got %d", cfg.CacheMaxBytes)
	}
	if cfg.CacheMaxBytes == 0 {
		cfg.CacheMaxBytes = DefaultCacheMaxBytes
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	cursors := cfg.Cursors
	if cursors == nil {
		cursors = newMemCursors()
	}

	archiveDir := filepath.Join(cfg.DataDir, "archive")
	thumbsDir := filepath.Join(cfg.DataDir, "thumbs")
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if cacheDir == "" {
		cacheDir = filepath.Join(cfg.DataDir, "cache")
	}
	cacheDir = filepath.Clean(cacheDir)
	checkAllDirs := func() error {
		if err := checkDisjointDirs("archive", archiveDir, "thumbs", thumbsDir); err != nil {
			return err
		}
		if err := checkDisjointDirs("archive", archiveDir, "cache", cacheDir); err != nil {
			return err
		}
		return checkDisjointDirs("thumbs", thumbsDir, "cache", cacheDir)
	}
	if err := checkAllDirs(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(archiveDir, 0o750); err != nil {
		return nil, fmt.Errorf("broadsheet: create %s: %w", archiveDir, err)
	}
	if err := checkAllDirs(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(thumbsDir, 0o750); err != nil {
		return nil, fmt.Errorf("broadsheet: create %s: %w", thumbsDir, err)
	}
	if err := checkAllDirs(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cacheDir, 0o750); err != nil {
		return nil, fmt.Errorf("broadsheet: create %s: %w", cacheDir, err)
	}
	if err := checkAllDirs(); err != nil {
		return nil, err
	}
	cfg.CacheDir = cacheDir

	// Migrate legacy malformed catalog ID directory (bra^pe-jdc -> bra-pe-jdc)
	// once on startup before indexing, and warn on any other non-hidden
	// directories whose name fails the source ID grammar so pre-existing data
	// isn't silently orphaned.
	migrateLegacyArchiveDirs(archiveDir, cfg.Logger)

	// A pre-rename deployment's database moves over automatically — once,
	// before the store opens it (WAL sidecars included).
	dbPath := filepath.Join(cfg.DataDir, "broadsheet.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "paperboy.db")); err == nil {
			for _, ext := range []string{"", "-wal", "-shm"} {
				old := filepath.Join(cfg.DataDir, "paperboy.db"+ext)
				if _, err := os.Stat(old); err == nil {
					_ = os.Rename(old, dbPath+ext)
				}
			}
			cfg.Logger.Info("renamed legacy paperboy.db to broadsheet.db")
		}
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return nil, fmt.Errorf("broadsheet: open store: %w", err)
	}
	importLegacyState(st, filepath.Join(cfg.DataDir, "state.json"), cfg.Logger)

	// Build the archive before reconciling sources: loadSources stamps archive
	// labels before it prunes, so a paper dropped in this release keeps its
	// history labeled (and the archive stays self-describing).
	arch := &archive.Store{Root: archiveDir}

	srcs := cfg.Sources
	if srcs == nil {
		srcs, err = loadSources(st, arch, cfg.Logger)
		if err != nil {
			_ = st.Close()
			return nil, err
		}
	} else {
		for _, s := range srcs {
			if err := source.ValidateID(s.ID); err != nil {
				_ = st.Close()
				return nil, fmt.Errorf("broadsheet: %w", err)
			}
		}
		// Embedder mode has no store to reconcile, but its archives should still
		// be self-describing — label them from the configured sources. There's no
		// prune here, so a label write failure is non-fatal; just note it.
		names := make(map[string]string, len(srcs))
		for _, s := range srcs {
			names[s.ID] = s.DisplayName
		}
		if err := stampArchiveLabels(arch, names); err != nil && cfg.Logger != nil {
			cfg.Logger.Warn("archive label stamping failed", "err", err)
		}
	}

	idleCh := make(chan struct{})
	close(idleCh)
	bgStopCtx, bgStopCancel := context.WithCancel(context.Background())

	p := &Engine{
		cfg:                cfg,
		sources:            srcs,
		archive:            arch,
		renderer:           render.New(),
		store:              st,
		cacheDir:           cacheDir,
		thumbsDir:          thumbsDir,
		diskCache:          newRenderCache(cacheDir, cfg.CacheMaxBytes),
		cursors:            cursors,
		now:                time.Now,
		renderSem:          make(chan struct{}, 1),
		composeSem:         make(chan struct{}, 2),
		variants:           newVariantCache(512, 256<<10),
		liveIdle:           idleCh,
		thumbQueued:        make(map[thumbKey]struct{}),
		thumbFails:         make(map[thumbFailKey]thumbFailState),
		thumbNotify:        make(chan struct{}, 1),
		thumbBackfillCh:    make(chan struct{}, 1),
		thumbBackfillDelay: defaultThumbBackfillDelay,
		bgStopCtx:          bgStopCtx,
		bgStopCancel:       bgStopCancel,
		cropEnabled:        !cfg.DisableCrop,
		cropper:            crop.NewContentTrim(),
	}
	p.reconciler = &reconcile.Reconciler{
		SourcesFn:        p.getSources, // live view: enable/disable applies next cycle
		Archive:          arch,
		Store:            st,
		Deps:             source.Deps{HTTP: &http.Client{Timeout: 30 * time.Second}, Logger: cfg.Logger},
		ArchiveRetention: archiveRetention,
		EventRetention:   defaultEventDays * 24 * time.Hour,
		PruneCacheFn:     p.pruneCaches,
		OnArchived: func(entry archive.Entry) {
			p.QueueThumbnail(entry.SourceID, entry.Date)
		},
		Interval: cfg.PollInterval,
		Logger:   cfg.Logger,
	}
	return p, nil
}

// pruneCaches cleans stale temp files, trims the render cache to its byte
// budget, prunes orphaned/stale thumbnails, and kicks the background backfill
// worker in case external files were dropped into the archive.
func (p *Engine) pruneCaches(ctx context.Context, now time.Time) (int, error) {
	removed, err := p.pruneDiskCache(ctx, now)
	if thumbRemoved, terr := p.pruneThumbs(now); terr != nil {
		p.cfg.Logger.Warn("thumbnail prune failed", "err", terr)
	} else if thumbRemoved > 0 {
		p.cfg.Logger.Info("pruned stale thumbnails", "count", thumbRemoved)
	}
	p.triggerThumbBackfill()
	return removed, err
}

// pruneDiskCache cleans stale temp files and trims the render cache to its
// byte budget, serialized under renderSem so it never races an in-flight write.
func (p *Engine) pruneDiskCache(ctx context.Context, now time.Time) (int, error) {
	select {
	case p.renderSem <- struct{}{}:
		defer func() { <-p.renderSem }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	return p.diskCache.evict(now)
}

// resolveArchiveRetention validates Config.ArchiveDays: 0 (ArchiveForever)
// disables pruning, positive values up to MaxRetentionDays enable finite
// pruning, and negative or overflowing values return an error.
func resolveArchiveRetention(days int) (time.Duration, error) {
	switch {
	case days == ArchiveForever:
		return 0, nil
	case days < 0:
		return 0, fmt.Errorf("broadsheet: ArchiveDays must be >= 0, got %d", days)
	case days > MaxRetentionDays:
		return 0, fmt.Errorf("broadsheet: ArchiveDays (%d) exceeds maximum of %d days (use ArchiveForever to disable pruning)", days, MaxRetentionDays)
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

// checkDisjointDirs ensures two data directories (archive, thumbs, cache)
// cannot overlap (same directory, parent, or child), even under symlinks or
// case-insensitive aliases.
func checkDisjointDirs(labelA, dirA, labelB, dirB string) error {
	a, err := canonicalPath(dirA)
	if err != nil {
		return fmt.Errorf("broadsheet: resolve %s dir: %w", labelA, err)
	}
	b, err := canonicalPath(dirB)
	if err != nil {
		return fmt.Errorf("broadsheet: resolve %s dir: %w", labelB, err)
	}
	if isSameOrSubpath(a, b) || isSameOrSubpath(b, a) ||
		sameOrAncestorByStat(a, b) || sameOrAncestorByStat(b, a) {
		return fmt.Errorf("broadsheet: %s directory %q must not overlap %s directory %q", labelB, dirB, labelA, dirA)
	}
	return nil
}

// migrateLegacyArchiveDirs renames known historical malformed source ID
// directories (such as bra^pe-jdc -> bra-pe-jdc) once on boot when the target
// does not yet exist, and logs a warning for any other non-hidden directory
// that does not match the source ID grammar.
func migrateLegacyArchiveDirs(archiveDir string, logger *slog.Logger) {
	legacyRenames := map[string]string{
		"bra^pe-jdc": "bra-pe-jdc",
	}
	for oldID, newID := range legacyRenames {
		oldPath := filepath.Join(archiveDir, oldID)
		newPath := filepath.Join(archiveDir, newID)
		if fi, err := os.Stat(oldPath); err == nil && fi.IsDir() {
			if _, dstErr := os.Stat(newPath); os.IsNotExist(dstErr) {
				if err := os.Rename(oldPath, newPath); err != nil {
					logger.Warn("failed to migrate legacy archive directory",
						"from", oldID, "to", newID, "err", err)
				} else {
					logger.Info("migrated legacy archive directory", "from", oldID, "to", newID)
				}
			}
		}
	}
	dirs, err := os.ReadDir(archiveDir)
	if err != nil {
		return
	}
	for _, d := range dirs {
		if !d.IsDir() || strings.HasPrefix(d.Name(), ".") || source.ValidID(d.Name()) {
			continue
		}
		logger.Warn("ignoring archive directory with invalid source id", "dir", d.Name())
	}
}

// sameOrAncestorByStat reports whether base exists on disk and matches target
// or any existing ancestor of target by filesystem identity (os.SameFile).
func sameOrAncestorByStat(base, target string) bool {
	baseInfo, err := os.Stat(base)
	if err != nil {
		return false
	}
	cur := target
	for {
		if curInfo, err := os.Stat(cur); err == nil && os.SameFile(baseInfo, curInfo) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// canonicalPath returns an absolute, symlink-resolved path, tolerating
// not-yet-created leaf directories by resolving the deepest existing ancestor.
func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := abs
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func isSameOrSubpath(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// stampArchiveLabels writes each source's display name into its archive metadata
// so history stays labeled — and the archive stays self-describing and portable —
// after a paper leaves the catalog and its store row is pruned. It only touches
// ids that already have an archive directory (SetName never creates one), and
// SetName rewrites only when the name changed. An id absent from names (a foreign
// paper transplanted into the archive, not in the catalog or store) is skipped,
// so its own label is left untouched; a known id is (re)labeled from names, which
// is the intended refresh. It returns the first write error so the caller can
// avoid a destructive prune when a soon-to-be-dropped paper's name wasn't saved.
func stampArchiveLabels(arch *archive.Store, names map[string]string) error {
	for _, id := range arch.SourceIDs() {
		if name := names[id]; name != "" {
			if err := arch.SetName(id, name); err != nil {
				return fmt.Errorf("broadsheet: stamp archive label %q: %w", id, err)
			}
		}
	}
	return nil
}

// getSources returns the active source set (an immutable snapshot).
func (p *Engine) getSources() []source.Source {
	p.srcMu.RLock()
	defer p.srcMu.RUnlock()
	return p.sources
}

// ReloadSources re-reads the enabled set from the store and swaps it in. A
// no-op for engines constructed with explicit Config.Sources. An empty enabled
// set is legal (the user can disable everything; devices get 4xx/503 until
// something is enabled again).
func (p *Engine) ReloadSources() error {
	if p.cfg.Sources != nil {
		return nil
	}
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	return p.reloadLocked()
}

func (p *Engine) reloadLocked() error {
	srcs, err := loadEnabled(p.store, p.cfg.Logger)
	if err != nil {
		return err
	}
	p.srcMu.Lock()
	p.sources = srcs
	p.srcMu.Unlock()
	return nil
}

// SetSourceEnabled flips a catalog source in or out of the enabled set and
// applies it immediately (rotation next request, polling next cycle).
func (p *Engine) SetSourceEnabled(sourceID string, enabled bool) error {
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()
	if err := p.store.SetSourceEnabled(sourceID, enabled); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
		}
		return fmt.Errorf("broadsheet: set enabled: %w", err)
	}
	if p.cfg.Sources != nil {
		return nil
	}
	return p.reloadLocked()
}

// CatalogEntry is one catalog paper with its enabled state, for browsing.
type CatalogEntry struct {
	ID       string
	Name     string
	Location string
	Enabled  bool
}

// Catalog returns every known paper (the full store catalog) with enabled
// flags, in position order.
func (p *Engine) Catalog() ([]CatalogEntry, error) {
	rows, err := p.store.ListSources(false)
	if err != nil {
		return nil, fmt.Errorf("broadsheet: catalog: %w", err)
	}
	loc := map[string]string{}
	if entries, err := catalog.All(); err == nil {
		for _, e := range entries {
			loc[e.ID] = e.Location
		}
	}
	out := make([]CatalogEntry, 0, len(rows))
	for _, r := range rows {
		out = append(out, CatalogEntry{
			ID: r.ID, Name: r.DisplayName, Location: loc[r.ID], Enabled: r.Enabled,
		})
	}
	return out, nil
}

// ArchiveName returns the display name captured alongside a source's archive
// while it was archiving, or "" if none. It lets the archive browser label a
// paper that has left the catalog — whose live catalog name is gone — with the
// name its history was collected under, instead of a bare id. The archive is
// self-describing: identity travels with the data, not the catalog row.
func (p *Engine) ArchiveName(id string) string {
	return p.archive.Name(id)
}

// ArchiveIndex returns edition dates (oldest first, same-day duplicates
// collapsed) for every source holding at least one archived edition — including
// disabled papers and papers dropped from the catalog entirely, whose collected
// history stays browsable until it ages out on the normal retention. Catalog
// membership governs polling and the catalog UI; the archive is independent data
// with its own age-based lifetime, so a dropped paper's front pages remain here
// (and renderable, via knownSource) rather than vanishing the moment it's removed.
func (p *Engine) ArchiveIndex() map[string][]time.Time {
	idx := p.archive.Index()
	out := make(map[string][]time.Time, len(idx))
	for id, entries := range idx {
		dates := make([]time.Time, len(entries))
		for i, entry := range entries {
			dates[i] = entry.Date
		}
		if len(dates) > 0 {
			out[id] = dates
		}
	}
	return out
}

// ListEditions returns the archived edition dates for a source, oldest first.
// Disabled catalog papers remain addressable — their history outlives the
// toggle. Same-day duplicates (media-type changes on re-post) are collapsed.
func (p *Engine) ListEditions(sourceID string) ([]time.Time, error) {
	if !source.ValidID(sourceID) || !p.knownSource(sourceID) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	entries := p.archive.List(sourceID)
	out := make([]time.Time, 0, len(entries))
	var last time.Time
	for _, e := range entries {
		if !e.Date.Equal(last) {
			out = append(out, e.Date)
			last = e.Date
		}
	}
	return out, nil
}

// RenderEdition renders a specific archived edition of a source.
func (p *Engine) RenderEdition(ctx context.Context, sourceID string, date time.Time, opts ...RenderOptions) (*Result, error) {
	if !source.ValidID(sourceID) || !p.knownSource(sourceID) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	entry, ok := p.archive.Get(sourceID, date)
	if !ok {
		// Permanent, not retryable: the date was pruned or never published.
		return nil, fmt.Errorf("%w: %s has no edition for %s", ErrEditionNotFound, sourceID, date.UTC().Format("20060102"))
	}
	return p.serve(ctx, entry, false, optsOrDefault(opts))
}

// loadSources seeds the store from the embedded catalog, then loads the
// enabled set. Seeding runs every boot and fully reconciles the store to the
// catalog (see store.SeedSources): papers added to the catalog appear, dropped
// papers are pruned, and existing papers' wiring is refreshed — all while the
// user's enabled toggles are preserved. Sources live as rows — provider type +
// JSON config — decoded into typed providers here; a row that fails to decode is
// skipped with a warning rather than taking the whole engine down.
func loadSources(st *store.Store, arch *archive.Store, logger *slog.Logger) ([]source.Source, error) {
	entries, err := catalog.All()
	if err != nil {
		return nil, fmt.Errorf("broadsheet: load catalog: %w", err)
	}

	// Stamp archive labels BEFORE reconciling. Names come from the current store
	// rows (which still hold the name of a paper about to be pruned) overlaid with
	// the catalog (fresh names win for papers that survive). Doing this ahead of
	// SeedSources' prune is what lets a paper dropped in *this* release keep its
	// history labeled; disabled papers, which never re-archive, are covered the
	// same way. The reconciler keeps active papers' labels fresh on each Put.
	names := map[string]string{}
	stored, err := st.ListSources(false)
	if err != nil {
		return nil, fmt.Errorf("broadsheet: list sources for archive labeling: %w", err)
	}
	for _, r := range stored {
		names[r.ID] = r.DisplayName
	}
	for _, e := range entries {
		names[e.ID] = e.Name
	}
	// If a label write fails, a paper about to be dropped this boot might lose the
	// name it needs to keep its archived history readable — so skip the prune this
	// boot rather than delete a row whose name we couldn't preserve. The upsert
	// still runs; the prune retries on the next boot once the write succeeds.
	prune := true
	if err := stampArchiveLabels(arch, names); err != nil {
		if logger != nil {
			logger.Warn("archive label stamping failed; skipping catalog prune this boot", "err", err)
		}
		prune = false
	}

	rows := make([]store.SourceRow, 0, len(entries))
	for i, e := range entries {
		rows = append(rows, store.SourceRow{
			ID: e.ID, DisplayName: e.Name,
			ProviderType: e.Provider, ProviderConfig: e.Config,
			Enabled: e.Default, Position: i,
		})
	}
	if err := st.SeedSources(rows, prune); err != nil {
		return nil, fmt.Errorf("broadsheet: seed sources: %w", err)
	}
	return loadEnabled(st, logger)
}

// loadEnabled reads and decodes the enabled set. Zero enabled rows is a legal,
// user-reachable state (everything toggled off); the error case is enabled
// rows existing but NONE decoding — that's data this build can't understand.
func loadEnabled(st *store.Store, logger *slog.Logger) ([]source.Source, error) {
	stored, err := st.ListSources(true)
	if err != nil {
		return nil, fmt.Errorf("broadsheet: list sources: %w", err)
	}
	out := make([]source.Source, 0, len(stored))
	for _, r := range stored {
		s, err := registry.Build(r.ID, r.DisplayName, r.ProviderType, r.ProviderConfig)
		if err != nil {
			logger.Warn("skipping undecodable source", "id", r.ID, "err", err)
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 && len(stored) > 0 {
		return nil, fmt.Errorf("broadsheet: none of the %d enabled sources decoded (version skew? check the warnings above)", len(stored))
	}
	return out, nil
}

// knownSource reports whether an ID is addressable for reads — in the live set,
// anywhere in the catalog (for store-backed engines), or holding archived
// editions on disk. Editions/refresh endpoints must address disabled papers too
// (the API advertises the full catalog), and archived history outlives catalog
// membership: a paper toggled off — or dropped from the catalog entirely — stays
// readable and renderable until its editions age out on the normal retention.
// Catalog membership and the archive are independent lifetimes.
func (p *Engine) knownSource(id string) bool {
	if !source.ValidID(id) {
		return false
	}
	if source.ByID(p.getSources(), id) != nil {
		return true
	}
	// Archived history keeps a paper addressable even with no catalog row left.
	if _, ok := p.archive.Newest(id); ok {
		return true
	}
	if p.cfg.Sources != nil {
		return false
	}
	rows, err := p.store.ListSources(false)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.ID == id {
			return true
		}
	}
	return false
}

// importLegacyState migrates a pre-SQLite state.json (provider ETags +
// per-source health) into the store, then sets the file aside so the import
// runs exactly once. Best-effort: its contents are re-derivable, so failures
// warn and move on.
func importLegacyState(st *store.Store, path string, logger *slog.Logger) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	legacy, err := cache.Open(path)
	if err != nil {
		logger.Warn("legacy state.json unreadable; skipping import", "err", err)
		return
	}
	snap := legacy.Snapshot()
	for id, vers := range snap.Versions {
		// Never overwrite tokens the store already has: if a previous import's
		// rename failed, the reconciler may have persisted newer ETags since.
		if len(st.Versions(id)) > 0 {
			continue
		}
		if err := st.SetVersions(id, vers); err != nil {
			logger.Warn("import legacy versions failed", "source", id, "err", err)
		}
	}
	for id, rec := range snap.Sources {
		if rec.LastFetchOK != nil {
			_ = st.RecordSuccess(id, *rec.LastFetchOK)
		}
		if rec.LastFetchError != nil {
			_ = st.RecordFailure(id, rec.LastErrorMsg, *rec.LastFetchError)
		}
	}
	// A corrupt legacy file was already set aside as .corrupt by cache.Open, so
	// the source file may be gone — that's fine, not a failed rename.
	if err := os.Rename(path, path+".imported"); err != nil && !os.IsNotExist(err) {
		logger.Warn("could not set aside legacy state.json; it will re-import next boot", "err", err)
		return
	}
	logger.Info("imported legacy state.json into the store",
		"sources", len(snap.Sources), "versions", len(snap.Versions))
}

// Close stops any background loops started by StartReconciler and releases the
// engine's persistent resources (the store's database handle). Call it when done
// with an engine constructed by New; the server does so on shutdown, and
// embedders constructing engines dynamically must too. Render/read calls must
// not race Close.
func (p *Engine) Close() error {
	p.bgMu.Lock()
	p.bgClosed = true
	cancels := p.bgCancels
	p.bgCancels = nil
	stopCancel := p.bgStopCancel
	p.bgMu.Unlock()
	if stopCancel != nil {
		stopCancel()
	}
	for _, cancel := range cancels {
		cancel()
	}
	p.bgWg.Wait()
	return p.store.Close()
}

// StartReconciler launches the background mirror loop and background thumbnail
// generator/backfill worker. Both run until ctx is canceled or Close is called.
func (p *Engine) StartReconciler(ctx context.Context) {
	bgCtx, cancel := context.WithCancel(ctx)
	p.bgMu.Lock()
	if p.bgClosed {
		p.bgMu.Unlock()
		cancel()
		return
	}
	p.bgCancels = append(p.bgCancels, cancel)
	p.bgWg.Add(2)
	p.bgMu.Unlock()

	go func() {
		defer p.bgWg.Done()
		p.reconciler.Run(bgCtx)
	}()
	go func() {
		defer p.bgWg.Done()
		p.runThumbWorker(bgCtx)
	}()
}

// Poll runs a single reconcile pass across all sources synchronously.
func (p *Engine) Poll(ctx context.Context) {
	p.reconciler.ReconcileOnce(ctx)
}

// Refresh polls a single source synchronously and archives any new edition.
func (p *Engine) Refresh(ctx context.Context, sourceID string) error {
	src := source.ByID(p.getSources(), sourceID)
	if src == nil && p.cfg.Sources == nil {
		// Disabled catalog papers are refreshable too (fetch-then-preview
		// without enabling into every display's rotation).
		if rows, err := p.store.ListSources(false); err == nil {
			for _, r := range rows {
				if r.ID != sourceID {
					continue
				}
				if s, err := registry.Build(r.ID, r.DisplayName, r.ProviderType, r.ProviderConfig); err == nil {
					src = &s
				}
				break
			}
		}
	}
	if src == nil {
		return fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	p.reconciler.ReconcileSource(ctx, *src, p.now().UTC())
	return nil
}

// RenderCurrent returns the current paper for the requesting device and advances
// that device's rotation cursor by one — so each load moves to the next paper.
// The device's own refresh cadence sets the pace; there is no server-side rotate
// clock. Falls back to the newest archived edition of any source if the selected
// source has none yet.
func (p *Engine) RenderCurrent(ctx context.Context, opts ...RenderOptions) (*Result, error) {
	o := optsOrDefault(opts)
	srcs := p.getSources()
	if len(o.Sources) > 0 {
		srcs = filterSources(srcs, o.Sources)
	}
	if len(srcs) == 0 {
		return nil, ErrNoSourcesMatch
	}

	src := srcs[p.cursors.Next(o.Device, len(srcs))]
	if entry, ok := p.archive.Newest(src.ID); ok {
		return p.serve(ctx, entry, false, o)
	}
	if entry, ok := p.archive.NewestAny(); ok {
		return p.serve(ctx, entry, true, o)
	}
	return nil, ErrNoneAvailable
}

// RenderFor returns the newest archived edition for a specific source.
func (p *Engine) RenderFor(ctx context.Context, sourceID string, opts ...RenderOptions) (*Result, error) {
	if source.ByID(p.getSources(), sourceID) == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	entry, ok := p.archive.Newest(sourceID)
	if !ok {
		// Retryable, not a caller error: the reconciler simply hasn't filled
		// this source yet.
		return nil, fmt.Errorf("%w: no archived edition for %s", ErrNoneAvailable, sourceID)
	}
	return p.serve(ctx, entry, false, optsOrDefault(opts))
}

func (p *Engine) serve(ctx context.Context, entry archive.Entry, stale bool, opts RenderOptions) (*Result, error) {
	master := WidthMaster(p.cfg)

	srcInfo, err := os.Stat(entry.Path)
	if err != nil {
		return nil, fmt.Errorf("broadsheet: stat archive: %w", err)
	}

	// The cache key carries the archived artifact's exact nanosecond mtime,
	// canonical extension/size identity, and master width: corrections, same-
	// mtime extension switches, and BROADSHEET_WIDTH changes naturally miss
	// without relying on the cache filesystem's timestamp precision.
	pngPath := p.masterPNGPath(entry, srcInfo, master)

	// Resolve the crop plan up front so its identity folds into the ETag. Auto
	// detection is deterministic in the master bytes (the archive identity in
	// the ETag pins them), so a version token suffices; a stored override carries
	// its own updated_at token.
	plan := p.resolveCrop(entry.SourceID)

	daysOld := int(p.now().UTC().Sub(entry.Date).Hours()) / 24
	if daysOld < 0 {
		daysOld = 0
	}

	// Fast path: check the variant cache against the archived artifact's exact
	// identity before touching CacheDir, avoiding opening (or re-rendering an
	// evicted) master PNG on hot hits.
	etag := contentETag(entry, srcInfo, master, opts, plan.token)
	if cached, ok := p.variants.get(etag); ok {
		out := *cached
		out.Stale = stale
		out.DaysOld = daysOld
		return &out, nil
	}

	// Ensure the cached master exists and hold an open file descriptor so
	// reading stays immune to concurrent cache eviction while waiting on
	// composeSem.
	f, err := p.openCachedMaster(ctx, entry, pngPath, master)
	if err != nil {
		return nil, err
	}
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	if p.onMasterOpen != nil {
		p.onMasterOpen()
	}

	// Re-check variants in case a concurrent caller populated it while we
	// waited for the master render.
	if cached, ok := p.variants.get(etag); ok {
		out := *cached
		out.Stale = stale
		out.DaysOld = daysOld
		return &out, nil
	}

	// Bound concurrent master decodes: each holds ~20MB of pixels, and a grid
	// page fans out many at once.
	select {
	case p.composeSem <- struct{}{}:
		defer func() { <-p.composeSem }()
	case <-ctx.Done():
		return nil, fmt.Errorf("broadsheet: %w", ctx.Err())
	}

	data, err := io.ReadAll(f)
	_ = f.Close()
	f = nil
	if err != nil {
		return nil, fmt.Errorf("broadsheet: read render: %w", err)
	}
	page, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("broadsheet: decode render: %w", err)
	}

	// Crop the decoded master before framing. A stored override wins; otherwise
	// the auto detector runs. A full/empty box is a no-op, so the page passes
	// through unchanged when there's nothing to trim.
	var applied crop.Box
	if plan.enabled {
		box := plan.box
		if !plan.fromDB {
			if b, found, derr := p.cropper.Detect(ctx, page, crop.Hints{}); derr == nil && found {
				box = b
			}
		}
		if !box.IsEffectivelyFull() {
			page = box.Apply(page)
			applied = box.Clamp()
		}
	}

	out := compose(page, opts, master)
	var buf bytes.Buffer
	if err := imgops.EncodePNG(&buf, out); err != nil {
		return nil, fmt.Errorf("broadsheet: encode: %w", err)
	}

	res := &Result{
		Image:     buf.Bytes(),
		SourceID:  entry.SourceID,
		FetchedAt: entry.Date,
		Stale:     stale,
		DaysOld:   daysOld,
		Width:     out.Bounds().Dx(),
		Height:    out.Bounds().Dy(),
		ETag:      etag,
		Crop:      applied,
	}
	p.variants.put(etag, res)
	return res, nil
}

// openCachedMaster renders the master PNG into the cache when missing and
// returns an open file handle. Pinning pngPath for the duration of
// openCachedMaster prevents concurrent evictions from removing the file before
// every caller (including singleflight waiters) opens its own fd; holding the
// open fd then keeps the read immune to subsequent eviction.
func (p *Engine) openCachedMaster(ctx context.Context, entry archive.Entry, pngPath string, master int) (*os.File, error) {
	p.diskCache.pin(pngPath)
	defer p.diskCache.unpin(pngPath)

	for attempt := range 2 {
		if !renderCacheExists(pngPath) {
			if _, err, _ := p.renderSF.Do(pngPath, func() (any, error) {
				if renderCacheExists(pngPath) {
					return nil, nil // a concurrent caller already rendered it
				}
				// Render detached from the requesting context: the flight's result
				// is shared by every concurrent waiter (and by the cache), so the
				// winner disconnecting must not cancel the render out from under
				// the rest. renderTimeout bounds both the queue wait and the render.
				rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), renderTimeout)
				defer cancel()
				// Signal a live display render so background thumbnail work
				// yields renderSem immediately.
				p.beginLiveRender()
				defer p.endLiveRender()

				// Queue for the global render slot — see renderSem.
				select {
				case p.renderSem <- struct{}{}:
					defer func() { <-p.renderSem }()
				case <-rctx.Done():
					return nil, fmt.Errorf("render queue: %w", rctx.Err())
				}
				if err := p.renderer.Render(rctx, entry.Path, entry.Media, pngPath, master); err != nil {
					return nil, err
				}
				now := p.now()
				p.diskCache.touch(pngPath, now)
				if _, evictErr := p.diskCache.evict(now); evictErr != nil {
					p.cfg.Logger.Warn("render cache evict failed", "err", evictErr)
				}
				return nil, nil
			}); err != nil {
				return nil, fmt.Errorf("broadsheet: render: %w", err)
			}
		}

		f, err := os.Open(pngPath) //nolint:gosec // G304: internal cache path from a validated source entry, not user input
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && attempt == 0 {
				continue
			}
			return nil, fmt.Errorf("broadsheet: open render: %w", err)
		}
		p.diskCache.touch(pngPath, p.now())
		return f, nil
	}
	return nil, fmt.Errorf("broadsheet: open render: cached master evicted before read")
}

// cropPlan is the crop decision for one serve, resolved before decode so its
// identity can fold into the ETag. When fromDB is set the box is already known
// (a stored override); otherwise the box is left zero and the auto detector
// fills it in after the master is decoded.
type cropPlan struct {
	enabled bool
	fromDB  bool
	box     crop.Box
	token   string
}

// resolveCrop decides how (and whether) to crop a source's pages. A stored
// per-source override takes precedence over the live auto-detector; both fold a
// stable token into the ETag so a re-crop invalidates client and variant caches.
func (p *Engine) resolveCrop(sourceID string) cropPlan {
	if !p.cropEnabled {
		return cropPlan{token: "off"}
	}
	if ov, err := p.store.GetCropOverride(sourceID); err == nil {
		return cropPlan{
			enabled: true,
			fromDB:  true,
			box:     crop.Box{X: ov.X, Y: ov.Y, W: ov.W, H: ov.H}.Clamp(),
			token:   "db:" + ov.UpdatedAt,
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		// A real store error: fall back to auto rather than failing the render.
		p.cfg.Logger.Warn("crop override lookup failed; using auto", "source", sourceID, "err", err)
	}
	return cropPlan{enabled: true, token: "auto:" + crop.AlgoVersion}
}

// variantCache is a small bounded FIFO memo of rendered outputs, keyed by
// ETag (which already encodes edition, render mtime, build, and params, so
// entries can never serve stale content — a change mints a new key). Only
// small outputs are kept: it exists for thumbnails, not full pages.
type variantCache struct {
	mu       sync.Mutex
	entries  map[string]*Result
	order    []string
	capacity int
	maxBytes int
}

func newVariantCache(capacity, maxBytes int) *variantCache {
	return &variantCache{
		entries: make(map[string]*Result, capacity), capacity: capacity, maxBytes: maxBytes,
	}
}

func (c *variantCache) get(key string) (*Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r, ok := c.entries[key]
	return r, ok
}

func (c *variantCache) put(key string, r *Result) {
	if len(r.Image) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; exists {
		return
	}
	for len(c.entries) >= c.capacity {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
	stored := *r // callers get copies with Stale/DaysOld patched; keep a canonical value
	c.entries[key] = &stored
	c.order = append(c.order, key)
}

// contentETag builds a strong validator over everything that determines the
// response bytes: the edition identity (source + date + artifact filename,
// size, and nanosecond mtime — so corrections and same-mtime extension switches
// both invalidate it), the build version (render-code changes must invalidate
// client caches), the master width, the framing parameters, and the crop token
// (a detector-version or override-updated_at string, so a re-crop invalidates
// caches). Pre-quoted for direct use as an HTTP ETag.
func contentETag(entry archive.Entry, srcInfo os.FileInfo, master int, opts RenderOptions, cropToken string) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%d|%d|%s|%d|%d|%d|%s|%g|%s",
		entry.SourceID, entry.Date.UTC().Format("20060102"),
		filepath.Base(entry.Path), srcInfo.Size(), srcInfo.ModTime().UTC().UnixNano(),
		buildinfo.Version,
		master, opts.OutputWidth, opts.OutputHeight, opts.Fit, opts.MarginPct, cropToken)
	return fmt.Sprintf("%q", strconv.FormatUint(h.Sum64(), 16))
}

// filterSources returns the sources whose IDs appear in ids, in the order ids
// lists them (so the caller controls the rotation sequence). Unknown IDs are
// skipped.
func filterSources(all []source.Source, ids []string) []source.Source {
	out := make([]source.Source, 0, len(ids))
	for _, id := range ids {
		if s := source.ByID(all, id); s != nil {
			out = append(out, *s)
		}
	}
	return out
}

// compose frames the page for a device that consumes a raw PNG: it fits the page
// onto the requested canvas (or the page's own aspect if only one dimension is
// given), on a white background with a margin so content never touches the edge.
// The page is never upscaled past its master resolution. The HTML display page
// does this in CSS instead and leaves OutputHeight/Fit/MarginPct unset.
func compose(page image.Image, o RenderOptions, master int) *image.Gray {
	const white = 255
	pageH := page.Bounds().Dy()

	mp := o.MarginPct
	switch {
	case mp == 0:
		mp = defaultMarginPct
	case mp < 0:
		mp = 0
	}
	marginPx := func(basis int) int { return int(math.Round(mp / 100 * float64(basis))) }

	w, h := o.OutputWidth, o.OutputHeight
	switch {
	case w > 0 && h > 0:
		m := marginPx(min(w, h))
		boxW, boxH := max(1, w-2*m), max(1, h-2*m)
		if o.Fit == FitCover {
			pw, ph := page.Bounds().Dx(), page.Bounds().Dy()
			if boxW > pw || boxH > ph {
				// Filling would upscale past the master ("never upscaled" is a
				// documented contract); crop the native-resolution center
				// region instead, leaving background where the page runs out.
				return imgops.PasteCenter(imgops.NewGray(w, h, white),
					imgops.CropCenter(page, min(boxW, pw), min(boxH, ph)))
			}
			return imgops.PasteCenter(imgops.NewGray(w, h, white),
				imgops.Fill(page, boxW, boxH))
		}
		return imgops.PasteCenter(imgops.NewGray(w, h, white),
			imgops.Fit(page, boxW, boxH)) // contain, never upscales
	case w > 0:
		m := marginPx(w)
		content := imgops.Resize(page, min(max(1, w-2*m), master), 0)
		return imgops.PasteCenter(imgops.NewGray(w, content.Bounds().Dy()+2*m, white), content)
	case h > 0:
		m := marginPx(h)
		content := imgops.Resize(page, 0, min(max(1, h-2*m), pageH))
		return imgops.PasteCenter(imgops.NewGray(content.Bounds().Dx()+2*m, h, white), content)
	default:
		m := marginPx(master)
		if m == 0 {
			return imgops.ToGray(page)
		}
		return imgops.PasteCenter(imgops.NewGray(page.Bounds().Dx()+2*m, pageH+2*m, white), page)
	}
}

func optsOrDefault(opts []RenderOptions) RenderOptions {
	if len(opts) > 0 {
		return opts[0]
	}
	return RenderOptions{}
}

// ListSources returns the configured sources.
func (p *Engine) ListSources() []Source {
	srcs := p.getSources()
	out := make([]Source, len(srcs))
	copy(out, srcs)
	return out
}

// Ready reports whether at least one usable edition has been archived.
func (p *Engine) Ready() bool {
	_, ok := p.archive.NewestAny()
	return ok
}

// HealthSnapshot returns the current per-source health.
func (p *Engine) HealthSnapshot() Health {
	snap, err := p.store.HealthSnapshot()
	if err != nil {
		p.cfg.Logger.Warn("health snapshot failed", "err", err)
		return Health{Sources: map[string]SourceHealth{}}
	}
	out := Health{Sources: make(map[string]SourceHealth, len(snap))}
	for id, rec := range snap {
		out.Sources[id] = SourceHealth{
			LastPollOK:     rec.LastPollOK,
			LastFetchOK:    rec.LastFetchOK,
			LastFetchError: rec.LastFetchError,
			LastError:      rec.LastErrorMsg,
		}
	}
	return out
}

// WidthMaster returns the master (cache) width for a Config, applying the
// default if unset.
func WidthMaster(c Config) int {
	if c.Width <= 0 {
		return defaultWidth
	}
	return c.Width
}

// renderCacheExists reports whether a non-empty cached master PNG exists at
// pngPath. Freshness against archive overwrites is encoded directly in pngPath
// via the archived artifact's nanosecond mtime.
func renderCacheExists(pngPath string) bool {
	fi, err := os.Stat(pngPath)
	return err == nil && fi.Size() > 0
}
