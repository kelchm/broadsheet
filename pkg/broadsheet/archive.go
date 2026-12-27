package broadsheet

import (
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/kelchm/broadsheet/internal/archive"
	"github.com/kelchm/broadsheet/internal/source"
)

// ArchiveFile is an open read-only file handle to an archived artifact (such as
// a raw PDF) or a generated JPEG thumbnail, ready for streaming via
// http.ServeContent. Callers must close File when done.
type ArchiveFile struct {
	File     *os.File
	SourceID string
	Date     time.Time
	ModTime  time.Time
	Size     int64
	ETag     string
}

func pdfETag(sourceID string, date time.Time, size int64, mtime time.Time) string {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "pdf|%s|%s|%d|%d",
		sourceID, date.UTC().Format("20060102"), size, mtime.UTC().UnixNano())
	return fmt.Sprintf("%q", strconv.FormatUint(h.Sum64(), 16))
}

func dayInt(t time.Time) int {
	u := t.UTC()
	return u.Year()*10000 + int(u.Month())*100 + u.Day()
}

// OpenPDF opens the raw archived PDF for (sourceID, date) confined within the
// archive directory via os.Root, verifying the target is a non-empty regular
// file. Returns ErrEditionNotFound for missing, image-only, or escaping-symlink
// editions so PNG bytes or external files are never served as application/pdf.
func (p *Engine) OpenPDF(sourceID string, date time.Time) (*ArchiveFile, error) {
	if !source.ValidID(sourceID) || !p.knownSource(sourceID) {
		return nil, fmt.Errorf("%w: %q", ErrUnknownSource, sourceID)
	}
	if date.IsZero() {
		return nil, fmt.Errorf("%w: empty date", ErrEditionNotFound)
	}
	f, fi, err := p.archive.OpenPDF(sourceID, date)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s has no PDF edition for %s",
				ErrEditionNotFound, sourceID, date.UTC().Format("20060102"))
		}
		return nil, fmt.Errorf("broadsheet: open pdf: %w", err)
	}
	day := time.Date(date.UTC().Year(), date.UTC().Month(), date.UTC().Day(), 0, 0, 0, 0, time.UTC)
	mtime := fi.ModTime().UTC()
	return &ArchiveFile{
		File:     f,
		SourceID: sourceID,
		Date:     day,
		ModTime:  mtime,
		Size:     fi.Size(),
		ETag:     pdfETag(sourceID, day, fi.Size(), mtime),
	}, nil
}

// ArchivePageRequest selects a date-descending page of archived editions.
type ArchivePageRequest struct {
	// SourceID optionally restricts the page to a single source.
	SourceID string
	// Before is an optional UTC day cursor. When Inclusive is false (the
	// default for infinite-scroll pagination), only dates strictly older than
	// Before are returned; when Inclusive is true (date jump), Before itself is
	// included.
	Before    time.Time
	Inclusive bool
	// Limit bounds the number of days returned. <=0 uses the default (10 days
	// across all papers, or 30 editions for a single paper); values above 60
	// are clamped to 60.
	Limit int
}

// ArchiveSourceSummary describes one source represented in the archive.
type ArchiveSourceSummary struct {
	ID       string
	Name     string
	Count    int
	Earliest time.Time
	Latest   time.Time
	Enabled  bool
}

// ArchiveEdition is one archived front page returned in an ArchivePage.
type ArchiveEdition struct {
	SourceID   string
	SourceName string
	Date       time.Time
	Media      source.MediaType
	HasThumb   bool
}

// ArchiveDay groups one UTC day's archived editions and any missing active
// sources for the archive browser.
type ArchiveDay struct {
	Date     time.Time
	Editions []ArchiveEdition
	Missing  []ArchiveSourceSummary
}

// ArchivePage is one date-descending page of the archive browser.
type ArchivePage struct {
	Days          []ArchiveDay
	Sources       []ArchiveSourceSummary
	TotalEditions int
	TotalDays     int
	Earliest      time.Time
	Latest        time.Time
	HasMore       bool
	NextBefore    time.Time
}

