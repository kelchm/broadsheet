// Package archive is broadsheet's durable store of newspaper editions.
//
// It is the source of truth: PDFs (or other artifacts) keyed by source and
// edition date, written atomically, pruned by retention. The rendered PNGs are
// a separate, disposable cache — not the archive. See docs/architecture.md.
package archive

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kelchm/broadsheet/internal/source"
)

const dateLayout = "20060102"

// metaFile is the per-source sidecar that makes the archive self-describing: it
// holds metadata captured while a source was archiving (currently just the
// display name) so a paper's history stays labeled with its real name even after
// it leaves the catalog and its store row is gone. JSON so fields can be added
// without a format change; the leading dot and non-date name keep it out of
// edition listings (list parses <date>.<ext> and skips everything else).
const metaFile = ".meta.json"

// sourceMeta is the archive's self-description for one source. Additive only —
// an older binary ignores unknown fields, a newer one defaults missing ones.
type sourceMeta struct {
	// Name is the source's display name at the time it last archived.
	Name string `json:"name,omitempty"`
}

// Store is an on-disk archive rooted at a directory. Layout:
//
//	<Root>/<sourceID>/<YYYYMMDD>.<ext>
//
// Directory listings are cached in memory by filename (no per-file lstat) and
// invalidated on writes/prunes or when a directory's mtime changes.
type Store struct {
	Root string

	mu sync.Mutex // serializes Put read-preserve-replace and Prune

	idxMu       sync.Mutex
	idxRootSet  bool
	idxRootMT   time.Time
	idxRootScan time.Time
	idxSources  []string
	idxBySource map[string]*sourceDirCache
}

// racyCleanWindow guards directory-mtime cache reuse against coarse filesystem
// timer ticks (e.g. FAT/exFAT/SMB/NFSv3 with 1-2s granularity): if a directory
// was modified within this window of the scan timestamp, the next read re-scans
// instead of trusting mtime equality alone.
const racyCleanWindow = 3 * time.Second

type rawArchiveFile struct {
	name  string
	date  time.Time
	media source.MediaType
	rank  int
}

type sourceDirCache struct {
	dirMT    time.Time
	scanAt   time.Time
	raw      []rawArchiveFile // sorted ascending by (date, rank, name)
	entries  []Entry          // deduplicated canonical entry per date, oldest first
	entryErr error            // first non-ENOENT child stat error seen during scan
	unusable []string         // date-matching filenames excluded as empty/unusable
}

// Entry is one archived edition on disk.
type Entry struct {
	SourceID string
	Date     time.Time // day precision, UTC
	Media    source.MediaType
	Path     string
}

func ext(m source.MediaType) string {
	if m == source.MediaImage {
		return ".png"
	}
	return ".pdf"
}

func mediaFromExt(e string) source.MediaType {
	switch strings.ToLower(e) {
	case ".png", ".jpg", ".jpeg":
		return source.MediaImage
	default:
		return source.MediaPDF
	}
}

// extRank assigns a canonical preference order to recognized archived edition
// extensions so Get, Has, List, Newest, and Index all choose the same edition
// when multiple extensions exist for a date (preferring the original PDF over
// raster images). Returns 0 for unrecognized extensions.
func extRank(e string) int {
	switch strings.ToLower(e) {
	case ".pdf":
		return 4
	case ".png":
		return 3
	case ".jpg":
		return 2
	case ".jpeg":
		return 1
	default:
		return 0
	}
}

// isArchiveExt reports whether e is a recognized archived edition extension.
// Requiring a known extension keeps listing, lookup, and finite pruning from
// treating unrelated date-prefixed files (e.g. 20200101.txt) as editions.
func isArchiveExt(e string) bool {
	return extRank(e) > 0
}

func (s *Store) invalidateSource(sourceID string) {
	s.idxMu.Lock()
	s.idxRootSet = false
	if s.idxBySource != nil {
		delete(s.idxBySource, sourceID)
	}
	s.idxMu.Unlock()
}

func (s *Store) invalidateAll() {
	s.idxMu.Lock()
	s.idxRootSet = false
	s.idxSources = nil
	s.idxBySource = nil
	s.idxMu.Unlock()
}

func dirCacheFresh(curMT, cachedMT, scanAt time.Time) bool {
	return curMT.Equal(cachedMT) && scanAt.Sub(cachedMT) > racyCleanWindow
}

