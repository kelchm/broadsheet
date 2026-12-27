package main

// The admin UI: server-rendered pages and htmx fragments over the same engine
// the JSON API uses. Hypermedia-first — server state is the only state; the
// few interactive behaviors (row toggle/refresh, health auto-refresh) are
// declarative htmx swaps of server-rendered fragments. htmx 2.0.9 is vendored
// via go:embed; there is no build step.

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kelchm/broadsheet/internal/buildinfo"
	"github.com/kelchm/broadsheet/internal/source"
	"github.com/kelchm/broadsheet/pkg/broadsheet"
)

//go:embed web/templates/*.html web/static/*
var webFS embed.FS

var uiTmpl = template.Must(template.ParseFS(webFS, "web/templates/*.html"))

// staticHandler serves the embedded assets with a day of caching — they only
// change with a new binary, and the binary restart busts nothing that matters.
func staticHandler() http.Handler {
	sub, err := fs.Sub(webFS, "web/static")
	if err != nil {
		panic(err) // embedded path; a failure is a build defect
	}
	files := http.FileServerFS(sub)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Assets only — no directory listings.
		if r.URL.Path == "" || strings.HasSuffix(r.URL.Path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		files.ServeHTTP(w, r)
	})
}

const adminCookie = "broadsheet_admin"

// cookieValue derives what the admin cookie stores: a digest, so the cookie
// jar never holds the reusable master secret itself.
func cookieValue(token string) string {
	sum := sha256.Sum256([]byte("broadsheet-admin:" + token))
	return hex.EncodeToString(sum[:])
}

// sameOriginOK rejects cross-site-shaped mutations (plain-form CSRF): browsers
// send Sec-Fetch-Site and/or Origin on cross-origin POSTs; non-browser clients
// send neither and pass. Defense-in-depth that also covers the no-token
// default, where there is no credential to forget to send.
func sameOriginOK(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if !strings.HasSuffix(origin, "://"+r.Host) {
			return false
		}
	}
	return true
}

// uiAuth gates mutating UI routes the same way the JSON API is gated, but
// browser-shaped: a bearer header still works, and so does a cookie planted by
// visiting any /admin page with ?token=<token> once. SameSite=Strict keeps
// cross-origin pages from riding the cookie (CSRF). No token configured = open
// (trusted-network default).
func uiAuth(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !sameOriginOK(r) {
				http.Error(w, "cross-origin mutation rejected", http.StatusForbidden)
				return
			}
			if token == "" {
				next.ServeHTTP(w, r)
				return
			}
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			if c, err := r.Cookie(adminCookie); err == nil &&
				subtle.ConstantTimeCompare([]byte(c.Value), []byte(cookieValue(token))) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "unauthorized: pass ?token= once to set the admin cookie, or send the bearer token", http.StatusUnauthorized)
		})
	}
}

