package rasterize

import (
	"bytes"
	"context"
	"errors"
	"image"
	_ "image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gen2brain/go-fitz"
)

const fixture = "testdata/one-page.pdf"

// TestRasterize_FixturePDF exercises the real MuPDF path end to end: open,
// bounds-derived DPI, render, grayscale, resize, atomic write. Keep the native library
// check hermetic and fast (see the glibc>=2.38 fix in git history).
func TestRasterize_FixturePDF(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.png")
	const width = 400

	if err := NewFitz().Rasterize(context.Background(), fixture, out, width); err != nil {
		t.Fatalf("Rasterize: %v", err)
	}

	data, err := os.ReadFile(out) //nolint:gosec // G304: t.TempDir()-derived path
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	img, format, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode output: %v", err)
	}
	if format != "png" {
		t.Errorf("format = %q, want png", format)
	}
	if _, ok := img.(*image.Gray); !ok {
		t.Errorf("decoded master type = %T, want *image.Gray (8-bit grayscale PNG)", img)
	}
	b := img.Bounds()
	if b.Dx() != width {
		t.Errorf("width = %d, want %d", b.Dx(), width)
	}
	// US Letter (612x792pt) at width 400 -> height ~518.
	if b.Dy() < 500 || b.Dy() > 540 {
		t.Errorf("height = %d, want ~518 (aspect preserved)", b.Dy())
	}

	// Grayscale output with real ink: the fixture draws a black band across the
	// top, so the top-center pixel must be dark and gray (R==G==B), and the
	// page background near the middle-left must be light.
	darkR, darkG, darkB, _ := img.At(width/2, b.Dy()/20).RGBA()
	if darkR != darkG || darkG != darkB {
		t.Errorf("output is not grayscale: got RGB %d,%d,%d", darkR>>8, darkG>>8, darkB>>8)
	}
	if darkR>>8 > 64 {
		t.Errorf("top band luminance = %d, want dark (the fixture's black band)", darkR>>8)
	}
	lightR, _, _, _ := img.At(width/20, b.Dy()/2).RGBA()
	if lightR>>8 < 192 {
		t.Errorf("background luminance = %d, want light", lightR>>8)
	}
}

func TestRasterize_CanceledContextStopsEarly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := filepath.Join(t.TempDir(), "out.png")
	if err := NewFitz().Rasterize(ctx, fixture, out, 400); err == nil {
		t.Fatal("Rasterize with canceled context should error")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("no output should be written on cancellation")
	}
}

func TestRasterizeImageConcurrent(t *testing.T) {
	const width, callers = 160, 8
	// Hold the shared worker until every instance has tried to enqueue.
	release := make(chan struct{})
	fitzWorker() <- func() { <-release }
	waiting := make(chan struct{}, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			ctx := &queueContext{Context: t.Context(), waiting: waiting}
			img, err := NewFitz().RasterizeImage(ctx, fixture, width)
			select {
			case <-release:
			default:
				t.Error("render bypassed the busy worker")
			}
			if err != nil {
				t.Errorf("RasterizeImage: %v", err)
				return
			}
			if img.Bounds().Dx() != width || img.Bounds().Dy() < 200 ||
				img.GrayAt(width/2, 10).Y > 64 || img.GrayAt(width/2, 100).Y < 192 {
				t.Errorf("unexpected grayscale fixture render: %v", img.Bounds())
			}
		})
	}
	timeout := time.After(2 * time.Second)
	for range callers {
		select {
		case <-waiting:
		case <-timeout:
			close(release)
			wg.Wait()
			t.Fatal("renders did not reach the worker queue")
		}
	}
	close(release)
	wg.Wait()
}

// queueContext signals when a caller evaluates the enqueue select.
type queueContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *queueContext) Done() <-chan struct{} {
	c.once.Do(func() { c.waiting <- struct{}{} })
	return c.Context.Done()
}

func TestFitzWorkerCancelWhileQueued(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	fitzWorker() <- func() { <-release }

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	queued := &queueContext{Context: ctx, waiting: make(chan struct{}, 1)}
	result := make(chan error, 1)
	go func() {
		_, err := onFitzThread(queued, func() (*image.RGBA, error) {
			t.Error("canceled job ran")
			return nil, nil
		})
		result <- err
	}()
	select {
	case <-queued.waiting:
	case <-time.After(2 * time.Second):
		t.Fatal("caller did not reach the worker queue")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued render: got %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled job waited for the running job")
	}
}

func TestFitzWorkerPanic(t *testing.T) {
	sentinel := errors.New("render panic")
	func() {
		defer func() {
			if got := recover(); got != sentinel {
				t.Fatalf("recovered %v, want original panic", got)
			}
		}()
		_, _ = onFitzThread(t.Context(), func() (*image.RGBA, error) {
			panic(sentinel)
		})
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := NewFitz().RasterizeImage(ctx, fixture, 160); err != nil {
		t.Fatalf("render after panic: %v", err)
	}
}

func TestDeriveDPI(t *testing.T) {
	doc, err := openFixture()
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer func() { _ = doc.Close() }()

	// Letter is 612pt wide: dpi = 72 * 1.5*width / 612.
	if got := deriveDPI(doc, 1600); got < 278 || got > 286 {
		// 72*2400/612 = 282.4
		t.Errorf("deriveDPI(1600) = %v, want ~282", got)
	}
	if got := deriveDPI(doc, 400); got < 70 || got > 75 {
		// 72*600/612 = 70.6 -> clamped up to 72
		t.Errorf("deriveDPI(400) = %v, want ~72", got)
	}
	if got := deriveDPI(doc, 0); got != 300 {
		t.Errorf("deriveDPI(0) = %v, want fallback 300", got)
	}
}

func openFixture() (*fitz.Document, error) { return fitz.New(fixture) }