// cachedSourceIDsChecked returns sorted valid source directory names under
// s.Root, returning any non-ENOENT filesystem error so callers (such as
// thumbnail pruning) can distinguish a missing root from a transient I/O error.
func (s *Store) cachedSourceIDsChecked() ([]string, error) {
	fi, err := os.Stat(s.Root)
	if err != nil {
		if os.IsNotExist(err) {
			s.invalidateAll()
			return nil, nil
		}
		return nil, err
	}
	rootMT := fi.ModTime()

	s.idxMu.Lock()
	if s.idxRootSet && dirCacheFresh(rootMT, s.idxRootMT, s.idxRootScan) {
		out := make([]string, len(s.idxSources))
		copy(out, s.idxSources)
		s.idxMu.Unlock()
		return out, nil
	}
	s.idxMu.Unlock()

	scanAt := time.Now()
	dirs, err := os.ReadDir(s.Root)
	if err != nil {
		if os.IsNotExist(err) {
			s.invalidateAll()
			return nil, nil
		}
		return nil, err
	}
	var ids []string
	present := make(map[string]struct{}, len(dirs))
	for _, d := range dirs {
		if !d.IsDir() || !source.ValidID(d.Name()) {
			continue
		}
		ids = append(ids, d.Name())
		present[d.Name()] = struct{}{}
	}
	sort.Strings(ids)

	s.idxMu.Lock()
	s.idxRootSet = true
	s.idxRootMT = rootMT
	s.idxRootScan = scanAt
	s.idxSources = ids
	// Drop cached entries for removed source directories.
	for id := range s.idxBySource {
		if _, ok := present[id]; !ok {
			delete(s.idxBySource, id)
		}
	}
	out := make([]string, len(ids))
	copy(out, ids)
	s.idxMu.Unlock()
	return out, nil
}

func (s *Store) cachedSourceIDs() []string {
	ids, _ := s.cachedSourceIDsChecked()
	return ids
}

func (s *Store) cachedSourceDirChecked(sourceID string) (*sourceDirCache, error) {
	if !source.ValidID(sourceID) {
		return nil, nil
	}
	dir := filepath.Join(s.Root, sourceID)
	fi, err := os.Stat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			s.idxMu.Lock()
			if s.idxBySource != nil {
				delete(s.idxBySource, sourceID)
			}
			s.idxMu.Unlock()
			return nil, nil
		}
		return nil, err
	}
	if !fi.IsDir() {
		return nil, nil
	}
	dirMT := fi.ModTime()

	s.idxMu.Lock()
	c := s.idxBySource[sourceID]
	fresh := c != nil && dirCacheFresh(dirMT, c.dirMT, c.scanAt)
	var cachedUnusable []string
	if fresh && len(c.unusable) > 0 {
		cachedUnusable = c.unusable
	}
	s.idxMu.Unlock()
	if fresh {
		// In-place writes to a previously excluded (empty) file don't update
		// dirMT; re-check only the excluded names (empty in healthy archives).
		recheck := false
		for _, name := range cachedUnusable {
			if sfi, serr := os.Stat(filepath.Join(dir, name)); serr == nil && sfi.Mode().IsRegular() && sfi.Size() > 0 {
				recheck = true
				break
			}
		}
		if !recheck {
			return c, nil
		}
	}

	scanAt := time.Now()
	files, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var raw []rawArchiveFile
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		e := filepath.Ext(name)
		rank := extRank(e)
		if rank == 0 {
			continue
		}
		stem := strings.TrimSuffix(name, e)
		if len(stem) != len(dateLayout) {
			continue
		}
		day, err := time.Parse(dateLayout, stem)
		if err != nil {
			continue
		}
		raw = append(raw, rawArchiveFile{
			name:  name,
			date:  day.UTC(),
			media: mediaFromExt(e),
			rank:  rank,
		})
	}
	// Order by (date ASC, rank ASC, name ASC) so the highest-priority edition
	// for each date (.pdf over .png/.jpg/.jpeg, lowercase over uppercase) is
	// always the last entry for that date.
	sort.Slice(raw, func(i, j int) bool {
		if !raw[i].date.Equal(raw[j].date) {
			return raw[i].date.Before(raw[j].date)
		}
		if raw[i].rank != raw[j].rank {
			return raw[i].rank < raw[j].rank
		}
		return raw[i].name < raw[j].name
	})

	// Build deduplicated canonical entries per date, selecting the highest-rank
	// usable (non-empty regular) file on each date so Index agrees with Get,
	// List, and Newest even when zero-byte files, dangling symlinks, or non-
	// regular files exist alongside valid editions. Record any non-ENOENT child
	// stat error (e.g. ELOOP or EACCES) in c.entryErr without discarding the
	// directory's raw listing, so targeted Get/Newest lookups for healthy dates
	// keep working while conservative callers like IndexChecked/pruneThumbs see
	// the error.
	entries := make([]Entry, 0, len(raw))
	var (
		entryErr error
		unusable []string
	)
	for i := 0; i < len(raw); {
		j := i + 1
		for j < len(raw) && raw[j].date.Equal(raw[i].date) {
			j++
		}
		for k := j - 1; k >= i; k-- {
			rf := raw[k]
			p := filepath.Join(dir, rf.name)
			sfi, err := os.Stat(p)
			if err != nil {
				if !os.IsNotExist(err) && entryErr == nil {
					entryErr = err
				}
				unusable = append(unusable, rf.name)
				continue
			}
			if sfi.Mode().IsRegular() && sfi.Size() > 0 {
				entries = append(entries, Entry{
					SourceID: sourceID,
					Date:     rf.date,
					Media:    rf.media,
					Path:     p,
				})
				break
			}
			unusable = append(unusable, rf.name)
		}
		i = j
	}

	c = &sourceDirCache{
		dirMT:    dirMT,
		scanAt:   scanAt,
		raw:      raw,
		entries:  entries,
		entryErr: entryErr,
		unusable: unusable,
	}
	s.idxMu.Lock()
	if s.idxBySource == nil {
		s.idxBySource = make(map[string]*sourceDirCache)
	}
	s.idxBySource[sourceID] = c
	s.idxMu.Unlock()
	return c, nil
}