// ArchivePage returns a paginated, date-descending slice of the archive built
// from the in-memory archive index. Exact thumbnail readiness is verified only
// for the editions on the returned page; missing thumbnails are queued for
// background generation.
func (p *Engine) ArchivePage(req ArchivePageRequest) ArchivePage {
	idx := p.archive.Index()
	if len(idx) == 0 {
		return ArchivePage{}
	}

	names := make(map[string]string)
	if cat, err := p.Catalog(); err == nil {
		for _, c := range cat {
			names[c.ID] = c.Name
		}
	}
	enabled := make(map[string]bool)
	for _, s := range p.getSources() {
		enabled[s.ID] = true
		if names[s.ID] == "" && s.DisplayName != "" {
			names[s.ID] = s.DisplayName
		}
	}

	resolveName := func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		if n := p.ArchiveName(id); n != "" {
			return n
		}
		return id
	}

	sources := make([]ArchiveSourceSummary, 0, len(idx))
	sourceMap := make(map[string]ArchiveSourceSummary, len(idx))
	for id, entries := range idx {
		if len(entries) == 0 {
			continue
		}
		s := ArchiveSourceSummary{
			ID:       id,
			Name:     resolveName(id),
			Count:    len(entries),
			Earliest: entries[0].Date,
			Latest:   entries[len(entries)-1].Date,
			Enabled:  enabled[id],
		}
		sources = append(sources, s)
		sourceMap[id] = s
	}
	sort.Slice(sources, func(i, j int) bool {
		if sources[i].Name != sources[j].Name {
			return sources[i].Name < sources[j].Name
		}
		return sources[i].ID < sources[j].ID
	})

	page := ArchivePage{Sources: sources}

	// Key days by integer YYYYMMDD to avoid formatting every date in multi-year
	// archives on each scroll request.
	byDay := make(map[int][]archive.Entry)
	dayTimes := make(map[int]time.Time)

	addEntries := func(entries []archive.Entry) {
		for _, e := range entries {
			k := dayInt(e.Date)
			byDay[k] = append(byDay[k], e)
			dayTimes[k] = e.Date
			page.TotalEditions++
		}
	}
	if req.SourceID != "" {
		if entries, ok := idx[req.SourceID]; ok {
			addEntries(entries)
		}
	} else {
		for _, s := range sources {
			addEntries(idx[s.ID])
		}
	}

	if len(byDay) == 0 {
		return page
	}

	allDays := make([]time.Time, 0, len(dayTimes))
	for _, d := range dayTimes {
		allDays = append(allDays, d)
	}
	sort.Slice(allDays, func(i, j int) bool { return allDays[i].After(allDays[j]) })

	page.TotalDays = len(allDays)
	page.Latest = allDays[0]
	page.Earliest = allDays[len(allDays)-1]

	// Apply cursor filter.
	start := 0
	if !req.Before.IsZero() {
		cursor := time.Date(req.Before.UTC().Year(), req.Before.UTC().Month(), req.Before.UTC().Day(), 0, 0, 0, 0, time.UTC)
		for start < len(allDays) {
			d := allDays[start]
			if req.Inclusive {
				if !d.After(cursor) {
					break
				}
			} else {
				if d.Before(cursor) {
					break
				}
			}
			start++
		}
	}

	limit := req.Limit
	if limit <= 0 {
		if req.SourceID != "" {
			limit = 30
		} else {
			limit = 10
		}
	}
	if limit > 60 {
		limit = 60
	}

	// Walk days starting at start until we collect `limit` non-empty usable
	// days (or exhaust allDays), so an in-place truncated day never strands
	// older valid editions behind an empty chunk.
	master := WidthMaster(p.cfg)
	thumbsBySrc := make(map[string]map[string]struct{})
	plansBySrc := make(map[string]cropPlan)
	ensureSrcMeta := func(sourceID string) {
		if _, seen := thumbsBySrc[sourceID]; !seen {
			thumbsBySrc[sourceID] = p.existingThumbFiles(sourceID)
			plansBySrc[sourceID] = p.resolveCrop(sourceID)
		}
	}

	nowUTC := p.now().UTC()
	todayUTC := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)

	days := make([]ArchiveDay, 0, limit)
	idxDay := start
	for idxDay < len(allDays) && len(days) < limit {
		d := allDays[idxDay]
		idxDay++

		entries := byDay[dayInt(d)]
		editions := make([]ArchiveEdition, 0, len(entries))
		present := make(map[string]bool, len(entries))
		for _, e := range entries {
			srcInfo, err := os.Stat(e.Path)
			if err != nil || !srcInfo.Mode().IsRegular() || srcInfo.Size() == 0 {
				// An in-place truncation or removal doesn't update dir mtime;
				// fall back to Get (which also invalidates the cached source
				// dir and selects any valid sibling extension on that date).
				cur, ok := p.archive.Get(e.SourceID, e.Date)
				if !ok {
					if page.TotalEditions > 0 {
						page.TotalEditions--
					}
					continue
				}
				srcInfo, err = os.Stat(cur.Path)
				if err != nil || !srcInfo.Mode().IsRegular() || srcInfo.Size() == 0 {
					continue
				}
				e = cur
			}
			ensureSrcMeta(e.SourceID)
			present[e.SourceID] = true
			hash := thumbVariantHash(e, srcInfo, master, plansBySrc[e.SourceID].token)
			wantName := thumbFileName(e.Date, srcInfo.ModTime().UTC(), hash)
			_, hasThumb := thumbsBySrc[e.SourceID][wantName]
			if !hasThumb {
				p.QueueThumbnail(e.SourceID, e.Date)
			}
			editions = append(editions, ArchiveEdition{
				SourceID:   e.SourceID,
				SourceName: sourceMap[e.SourceID].Name,
				Date:       e.Date,
				Media:      e.Media,
				HasThumb:   hasThumb,
			})
		}
		if len(editions) == 0 {
			continue
		}
		sort.Slice(editions, func(i, j int) bool {
			if editions[i].SourceName != editions[j].SourceName {
				return editions[i].SourceName < editions[j].SourceName
			}
			return editions[i].SourceID < editions[j].SourceID
		})

		var missing []ArchiveSourceSummary
		// Suppress missing-edition gaps for today (UTC) because papers in later
		// timezones may simply not have published yet.
		if req.SourceID == "" && d.Before(todayUTC) {
			for _, s := range sources {
				if present[s.ID] {
					continue
				}
				if d.Before(s.Earliest) {
					continue
				}
				if !s.Enabled && d.After(s.Latest) {
					continue
				}
				missing = append(missing, s)
			}
		}

		days = append(days, ArchiveDay{
			Date:     d,
			Editions: editions,
			Missing:  missing,
		})
	}
	if idxDay < len(allDays) && len(days) > 0 {
		page.HasMore = true
		page.NextBefore = days[len(days)-1].Date
	}
	page.Days = days
	return page
}
