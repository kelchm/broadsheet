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
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/kelchm/broadsheet/internal/archive"
	"github.com/kelchm/broadsheet/internal/buildinfo"
	"github.com/kelchm/broadsheet/internal/crop"
	"github.com/kelchm/broadsheet/internal/imgops"
	"github.com/kelchm/broadsheet/internal/source"
)

// ErrThumbnailPending is returned when an archived edition exists on disk but
// its background-generated JPEG thumbnail is not yet ready. Callers should
// serve a non-cacheable placeholder rather than blocking on MuPDF.
var ErrThumbnailPending = errors.New("broadsheet: thumbnail not yet generated")

const (
	thumbWidth                = 320
	thumbQuality              = 75
	thumbQueueCap             = 512
	thumbFailMapCap           = 2048
	thumbFailBaseBackoff      = time.Minute
	thumbFailMaxBackoff       = 6 * time.Hour
	defaultThumbBackfillDelay = 50 * time.Millisecond
)

type thumbKey struct {
	sourceID string
	day      string // YYYYMMDD
}

type thumbFailKey struct {
	sourceID    string
	day         string
	mtimeNs     int64
	variantHash string
}

type thumbFailState struct {
	attempts  int
	nextRetry time.Time
}

// beginLiveRender marks an active or queued live display render so background
// thumbnail work yields the global rasterizer slot to displays.
func (p *Engine) beginLiveRender() {
	p.liveMu.Lock()
	p.liveCount++
	if p.liveCount == 1 {
		p.liveIdle = make(chan struct{})
	}
	p.liveMu.Unlock()
}

func (p *Engine) endLiveRender() {
	p.liveMu.Lock()
	p.liveCount--
	if p.liveCount == 0 {
		close(p.liveIdle)
	}
	p.liveMu.Unlock()
}

func (p *Engine) hasLiveRender() bool {
	p.liveMu.Lock()
	busy := p.liveCount > 0
	p.liveMu.Unlock()
	return busy
}

