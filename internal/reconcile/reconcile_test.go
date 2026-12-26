package reconcile

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/kelchm/broadsheet/internal/archive"
	"github.com/kelchm/broadsheet/internal/cache"
	"github.com/kelchm/broadsheet/internal/source"
	"github.com/kelchm/broadsheet/internal/store"
)

type fakeProvider struct {
	editions []source.Edition
	versions map[string]string
	err      error
	calls    int
}

func (f *fakeProvider) Poll(_ context.Context, _ source.Deps, _ map[string]string, _ time.Time) (
	[]source.Edition, map[string]string, error) {
	f.calls++
	return f.editions, f.versions, f.err
}

func newReconciler(t *testing.T, srcs []source.Source) (*Reconciler, *archive.Store, *cache.Store) {
	t.Helper()
	dir := t.TempDir()
	store, err := cache.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)
	return &Reconciler{
		Sources:          srcs,
		Archive:          arch,
		Store:            store,
		ArchiveRetention: 14 * 24 * time.Hour,
		EventRetention:   30 * 24 * time.Hour,
		Now:              func() time.Time { return now },
	}, arch, store
}

func TestReconcileOnce_ArchivesAndPersists(t *testing.T) {
	prov := &fakeProvider{
		editions: []source.Edition{{
			Date:  time.Date(2026, 6, 30, 5, 0, 0, 0, time.UTC),
			Media: source.MediaPDF, Data: []byte("PDF"), Version: "e30",
		}},
		versions: map[string]string{"url30": "e30"},
	}
	src := source.Source{ID: "ny-nyt", DisplayName: "The New York Times", Provider: prov}
	r, arch, store := newReconciler(t, []source.Source{src})

	r.ReconcileOnce(context.Background())

	if _, ok := arch.Newest("ny-nyt"); !ok {
		t.Error("expected an archived edition after reconcile")
	}
	if v := store.Versions("ny-nyt"); v["url30"] != "e30" {
		t.Errorf("versions not persisted: %v", v)
	}
	if rec := store.Snapshot().Sources["ny-nyt"]; rec.LastFetchOK == nil {
		t.Error("expected LastFetchOK recorded after storing an edition")
	}
	// The archive is stamped with the display name so its history stays labeled
	// after the paper leaves the catalog.
	if got := arch.Name("ny-nyt"); got != "The New York Times" {
		t.Errorf("archive label = %q, want the source's display name", got)
	}
}

func TestReconcileOnce_PollErrorRecordsFailure(t *testing.T) {
	prov := &fakeProvider{err: errors.New("upstream down")}
	src := source.Source{ID: "ny-nyt", Provider: prov}
	r, arch, store := newReconciler(t, []source.Source{src})

	r.ReconcileOnce(context.Background())

	if _, ok := arch.Newest("ny-nyt"); ok {
		t.Error("no edition should be archived on poll error")
	}
	rec := store.Snapshot().Sources["ny-nyt"]
	if rec.LastFetchError == nil || rec.LastErrorMsg == "" {
		t.Errorf("expected failure recorded, got %+v", rec)
	}
}

func TestReconcileSource_PutFailureRevertsTokenAndRecordsFailure(t *testing.T) {
	// A zero-date edition is rejected by archive.Put. Its fresh ETag must NOT
	// be carried forward (or the next poll 304s past the edition forever), and
	// the failure must be visible in health.
	prov := &fakeProvider{
		editions: []source.Edition{{
			// zero Date -> archive.Put error
			Media: source.MediaPDF, Data: []byte("PDF"), Version: "e-new",
		}},
		versions: map[string]string{"url30": "e-new", "url29": "e29"},
	}
	src := source.Source{ID: "ny-nyt", Provider: prov}
	r, arch, store := newReconciler(t, []source.Source{src})

	// Seed a previously-seen token for url30 so we can observe the revert.
	if err := store.SetVersions("ny-nyt", map[string]string{"url30": "e-old"}); err != nil {
		t.Fatalf("SetVersions: %v", err)
	}

	r.ReconcileOnce(context.Background())

	if _, ok := arch.Newest("ny-nyt"); ok {
		t.Error("zero-date edition must not be archived")
	}
	v := store.Versions("ny-nyt")
	if v["url30"] != "e-old" {
		t.Errorf("url30 token = %q, want reverted e-old (burning e-new loses the edition)", v["url30"])
	}
	if v["url29"] != "e29" {
		t.Errorf("url29 token = %q, want e29 (unrelated tokens still carry forward)", v["url29"])
	}
	rec := store.Snapshot().Sources["ny-nyt"]
	if rec.LastFetchError == nil || rec.LastErrorMsg == "" {
		t.Errorf("expected put failure recorded in health, got %+v", rec)
	}
}

