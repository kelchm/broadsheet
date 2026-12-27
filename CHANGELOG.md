# Changelog

All notable changes to broadsheet are documented here. The format is based on
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project aims to
follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

### Fixed: high idle memory use after PDF thumbnail backfills

MuPDF now renders on one OS thread and calls `malloc_trim(0)` after each
document on Linux with glibc. The container also sets `MALLOC_ARENA_MAX=2`
to limit memory retained by other threads.

### Added: infinite-scroll archive browser, raw PDF streaming, and background thumbnails

Browsing multi-year permanent archives is now fast, vertical, and decoupled from
live display rendering:

- **Infinite-scroll `/admin/archive` browser:** replaced the 21-column
  horizontal table with a vertical, date-descending front-page gallery backed by
  htmx infinite scroll (`/admin/fragments/archive`), paper filtering
  (`?source=<id>`), inclusive date jumping (`?date=YYYY-MM-DD`), and per-day
  missing-edition gap indicators.
- **Raw archived PDF endpoint (`GET /paper/{id}/{date}.pdf`):** streams archived
  PDFs directly from `archive/` via `os.Root` confinement and regular-file
  checks with `Content-Type: application/pdf`, `X-Content-Type-Options: nosniff`,
  safe `Content-Disposition` (`inline` by default, `attachment` with
  `?download=1`), `ETag`, and `Range` support. Image-only editions return `404`.
- **Background 320px JPEG thumbnails (`<BROADSHEET_DATA_DIR>/thumbs/`):**
  generated asynchronously on archive ingest and via a low-priority newest-first
  backfill that yields the rasterizer slot to live display renders, without
  writing master PNGs into `BROADSHEET_CACHE_DIR`. Served non-blockingly at
  `GET /paper/{id}/{date}.thumb.jpg` and `GET /paper/{id}.thumb.jpg`, and used
  by both `/admin/archive` and `/admin/papers`.
- **Validated source IDs & in-memory archive index:** enforced the
  `[a-z0-9]+(?:-[a-z0-9]+)*` source ID grammar (1–64 bytes) across catalog load,
  archive storage, and HTTP lookups (logging a startup warning for any
  non-hidden archive directory with an invalid name); unified same-day
  extension precedence (preferring `.pdf` over image extensions); and added an
  in-memory directory index invalidated on writes/prunes and directory mtime
  changes.

### Changed: permanent PDF archival by default and self-bounding render cache

Archived source PDFs are now kept forever by default, archive writes are
hardened against overwrites and unsafe cleanup, and the disposable PNG render
cache is now self-bounded by size rather than edition age:

- **Archive retention (`BROADSHEET_ARCHIVE_DAYS`):** defaults to infinite when
  unset (and accepts `infinite`, which also fails closed on accidental rollback
  to older integer-only binaries). Set a positive integer (e.g. `30`) to opt
  into finite pruning. Go library callers now use `Config.ArchiveDays: 0`
  (`broadsheet.ArchiveForever`, the zero value) for infinite retention; negative
  or overflowing values return an error.
- **Strict startup config parsing:** explicitly empty, `0`, `none`, `forever`,
  negative, or overflowing `BROADSHEET_ARCHIVE_DAYS` values now fail fast
  (exit `2`) instead of silently falling back to 14 days. Check Compose files
  for `${BROADSHEET_ARCHIVE_DAYS:-}` patterns that pass an empty string.
- **Self-bounding render cache (`BROADSHEET_CACHE_DIR`, `BROADSHEET_CACHE_MAX_SIZE`):**
  rendered master PNGs are LRU-evicted down to a soft byte budget (default
  `512Mi`, minimum `16Mi`) instead of expiring by edition date, and can be
  pointed at a separate unbacked directory (such as a Kubernetes `emptyDir`) so
  persistent volumes and backups only grow with archived PDFs. After moving
  `BROADSHEET_CACHE_DIR`, delete any legacy `<BROADSHEET_DATA_DIR>/cache`
  directory once to reclaim space.
- **Archive durability & SQLite bounds:** differing same-day replacements now
  preserve superseded bytes alongside (`<YYYYMMDD>.<mtime>.<ext>`) under a
  cross-process `.archive.lock` with directory `fsync`s; finite `Prune` no
  longer calls `os.RemoveAll` on unrecognized directories; `fetch_events` stays
  internally bounded at 30 days.

### Changed: refreshed newspaper catalog

Added 62 Freedom Forum papers that currently publish front pages, taking the
catalog from 525 to 587. Nineteen of them shipped before and were dropped in
July; they return under their original IDs, except Jornal do Commercio, whose ID
is now `bra-pe-jdc` (it was the malformed `bra^pe-jdc`). All are disabled by
default. No existing entry, default, or enabled flag changes.

### Changed: HTML display pages now fit to width, top-aligned

The HTML display pages (`/rotation` for Visionect and the zero-config root `/`)
default to fitting the image to the viewport **width**, keeping the aspect ratio,
pinning the top of the page to the top of the viewport, and clipping whatever
runs past the bottom. This keeps the masthead and lead story large and legible on
panels whose aspect ratio differs from the paper's, instead of shrinking the whole
page to a letterboxed thumbnail.