func (s *Store) cachedSourceDir(sourceID string) *sourceDirCache {
	c, _ := s.cachedSourceDirChecked(sourceID)
	return c
}

// Put writes an edition to the archive atomically and returns its entry. When
// an edition already exists on that day with different bytes (e.g. a corrected
// re-post or shifted Last-Modified), the previous file is preserved alongside
// as <YYYYMMDD>.<mtime>.<ext> before the canonical path is replaced so no
// archived PDF bytes are silently lost. Identical re-writes re-verify directory
// durability without creating a duplicate revision.
func (s *Store) Put(sourceID string, ed source.Edition) (Entry, error) {
	if err := source.ValidateID(sourceID); err != nil {
		return Entry{}, fmt.Errorf("archive: %w", err)
	}
	if ed.Date.IsZero() {
		return Entry{}, fmt.Errorf("archive: edition for %s has zero date", sourceID)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	unlock, err := s.lockArchive()
	if err != nil {
		return Entry{}, err
	}
	defer unlock()

	dir := filepath.Join(s.Root, sourceID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return Entry{}, fmt.Errorf("archive: mkdir %s: %w", dir, err)
	}
	dayStr := ed.Date.UTC().Format(dateLayout)
	extStr := ext(ed.Media)
	dst := filepath.Join(dir, dayStr+extStr)

	var prevMtime time.Time
	if existing, err := os.ReadFile(dst); err == nil && len(existing) > 0 { //nolint:gosec // G304: archive path rooted at s.Root with validated source id and formatted date
		if bytes.Equal(existing, ed.Data) {
			// Re-verify directory durability so a retry after a prior failed
			// directory sync cannot acknowledge un-synced metadata.
			if err := syncDir(dir); err != nil {
				return Entry{}, fmt.Errorf("archive: sync dir %s: %w", dir, err)
			}
			if err := syncDir(s.Root); err != nil {
				return Entry{}, fmt.Errorf("archive: sync root %s: %w", s.Root, err)
			}
			s.invalidateSource(sourceID)
			return Entry{SourceID: sourceID, Date: dayUTC(ed.Date), Media: ed.Media, Path: dst}, nil
		}
		fi, statErr := os.Stat(dst)
		if statErr != nil {
			return Entry{}, fmt.Errorf("archive: stat existing %s: %w", dst, statErr)
		}
		prevMtime = fi.ModTime()
		if err := preserveSuperseded(dst, fi, dir, dayStr, extStr, existing); err != nil {
			return Entry{}, fmt.Errorf("archive: preserve superseded %s: %w", dst, err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return Entry{}, fmt.Errorf("archive: read existing %s: %w", dst, err)
	}

	if err := writeAtomic(dst, ed.Data, prevMtime); err != nil {
		return Entry{}, err
	}
	if err := syncDir(s.Root); err != nil {
		return Entry{}, fmt.Errorf("archive: sync root %s: %w", s.Root, err)
	}
	s.invalidateSource(sourceID)
	return Entry{SourceID: sourceID, Date: dayUTC(ed.Date), Media: ed.Media, Path: dst}, nil
}

// ensureMtimeAfter guarantees path's mtime is strictly newer than prev so
// downstream mtime-based caches and ETags always invalidate on differing
// replacements, even on coarse-granularity filesystems.
func ensureMtimeAfter(path string, prev time.Time) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if fi.ModTime().After(prev) {
		return nil
	}
	for _, bump := range []time.Duration{time.Millisecond, time.Second, 2 * time.Second} {
		next := prev.Add(bump)
		if err := os.Chtimes(path, next, next); err != nil {
			return err
		}
		fi, err = os.Stat(path)
		if err != nil {
			return err
		}
		if fi.ModTime().After(prev) {
			return nil
		}
	}
	return fmt.Errorf("mtime %v did not advance past %v", fi.ModTime(), prev)
}

// preserveSuperseded saves the existing file at dst under a unique
// <YYYYMMDD>.<mtime>[-<seq>].<ext> name before dst is atomically replaced.
// Listings and lookups ignore non-8-digit stems, so the canonical edition stays
// unambiguous while prior bytes remain recoverable on disk. If a matching
// revision with the same inode or identical bytes already exists (e.g. a retry
// after a failed replace), it re-syncs the directory without creating a
// duplicate copy.
func preserveSuperseded(dst string, dstInfo os.FileInfo, dir, dayStr, extStr string, existing []byte) error {
	ts := dstInfo.ModTime().UTC().UnixNano()
	for seq := 0; ; seq++ {
		name := fmt.Sprintf("%s.%d%s", dayStr, ts, extStr)
		if seq > 0 {
			name = fmt.Sprintf("%s.%d-%d%s", dayStr, ts, seq, extStr)
		}
		backup := filepath.Join(dir, name)
		err := os.Link(dst, backup)
		if err == nil {
			return syncDir(dir)
		}
		if os.IsExist(err) {
			if alreadyPreserved(backup, dstInfo, existing) {
				return syncDir(dir)
			}
			continue
		}
		// Fallback for filesystems without hardlink support.
		if _, statErr := os.Stat(backup); statErr == nil {
			if alreadyPreserved(backup, dstInfo, existing) {
				return syncDir(dir)
			}
			continue
		}
		return writeAtomic(backup, existing, time.Time{})
	}
}

func alreadyPreserved(backup string, dstInfo os.FileInfo, existing []byte) bool {
	if bi, err := os.Stat(backup); err == nil && os.SameFile(dstInfo, bi) {
		return true
	}
	b, err := os.ReadFile(backup) //nolint:gosec // G304: internal archive backup path under s.Root
	return err == nil && bytes.Equal(b, existing)
}

// parseSupersededDate parses filenames produced by preserveSuperseded
// (<YYYYMMDD>.<digits>[-<digits>].<ext>) so finite retention can age them out
// without touching arbitrary unrecognized files.
func parseSupersededDate(name string) (time.Time, bool) {
	e := filepath.Ext(name)
	if !isArchiveExt(e) {
		return time.Time{}, false
	}
	stem := strings.TrimSuffix(name, e)
	dayStr, suffix, ok := strings.Cut(stem, ".")
	if !ok || len(dayStr) != len(dateLayout) || len(suffix) == 0 {
		return time.Time{}, false
	}
	// UnixNano timestamps may be negative for pre-1970 mtimes (e.g. "-1000-1").
	rest := strings.TrimPrefix(suffix, "-")
	partA, partB, hasDash := strings.Cut(rest, "-")
	if !allDigits(partA) || (hasDash && !allDigits(partB)) {
		return time.Time{}, false
	}
	day, err := time.Parse(dateLayout, dayStr)
	if err != nil {
		return time.Time{}, false
	}
	return day.UTC(), true
}

func allDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// onlyOwnedMetaOrTemp reports whether every entry in a source directory is
// broadsheet-owned metadata (.meta.json) or temp write litter (.tmp-*).
func onlyOwnedMetaOrTemp(entries []os.DirEntry) bool {
	for _, f := range entries {
		if f.IsDir() {
			return false
		}
		name := f.Name()
		if name != metaFile && !strings.HasPrefix(name, ".tmp-") {
			return false
		}
	}
	return true
}

// SetName records a source's display name in its archive metadata, so the
// archive can label itself once the catalog no longer can. Idempotent; a blank
// id or name is a no-op. Read-modify-write preserves any other metadata fields.
// Written atomically like editions.
func (s *Store) SetName(sourceID, name string) error {
	if sourceID == "" || name == "" {
		return nil
	}
	if err := source.ValidateID(sourceID); err != nil {
		return fmt.Errorf("archive: %w", err)
	}
	dir := filepath.Join(s.Root, sourceID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("archive: mkdir %s: %w", dir, err)
	}
	m := s.meta(sourceID)
	if m.Name == name {
		return nil // already current — skip the rewrite
	}
	m.Name = name
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("archive: marshal meta for %s: %w", sourceID, err)
	}
	if err := writeAtomic(filepath.Join(dir, metaFile), b, time.Time{}); err != nil {
		return err
	}
	s.invalidateSource(sourceID)
	return nil
}

// Name returns the display name recorded for a source, or "" if none was ever
// written (a pre-metadata archive, or a source that never archived).
func (s *Store) Name(sourceID string) string {
	return strings.TrimSpace(s.meta(sourceID).Name)
}

// meta reads a source's archive metadata, returning the zero value when absent
// or unreadable (a pre-metadata archive is simply unlabeled, not an error).
func (s *Store) meta(sourceID string) sourceMeta {
	if !source.ValidID(sourceID) {
		return sourceMeta{}
	}
	b, err := os.ReadFile(filepath.Join(s.Root, sourceID, metaFile)) //nolint:gosec // G304: archive path rooted at s.Root with validated source id
	if err != nil {
		return sourceMeta{}
	}
	var m sourceMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return sourceMeta{}
	}
	return m
}