func (p *Engine) waitLiveIdle(ctx context.Context) error {
	for {
		p.liveMu.Lock()
		ch := p.liveIdle
		idle := p.liveCount == 0
		p.liveMu.Unlock()
		if idle {
			return nil
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *Engine) acquireThumbRenderSlot(ctx context.Context, lowPriority bool) error {
	if !lowPriority {
		select {
		case p.renderSem <- struct{}{}:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for {
		if err := p.waitLiveIdle(ctx); err != nil {
			return err
		}
		select {
		case p.renderSem <- struct{}{}:
			// Re-check after acquiring in case a live display render arrived in
			// the same instant; yield the slot immediately if so.
			if p.hasLiveRender() {
				<-p.renderSem
				continue
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// thumbVariantHash folds the canonical archive artifact identity (filename +
// byte size) alongside render width, quality, and crop token so switching
// same-day extensions (e.g. .png -> .pdf) with an identical mtime still misses
// stale thumbnails. Always 16 lowercase hex chars.
func thumbVariantHash(entry archive.Entry, srcInfo os.FileInfo, master int, cropToken string) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "v1|w%d|q%d|m%d|%s|%d|%s",
		thumbWidth, thumbQuality, master,
		filepath.Base(entry.Path), srcInfo.Size(), cropToken)
	return fmt.Sprintf("%016x", h.Sum64())
}

func thumbFileName(date time.Time, srcMtime time.Time, variantHash string) string {
	return fmt.Sprintf("%s.%d.%s.jpg", date.UTC().Format("20060102"), srcMtime.UTC().UnixNano(), variantHash)
}

// parseThumbFileName parses ONLY Broadsheet-owned thumbnail filenames
// (<8-digit YYYYMMDD>.<signed-int64 mtimeNs>.<16-lowercase-hex>.jpg).
// Ordinary archived JPEGs (e.g. 20260630.jpg) and superseded archive revisions
// (e.g. 20260630.12345.jpg) are strictly rejected so thumbnail cleanup can
// never touch non-thumbnail files.
func parseThumbFileName(name string) (day string, mtimeNs int64, variantHash string, ok bool) {
	if !strings.HasSuffix(name, ".jpg") {
		return "", 0, "", false
	}
	stem := strings.TrimSuffix(name, ".jpg")
	dayPart, rest, hasDot := strings.Cut(stem, ".")
	if !hasDot || len(dayPart) != 8 {
		return "", 0, "", false
	}
	for i := 0; i < 8; i++ {
		if dayPart[i] < '0' || dayPart[i] > '9' {
			return "", 0, "", false
		}
	}
	mtimePart, hashPart, hasSecondDot := strings.Cut(rest, ".")
	if !hasSecondDot || len(mtimePart) == 0 || len(hashPart) != 16 {
		return "", 0, "", false
	}
	mtime, err := strconv.ParseInt(mtimePart, 10, 64)
	if err != nil {
		return "", 0, "", false
	}
	for i := 0; i < len(hashPart); i++ {
		c := hashPart[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", 0, "", false
		}
	}
	return dayPart, mtime, hashPart, true
}

func thumbETag(entry archive.Entry, srcInfo os.FileInfo, master int, cropToken string) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "thumb|%s|%s|%s|%d|%d|%s|%d|%d|%d|%s",
		entry.SourceID, entry.Date.UTC().Format("20060102"),
		filepath.Base(entry.Path), srcInfo.Size(), srcInfo.ModTime().UTC().UnixNano(),
		buildinfo.Version, master, thumbWidth, thumbQuality, cropToken)
	return fmt.Sprintf("%q", strconv.FormatUint(h.Sum64(), 16))
}

func artifactIDHash(entry archive.Entry, srcInfo os.FileInfo) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s|%d", filepath.Base(entry.Path), srcInfo.Size())
	return fmt.Sprintf("%016x", h.Sum64())
}

func (p *Engine) masterPNGPath(entry archive.Entry, srcInfo os.FileInfo, master int) string {
	return filepath.Join(p.cacheDir, entry.SourceID,
		fmt.Sprintf("%s.%d.%s.w%d.png",
			entry.Date.UTC().Format("20060102"),
			srcInfo.ModTime().UTC().UnixNano(),
			artifactIDHash(entry, srcInfo),
			master))
}

func (p *Engine) lockThumbPub(sourceID, day string) func() {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s|%s", sourceID, day)
	mu := &p.thumbPubLocks[h.Sum64()%uint64(len(p.thumbPubLocks))]
	mu.Lock()
	return mu.Unlock
}

// QueueThumbnail schedules background thumbnail generation for (sourceID, date)
// without blocking. The bounded queue prioritizes the most recently requested
// editions (evicting the oldest queued item when full) so scrolling stays
// responsive.
func (p *Engine) QueueThumbnail(sourceID string, date time.Time) {
	if !source.ValidID(sourceID) || date.IsZero() {
		return
	}
	k := thumbKey{sourceID: sourceID, day: date.UTC().Format("20060102")}
	p.thumbMu.Lock()
	if _, exists := p.thumbQueued[k]; !exists {
		if len(p.thumbPending) >= thumbQueueCap {
			oldest := p.thumbPending[0]
			p.thumbPending = p.thumbPending[1:]
			delete(p.thumbQueued, oldest)
		}
		p.thumbQueued[k] = struct{}{}
		p.thumbPending = append(p.thumbPending, k)
	}
	p.thumbMu.Unlock()

	select {
	case p.thumbNotify <- struct{}{}:
	default:
	}
}

func (p *Engine) popThumbKey() (thumbKey, bool) {
	p.thumbMu.Lock()
	defer p.thumbMu.Unlock()
	n := len(p.thumbPending)
	if n == 0 {
		return thumbKey{}, false
	}
	// Pop from the tail (LIFO) so the newest archive ingests and whatever the
	// user is actively viewing now are processed before stale scroll requests.
	k := p.thumbPending[n-1]
	p.thumbPending = p.thumbPending[:n-1]
	delete(p.thumbQueued, k)
	return k, true
}

func (p *Engine) triggerThumbBackfill() {
	select {
	case p.thumbBackfillCh <- struct{}{}:
	default:
	}
}

func (p *Engine) thumbInBackoff(fk thumbFailKey, now time.Time) bool {
	p.thumbMu.Lock()
	defer p.thumbMu.Unlock()
	st, ok := p.thumbFails[fk]
	return ok && now.Before(st.nextRetry)
}

func (p *Engine) recordThumbFailure(fk thumbFailKey, now time.Time) time.Duration {
	p.thumbMu.Lock()
	defer p.thumbMu.Unlock()
	if len(p.thumbFails) >= thumbFailMapCap {
		for k, st := range p.thumbFails {
			if !now.Before(st.nextRetry) {
				delete(p.thumbFails, k)
			}
		}
		if len(p.thumbFails) >= thumbFailMapCap {
			clear(p.thumbFails)
		}
	}
	st := p.thumbFails[fk]
	st.attempts++
	shift := min(st.attempts-1, 10)
	backoff := min(thumbFailBaseBackoff<<shift, thumbFailMaxBackoff)
	st.nextRetry = now.Add(backoff)
	p.thumbFails[fk] = st
	return backoff
}

func (p *Engine) clearThumbFailure(fk thumbFailKey) {
	p.thumbMu.Lock()
	delete(p.thumbFails, fk)
	p.thumbMu.Unlock()
}

// GenerateThumbnail synchronously generates and persists the 320px cropped
// grayscale JPEG thumbnail for (sourceID, date) if it does not already exist
// for the archived edition's current artifact and crop settings. If the edition
// is replaced mid-render, it retries once against the new revision so a nil
// return guarantees a usable thumbnail exists on disk for the current revision.
func (p *Engine) GenerateThumbnail(ctx context.Context, sourceID string, date time.Time) error {
	if !source.ValidID(sourceID) || !p.knownSource(sourceID) {
		return fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	for attempt := range 2 {
		status, err := p.ensureThumbnail(ctx, sourceID, date, false)
		if err != nil {
			return err
		}
		if status != thumbSuperseded {
			return nil
		}
		if attempt == 1 {
			return fmt.Errorf("broadsheet: edition %s/%s changed concurrently during thumbnail generation",
				sourceID, date.UTC().Format("20060102"))
		}
	}
	return nil
}

type thumbEnsureStatus int

const (
	thumbExisting thumbEnsureStatus = iota
	thumbCreated
	thumbSuperseded
)

// ensureThumbnail generates the JPEG thumbnail for (sourceID, date) if missing.
func (p *Engine) ensureThumbnail(ctx context.Context, sourceID string, date time.Time, lowPriority bool) (thumbEnsureStatus, error) {
	if err := ctx.Err(); err != nil {
		return thumbExisting, err
	}
	entry, ok := p.archive.Get(sourceID, date)
	if !ok {
		return thumbExisting, fmt.Errorf("%w: %s has no edition for %s", ErrEditionNotFound, sourceID, date.UTC().Format("20060102"))
	}
	srcInfo, err := os.Stat(entry.Path)
	if err != nil {
		return thumbExisting, fmt.Errorf("broadsheet: stat archive: %w", err)
	}
	srcMtime := srcInfo.ModTime().UTC()
	master := WidthMaster(p.cfg)
	plan := p.resolveCrop(sourceID)
	variantHash := thumbVariantHash(entry, srcInfo, master, plan.token)
	dayStr := entry.Date.UTC().Format("20060102")
	dstPath := filepath.Join(p.thumbsDir, sourceID, thumbFileName(entry.Date, srcMtime, variantHash))

	if renderCacheExists(dstPath) {
		return thumbExisting, nil
	}

	fk := thumbFailKey{
		sourceID:    sourceID,
		day:         dayStr,
		mtimeNs:     srcMtime.UnixNano(),
		variantHash: variantHash,
	}
	if lowPriority && p.thumbInBackoff(fk, p.now()) {
		return thumbExisting, nil
	}

	// Track in-flight singleflight work under bgWg so Close() cancels bgStopCtx
	// and waits for every active thumbnail render to finish before closing the
	// store. Keep the shared render decoupled from any single caller's ctx so
	// one caller canceling cannot fail a concurrent waiter.
	p.bgMu.Lock()
	if p.bgClosed {
		p.bgMu.Unlock()
		return thumbExisting, context.Canceled
	}
	p.bgWg.Add(1)
	p.bgMu.Unlock()

	resCh := make(chan singleflight.Result, 1)
	ch := p.thumbSF.DoChan(dstPath, func() (any, error) {
		if renderCacheExists(dstPath) {
			return thumbExisting, nil
		}
		baseCtx := p.bgStopCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		rctx, cancel := context.WithTimeout(baseCtx, renderTimeout)
		defer cancel()
		status, err := p.safeRenderAndWriteThumbnail(rctx, entry, srcInfo, master, plan, dstPath, lowPriority)
		if err != nil {
			if lowPriority && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrEditionNotFound) {
				p.recordThumbFailure(fk, p.now())
			}
			return thumbExisting, err
		}
		if status == thumbCreated {
			p.clearThumbFailure(fk)
		}
		return status, nil
	})
	go func() {
		resCh <- <-ch
		p.bgWg.Done()
	}()

	select {
	case res := <-resCh:
		if res.Err != nil {
			return thumbExisting, res.Err
		}
		status, _ := res.Val.(thumbEnsureStatus)
		return status, nil
	case <-ctx.Done():
		return thumbExisting, ctx.Err()
	}
}

func (p *Engine) safeRenderAndWriteThumbnail(
	ctx context.Context,
	entry archive.Entry,
	srcInfo os.FileInfo,
	master int,
	plan cropPlan,
	dstPath string,
	lowPriority bool,
) (status thumbEnsureStatus, err error) {
	defer func() {
		if r := recover(); r != nil {
			status = thumbExisting
			err = fmt.Errorf("broadsheet: panic generating thumbnail for %s/%s: %v",
				entry.SourceID, entry.Date.UTC().Format("20060102"), r)
			p.cfg.Logger.Error("recovered panic in thumbnail generator",
				"source", entry.SourceID,
				"date", entry.Date.UTC().Format("20060102"),
				"panic", r,
				"stack", string(debug.Stack()))
		}
	}()
	return p.renderAndWriteThumbnail(ctx, entry, srcInfo, master, plan, dstPath, lowPriority)
}

func (p *Engine) renderAndWriteThumbnail(
	ctx context.Context,
	entry archive.Entry,
	srcInfo os.FileInfo,
	master int,
	plan cropPlan,
	dstPath string,
	lowPriority bool,
) (thumbEnsureStatus, error) {
	// If the master PNG is already warm in CacheDir, decode, crop, and downscale
	// while holding composeSem instead of running MuPDF again.
	thumb, ok, err := p.tryThumbFromCachedMaster(ctx, entry, srcInfo, master, plan, lowPriority)
	if err != nil {
		return thumbExisting, err
	}

	if !ok {
		if err := p.acquireThumbRenderSlot(ctx, lowPriority); err != nil {
			return thumbExisting, err
		}
		// Keep renderSem held until the 1600px raster is downscaled to 320px so
		// peak memory stays bounded on small hosts, then release before disk I/O.
		thumb, err = func() (*image.Gray, error) {
			defer func() { <-p.renderSem }()
			if renderCacheExists(dstPath) {
				return nil, nil
			}
			img, rerr := p.renderer.RenderImage(ctx, entry.Path, entry.Media, master)
			if rerr != nil {
				return nil, fmt.Errorf("broadsheet: thumbnail render: %w", rerr)
			}
			return p.cropAndResizeThumb(ctx, img, plan)
		}()
		if err != nil {
			return thumbExisting, err
		}
		if thumb == nil {
			return thumbExisting, nil // created concurrently while waiting
		}
	}

	if err := ctx.Err(); err != nil {
		return thumbExisting, err
	}

	// Serialize publication and sibling cleanup per (source, day) and verify
	// that this render still matches the current canonical archive revision so
	// an older suspended render can never overwrite or delete a newer thumbnail.
	dayStr := entry.Date.UTC().Format("20060102")
	unlock := p.lockThumbPub(entry.SourceID, dayStr)
	defer unlock()

	curEntry, curOK := p.archive.Get(entry.SourceID, entry.Date)
	if !curOK {
		return thumbExisting, fmt.Errorf("%w: %s/%s removed during thumbnail render", ErrEditionNotFound, entry.SourceID, dayStr)
	}
	curInfo, statErr := os.Stat(curEntry.Path)
	if statErr != nil {
		return thumbExisting, fmt.Errorf("broadsheet: stat archive before thumb publish: %w", statErr)
	}
	curPlan := p.resolveCrop(entry.SourceID)
	curHash := thumbVariantHash(curEntry, curInfo, master, curPlan.token)
	curDst := filepath.Join(p.thumbsDir, entry.SourceID, thumbFileName(curEntry.Date, curInfo.ModTime().UTC(), curHash))
	if curDst != dstPath {
		return thumbSuperseded, nil
	}

	if err := writeAtomicJPEG(dstPath, thumb, thumbQuality); err != nil {
		return thumbExisting, fmt.Errorf("broadsheet: write thumbnail: %w", err)
	}
	cleanupSiblingThumbs(filepath.Dir(dstPath), dayStr, filepath.Base(dstPath))
	return thumbCreated, nil
}

func (p *Engine) tryThumbFromCachedMaster(
	ctx context.Context,
	entry archive.Entry,
	srcInfo os.FileInfo,
	master int,
	plan cropPlan,
	lowPriority bool,
) (*image.Gray, bool, error) {
	pngPath := p.masterPNGPath(entry, srcInfo, master)
	p.diskCache.pin(pngPath)
	defer p.diskCache.unpin(pngPath)

	f, err := os.Open(pngPath) //nolint:gosec // G304: internal cache path derived from validated entry
	if err != nil {
		return nil, false, nil
	}
	defer func() { _ = f.Close() }()

	if lowPriority {
		if err := p.waitLiveIdle(ctx); err != nil {
			return nil, false, err
		}
	}
	select {
	case p.composeSem <- struct{}{}:
		defer func() { <-p.composeSem }()
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}

	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false, nil
	}
	page, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false, nil
	}
	thumb, err := p.cropAndResizeThumb(ctx, page, plan)
	if err != nil {
		return nil, false, err
	}
	return thumb, true, nil
}

func (p *Engine) cropAndResizeThumb(ctx context.Context, page image.Image, plan cropPlan) (*image.Gray, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if plan.enabled {
		box := plan.box
		if !plan.fromDB {
			b, found, err := p.cropper.Detect(ctx, page, crop.Hints{})
			if err != nil {
				return nil, fmt.Errorf("broadsheet: thumbnail crop detect: %w", err)
			}
			if found {
				box = b
			}
		}
		if !box.IsEffectivelyFull() {
			page = box.Apply(page)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if page.Bounds().Dx() <= thumbWidth {
		return imgops.ToGray(page), nil
	}
	return imgops.Resize(page, thumbWidth, 0), nil
}

func writeAtomicJPEG(dstPath string, img image.Image, quality int) error {
	dir := filepath.Dir(dstPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".thumb-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if err := imgops.EncodeJPEG(tmp, img, quality); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dstPath)
}

// cleanupSiblingThumbs removes older Broadsheet-owned thumbnails for the same
// (source, day) after a replacement or crop change writes a newer file. Files
// that do not match Broadsheet's strict thumbnail filename grammar are never
// touched.
func cleanupSiblingThumbs(dir, dayPrefix, keepName string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range entries {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if name == keepName {
			continue
		}
		day, _, _, ok := parseThumbFileName(name)
		if ok && day == dayPrefix {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// runThumbWorker generates thumbnails for newly archived or requested editions
// and slowly backfills historical editions newest-first, yielding to live
// display renders.
func (p *Engine) runThumbWorker(ctx context.Context) {
	p.runThumbBackfillPass(ctx)

	for {
		p.drainThumbQueue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-p.thumbNotify:
			p.drainThumbQueue(ctx)
		case <-p.thumbBackfillCh:
			p.runThumbBackfillPass(ctx)
		}
	}
}

func (p *Engine) drainThumbQueue(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		k, ok := p.popThumbKey()
		if !ok {
			return
		}
		day, err := time.Parse("20060102", k.day)
		if err != nil {
			continue
		}
		if _, err := p.ensureThumbnail(ctx, k.sourceID, day.UTC(), true); err != nil &&
			!errors.Is(err, context.Canceled) && !errors.Is(err, ErrEditionNotFound) {
			p.cfg.Logger.Warn("background thumbnail generation failed",
				"source", k.sourceID, "date", k.day, "err", err)
		}
	}
}

func (p *Engine) runThumbBackfillPass(ctx context.Context) {
	idx := p.archive.Index()
	if len(idx) == 0 {
		return
	}

	// Pre-resolve crop plans and existing thumbnail filenames once per source
	// so already-warm archives skip existing editions without per-edition DB
	// lookups or extra directory scans.
	master := WidthMaster(p.cfg)
	plans := make(map[string]cropPlan, len(idx))
	existingBySrc := make(map[string]map[string]struct{}, len(idx))
	for id := range idx {
		plans[id] = p.resolveCrop(id)
		existingBySrc[id] = p.existingThumbFiles(id)
	}

	type item struct {
		entry archive.Entry
	}
	var items []item
	for _, entries := range idx {
		for _, e := range entries {
			items = append(items, item{entry: e})
		}
	}
	// Newest dates first so what operators scroll through first warms earliest.
	sort.Slice(items, func(i, j int) bool {
		if !items[i].entry.Date.Equal(items[j].entry.Date) {
			return items[i].entry.Date.After(items[j].entry.Date)
		}
		return items[i].entry.SourceID < items[j].entry.SourceID
	})

	delay := p.thumbBackfillDelay
	for _, it := range items {
		p.drainThumbQueue(ctx)
		if ctx.Err() != nil {
			return
		}
		e := it.entry
		if srcInfo, err := os.Stat(e.Path); err == nil {
			hash := thumbVariantHash(e, srcInfo, master, plans[e.SourceID].token)
			wantName := thumbFileName(e.Date, srcInfo.ModTime().UTC(), hash)
			if _, ok := existingBySrc[e.SourceID][wantName]; ok {
				continue
			}
		}

		status, err := p.ensureThumbnail(ctx, e.SourceID, e.Date, true)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return
			}
			if !errors.Is(err, ErrEditionNotFound) {
				p.cfg.Logger.Warn("thumbnail backfill failed",
					"source", e.SourceID, "date", e.Date.UTC().Format("20060102"), "err", err)
			}
			// Pace errors as well as successes so a run of corrupt files cannot
			// spin at full CPU without yielding.
			if delay > 0 && !sleepContext(ctx, delay) {
				return
			}
			continue
		}
		if status == thumbCreated && delay > 0 && !sleepContext(ctx, delay) {
			return
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// OpenThumbnail opens the generated 320px grayscale JPEG thumbnail for
// (sourceID, date). Never invokes MuPDF on the HTTP request path: if the
// archived edition exists but its thumbnail has not been generated yet, it
// enqueues background generation and returns ErrThumbnailPending.
func (p *Engine) OpenThumbnail(sourceID string, date time.Time) (*ArchiveFile, error) {
	if !source.ValidID(sourceID) || !p.knownSource(sourceID) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	if date.IsZero() {
		return nil, fmt.Errorf("%w: empty date", ErrEditionNotFound)
	}
	entry, ok := p.archive.Get(sourceID, date)
	if !ok {
		return nil, fmt.Errorf("%w: %s has no edition for %s", ErrEditionNotFound, sourceID, date.UTC().Format("20060102"))
	}
	srcInfo, err := os.Stat(entry.Path)
	if err != nil {
		return nil, fmt.Errorf("broadsheet: stat archive: %w", err)
	}
	srcMtime := srcInfo.ModTime().UTC()
	master := WidthMaster(p.cfg)
	plan := p.resolveCrop(sourceID)
	variantHash := thumbVariantHash(entry, srcInfo, master, plan.token)
	fileName := thumbFileName(entry.Date, srcMtime, variantHash)

	root, err := os.OpenRoot(p.thumbsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			p.QueueThumbnail(sourceID, entry.Date)
			return nil, ErrThumbnailPending
		}
		return nil, fmt.Errorf("broadsheet: open thumbs root: %w", err)
	}
	defer func() { _ = root.Close() }()

	rel := filepath.Join(sourceID, fileName)
	sfi, err := root.Stat(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "escapes from parent") {
			p.QueueThumbnail(sourceID, entry.Date)
			return nil, ErrThumbnailPending
		}
		return nil, fmt.Errorf("broadsheet: stat thumbnail: %w", err)
	}
	if !sfi.Mode().IsRegular() || sfi.Size() == 0 {
		p.QueueThumbnail(sourceID, entry.Date)
		return nil, ErrThumbnailPending
	}

	f, err := root.Open(rel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "escapes from parent") {
			p.QueueThumbnail(sourceID, entry.Date)
			return nil, ErrThumbnailPending
		}
		return nil, fmt.Errorf("broadsheet: open thumbnail: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("broadsheet: stat thumbnail: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		_ = f.Close()
		p.QueueThumbnail(sourceID, entry.Date)
		return nil, ErrThumbnailPending
	}

	return &ArchiveFile{
		File:     f,
		SourceID: sourceID,
		Date:     entry.Date,
		ModTime:  fi.ModTime().UTC(),
		Size:     fi.Size(),
		ETag:     thumbETag(entry, srcInfo, master, plan.token),
	}, nil
}

// OpenLatestThumbnail opens the generated thumbnail for a source's newest
// archived edition without blocking on MuPDF.
func (p *Engine) OpenLatestThumbnail(sourceID string) (*ArchiveFile, error) {
	if !source.ValidID(sourceID) || !p.knownSource(sourceID) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	entry, ok := p.archive.Newest(sourceID)
	if !ok {
		return nil, fmt.Errorf("%w: no archived edition for %s", ErrNoneAvailable, sourceID)
	}
	return p.OpenThumbnail(sourceID, entry.Date)
}

// existingThumbFiles returns the set of usable (non-empty regular) Broadsheet-
// owned thumbnail filenames present in p.thumbsDir/<sourceID>.
func (p *Engine) existingThumbFiles(sourceID string) map[string]struct{} {
	if !source.ValidID(sourceID) {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(p.thumbsDir, sourceID))
	if err != nil {
		return nil
	}
	out := make(map[string]struct{}, len(entries))
	for _, f := range entries {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if _, _, _, ok := parseThumbFileName(name); !ok {
			continue
		}
		fi, err := f.Info()
		if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			continue
		}
		out[name] = struct{}{}
	}
	return out
}

// LatestThumbnailReady reports whether sourceID has a newest archived edition
// with a generated thumbnail ready on disk (returning its date), and enqueues
// background generation when the edition exists but its thumbnail is pending.
func (p *Engine) LatestThumbnailReady(sourceID string) (time.Time, bool) {
	if !source.ValidID(sourceID) {
		return time.Time{}, false
	}
	entry, ok := p.archive.Newest(sourceID)
	if !ok {
		return time.Time{}, false
	}
	srcInfo, err := os.Stat(entry.Path)
	if err != nil {
		return time.Time{}, false
	}
	master := WidthMaster(p.cfg)
	variantHash := thumbVariantHash(entry, srcInfo, master, p.resolveCrop(sourceID).token)
	dstPath := filepath.Join(p.thumbsDir, sourceID, thumbFileName(entry.Date, srcInfo.ModTime().UTC(), variantHash))
	if renderCacheExists(dstPath) {
		return entry.Date, true
	}
	p.QueueThumbnail(sourceID, entry.Date)
	return entry.Date, false
}

// pruneThumbs cleans stale temp files and removes Broadsheet-owned thumbnails
// whose archived edition no longer exists. Any unreadable archive root or
// source directory (or an unexpectedly empty archive) skips orphan deletion so
// transient storage errors never wipe thumbnails; stale crop-version thumbnails
// are replaced in place by cleanupSiblingThumbs once the new thumbnail lands.
func (p *Engine) pruneThumbs(now time.Time) (int, error) {
	if p.thumbsDir == "" {
		return 0, nil
	}
	idx, srcErrs, rootErr := p.archive.IndexChecked()
	if rootErr != nil {
		return 0, fmt.Errorf("broadsheet: archive index for thumb prune: %w", rootErr)
	}

	dirs, err := os.ReadDir(p.thumbsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}

	liveDates := make(map[string]map[string]bool, len(idx))
	for id, entries := range idx {
		ds := make(map[string]bool, len(entries))
		for _, e := range entries {
			ds[e.Date.UTC().Format("20060102")] = true
		}
		liveDates[id] = ds
	}
	// If the archive appears completely empty while thumbnails exist (e.g. an
	// unmounted volume), clean stale temps only and refuse to wipe thumbnails.
	archiveEmpty := len(liveDates) == 0 && len(srcErrs) == 0

	tmpCutoff := now.Add(-24 * time.Hour)
	removed := 0

	for _, d := range dirs {
		if !d.IsDir() || !source.ValidID(d.Name()) {
			continue
		}
		id := d.Name()
		if srcErrs[id] != nil {
			continue // archive source directory unreadable — keep its thumbnails intact
		}
		dir := filepath.Join(p.thumbsDir, id)
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		srcDates := liveDates[id]
		for _, f := range entries {
			if f.IsDir() {
				continue
			}
			name := f.Name()
			full := filepath.Join(dir, name)
			if strings.HasPrefix(name, ".thumb-") && strings.HasSuffix(name, ".tmp") {
				if fi, err := f.Info(); err == nil && fi.ModTime().Before(tmpCutoff) {
					if os.Remove(full) == nil {
						removed++
					}
				}
				continue
			}
			if archiveEmpty {
				continue
			}
			dayStr, _, _, ok := parseThumbFileName(name)
			if !ok {
				continue
			}
			if !srcDates[dayStr] {
				// Coordinate with thumbnail publication and recheck live archive
				// membership so a concurrent refresh + publish after our initial
				// snapshot cannot have its new thumbnail deleted as an orphan.
				day, perr := time.Parse("20060102", dayStr)
				if perr != nil {
					continue
				}
				unlock := p.lockThumbPub(id, dayStr)
				exists, herr := p.archive.HasChecked(id, day.UTC())
				if herr == nil && !exists {
					if os.Remove(full) == nil {
						removed++
					}
				}
				unlock()
			}
		}
		if remaining, err := os.ReadDir(dir); err == nil && len(remaining) == 0 {
			_ = os.Remove(dir)
		}
	}
	return removed, nil
}
