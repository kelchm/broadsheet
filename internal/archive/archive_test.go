package archive

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/kelchm/broadsheet/internal/source"
)

func ed(date string, body string) source.Edition {
	d, _ := time.Parse("2006-01-02", date)
	return source.Edition{Date: d.UTC(), Media: source.MediaPDF, Data: []byte(body)}
}

func TestPutNewestHas(t *testing.T) {
	s := &Store{Root: t.TempDir()}

	if _, ok := s.Newest("ny-nyt"); ok {
		t.Fatal("empty archive should have no newest")
	}

	if _, err := s.Put("ny-nyt", ed("2026-06-29", "old")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	e30, err := s.Put("ny-nyt", ed("2026-06-30", "new"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	got, ok := s.Newest("ny-nyt")
	if !ok || got.Date.Format(dateLayout) != "20260630" || got.Media != source.MediaPDF {
		t.Errorf("Newest = %+v, want 20260630/PDF", got)
	}
	if got.Path != e30.Path {
		t.Errorf("Newest path = %s, want %s", got.Path, e30.Path)
	}

	if !s.Has("ny-nyt", mustDay("2026-06-30")) {
		t.Error("Has(20260630) = false, want true")
	}
	if s.Has("ny-nyt", mustDay("2026-06-28")) {
		t.Error("Has(20260628) = true, want false")
	}

	// The on-disk bytes are the ones we wrote.
	b, _ := os.ReadFile(got.Path)
	if string(b) != "new" {
		t.Errorf("stored bytes = %q, want new", b)
	}
}

func TestPutZeroDateRejected(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	if _, err := s.Put("ny-nyt", source.Edition{Media: source.MediaPDF, Data: []byte("x")}); err == nil {
		t.Error("Put with zero date should error")
	}
}

func TestNewestAny(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	_, _ = s.Put("ny-nyt", ed("2026-06-29", "nyt"))
	_, _ = s.Put("dc-wp", ed("2026-06-30", "wp"))

	got, ok := s.NewestAny()
	if !ok || got.SourceID != "dc-wp" {
		t.Errorf("NewestAny = %+v, want dc-wp (newest across sources)", got)
	}
}

func TestPrune(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	_, _ = s.Put("ny-nyt", ed("2026-06-10", "ancient"))
	_, _ = s.Put("ny-nyt", ed("2026-06-29", "recent"))
	now := mustDay("2026-06-30")

	removed, err := s.Prune(14*24*time.Hour, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 1 {
		t.Errorf("removed = %d, want 1", removed)
	}
	if s.Has("ny-nyt", mustDay("2026-06-10")) {
		t.Error("ancient edition should have been pruned")
	}
	if !s.Has("ny-nyt", mustDay("2026-06-29")) {
		t.Error("recent edition should survive pruning")
	}
}

func TestPrune_ReclaimsEmptiedSourceDir(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	// "gone" only holds an edition old enough to age out, plus a name label;
	// "ny-nyt" keeps a recent one. After pruning, the emptied directory (label
	// and all) is reclaimed and the live one stays.
	_, _ = s.Put("gone", ed("2026-06-10", "old"))
	_ = s.SetName("gone", "Gone Gazette")
	_, _ = s.Put("ny-nyt", ed("2026-06-29", "recent"))
	now := mustDay("2026-06-30")

	if _, err := s.Prune(14*24*time.Hour, now); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "gone")); !os.IsNotExist(err) {
		t.Errorf("emptied source dir should be reclaimed; stat err = %v", err)
	}
	if got := s.Name("gone"); got != "" {
		t.Errorf("label should be gone once editions age out, got %q", got)
	}
	if fi, err := os.Stat(filepath.Join(s.Root, "ny-nyt")); err != nil || !fi.IsDir() {
		t.Errorf("active source dir must remain; err = %v", err)
	}
}

func TestName_RoundTripAndNotAnEdition(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	if got := s.Name("x"); got != "" {
		t.Errorf("Name of never-archived source = %q, want empty", got)
	}
	if _, err := s.Put("x", ed("2026-06-29", "front")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := s.SetName("x", "The X Times"); err != nil {
		t.Fatalf("SetName: %v", err)
	}
	if got := s.Name("x"); got != "The X Times" {
		t.Errorf("Name = %q, want The X Times", got)
	}
	// The label must not be mistaken for an edition.
	if eds := s.List("x"); len(eds) != 1 {
		t.Errorf("List after SetName = %d editions, want 1 (label ignored)", len(eds))
	}
	// A later rename overwrites in place.
	if err := s.SetName("x", "X Herald"); err != nil {
		t.Fatalf("SetName rename: %v", err)
	}
	if got := s.Name("x"); got != "X Herald" {
		t.Errorf("Name after rename = %q, want X Herald", got)
	}
}

func TestPut_PreservesSupersededBytes(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.Root, "ny-nyt")

	e1, err := s.Put("ny-nyt", ed("2026-06-30", "version-1"))
	if err != nil {
		t.Fatalf("Put v1: %v", err)
	}
	// Identical re-write must not create a revision file.
	if _, err := s.Put("ny-nyt", ed("2026-06-30", "version-1")); err != nil {
		t.Fatalf("Put v1 repeat: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("after identical rewrite: %d files (err %v), want 1", len(entries), err)
	}

	// Replacing with different bytes preserves version-1 alongside version-2.
	if _, err := s.Put("ny-nyt", ed("2026-06-30", "version-2")); err != nil {
		t.Fatalf("Put v2: %v", err)
	}
	// A third distinct write must preserve version-2 without clobbering version-1.
	if _, err := s.Put("ny-nyt", ed("2026-06-30", "version-3")); err != nil {
		t.Fatalf("Put v3: %v", err)
	}

	got, err := os.ReadFile(e1.Path)
	if err != nil {
		t.Fatalf("read canonical: %v", err)
	}
	if string(got) != "version-3" {
		t.Errorf("canonical bytes = %q, want version-3", got)
	}

	// List and Newest still report only the single canonical edition.
	if list := s.List("ny-nyt"); len(list) != 1 {
		t.Errorf("List len = %d, want 1 (superseded files ignored)", len(list))
	}
	if newest, ok := s.Newest("ny-nyt"); !ok || newest.Path != e1.Path {
		t.Errorf("Newest = %+v (%v), want canonical %s", newest, ok, e1.Path)
	}

	// Both prior versions must be present on disk as separate revision files.
	entries, err = os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("dir has %d files, want 3 (canonical + 2 superseded revisions)", len(entries))
	}
	seen := map[string]bool{}
	for _, f := range entries {
		b, err := os.ReadFile(filepath.Join(dir, f.Name())) //nolint:gosec // G304: reading files created in t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		seen[string(b)] = true
	}
	for _, want := range []string{"version-1", "version-2", "version-3"} {
		if !seen[want] {
			t.Errorf("missing preserved bytes %q in archive dir (saw %v)", want, seen)
		}
	}
}

func TestPrune_SafeDirCleanupPreservesUnrecognizedFiles(t *testing.T) {
	s := &Store{Root: t.TempDir()}

	// Unrecognized nested directory (no date-named files at top level) must NEVER
	// be recursively deleted by Prune.
	nestedFile := filepath.Join(s.Root, "movies", "Film", "film.mkv")
	if err := os.MkdirAll(filepath.Dir(nestedFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedFile, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A source dir holding an aged edition AND unrecognized files — including
	// date-shaped non-archive names — must prune only recognized archive files.
	_, _ = s.Put("mixed", ed("2026-06-10", "old-v1"))
	_, _ = s.Put("mixed", ed("2026-06-10", "old-v2")) // creates superseded revision too
	unrecognized := []string{
		filepath.Join(s.Root, "mixed", "notes.txt"),
		filepath.Join(s.Root, "mixed", "20200101.txt"),
		filepath.Join(s.Root, "mixed", "20200101.123.csv"),
		filepath.Join(s.Root, "mixed", "20200101"),
	}
	for _, p := range unrecognized {
		if err := os.WriteFile(p, []byte("keep me"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A source dir whose aged edition + superseded revision age out with only
	// .meta.json and .tmp-* left IS cleanly reclaimed.
	_, _ = s.Put("gone", ed("2026-06-10", "gone-v1"))
	_, _ = s.Put("gone", ed("2026-06-10", "gone-v2"))
	_ = s.SetName("gone", "Gone Gazette")
	if err := os.WriteFile(filepath.Join(s.Root, "gone", ".tmp-orphan"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := mustDay("2026-06-30")
	removed, err := s.Prune(14*24*time.Hour, now)
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	// 2 files in "mixed" (canonical + superseded) + 2 files in "gone" (canonical + superseded).
	if removed != 4 {
		t.Errorf("removed = %d, want 4", removed)
	}
	if _, err := os.Stat(nestedFile); err != nil {
		t.Errorf("unrecognized nested directory was deleted: %v", err)
	}
	for _, p := range unrecognized {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("unrecognized file %s was deleted: %v", filepath.Base(p), err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.Root, "gone")); !os.IsNotExist(err) {
		t.Errorf("emptied broadsheet-only dir should be reclaimed; stat err = %v", err)
	}
}

func TestPut_ConcurrentDistinctStoresPreserveAllRevisions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cross-process archive flock is Unix-only")
	}
	root := t.TempDir()
	const writers = 8

	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Distinct Store instance per goroutine exercises the cross-process
			// filesystem lock rather than only in-memory Store.mu.
			s := &Store{Root: root}
			_, errs[i] = s.Put("ny-nyt", ed("2026-06-30", fmt.Sprintf("rev-%d", i)))
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}

	dir := filepath.Join(root, "ny-nyt")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != writers {
		t.Fatalf("got %d files, want %d (1 canonical + %d preserved revisions)", len(entries), writers, writers-1)
	}
	seen := map[string]bool{}
	for _, f := range entries {
		b, err := os.ReadFile(filepath.Join(dir, f.Name())) //nolint:gosec // G304: reading files created in t.TempDir()
		if err != nil {
			t.Fatal(err)
		}
		seen[string(b)] = true
	}
	for i := range writers {
		want := fmt.Sprintf("rev-%d", i)
		if !seen[want] {
			t.Errorf("lost revision %q under concurrent distinct-Store writes", want)
		}
	}
}

func TestPut_ReplacementAdvancesMtime(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	e1, err := s.Put("ny-nyt", ed("2026-06-30", "v1"))
	if err != nil {
		t.Fatal(err)
	}
	fi1, err := os.Stat(e1.Path)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := s.Put("ny-nyt", ed("2026-06-30", "v2"))
	if err != nil {
		t.Fatal(err)
	}
	fi2, err := os.Stat(e2.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !fi2.ModTime().After(fi1.ModTime()) {
		t.Errorf("replacement mtime %v is not strictly after prior mtime %v", fi2.ModTime(), fi1.ModTime())
	}
}

func TestPrune_RemovesNegativeTimestampSupersededRevision(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	e1, err := s.Put("legacy", ed("2026-06-10", "old-v1"))
	if err != nil {
		t.Fatal(err)
	}
	preEpoch := time.Date(1969, 12, 31, 23, 59, 59, 0, time.UTC)
	if err := os.Chtimes(e1.Path, preEpoch, preEpoch); err != nil {
		t.Fatal(err)
	}
	// Overwriting emits a negative UnixNano revision filename (20260610.-1000000000.pdf).
	if _, err := s.Put("legacy", ed("2026-06-10", "old-v2")); err != nil {
		t.Fatal(err)
	}

	removed, err := s.Prune(14*24*time.Hour, mustDay("2026-06-30"))
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed = %d, want 2 (canonical + pre-epoch revision)", removed)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "legacy")); !os.IsNotExist(err) {
		t.Errorf("emptied source dir should be reclaimed after pruning negative-timestamp revision; err = %v", err)
	}
}

func TestPreserveSuperseded_DeduplicatesRetry(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	e1, err := s.Put("ny-nyt", ed("2026-06-30", "v1"))
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(e1.Path)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(e1.Path)
	// Simulate repeated retries after a failed replace: preserving the same
	// unchanged canonical file twice must not accumulate -1, -2 duplicate copies.
	for range 3 {
		if err := preserveSuperseded(e1.Path, fi, dir, "20260630", ".pdf", []byte("v1")); err != nil {
			t.Fatalf("preserveSuperseded: %v", err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("dir has %d files after 3 preserve retries, want 2 (canonical + 1 backup)", len(entries))
	}
}

func TestPrune_NonPositiveDisablesPruning(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	_, _ = s.Put("ny-nyt", ed("2020-01-01", "ancient"))
	_ = s.SetName("ny-nyt", "The New York Times")
	now := mustDay("2026-06-30")

	for _, ret := range []time.Duration{0, -24 * time.Hour} {
		removed, err := s.Prune(ret, now)
		if err != nil {
			t.Fatalf("Prune(%v): %v", ret, err)
		}
		if removed != 0 {
			t.Errorf("Prune(%v) removed = %d, want 0", ret, removed)
		}
		if !s.Has("ny-nyt", mustDay("2020-01-01")) {
			t.Errorf("Prune(%v) deleted ancient edition", ret)
		}
		if got := s.Name("ny-nyt"); got != "The New York Times" {
			t.Errorf("Prune(%v) lost label, got %q", ret, got)
		}
	}
}

func TestNewest_ReverseScanEdgeCases(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.Root, "ny-nyt")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	// Non-date files sorting before and after YYYYMMDD, invalid calendar dates,
	// a date-named subdirectory, and a zero-byte newer file must all be skipped.
	_, _ = s.Put("ny-nyt", ed("2026-06-28", "older"))
	e29, err := s.Put("ny-nyt", ed("2026-06-29", "latest-valid"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	_ = s.SetName("ny-nyt", "The New York Times")
	for _, f := range []struct {
		name string
		data []byte
	}{
		{".tmp-abc", []byte("partial")},
		{"20260630.pdf", nil},             // newer date, zero bytes -> skip
		{"20260230.pdf", []byte("bogus")}, // invalid calendar date -> skip
		{"99999999.pdf", []byte("bogus")}, // invalid date sorting after valid -> skip
		{"notes.txt", []byte("hello")},    // non-date sorting after digits -> skip
		{"zzz.pdf", []byte("hello")},      // non-date sorting after digits -> skip
	} {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "20990101"), 0o750); err != nil {
		t.Fatal(err)
	}

	got, ok := s.Newest("ny-nyt")
	if !ok {
		t.Fatal("Newest returned false, want 20260629")
	}
	if got.Date.Format(dateLayout) != "20260629" || got.Path != e29.Path {
		t.Errorf("Newest = %+v, want %+v", got, e29)
	}
}

func TestNewest_MatchesLastOfList(t *testing.T) {
	type fileSpec struct {
		name      string
		data      []byte
		symlinkTo string
	}
	cases := []struct {
		name  string
		files []fileSpec
	}{
		{
			name:  "empty dir",
			files: nil,
		},
		{
			name: "same-date pdf and png",
			files: []fileSpec{
				{name: "20260629.pdf", data: []byte("pdf29")},
				{name: "20260630.pdf", data: []byte("pdf30")},
				{name: "20260630.png", data: []byte("png30")},
			},
		},
		{
			name: "uppercase extensions",
			files: []fileSpec{
				{name: "20260629.PDF", data: []byte("pdf29")},
				{name: "20260630.PNG", data: []byte("png30")},
			},
		},
		{
			name: "dangling symlink on newest date",
			files: []fileSpec{
				{name: "20260628.pdf", data: []byte("pdf28")},
				{name: "20260630.pdf", symlinkTo: "/nonexistent/edition.pdf"},
			},
		},
		{
			name: "multiple newer zero-byte files",
			files: []fileSpec{
				{name: "20260627.pdf", data: []byte("valid")},
				{name: "20260628.pdf", data: nil},
				{name: "20260629.pdf", data: nil},
				{name: "20260630.pdf", data: nil},
			},
		},
		{
			name: "only non-date files",
			files: []fileSpec{
				{name: ".meta.json", data: []byte(`{"name":"Test"}`)},
				{name: "readme.txt", data: []byte("hi")},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Store{Root: t.TempDir()}
			dir := filepath.Join(s.Root, "src")
			if err := os.MkdirAll(dir, 0o750); err != nil {
				t.Fatal(err)
			}
			for _, f := range tc.files {
				p := filepath.Join(dir, f.name)
				if f.symlinkTo != "" {
					if err := os.Symlink(f.symlinkTo, p); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.WriteFile(p, f.data, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			list := s.List("src")
			got, ok := s.Newest("src")
			if len(list) == 0 {
				if ok {
					t.Fatalf("Newest = %+v, true; want false (List is empty)", got)
				}
				return
			}
			want := list[len(list)-1]
			if !ok {
				t.Fatalf("Newest returned false; want %+v", want)
			}
			if got != want {
				t.Errorf("Newest = %+v, want %+v (last of List)", got, want)
			}
		})
	}
}

func mustDay(s string) time.Time {
	d, _ := time.Parse("2006-01-02", s)
	return d.UTC()
}

func TestSourceIDValidationAndJunkDirsIgnored(t *testing.T) {
	s := &Store{Root: t.TempDir()}

	for _, bad := range []string{"", "../etc", "NY-NYT", "my_paper", "a..b", ".hidden", "bra^pe-jdc"} {
		if _, err := s.Put(bad, ed("2026-06-30", "pdf")); err == nil {
			t.Errorf("Put(%q) succeeded, want error", bad)
		}
		if bad != "" {
			if err := s.SetName(bad, "Bad"); err == nil {
				t.Errorf("SetName(%q) succeeded, want error", bad)
			}
		}
		if s.Has(bad, mustDay("2026-06-30")) {
			t.Errorf("Has(%q) = true, want false", bad)
		}
		if _, ok := s.Get(bad, mustDay("2026-06-30")); ok {
			t.Errorf("Get(%q) = true, want false", bad)
		}
		if _, ok := s.Newest(bad); ok {
			t.Errorf("Newest(%q) = true, want false", bad)
		}
	}

	// Junk directories with non-SourceID names must be ignored by SourceIDs,
	// Index, NewestAny, and Prune.
	if _, err := s.Put("ny-nyt", ed("2026-06-30", "valid")); err != nil {
		t.Fatal(err)
	}
	junkFile := filepath.Join(s.Root, "Bad_Dir", "20200101.pdf")
	if err := os.MkdirAll(filepath.Dir(junkFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(junkFile, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	ids := s.SourceIDs()
	if len(ids) != 1 || ids[0] != "ny-nyt" {
		t.Errorf("SourceIDs = %v, want [ny-nyt]", ids)
	}
	idx := s.Index()
	if len(idx) != 1 || len(idx["ny-nyt"]) != 1 {
		t.Errorf("Index = %v, want only ny-nyt", idx)
	}
	if removed, err := s.Prune(24*time.Hour, mustDay("2026-07-01")); err != nil || removed != 0 {
		t.Errorf("Prune = (%d, %v), want (0, nil)", removed, err)
	}
	if _, err := os.Stat(junkFile); err != nil {
		t.Errorf("Prune touched junk directory file: %v", err)
	}
}

func TestUnifiedExtensionPrecedenceAndIndex(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.Root, "ny-nyt")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Put both PNG and PDF on the same day, plus an uppercase JPG on another day.
	for name, body := range map[string]string{
		"20260628.JPG": "jpg28",
		"20260630.png": "png30",
		"20260630.pdf": "pdf30",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	got30, ok := s.Get("ny-nyt", mustDay("2026-06-30"))
	if !ok || got30.Media != source.MediaPDF || filepath.Base(got30.Path) != "20260630.pdf" {
		t.Errorf("Get(20260630) = %+v (%v), want 20260630.pdf", got30, ok)
	}
	got28, ok := s.Get("ny-nyt", mustDay("2026-06-28"))
	if !ok || got28.Media != source.MediaImage || filepath.Base(got28.Path) != "20260628.JPG" {
		t.Errorf("Get(20260628) = %+v (%v), want 20260628.JPG", got28, ok)
	}
	newest, ok := s.Newest("ny-nyt")
	if !ok || newest != got30 {
		t.Errorf("Newest = %+v, want %+v (PDF preferred over PNG)", newest, got30)
	}
	idx := s.Index()
	entries := idx["ny-nyt"]
	if len(entries) != 2 || entries[0].Date != mustDay("2026-06-28") || entries[1] != got30 {
		t.Errorf("Index[ny-nyt] = %+v, want [20260628.JPG, 20260630.pdf]", entries)
	}

	// Put invalidates cached index immediately.
	if _, err := s.Put("ny-nyt", ed("2026-07-01", "pdf01")); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Index()["ny-nyt"]); got != 3 {
		t.Errorf("Index len after Put = %d, want 3", got)
	}
}

func TestOpenPDF_ConfinedAndRejectsImagesAndSymlinkEscape(t *testing.T) {
	s := &Store{Root: t.TempDir()}

	if _, err := s.Put("ny-nyt", ed("2026-06-30", "%PDF-1.7-body")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put("img-only", source.Edition{
		Date: mustDay("2026-06-30"), Media: source.MediaImage, Data: []byte("not-a-pdf"),
	}); err != nil {
		t.Fatal(err)
	}

	// Regular PDF opens cleanly.
	f, fi, err := s.OpenPDF("ny-nyt", mustDay("2026-06-30"))
	if err != nil {
		t.Fatalf("OpenPDF(ny-nyt): %v", err)
	}
	_ = f.Close()
	if fi.Size() != int64(len("%PDF-1.7-body")) {
		t.Errorf("OpenPDF size = %d, want %d", fi.Size(), len("%PDF-1.7-body"))
	}

	// Image-only edition must return os.ErrNotExist.
	if f, _, err := s.OpenPDF("img-only", mustDay("2026-06-30")); !os.IsNotExist(err) {
		if f != nil {
			_ = f.Close()
		}
		t.Errorf("OpenPDF(img-only) err = %v, want os.ErrNotExist", err)
	}

	// Symlink escaping archive root must be rejected by os.Root.
	outside := filepath.Join(t.TempDir(), "secret.pdf")
	if err := os.WriteFile(outside, []byte("secret-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeDir := filepath.Join(s.Root, "escape")
	if err := os.MkdirAll(escapeDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(escapeDir, "20260630.pdf")); err != nil {
		t.Fatal(err)
	}
	if f, _, err := s.OpenPDF("escape", mustDay("2026-06-30")); !os.IsNotExist(err) {
		if f != nil {
			_ = f.Close()
		}
		t.Fatalf("OpenPDF(escape) err = %v, want os.ErrNotExist", err)
	}
}

func TestIndex_ConsistentWithGetOnEmptyFilesAndDanglingSymlinks(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.Root, "ny-nyt")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Valid PNG on June 30 alongside a 0-byte same-day PDF, plus a 0-byte newer
	// PDF on July 1 and a dangling symlink on July 2.
	if err := os.WriteFile(filepath.Join(dir, "20260630.png"), []byte("png30"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "20260630.pdf"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "20260701.pdf"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent/edition.pdf", filepath.Join(dir, "20260702.pdf")); err != nil {
		t.Fatal(err)
	}

	idx := s.Index()
	entries := idx["ny-nyt"]
	if len(entries) != 1 {
		t.Fatalf("Index[ny-nyt] = %+v, want 1 usable entry (20260630.png)", entries)
	}
	got, ok := s.Get("ny-nyt", mustDay("2026-06-30"))
	if !ok || entries[0] != got || got.Media != source.MediaImage {
		t.Errorf("Index[0]=%+v vs Get=%+v (ok=%v), want matching MediaImage", entries[0], got, ok)
	}
	newest, ok := s.Newest("ny-nyt")
	if !ok || newest != got {
		t.Errorf("Newest = %+v (ok=%v), want %+v", newest, ok, got)
	}

	// External file drop (not through Put) must become visible in Index().
	if err := os.WriteFile(filepath.Join(dir, "20260703.pdf"), []byte("%PDF-ext"), 0o600); err != nil {
		t.Fatal(err)
	}
	idx2 := s.Index()
	if len(idx2["ny-nyt"]) != 2 || idx2["ny-nyt"][1].Date != mustDay("2026-07-03") {
		t.Errorf("external file drop not visible in Index: %+v", idx2["ny-nyt"])
	}
}

func TestHistoricalELOOPDoesNotDisableValidLookups(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("self-referential symlink test is Unix-only")
	}
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.Root, "ny-nyt")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "20260629.pdf"), filepath.Join(dir, "20260629.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "20260630.pdf"), []byte("%PDF-ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, ok := s.Get("ny-nyt", mustDay("2026-06-30"))
	if !ok || got.Date != mustDay("2026-06-30") {
		t.Fatalf("Get(20260630) = (%+v, %v), want valid edition despite ELOOP sibling", got, ok)
	}
	newest, ok := s.Newest("ny-nyt")
	if !ok || newest.Date != mustDay("2026-06-30") {
		t.Fatalf("Newest = (%+v, %v), want 20260630", newest, ok)
	}
	idx, srcErrs, rootErr := s.IndexChecked()
	if rootErr != nil {
		t.Fatalf("IndexChecked rootErr = %v", rootErr)
	}
	if len(idx["ny-nyt"]) != 1 || idx["ny-nyt"][0].Date != mustDay("2026-06-30") {
		t.Errorf("IndexChecked[ny-nyt] = %+v, want [20260630]", idx["ny-nyt"])
	}
	if srcErrs["ny-nyt"] == nil {
		t.Error("IndexChecked did not record non-ENOENT ELOOP error for conservative pruning")
	}
}

func TestIndex_DetectsInPlaceFillOfPreviouslyEmptyFile(t *testing.T) {
	s := &Store{Root: t.TempDir()}
	dir := filepath.Join(s.Root, "ny-nyt")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "20260630.pdf")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Backdate directory mtime past racyCleanWindow so cache hit path is exercised.
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Index()["ny-nyt"]); got != 0 {
		t.Fatalf("initial Index len = %d, want 0 for empty file", got)
	}
	// Fill the existing file in place (dir mtime unchanged).
	if err := os.WriteFile(p, []byte("%PDF-filled"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if got := len(s.Index()["ny-nyt"]); got != 1 {
		t.Fatalf("Index len after in-place fill = %d, want 1", got)
	}
}