// Has reports whether an edition for (sourceID, date's day) is already stored.
func (s *Store) Has(sourceID string, date time.Time) bool {
	_, ok := s.Get(sourceID, date)
	return ok
}

// HasChecked reports whether an edition for (sourceID, date's day) is stored,
// returning any non-ENOENT directory or stat error so cleanup callers never
// mistake an unreadable archive for a deleted edition.
func (s *Store) HasChecked(sourceID string, date time.Time) (bool, error) {
	if !source.ValidID(sourceID) || date.IsZero() {
		return false, nil
	}
	c, err := s.cachedSourceDirChecked(sourceID)
	if err != nil {
		return false, err
	}
	if c == nil || len(c.raw) == 0 {
		return false, nil
	}
	day := dayUTC(date)
	dir := filepath.Join(s.Root, sourceID)
	end := sort.Search(len(c.raw), func(i int) bool { return c.raw[i].date.After(day) })
	var statErr error
	for i := end - 1; i >= 0 && c.raw[i].date.Equal(day); i-- {
		p := filepath.Join(dir, c.raw[i].name)
		fi, err := os.Stat(p)
		if err != nil {
			if !os.IsNotExist(err) && statErr == nil {
				statErr = err
			}
			continue
		}
		if fi.Mode().IsRegular() && fi.Size() > 0 {
			return true, nil
		}
	}
	return false, statErr
}

