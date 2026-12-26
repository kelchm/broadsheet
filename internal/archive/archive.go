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
type Store struct {
	Root string

	mu sync.Mutex // serializes Put read-preserve-replace and Prune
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

// isArchiveExt reports whether e is a recognized archived edition extension.
// Requiring a known extension keeps listing, lookup, and finite pruning from
// treating unrelated date-prefixed files (e.g. 20200101.txt) as editions.
func isArchiveExt(e string) bool {
	switch strings.ToLower(e) {
	case ".pdf", ".png", ".jpg", ".jpeg":
		return true
	default:
		return false
	}
}

// Put writes an edition to the archive atomically and returns its entry. When
// an edition already exists on that day with different bytes (e.g. a corrected
// re-post or shifted Last-Modified), the previous file is preserved alongside
// as <YYYYMMDD>.<mtime>.<ext> before the canonical path is replaced so no
// archived PDF bytes are silently lost. Identical re-writes re-verify directory
// durability without creating a duplicate revision.
func (s *Store) Put(sourceID string, ed source.Edition) (Entry, error) {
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
	if existing, err := os.ReadFile(dst); err == nil && len(existing) > 0 { //nolint:gosec // G304: archive path rooted at s.Root with internal source id and formatted date
		if bytes.Equal(existing, ed.Data) {
			// Re-verify directory durability so a retry after a prior failed
			// directory sync cannot acknowledge un-synced metadata.
			if err := syncDir(dir); err != nil {
				return Entry{}, fmt.Errorf("archive: sync dir %s: %w", dir, err)
			}
			if err := syncDir(s.Root); err != nil {
				return Entry{}, fmt.Errorf("archive: sync root %s: %w", s.Root, err)
			}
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
	return writeAtomic(filepath.Join(dir, metaFile), b, time.Time{})
}

// Name returns the display name recorded for a source, or "" if none was ever
// written (a pre-metadata archive, or a source that never archived).
func (s *Store) Name(sourceID string) string {
	return strings.TrimSpace(s.meta(sourceID).Name)
}

// meta reads a source's archive metadata, returning the zero value when absent
// or unreadable (a pre-metadata archive is simply unlabeled, not an error).
func (s *Store) meta(sourceID string) sourceMeta {
	b, err := os.ReadFile(filepath.Join(s.Root, sourceID, metaFile)) //nolint:gosec // G304: archive path rooted at s.Root with an internal source id, not user input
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
	if date.IsZero() {
		return false
	}
	base := filepath.Join(s.Root, sourceID, date.UTC().Format(dateLayout))
	for _, e := range []string{".pdf", ".png"} {
		if fi, err := os.Stat(base + e); err == nil && fi.Size() > 0 {
			return true
		}
	}
	return false
}

// SourceIDs returns every source directory present in the archive, sorted.
func (s *Store) SourceIDs() []string {
	dirs, err := os.ReadDir(s.Root)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range dirs {
		if d.IsDir() {
			out = append(out, d.Name())
		}
	}
	sort.Strings(out)
	return out
}

// List returns a source's archived editions, oldest first.
func (s *Store) List(sourceID string) []Entry {
	return s.list(sourceID)
}

// Get returns the archived edition for (sourceID, date's day), if stored.
func (s *Store) Get(sourceID string, date time.Time) (Entry, bool) {
	if date.IsZero() {
		return Entry{}, false
	}
	base := filepath.Join(s.Root, sourceID, date.UTC().Format(dateLayout))
	for _, e := range []string{".pdf", ".png"} {
		if fi, err := os.Stat(base + e); err == nil && fi.Size() > 0 {
			return Entry{
				SourceID: sourceID, Date: dayUTC(date), Media: mediaFromExt(e),
				Path: base + e,
			}, true
		}
	}
	return Entry{}, false
}

// Newest returns the newest stored edition for a source. os.ReadDir returns
// entries sorted by filename; because fixed-width YYYYMMDD stems sort in the
// same order as calendar dates, scanning in reverse typically finds the newest
// non-empty edition with O(1) stat calls instead of stat-ing the full history.
func (s *Store) Newest(sourceID string) (Entry, bool) {
	dir := filepath.Join(s.Root, sourceID)
	files, err := os.ReadDir(dir)
	if err != nil {
		return Entry{}, false
	}
	for i := len(files) - 1; i >= 0; i-- {
		f := files[i]
		if f.IsDir() {
			continue
		}
		e := filepath.Ext(f.Name())
		if !isArchiveExt(e) {
			continue
		}
		stem := strings.TrimSuffix(f.Name(), e)
		if len(stem) != len(dateLayout) {
			continue
		}
		day, err := time.Parse(dateLayout, stem)
		if err != nil {
			continue
		}
		fi, err := f.Info()
		if err != nil || fi.Size() == 0 {
			continue
		}
		return Entry{
			SourceID: sourceID, Date: day.UTC(), Media: mediaFromExt(e),
			Path: filepath.Join(dir, f.Name()),
		}, true
	}
	return Entry{}, false
}

// NewestAny returns the newest edition across all sources (the stale fallback).
func (s *Store) NewestAny() (Entry, bool) {
	dirs, err := os.ReadDir(s.Root)
	if err != nil {
		return Entry{}, false
	}
	var best Entry
	found := false
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		if e, ok := s.Newest(d.Name()); ok {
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
		if !d.IsDir() {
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

// list returns a source's entries sorted ascending by date.
func (s *Store) list(sourceID string) []Entry {
	dir := filepath.Join(s.Root, sourceID)
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []Entry
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		e := filepath.Ext(f.Name())
		if !isArchiveExt(e) {
			continue
		}
		day, err := time.Parse(dateLayout, strings.TrimSuffix(f.Name(), e))
		if err != nil {
			continue
		}
		fi, err := f.Info()
		if err != nil || fi.Size() == 0 {
			continue
		}
		out = append(out, Entry{
			SourceID: sourceID, Date: day.UTC(), Media: mediaFromExt(e),
			Path: filepath.Join(dir, f.Name()),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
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
