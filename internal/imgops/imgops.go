// Package imgops provides Broadsheet's grayscale image primitives: PNG/JPEG
// decoding (explicitly excluding TIFF/BMP), 8-bit grayscale conversion,
// separable Lanczos-3 resampling, framing helpers, and PNG encoding.
//
// Operating natively on *image.Gray keeps intermediate buffers and encoded PNGs
// at 1 byte per pixel instead of 4-byte NRGBA, cutting memory, resize CPU, and
// PNG encode/decode cost across the render and serve paths.
package imgops

import (
	"bufio"
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"runtime"
	"sync"
)

// NewGray returns a w×h 8-bit grayscale image filled with level.
func NewGray(w, h int, level uint8) *image.Gray {
	if w <= 0 || h <= 0 {
		return &image.Gray{}
	}
	dst := image.NewGray(image.Rect(0, 0, w, h))
	if level != 0 {
		for i := range dst.Pix {
			dst.Pix[i] = level
		}
	}
	return dst
}

// ToGray returns an 8-bit grayscale view of src using Rec. 601 luma.
// If src is already an *image.Gray, it is returned directly without copying,
// so callers must not mutate the returned image's pixels.
func ToGray(src image.Image) *image.Gray {
	if g, ok := src.(*image.Gray); ok {
		return g
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return &image.Gray{}
	}
	dst := image.NewGray(image.Rect(0, 0, w, h))
	switch s := src.(type) {
	case *image.RGBA:
		for y := 0; y < h; y++ {
			si := s.PixOffset(b.Min.X, b.Min.Y+y)
			di := y * dst.Stride
			for x := 0; x < w; x++ {
				r, g, bl, a := int(s.Pix[si]), int(s.Pix[si+1]), int(s.Pix[si+2]), int(s.Pix[si+3])
				if a < 255 {
					// Premultiplied RGBA composited over white (255).
					inv := 255 - a
					r = min(255, r+inv)
					g = min(255, g+inv)
					bl = min(255, bl+inv)
				}
				// (299+587+114)*255 + 500 = 255500; /1000 = 255.
				dst.Pix[di] = uint8((299*r + 587*g + 114*bl + 500) / 1000) //nolint:gosec // G115: bounded to [0,255]
				si += 4
				di++
			}
		}
	case *image.NRGBA:
		for y := 0; y < h; y++ {
			si := s.PixOffset(b.Min.X, b.Min.Y+y)
			di := y * dst.Stride
			for x := 0; x < w; x++ {
				r, g, bl, a := int(s.Pix[si]), int(s.Pix[si+1]), int(s.Pix[si+2]), int(s.Pix[si+3])
				if a < 255 {
					// Non-premultiplied NRGBA composited over white (255).
					inv := 255 * (255 - a)
					r = (r*a + inv + 127) / 255
					g = (g*a + inv + 127) / 255
					bl = (bl*a + inv + 127) / 255
				}
				dst.Pix[di] = uint8((299*r + 587*g + 114*bl + 500) / 1000) //nolint:gosec // G115: bounded to [0,255]
				si += 4
				di++
			}
		}
	default:
		for y := 0; y < h; y++ {
			di := y * dst.Stride
			for x := 0; x < w; x++ {
				r, g, bl, a := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
				if a < 0xffff {
					inv := 0xffff - a
					r = min(0xffff, r+inv)
					g = min(0xffff, g+inv)
					bl = min(0xffff, bl+inv)
				}
				// 16-bit premultiplied [0, 0xffff] -> 8-bit Rec. 601 luma.
				luma := (299*r + 587*g + 114*bl + 500) / 1000
				dst.Pix[di] = uint8(luma >> 8) //nolint:gosec // G115: bounded to [0,255]
				di++
			}
		}
	}
	return dst
}

// cloneGray returns an independent *image.Gray with origin (0,0).
func cloneGray(g *image.Gray) *image.Gray {
	b := g.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return &image.Gray{}
	}
	dst := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		si := g.PixOffset(b.Min.X, b.Min.Y+y)
		di := y * dst.Stride
		copy(dst.Pix[di:di+w], g.Pix[si:si+w])
	}
	return dst
}