- New `?fit=` values on the HTML pages: default (width, top-aligned),
  `?fit=contain` (the previous behavior — whole page, letterboxed), and
  `?fit=cover` (fill, center-crop). Pair with `?margin=0` to pin the image flush
  to the top-left corner. `fit=width` is client-side CSS only; the raw-image
  endpoint (`/rotation.png`) still frames with `contain`/`cover` server-side.
- The URL builder's Fit control offers all three for the Visionect target
  (defaulting to width) and `contain`/`cover` for the image/TRMNL targets.
- **Behavior change:** existing HTML displays render fit-to-width on upgrade.
  Add `?fit=contain` to the page URL to restore the previous letterboxed layout.

### Added: content-aware cropping

Served pages are now trimmed to their content bounds before framing
(`internal/crop`). The default `content-trim` detector removes whitespace
margins and steps over top-bleed printer's marks (registration / CMYK bars,
plate-ident codes) — safely: it only ever removes rows/columns with no content,
so it can never cut into the page. It does **not** yet remove ad or promo
skyboxes above the masthead; the crop seam is built so a smarter top-edge
detector plugs in later.

- On by default. `BROADSHEET_CROP=off` restores full, uncropped pages.
- The applied box is echoed in the `X-Broadsheet-Crop` response header and folded
  into the ETag (so a re-crop invalidates caches). A stored per-source
  `crop_overrides` box takes precedence over the auto-detector.
- **Behavior change:** existing deployments start serving cropped pages on
  upgrade. It's safe (whitespace and printer's-marks only); set
  `BROADSHEET_CROP=off` to keep full pages.

### Renamed: paperboy is now broadsheet

The project, module path (`github.com/kelchm/broadsheet`), binaries
(`broadsheet`, `broadsheet-server`), container image, env prefix
(`BROADSHEET_*`), response headers (`X-Broadsheet-*`), and database file
(`broadsheet.db`) are all renamed. The public engine type is now
`broadsheet.Engine` (was `paperboy.Paperboy`).

Upgrading an existing deployment:
- `PAPERBOY_*` env vars still work with a deprecation warning (removed at 1.0).
- `paperboy.db` is renamed to `broadsheet.db` automatically on first boot.
- Anything reading `X-Paperboy-*` response headers must switch to
  `X-Broadsheet-*` — no fallback is emitted.
- Pull images from `ghcr.io/kelchm/broadsheet`.

## [0.0.1] — Unreleased

Initial release — inspired by [newsprint](https://github.com/graiz/newsprint).

### Added
- HTTP server (`broadsheet-server`) exposing `/current.png`, `/paper/{id}.png`,
  `/sources`, `/health`, and `/healthz`.
- Debug/ops CLI (`broadsheet`) with `list`, `fetch`, and `health`, plus `--version`.
- Embeddable Go library (`pkg/broadsheet`): `RenderCurrent`, `RenderFor`,
  `StartReconciler`, `ListSources`, `HealthSnapshot`, `Ready`.
- Eager mirror architecture: a background reconciler keeps a local, multi-day
  PDF archive current; HTTP handlers are pure reads over the archive and never
  fetch. See [docs/architecture.md](docs/architecture.md).
- Graceful fallback with no "Not Found": serve the device's current source's
  newest archived edition, else the newest from any source (with
  `X-Broadsheet-Stale`), else 503 only on a cold, empty archive.
- A display page (`GET /`) that fills the viewport and frames the current paper
  in CSS — zero device config — for HTML-rendering displays (Visionect, browsers).
- Server-side sizing/framing on the image endpoints (`?w=`, `?h=`,
  `?fit=contain|cover`, `?margin=`) for devices that pull a raw, exactly-sized
  image. Never upscaled past the cached master.
- Per-device rotation that advances on each load: a device (identified by
  `?device=` or its IP) steps to the next paper every fetch, so its own refresh
  cadence sets the pace.
- Pluggable upstreams behind a typed `Provider` seam (`FreedomForum` first);
  editions carry a `MediaType`, so non-PDF sources are possible.
- Editions keyed by their real edition date (HTTP `Last-Modified`), fetched with
  conditional GET / ETags across a timezone-universal 3-folder window.
- Per-source health, surfaced via `/sources` and `/healthz`.
- Atomic on-disk writes throughout (fetch, archive, render).
- Configuration via `BROADSHEET_PORT`, `BROADSHEET_DATA_DIR`, `BROADSHEET_WIDTH`,
  `BROADSHEET_POLL_INTERVAL`, `BROADSHEET_ARCHIVE_DAYS`, and `BROADSHEET_LOG_LEVEL`.
- Production Docker image on `distroless/cc` (cgo build, no system PDF/vision
  libraries) and a cross-platform dev container.

[0.0.1]: https://github.com/kelchm/broadsheet/releases/tag/v0.0.1