// plantAdminCookie turns a valid ?token= query into the SameSite=Strict admin
// cookie. Applied to the (open) page routes so a bookmarked /admin?token=…
// enables the mutation buttons.
func plantAdminCookie(token string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if token != "" {
				if q := r.URL.Query().Get("token"); q != "" &&
					subtle.ConstantTimeCompare([]byte(q), []byte(token)) == 1 {
					// Secure only when the request arrived over TLS: forcing it
					// would silently break plain-HTTP homelab deployments. The
					// value is a digest, never the raw secret.
					http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure is set when TLS is present; HttpOnly+SameSite always
						Name: adminCookie, Value: cookieValue(token), Path: "/admin",
						HttpOnly: true, SameSite: http.SameSiteStrictMode,
						Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
					})
					// Strip the secret out of the address bar, history, and any
					// fronting proxy's access-log request line.
					if r.Method == http.MethodGet {
						q := r.URL.Query()
						q.Del("token")
						target := r.URL.Path // relative: our own /admin route path, never a foreign host
						if enc := q.Encode(); enc != "" {
							target += "?" + enc
						}
						http.Redirect(w, r, target, http.StatusSeeOther) //nolint:gosec // G710: same-page relative redirect (path from our own matched route, no scheme/host)
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// paperRow is the view model for one catalog row (papers page + fragments).
type paperRow struct {
	ID, Name, Location string
	Search             string
	ThumbURL           string
	Enabled            bool
	LastPoll           string
	LastEdition        string
	Err                string
	ErrDetail          string
}

// ago humanizes a timestamp for the health tables.
func ago(t *time.Time) string {
	if t == nil {
		return ""
	}
	d := time.Since(*t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// paperRows assembles view models for the full catalog (or a single ID).
func paperRows(p *broadsheet.Engine, onlyID string) ([]paperRow, error) {
	cat, err := p.Catalog()
	if err != nil {
		return nil, err
	}
	health := p.HealthSnapshot().Sources
	rows := make([]paperRow, 0, len(cat))
	for _, c := range cat {
		if onlyID != "" && c.ID != onlyID {
			continue
		}
		h := health[c.ID]
		row := paperRow{
			ID: c.ID, Name: c.Name, Location: c.Location,
			Search:   strings.ToLower(c.Name + " " + c.Location + " " + c.ID),
			Enabled:  c.Enabled,
			LastPoll: ago(h.LastPollOK),
		}
		if h.LastFetchOK != nil {
			row.LastEdition = ago(h.LastFetchOK)
		}
		if c.Enabled {
			if date, ready := p.LatestThumbnailReady(c.ID); ready {
				row.ThumbURL = fmt.Sprintf("/paper/%s/%s.thumb.jpg", c.ID, date.UTC().Format("20060102"))
			}
		}
		if h.LastError != "" {
			row.Err = "error"
			row.ErrDetail = h.LastError
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func renderUI(w http.ResponseWriter, name string, data any) {
	// Buffer first: streaming straight to the ResponseWriter commits a 200
	// before a template error can surface as a 500.
	var buf bytes.Buffer
	if err := uiTmpl.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Inline page scripts need 'unsafe-inline'; the win is blocking anything remote.
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self'; img-src 'self'")
	_, _ = w.Write(buf.Bytes())
}

func handleUIStatus(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		rows, err := enabledRows(p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		cat, err := p.Catalog()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderUI(w, "page_status", map[string]any{
			"Version": buildinfo.Version, "Commit": buildinfo.Commit,
			"Ready": p.Ready(), "Enabled": len(p.ListSources()), "CatalogSize": len(cat),
			"Rows": rows,
		})
	}
}

func enabledRows(p *broadsheet.Engine) ([]paperRow, error) {
	all, err := paperRows(p, "")
	if err != nil {
		return nil, err
	}
	out := all[:0]
	for _, r := range all {
		if r.Enabled {
			out = append(out, r)
		}
	}
	return out, nil
}

func handleUIHealthFragment(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		rows, err := enabledRows(p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderUI(w, "health_table", rows)
	}
}

func handleUIPapers(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		rows, err := paperRows(p, "")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		enabled := 0
		for _, r := range rows {
			if r.Enabled {
				enabled++
			}
		}
		renderUI(w, "page_papers", map[string]any{
			"Rows": rows, "Enabled": enabled, "Total": len(rows),
		})
	}
}

func handleUIBuilder(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		rows, err := enabledRows(p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		renderUI(w, "page_builder", map[string]any{"Enabled": rows})
	}
}

// renderRow re-renders one paper row after a mutation (the htmx swap target).
func renderRow(w http.ResponseWriter, p *broadsheet.Engine, id string) {
	rows, err := paperRows(p, id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(rows) == 0 {
		http.Error(w, "unknown source", http.StatusNotFound)
		return
	}
	renderUI(w, "paper_row", rows[0])
}

func handleUIToggle(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// The rendered button carries the explicit target state (?to=), so a
		// double-click or a concurrent click is idempotent rather than a
		// read-modify-write race that flips twice.
		to := r.URL.Query().Get("to") == "true"
		id := chi.URLParam(r, "id")
		if err := p.SetSourceEnabled(id, to); err != nil {
			writeEngineError(w, err)
			return
		}
		renderRow(w, p, id)
	}
}

func handleUIRefresh(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if err := p.Refresh(r.Context(), id); err != nil {
			writeEngineError(w, err)
			return
		}
		renderRow(w, p, id)
	}
}

// archiveCardVM is one edition card in the vertical archive browser.
type archiveCardVM struct {
	SourceID   string
	SourceName string
	Date       string // YYYYMMDD
	DateLabel  string // Mon, Jan 2, 2006
	ShortDate  string // Jan 2, 2006
	IsPDF      bool
	OpenURL    string // raw PDF for PDF editions, full PNG for image editions
	PNGURL     string // cropped rendered PNG
	ThumbURL   string // static 320px grayscale JPEG thumbnail
	HasThumb   bool
}

type archiveDayVM struct {
	Date         string
	Heading      string
	Count        int
	Expected     int
	Cards        []archiveCardVM
	MissingNames []string
}

type archiveSourceVM struct {
	ID       string
	Name     string
	Count    int
	Selected bool
}

type archiveChunkVM struct {
	SingleSource bool
	Source       string
	Days         []archiveDayVM
	Cards        []archiveCardVM
	HasMore      bool
	NextURL      string
	FallbackURL  string
}

type archivePageVM struct {
	Chunk         archiveChunkVM
	Sources       []archiveSourceVM
	SelectedID    string
	SelectedName  string
	JumpDate      string // YYYY-MM-DD for <input type="date">
	Filtered      bool
	TotalEditions int
	TotalDays     int
	DateSpan      string
}

func parseArchiveDateParam(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 8 {
		if t, err := time.Parse("20060102", raw); err == nil {
			return t.UTC(), nil
		}
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("invalid date %q (want YYYY-MM-DD or YYYYMMDD)", raw)
}

func parseArchiveRequest(r *http.Request) (broadsheet.ArchivePageRequest, string, error) {
	q := r.URL.Query()
	srcID := strings.TrimSpace(q.Get("source"))
	if srcID != "" && !source.ValidID(srcID) {
		return broadsheet.ArchivePageRequest{}, "", fmt.Errorf("invalid source %q", srcID)
	}
	req := broadsheet.ArchivePageRequest{
		SourceID: srcID,
	}
	var jumpDate string
	if rawDate := strings.TrimSpace(q.Get("date")); rawDate != "" {
		t, err := parseArchiveDateParam(rawDate)
		if err != nil {
			return req, "", err
		}
		req.Before = t
		req.Inclusive = true
		jumpDate = t.Format("2006-01-02")
	} else if rawBefore := strings.TrimSpace(q.Get("before")); rawBefore != "" {
		t, err := parseArchiveDateParam(rawBefore)
		if err != nil {
			return req, "", err
		}
		req.Before = t
		req.Inclusive = false
	}
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n <= 0 {
			return req, "", fmt.Errorf("invalid limit %q (want positive integer)", rawLimit)
		}
		req.Limit = n
	}
	return req, jumpDate, nil
}

func buildArchiveChunk(page broadsheet.ArchivePage, req broadsheet.ArchivePageRequest) archiveChunkVM {
	chunk := archiveChunkVM{
		SingleSource: req.SourceID != "",
		Source:       req.SourceID,
		HasMore:      page.HasMore,
	}
	if page.HasMore {
		q := url.Values{}
		q.Set("before", page.NextBefore.UTC().Format("20060102"))
		if req.SourceID != "" {
			q.Set("source", req.SourceID)
		}
		if req.Limit > 0 {
			q.Set("limit", strconv.Itoa(req.Limit))
		}
		enc := q.Encode()
		chunk.NextURL = "/admin/fragments/archive?" + enc
		chunk.FallbackURL = "/admin/archive?" + enc
	}

	for _, day := range page.Days {
		dayStr := day.Date.UTC().Format("20060102")
		cards := make([]archiveCardVM, 0, len(day.Editions))
		for _, ed := range day.Editions {
			isPDF := ed.Media == source.MediaPDF
			pngURL := fmt.Sprintf("/paper/%s/%s.png", ed.SourceID, dayStr)
			openURL := pngURL
			if isPDF {
				openURL = fmt.Sprintf("/paper/%s/%s.pdf", ed.SourceID, dayStr)
			}
			cards = append(cards, archiveCardVM{
				SourceID:   ed.SourceID,
				SourceName: ed.SourceName,
				Date:       dayStr,
				DateLabel:  day.Date.UTC().Format("Mon, Jan 2, 2006"),
				ShortDate:  day.Date.UTC().Format("Jan 2, 2006"),
				IsPDF:      isPDF,
				OpenURL:    openURL,
				PNGURL:     pngURL,
				ThumbURL:   fmt.Sprintf("/paper/%s/%s.thumb.jpg", ed.SourceID, dayStr),
				HasThumb:   ed.HasThumb,
			})
		}
		if chunk.SingleSource {
			chunk.Cards = append(chunk.Cards, cards...)
			continue
		}
		missing := make([]string, 0, len(day.Missing))
		for _, m := range day.Missing {
			missing = append(missing, m.Name)
		}
		chunk.Days = append(chunk.Days, archiveDayVM{
			Date:         dayStr,
			Heading:      day.Date.UTC().Format("Mon, Jan 2, 2006"),
			Count:        len(cards),
			Expected:     len(cards) + len(missing),
			Cards:        cards,
			MissingNames: missing,
		})
	}
	return chunk
}

// handleUIArchive renders the date-descending infinite-scroll archive browser.
// Supports ?source=<id> filtering, ?date=YYYY-MM-DD jumping, and ?before=YYYYMMDD
// pagination (including no-JS fallback).
func handleUIArchive(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, jumpDate, err := parseArchiveRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		page := p.ArchivePage(req)
		chunk := buildArchiveChunk(page, req)

		sources := make([]archiveSourceVM, 0, len(page.Sources))
		selectedName := ""
		for _, s := range page.Sources {
			sel := s.ID == req.SourceID
			if sel {
				selectedName = s.Name
			}
			sources = append(sources, archiveSourceVM{
				ID:       s.ID,
				Name:     s.Name,
				Count:    s.Count,
				Selected: sel,
			})
		}

		var span string
		if !page.Earliest.IsZero() && !page.Latest.IsZero() {
			if page.Earliest.Equal(page.Latest) {
				span = page.Latest.UTC().Format("Jan 2, 2006")
			} else {
				span = page.Earliest.UTC().Format("Jan 2, 2006") + " – " + page.Latest.UTC().Format("Jan 2, 2006")
			}
		}

		renderUI(w, "page_archive", archivePageVM{
			Chunk:         chunk,
			Sources:       sources,
			SelectedID:    req.SourceID,
			SelectedName:  selectedName,
			JumpDate:      jumpDate,
			Filtered:      req.SourceID != "" || !req.Before.IsZero(),
			TotalEditions: page.TotalEditions,
			TotalDays:     page.TotalDays,
			DateSpan:      span,
		})
	}
}

// handleUIArchiveFragment serves the next chunk of days/cards for htmx
// infinite scroll on /admin/archive.
func handleUIArchiveFragment(p *broadsheet.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req, _, err := parseArchiveRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		page := p.ArchivePage(req)
		chunk := buildArchiveChunk(page, req)
		if chunk.SingleSource {
			renderUI(w, "archive_chunk_single", chunk)
			return
		}
		renderUI(w, "archive_chunk_days", chunk)
	}
}