// Resize converts src to grayscale and resizes it to width×height using a
// separable Lanczos-3 filter. If one of width or height is 0, it is computed
// from the other to preserve src's aspect ratio (minimum 1px).
func Resize(src image.Image, width, height int) *image.Gray {
	if width < 0 || height < 0 || (width == 0 && height == 0) {
		return &image.Gray{}
	}
	g := ToGray(src)
	b := g.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return &image.Gray{}
	}

	dstW, dstH := width, height
	if dstW == 0 {
		dstW = max(1, int(math.Round(float64(dstH)*float64(srcW)/float64(srcH))))
	}
	if dstH == 0 {
		dstH = max(1, int(math.Round(float64(dstW)*float64(srcH)/float64(srcW))))
	}
	if dstW == srcW && dstH == srcH {
		return cloneGray(g)
	}

	if dstW == srcW {
		return resizeVertical(g, dstH)
	}
	if dstH == srcH {
		return resizeHorizontal(g, dstW)
	}
	tmp := resizeHorizontal(g, dstW)
	return resizeVertical(tmp, dstH)
}

// Fit scales src down to fit within maxW×maxH while preserving aspect ratio.
// It never upscales: if src already fits, its grayscale pixels are returned at
// their native dimensions.
func Fit(src image.Image, maxW, maxH int) *image.Gray {
	if maxW <= 0 || maxH <= 0 {
		return &image.Gray{}
	}
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return &image.Gray{}
	}
	if srcW <= maxW && srcH <= maxH {
		return cloneGray(ToGray(src))
	}

	var newW, newH int
	if int64(srcW)*int64(maxH) >= int64(srcH)*int64(maxW) {
		newW = maxW
		newH = min(maxH, max(1, int(math.Round(float64(maxW)*float64(srcH)/float64(srcW)))))
	} else {
		newH = maxH
		newW = min(maxW, max(1, int(math.Round(float64(maxH)*float64(srcW)/float64(srcH)))))
	}
	return Resize(src, newW, newH)
}

// Fill scales and center-crops src to completely cover width×height while
// preserving aspect ratio. Cropping to the target aspect before resizing avoids
// filtering pixels that would be discarded.
func Fill(src image.Image, width, height int) *image.Gray {
	if width <= 0 || height <= 0 {
		return &image.Gray{}
	}
	g := ToGray(src)
	b := g.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return &image.Gray{}
	}

	// Determine the largest centered sub-rectangle of src matching width:height.
	cropW, cropH := srcW, srcH
	if int64(srcW)*int64(height) > int64(srcH)*int64(width) {
		cropW = min(srcW, max(1, int(math.Round(float64(srcH)*float64(width)/float64(height)))))
	} else if int64(srcW)*int64(height) < int64(srcH)*int64(width) {
		cropH = min(srcH, max(1, int(math.Round(float64(srcW)*float64(height)/float64(width)))))
	}
	cropped := cropCenterSub(g, cropW, cropH)
	return Resize(cropped, width, height)
}

// CropCenter returns a centered width×height crop of src (clamped to src's
// dimensions), normalized to origin (0,0).
func CropCenter(src image.Image, width, height int) *image.Gray {
	if width <= 0 || height <= 0 {
		return &image.Gray{}
	}
	g := ToGray(src)
	return cloneGray(cropCenterSub(g, width, height))
}

// cropCenterSub returns a zero-copy centered *image.Gray SubImage of g.
func cropCenterSub(g *image.Gray, width, height int) *image.Gray {
	b := g.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 || width <= 0 || height <= 0 {
		return &image.Gray{}
	}
	w := min(width, srcW)
	h := min(height, srcH)
	x0 := b.Min.X + (srcW-w)/2
	y0 := b.Min.Y + (srcH-h)/2
	return g.SubImage(image.Rect(x0, y0, x0+w, y0+h)).(*image.Gray)
}