// SourceIDs returns every valid source directory present in the archive, sorted.
func (s *Store) SourceIDs() []string {
	return s.cachedSourceIDs()
}

// Index returns the cached canonical edition index across all valid source
// directories: oldest first, deduplicated per date (preferring PDF over image
// extensions). Warm reads hit memory without per-file stat calls.
func (s *Store) Index() map[string][]Entry {
	out, _, _ := s.IndexChecked()
	return out
}

// IndexChecked returns the canonical edition index along with any per-source
// or root directory scan errors so callers that clean up derived artifacts
// (such as thumbnails) never treat an unreadable directory as deleted editions.
func (s *Store) IndexChecked() (map[string][]Entry, map[string]error, error) {
	ids, err := s.cachedSourceIDsChecked()
	if err != nil {
		return nil, nil, err
	}
	out := make(map[string][]Entry, len(ids))
	var srcErrs map[string]error
	for _, id := range ids {
		c, serr := s.cachedSourceDirChecked(id)
		if serr != nil {
			if srcErrs == nil {
				srcErrs = make(map[string]error)
			}
			srcErrs[id] = serr
			continue
		}
		if c == nil {
			continue
		}
		if c.entryErr != nil {
			if srcErrs == nil {
				srcErrs = make(map[string]error)
			}
			srcErrs[id] = c.entryErr
		}
		if len(c.entries) == 0 {
			continue
		}
		cp := make([]Entry, len(c.entries))
		copy(cp, c.entries)
		out[id] = cp
	}
	return out, srcErrs, nil
}

