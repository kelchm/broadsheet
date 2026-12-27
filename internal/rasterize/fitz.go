package rasterize

import (
	"context"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"

	"github.com/gen2brain/go-fitz"

	"github.com/kelchm/broadsheet/internal/imgops"
)

// FitzRasterizer renders PDFs using go-fitz, which links the bundled MuPDF via
// cgo on default builds (an FFI/purego variant exists behind go-fitz's nocgo
// build tag). No external process, no system PDF libraries.
type FitzRasterizer struct {
	// DPI forces a fixed render DPI. 0 (the default) derives the DPI from the
	// page bounds so the raster comes out ~2x the target width — enough
	// supersampling for a sharp Lanczos downscale without the fixed-300-DPI
	// memory spike a large broadsheet incurs (a full page at 300 DPI is a
	// ~100MB+ RGBA allocation before grayscale/resize copies).
	DPI float64
}

// NewFitz returns a FitzRasterizer with defaults (bounds-derived DPI).
func NewFitz() *FitzRasterizer {
	return &FitzRasterizer{}
}

// Serializing renders alone lets Go spread MuPDF allocations across OS
// threads, leaving a glibc malloc arena resident on each. Share one pinned
// worker across all FitzRasterizers for the lifetime of the process.
var fitzWorker = sync.OnceValue(func() chan<- func() {
	jobs := make(chan func())
	go func() {
		runtime.LockOSThread()
		for job := range jobs {
			job()
		}
	}()
	return jobs
})

func onFitzThread(ctx context.Context, render func() (*image.RGBA, error)) (img *image.RGBA, err error) {
	done := make(chan struct{})
	var panicValue any
	job := func() {
		defer func() {
			panicValue = recover()
			close(done)
		}()
		// Cancellation and a ready worker can win the select simultaneously.
		if err = ctx.Err(); err == nil {
			img, err = render()
		}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case fitzWorker() <- job:
		// Once accepted, wait for document cleanup even on cancellation.
		<-done
	}
	if panicValue != nil {
		panic(panicValue)
	}
	return img, err
}

// RasterizeImage implements ImageRasterizer, returning an 8-bit grayscale
// image of page 0 scaled to width without encoding a PNG to disk.
func (f *FitzRasterizer) RasterizeImage(ctx context.Context, pdfPath string, width int) (*image.Gray, error) {
	// Release the transient full-page Go buffers after resizing. The native
	// allocations are released separately on the MuPDF thread.
	defer debug.FreeOSMemory()
	img, err := onFitzThread(ctx, func() (*image.RGBA, error) {
		return f.renderPage(ctx, pdfPath, width)
	})
	if err != nil {
		return nil, fmt.Errorf("rasterize: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("rasterize: %w", err)
	}

	// ImageDPI copied the pixels into Go memory, so conversion and resizing
	// need neither the document nor the pinned thread.
	gray := imgops.ToGray(img)
	img = nil //nolint:ineffassign,wastedassign // release the raster before the resize allocates
	return imgops.Resize(gray, width, 0), nil
}

func (f *FitzRasterizer) renderPage(ctx context.Context, pdfPath string, width int) (*image.RGBA, error) {
	defer trimCHeap()
	doc, err := fitz.New(pdfPath)
	if doc != nil { // New can return an open document alongside ErrNeedsPassword.
		defer func() { _ = doc.Close() }()
	}
	if err != nil {
		return nil, fmt.Errorf("open pdf %s: %w", pdfPath, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if doc.NumPage() == 0 {
		return nil, fmt.Errorf("pdf %s has no pages", pdfPath)
	}

	dpi := f.DPI
	if dpi <= 0 {
		dpi = deriveDPI(doc, width)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	img, err := doc.ImageDPI(0, dpi)
	if err != nil {
		return nil, fmt.Errorf("render page 0: %w", err)
	}
	return img, nil
}

// Rasterize implements Rasterizer.
func (f *FitzRasterizer) Rasterize(ctx context.Context, pdfPath, pngPath string, width int) error {
	resized, err := f.RasterizeImage(ctx, pdfPath, width)
	if err != nil {
		return err
	}

	// Write atomically: encode to a temp file in the destination directory,
	// then rename into place. This guarantees a concurrent reader (or a second
	// render of the same source) never observes a half-written PNG.
	tmp, err := os.CreateTemp(filepath.Dir(pngPath), ".png-*.tmp")
	if err != nil {
		return fmt.Errorf("rasterize: tmp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }() // no-op once renamed

	if err := imgops.EncodePNG(tmp, resized); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("rasterize: encode png: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("rasterize: sync png: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("rasterize: close png: %w", err)
	}
	if err := os.Rename(tmpName, pngPath); err != nil {
		return fmt.Errorf("rasterize: rename png %s: %w", pngPath, err)
	}
	return nil
}

// deriveDPI picks the render DPI that makes page 0 come out about 1.5x the
// target pixel width, clamped to [72, 300]. Page bounds are in points
// (1/72 inch), so dpi = 72 * desiredPx / boundsWidthPts. 1.5x supersampling
// keeps Lanczos output crisp while the full-page raster — the single largest
// allocation in the process, and the one that OOMs small hosts — stays ~half
// the size 2x would need. Falls back to 300 (the old fixed value) when bounds
// are unavailable.
func deriveDPI(doc *fitz.Document, width int) float64 {
	const minDPI, maxDPI = 72.0, 300.0
	bounds, err := doc.Bound(0)
	if err != nil || bounds.Dx() <= 0 || width <= 0 {
		return maxDPI
	}
	dpi := 72 * 1.5 * float64(width) / float64(bounds.Dx())
	return math.Min(maxDPI, math.Max(minDPI, dpi))
}