// PasteCenter copies fg centered onto bg and returns bg. Pixels outside bg's
// bounds are clipped. bg is modified in place to avoid allocating a second
// full-canvas buffer when framing onto a freshly created background.
func PasteCenter(bg *image.Gray, fg image.Image) *image.Gray {
	if bg == nil {
		return &image.Gray{}
	}
	g := ToGray(fg)
	bgB := bg.Bounds()
	fgB := g.Bounds()
	if bgB.Empty() || fgB.Empty() {
		return bg
	}

	ox := bgB.Min.X + (bgB.Dx()-fgB.Dx())/2
	oy := bgB.Min.Y + (bgB.Dy()-fgB.Dy())/2

	// Intersect destination placement with bg bounds.
	dstRect := image.Rect(ox, oy, ox+fgB.Dx(), oy+fgB.Dy()).Intersect(bgB)
	if dstRect.Empty() {
		return bg
	}
	srcX0 := fgB.Min.X + (dstRect.Min.X - ox)
	srcY0 := fgB.Min.Y + (dstRect.Min.Y - oy)
	copyW := dstRect.Dx()
	copyH := dstRect.Dy()

	for y := 0; y < copyH; y++ {
		si := g.PixOffset(srcX0, srcY0+y)
		di := bg.PixOffset(dstRect.Min.X, dstRect.Min.Y+y)
		copy(bg.Pix[di:di+copyW], g.Pix[si:si+copyW])
	}
	return bg
}

var (
	pngMagic  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	jpegMagic = []byte{0xff, 0xd8, 0xff}
)

// Open decodes a PNG or JPEG image from path, dispatching directly to
// image/png or image/jpeg based on magic bytes rather than Go's global
// image.Decode registry so embedders cannot inadvertently enable other codecs
// (such as TIFF) for archived input.
func Open(path string) (image.Image, error) {
	f, err := os.Open(path) //nolint:gosec // G304: internal archive or test fixture path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReader(f)
	hdr, err := br.Peek(len(pngMagic))
	if err != nil && len(hdr) < len(jpegMagic) {
		return nil, fmt.Errorf("imgops: sniff %s: %w", path, err)
	}
	switch {
	case len(hdr) >= len(pngMagic) && bytes.Equal(hdr[:len(pngMagic)], pngMagic):
		return png.Decode(br)
	case bytes.Equal(hdr[:len(jpegMagic)], jpegMagic):
		return jpeg.Decode(br)
	default:
		return nil, fmt.Errorf("imgops: unsupported image format in %s", path)
	}
}

// EncodePNG writes img to w in PNG format. When img is an *image.Gray, Go's
// image/png encoder writes an 8-bit grayscale PNG (color type 0).
func EncodePNG(w io.Writer, img image.Image) error {
	return png.Encode(w, img)
}

// EncodeJPEG writes img to w in JPEG format at the given quality (1-100).
// Converting to *image.Gray keeps the output single-channel grayscale.
func EncodeJPEG(w io.Writer, img image.Image, quality int) error {
	return jpeg.Encode(w, ToGray(img), &jpeg.Options{Quality: quality})
}