func TestReconcileSource_PutFailureWithNoPriorTokenDropsKey(t *testing.T) {
	prov := &fakeProvider{
		editions: []source.Edition{{
			Media: source.MediaPDF, Data: []byte("PDF"), Version: "e-new",
		}},
		versions: map[string]string{"url30": "e-new"},
	}
	src := source.Source{ID: "ny-nyt", Provider: prov}
	r, _, store := newReconciler(t, []source.Source{src})

	r.ReconcileOnce(context.Background())

	if v := store.Versions("ny-nyt"); v["url30"] != "" {
		t.Errorf("url30 token = %q, want dropped so the next poll re-fetches", v["url30"])
	}
}

func TestReconcileOnce_NoEditionsIsNotFailure(t *testing.T) {
	// All-304 poll: no editions, no error. Health should be untouched (neither
	// success nor failure), versions still carried forward.
	prov := &fakeProvider{versions: map[string]string{"url30": "e30"}}
	src := source.Source{ID: "ny-nyt", Provider: prov}
	r, _, store := newReconciler(t, []source.Source{src})

	r.ReconcileOnce(context.Background())

	rec := store.Snapshot().Sources["ny-nyt"]
	if rec.LastFetchError != nil {
		t.Error("a clean no-op poll must not record a failure")
	}
	if store.Versions("ny-nyt")["url30"] != "e30" {
		t.Error("versions should carry forward on a no-op poll")
	}
}

func TestReconcileOnce_DecoupledRetentions(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "broadsheet.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	arch := &archive.Store{Root: filepath.Join(dir, "archive")}
	now := time.Date(2026, 6, 30, 12, 0, 0, 0, time.UTC)

	// Seed an ancient archived PDF (2 years old) and three fetch events:
	// 45d (prunable at 30d), 20d (survives 30d, would be pruned at 14d), and today.
	if _, err := arch.Put("ny-nyt", source.Edition{
		Date:  time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC),
		Media: source.MediaPDF, Data: []byte("%PDF-old"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordPoll("ny-nyt", now.AddDate(0, 0, -45)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordPoll("ny-nyt", now.AddDate(0, 0, -20)); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordPoll("ny-nyt", now); err != nil {
		t.Fatal(err)
	}

	var cachePrunedAt time.Time
	r := &Reconciler{
		Archive:          arch,
		Store:            st,
		ArchiveRetention: 0, // infinite archive retention
		EventRetention:   30 * 24 * time.Hour,
		PruneCacheFn: func(_ context.Context, ts time.Time) (int, error) {
			cachePrunedAt = ts
			return 2, nil
		},
		Now: func() time.Time { return now },
	}
	r.ReconcileOnce(context.Background())

	if !arch.Has("ny-nyt", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Error("ancient archived PDF must survive when ArchiveRetention <= 0")
	}
	if !cachePrunedAt.Equal(now) {
		t.Errorf("PruneCacheFn called with %v, want %v", cachePrunedAt, now)
	}
	// Verify the 45-day-old poll was pruned while the 20-day-old poll survived 30d.
	if n, err := st.PruneFetchEvents(30*24*time.Hour, now); err != nil || n != 0 {
		t.Errorf("old fetch_events should already have been pruned; remaining prunable = %d, err = %v", n, err)
	}
	if n, err := st.PruneFetchEvents(14*24*time.Hour, now); err != nil || n != 1 {
		t.Errorf("20-day-old poll should have survived 30d prune; prunable at 14d = %d, err = %v", n, err)
	}
}