// List returns a source's archived editions, oldest first.
func (s *Store) List(sourceID string) []Entry {
	return s.list(sourceID)
}

// Get returns the archived edition for (sourceID, date's day), if stored.
// Prefers PDF over image extensions when multiple files share a date, matching
// List, Newest, and Index.
func (s *Store) Get(sourceID string, date time.Time) (Entry, bool) {
	if !source.ValidID(sourceID) || date.IsZero() {
		return Entry{}, false
	}
	c := s.cachedSourceDir(sourceID)
	if c == nil || len(c.raw) == 0 {
		return Entry{}, false
	}
	day := dayUTC(date)
	dir := filepath.Join(s.Root, sourceID)
	// Binary-search past the last entry matching day, then walk backward so
	// highest-ranked extensions (.pdf before .png/.jpg/.jpeg) are tried first.
	end := sort.Search(len(c.raw), func(i int) bool { return c.raw[i].date.After(day) })
	skipped := false
	for i := end - 1; i >= 0 && c.raw[i].date.Equal(day); i-- {
		rf := c.raw[i]
		p := filepath.Join(dir, rf.name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			if skipped {
				// An in-place truncation or removal changed which candidate won
				// without updating dir mtime; drop the cached canonical slice.
				s.invalidateSource(sourceID)
			}
			return Entry{
				SourceID: sourceID, Date: day, Media: rf.media, Path: p,
			}, true
		}
		skipped = true
	}
	if skipped {
		s.invalidateSource(sourceID)
	}
	return Entry{}, false
}

// OpenPDF opens the raw archived PDF for (sourceID, date's day) confined within
// s.Root via os.Root, verifying the target is a non-empty regular file. Returns
// os.ErrNotExist when no PDF exists on that date (including for image-only
// editions, so image bytes are never served as application/pdf).
func (s *Store) OpenPDF(sourceID string, date time.Time) (*os.File, os.FileInfo, error) {
	if !source.ValidID(sourceID) || date.IsZero() {
		return nil, nil, os.ErrNotExist
	}
	c, err := s.cachedSourceDirChecked(sourceID)
	if err != nil {
		return nil, nil, err
	}
	if c == nil || len(c.raw) == 0 {
		return nil, nil, os.ErrNotExist
	}
	day := dayUTC(date)
	end := sort.Search(len(c.raw), func(i int) bool { return c.raw[i].date.After(day) })

	var candidates []string
	for i := end - 1; i >= 0 && c.raw[i].date.Equal(day); i-- {
		if c.raw[i].media == source.MediaPDF {
			candidates = append(candidates, c.raw[i].name)
		}
	}
	if len(candidates) == 0 {
		return nil, nil, os.ErrNotExist
	}

	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()

	for _, name := range candidates {
		rel := filepath.Join(sourceID, name)
		// Stat before opening so a FIFO or device node cannot block Open().
		sfi, err := root.Stat(rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || isRootEscapeErr(err) {
				continue
			}
			return nil, nil, err
		}
		if !sfi.Mode().IsRegular() || sfi.Size() == 0 {
			continue
		}
		f, err := root.Open(rel)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || isRootEscapeErr(err) {
				continue
			}
			return nil, nil, err
		}
		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		if !fi.Mode().IsRegular() || fi.Size() == 0 {
			_ = f.Close()
			continue
		}
		return f, fi, nil
	}
	return nil, nil, os.ErrNotExist
}

func isRootEscapeErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "escapes from parent")
}