// SavePNG writes img to path as a PNG file.
func SavePNG(img image.Image, path string) error {
	f, err := os.Create(path) //nolint:gosec // G304: internal cache or test fixture path
	if err != nil {
		return err
	}
	if err := png.Encode(f, img); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// --- Separable Lanczos-3 resampler (native 8-bit grayscale) ---

type weightSpan struct {
	left   int
	offset int
	count  int
}

type weightTable struct {
	spans   []weightSpan
	weights []float32
}

func lanczos3(x float64) float64 {
	x = math.Abs(x)
	if x == 0 {
		return 1
	}
	if x >= 3 {
		return 0
	}
	px := math.Pi * x
	px3 := px / 3
	return (math.Sin(px) / px) * (math.Sin(px3) / px3)
}

func buildWeights(srcSize, dstSize int) weightTable {
	scale := float64(srcSize) / float64(dstSize)
	filterScale := math.Max(1.0, scale)
	radius := 3.0 * filterScale
	maxTaps := int(math.Ceil(2*radius)) + 2

	spans := make([]weightSpan, dstSize)
	weights := make([]float32, 0, dstSize*maxTaps)

	for i := 0; i < dstSize; i++ {
		center := (float64(i)+0.5)*scale - 0.5
		left := max(0, int(math.Floor(center-radius)))
		right := min(srcSize-1, int(math.Ceil(center+radius)))

		// Trim leading/trailing zero taps and normalize remaining weights.
		offset := len(weights)
		var sum float64
		first := -1
		for j := left; j <= right; j++ {
			w := lanczos3((float64(j) - center) / filterScale)
			if w == 0 {
				continue
			}
			if first < 0 {
				first = j
			}
			// Preserve contiguous index addressing from first..j.
			for len(weights)-offset < j-first {
				weights = append(weights, 0)
			}
			weights = append(weights, float32(w))
			sum += w
		}
		if first < 0 || sum == 0 {
			nearest := min(srcSize-1, max(0, int(math.Round(center))))
			weights = append(weights, 1)
			spans[i] = weightSpan{left: nearest, offset: offset, count: 1}
			continue
		}
		inv := float32(1.0 / sum)
		for k := offset; k < len(weights); k++ {
			weights[k] *= inv
		}
		spans[i] = weightSpan{left: first, offset: offset, count: len(weights) - offset}
	}
	return weightTable{spans: spans, weights: weights}
}

func clampByte(v float32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v + 0.5)
}

func resizeHorizontal(src *image.Gray, dstW int) *image.Gray {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewGray(image.Rect(0, 0, dstW, srcH))
	wt := buildWeights(srcW, dstW)

	parallelRows(srcH, func(y0, y1 int) {
		for y := y0; y < y1; y++ {
			sRow := src.Pix[src.PixOffset(b.Min.X, b.Min.Y+y):]
			dRow := dst.Pix[y*dst.Stride:]
			for x := 0; x < dstW; x++ {
				sp := wt.spans[x]
				ws := wt.weights[sp.offset : sp.offset+sp.count]
				srcSlice := sRow[sp.left : sp.left+sp.count]
				var acc float32
				for k, w := range ws {
					acc += float32(srcSlice[k]) * w
				}
				dRow[x] = clampByte(acc)
			}
		}
	})
	return dst
}

func resizeVertical(src *image.Gray, dstH int) *image.Gray {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewGray(image.Rect(0, 0, srcW, dstH))
	wt := buildWeights(srcH, dstH)
	sStride := src.Stride
	sBase := src.PixOffset(b.Min.X, b.Min.Y)

	parallelRows(dstH, func(y0, y1 int) {
		// Reuse a per-worker row accumulator to stay cache-friendly across srcW.
		acc := make([]float32, srcW)
		for y := y0; y < y1; y++ {
			clear(acc)
			sp := wt.spans[y]
			ws := wt.weights[sp.offset : sp.offset+sp.count]
			for k, w := range ws {
				if w == 0 {
					continue
				}
				sRow := src.Pix[sBase+(sp.left+k)*sStride : sBase+(sp.left+k)*sStride+srcW]
				for x, px := range sRow {
					acc[x] += float32(px) * w
				}
			}
			dRow := dst.Pix[y*dst.Stride : y*dst.Stride+srcW]
			for x, v := range acc {
				dRow[x] = clampByte(v)
			}
		}
	})
	return dst
}

// parallelRows partitions [0, rows) across up to GOMAXPROCS workers when the
// image is tall enough to amortize goroutine overhead.
func parallelRows(rows int, fn func(y0, y1 int)) {
	workers := min(runtime.GOMAXPROCS(0), rows/64)
	if workers <= 1 {
		fn(0, rows)
		return
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		y0 := w * rows / workers
		y1 := (w + 1) * rows / workers
		go func() {
			defer wg.Done()
			fn(y0, y1)
		}()
	}
	wg.Wait()
}