// Newest returns the newest stored edition for a source, matching the last
// element of List (preferring PDF over image extensions on the same date)
// while typically needing only a single stat call.
func (s *Store) Newest(sourceID string) (Entry, bool) {
	if !source.ValidID(sourceID) {
		return Entry{}, false
	}
	c := s.cachedSourceDir(sourceID)
	if c == nil || len(c.raw) == 0 {
		return Entry{}, false
	}
	dir := filepath.Join(s.Root, sourceID)
	for i := len(c.raw) - 1; i >= 0; i-- {
		rf := c.raw[i]
		p := filepath.Join(dir, rf.name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return Entry{
				SourceID: sourceID, Date: rf.date, Media: rf.media, Path: p,
			}, true
		}
	}
	return Entry{}, false
}

// NewestAny returns the newest edition across all valid sources (the stale
// fallback).
func (s *Store) NewestAny() (Entry, bool) {
	var best Entry
	found := false
	for _, id := range s.cachedSourceIDs() {
		if e, ok := s.Newest(id); ok {
			if !found || e.Date.After(best.Date) {
				best, found = e, true
			}
		}
	}
	return best, found
}

// Prune removes editions older than retention (relative to now). A non-positive
// retention disables pruning and returns (0, nil). Returns the number of files
// removed.
func (s *Store) Prune(retention time.Duration, now time.Time) (int, error) {
	if retention <= 0 {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := os.Stat(s.Root); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("archive: stat root: %w", err)
	}
	unlock, err := s.lockArchive()
	if err != nil {
		return 0, err
	}
	defer unlock()
	defer s.invalidateAll()

	cutoff := dayUTC(now.Add(-retention))
	dirs, err := os.ReadDir(s.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("archive: read root: %w", err)
	}
	removed := 0
	for _, d := range dirs {
		if !d.IsDir() || !source.ValidID(d.Name()) {
			continue
		}
		dir := filepath.Join(s.Root, d.Name())
		for _, e := range s.list(d.Name()) {
			if e.Date.Before(cutoff) {
				if err := os.Remove(e.Path); err == nil {
					removed++
				}
			}
		}
		// Age out superseded revisions created by preserveSuperseded when finite
		// retention is enabled, leaving any unrecognized files untouched.
		if entries, err := os.ReadDir(dir); err == nil {
			for _, f := range entries {
				if f.IsDir() {
					continue
				}
				if day, ok := parseSupersededDate(f.Name()); ok && day.Before(cutoff) {
					if err := os.Remove(filepath.Join(dir, f.Name())); err == nil {
						removed++
					}
				}
			}
		}
		// Reclaim a source directory only once no editions, revisions, or
		// unrecognized files/subdirectories remain. Delete only broadsheet's own
		// sidecar/temp files and call plain os.Remove (never os.RemoveAll) so an
		// unrelated directory can never be wiped recursively.
		if entries, err := os.ReadDir(dir); err == nil && onlyOwnedMetaOrTemp(entries) {
			for _, f := range entries {
				_ = os.Remove(filepath.Join(dir, f.Name()))
			}
			_ = os.Remove(dir)
		}
	}
	return removed, nil
}

// list returns a source's non-empty entries sorted ascending by (date, rank, name).
func (s *Store) list(sourceID string) []Entry {
	if !source.ValidID(sourceID) {
		return nil
	}
	c := s.cachedSourceDir(sourceID)
	if c == nil || len(c.raw) == 0 {
		return nil
	}
	dir := filepath.Join(s.Root, sourceID)
	out := make([]Entry, 0, len(c.raw))
	for _, rf := range c.raw {
		p := filepath.Join(dir, rf.name)
		if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			continue
		}
		out = append(out, Entry{
			SourceID: sourceID, Date: rf.date, Media: rf.media, Path: p,
		})
	}
	return out
}

func dayUTC(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func writeAtomic(dst string, data []byte, minMtime time.Time) error {
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".tmp-*")
	if err != nil {
		return fmt.Errorf("archive: tmp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("archive: write: %w", err)
	}
	if !minMtime.IsZero() {
		if err := ensureMtimeAfter(tmpName, minMtime); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("archive: advance mtime %s: %w", dst, err)
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("archive: sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("archive: close: %w", err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		return fmt.Errorf("archive: rename %s: %w", dst, err)
	}
	if err := syncDir(filepath.Dir(dst)); err != nil {
		return fmt.Errorf("archive: sync dir %s: %w", filepath.Dir(dst), err)
	}
	return nil
}

// syncDir flushes the parent directory entry after a rename or hardlink so the
// update survives power loss rather than relying solely on file data sync.
func syncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: internal archive directory, not user input
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil && !errors.Is(syncErr, syscall.EINVAL) {
		return syncErr
	}
	return closeErr
}
