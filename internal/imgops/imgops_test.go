package imgops

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestToGray_FormatsAndSubImage(t *testing.T) {
	// RGBA conversion (Rec. 601: 299*100 + 587*150 + 114*50 = 123650 -> 124).
	rgba := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			rgba.SetRGBA(x, y, color.RGBA{R: 100, G: 150, B: 50, A: 255})
		}
	}
	g := ToGray(rgba)
	if got := g.GrayAt(2, 2).Y; got != 124 {
		t.Errorf("RGBA luma = %d, want 124", got)
	}

	// NRGBA sub-image with non-zero Rect.Min.
	nrgba := image.NewNRGBA(image.Rect(0, 0, 10, 10))
	nrgba.SetNRGBA(6, 7, color.NRGBA{R: 255, G: 255, B: 255, A: 255})
	sub := nrgba.SubImage(image.Rect(5, 5, 9, 9))
	gs := ToGray(sub)
	if gs.Bounds() != image.Rect(0, 0, 4, 4) {
		t.Fatalf("sub bounds = %v, want 4x4 at origin", gs.Bounds())
	}
	if got := gs.GrayAt(1, 2).Y; got != 255 {
		t.Errorf("sub pixel (1,2) = %d, want 255", got)
	}

	// Already *image.Gray is returned zero-copy.
	orig := NewGray(8, 8, 77)
	if ToGray(orig) != orig {
		t.Error("expected *image.Gray fast path to return input without copy")
	}
}

func TestToGray_CompositesAlphaOverWhite(t *testing.T) {
	// NRGBA: transparent black (hidden RGB=0, A=0) -> white (255);
	// 50% black (RGB=0, A=128) -> ~127.
	nrgba := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	nrgba.SetNRGBA(0, 0, color.NRGBA{R: 0, G: 0, B: 0, A: 0})
	nrgba.SetNRGBA(1, 0, color.NRGBA{R: 0, G: 0, B: 0, A: 128})
	gn := ToGray(nrgba)
	if got := gn.GrayAt(0, 0).Y; got != 255 {
		t.Errorf("NRGBA transparent pixel = %d, want 255 (white)", got)
	}
	if got := gn.GrayAt(1, 0).Y; got < 126 || got > 128 {
		t.Errorf("NRGBA 50%% black pixel = %d, want ~127", got)
	}

	// RGBA (premultiplied): transparent (0,0,0,0) -> white (255);
	// 50% black (0,0,0,128) -> 127.
	rgba := image.NewRGBA(image.Rect(0, 0, 2, 1))
	rgba.SetRGBA(0, 0, color.RGBA{R: 0, G: 0, B: 0, A: 0})
	rgba.SetRGBA(1, 0, color.RGBA{R: 0, G: 0, B: 0, A: 128})
	gr := ToGray(rgba)
	if got := gr.GrayAt(0, 0).Y; got != 255 {
		t.Errorf("RGBA transparent pixel = %d, want 255 (white)", got)
	}
	if got := gr.GrayAt(1, 0).Y; got < 126 || got > 128 {
		t.Errorf("RGBA 50%% black pixel = %d, want ~127", got)
	}
}

func TestResize_DimensionsAndUniformPreservation(t *testing.T) {
	src := NewGray(400, 600, 128)

	// Width-only preserves aspect.
	rW := Resize(src, 200, 0)
	if rW.Bounds().Dx() != 200 || rW.Bounds().Dy() != 300 {
		t.Fatalf("width-only = %dx%d, want 200x300", rW.Bounds().Dx(), rW.Bounds().Dy())
	}
	if got := rW.GrayAt(100, 150).Y; got != 128 {
		t.Errorf("uniform gray after downscale = %d, want 128", got)
	}

	// Height-only preserves aspect.
	rH := Resize(src, 0, 150)
	if rH.Bounds().Dx() != 100 || rH.Bounds().Dy() != 150 {
		t.Fatalf("height-only = %dx%d, want 100x150", rH.Bounds().Dx(), rH.Bounds().Dy())
	}

	// Non-zero origin sub-image input.
	sub := src.SubImage(image.Rect(50, 50, 250, 350))
	rSub := Resize(sub, 100, 150)
	if rSub.Bounds() != image.Rect(0, 0, 100, 150) {
		t.Fatalf("sub resize bounds = %v, want 100x150", rSub.Bounds())
	}
	if got := rSub.GrayAt(50, 75).Y; got != 128 {
		t.Errorf("sub resize pixel = %d, want 128", got)
	}

	// Degenerate dimensions return empty image without panicking.
	if !Resize(src, 0, 0).Bounds().Empty() || !Resize(src, -5, 10).Bounds().Empty() {
		t.Error("expected empty image for degenerate resize args")
	}
}

func TestResize_DownscalePreservesHighContrastBand(t *testing.T) {
	// Mirrors rasterize's black top band on a white page.
	src := NewGray(600, 800, 255)
	for y := 0; y < 80; y++ {
		for x := 0; x < 600; x++ {
			src.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	out := Resize(src, 300, 0)
	if got := out.GrayAt(150, 15).Y; got > 10 {
		t.Errorf("top black band pixel = %d, want near 0", got)
	}
	if got := out.GrayAt(150, 200).Y; got < 245 {
		t.Errorf("white background pixel = %d, want near 255", got)
	}
}

func TestFit_ContainAndNeverUpscales(t *testing.T) {
	// Portrait 400x600 into 300x300 -> 200x300.
	out := Fit(NewGray(400, 600, 100), 300, 300)
	if out.Bounds().Dx() != 200 || out.Bounds().Dy() != 300 {
		t.Fatalf("fit portrait = %dx%d, want 200x300", out.Bounds().Dx(), out.Bounds().Dy())
	}
	// Landscape 600x400 into 300x300 -> 300x200.
	out = Fit(NewGray(600, 400, 100), 300, 300)
	if out.Bounds().Dx() != 300 || out.Bounds().Dy() != 200 {
		t.Fatalf("fit landscape = %dx%d, want 300x200", out.Bounds().Dx(), out.Bounds().Dy())
	}
	// Smaller than box -> never upscales.
	out = Fit(NewGray(100, 150, 100), 500, 500)
	if out.Bounds().Dx() != 100 || out.Bounds().Dy() != 150 {
		t.Fatalf("fit smaller = %dx%d, want 100x150 (no upscale)", out.Bounds().Dx(), out.Bounds().Dy())
	}
}

func TestFill_CoverCenterCrop(t *testing.T) {
	// 400x600 white page with a black square in the middle 200x200.
	src := NewGray(400, 600, 255)
	for y := 200; y < 400; y++ {
		for x := 100; x < 300; x++ {
			src.SetGray(x, y, color.Gray{Y: 0})
		}
	}
	out := Fill(src, 200, 200)
	if out.Bounds().Dx() != 200 || out.Bounds().Dy() != 200 {
		t.Fatalf("fill dims = %dx%d, want 200x200", out.Bounds().Dx(), out.Bounds().Dy())
	}
	if got := out.GrayAt(100, 100).Y; got > 10 {
		t.Errorf("center pixel = %d, want dark (center preserved)", got)
	}
	if got := out.GrayAt(5, 5).Y; got < 245 {
		t.Errorf("corner pixel = %d, want white", got)
	}
}

func TestCropCenterAndPasteCenter(t *testing.T) {
	fg := NewGray(100, 100, 64)
	cropped := CropCenter(fg, 40, 60)
	if cropped.Bounds().Dx() != 40 || cropped.Bounds().Dy() != 60 {
		t.Fatalf("crop = %dx%d, want 40x60", cropped.Bounds().Dx(), cropped.Bounds().Dy())
	}

	canvas := PasteCenter(NewGray(100, 100, 255), cropped)
	if got := canvas.GrayAt(50, 50).Y; got != 64 {
		t.Errorf("pasted center = %d, want 64", got)
	}
	if got := canvas.GrayAt(5, 5).Y; got != 255 {
		t.Errorf("margin corner = %d, want 255", got)
	}
}

func TestEncodePNG_WritesTrue8BitGrayAndOpenRejectsTIFF(t *testing.T) {
	var buf bytes.Buffer
	if err := EncodePNG(&buf, NewGray(32, 48, 120)); err != nil {
		t.Fatalf("EncodePNG: %v", err)
	}
	decoded, err := png.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if _, ok := decoded.(*image.Gray); !ok {
		t.Fatalf("decoded PNG type = %T, want *image.Gray (8-bit grayscale PNG)", decoded)
	}

	// Open round-trips PNG and JPEG files and rejects TIFF headers.
	dir := t.TempDir()
	pngPath := filepath.Join(dir, "ok.png")
	if err := SavePNG(NewGray(16, 16, 200), pngPath); err != nil {
		t.Fatalf("SavePNG: %v", err)
	}
	opened, err := Open(pngPath)
	if err != nil {
		t.Fatalf("Open(png): %v", err)
	}
	if opened.Bounds().Dx() != 16 {
		t.Errorf("opened width = %d, want 16", opened.Bounds().Dx())
	}

	jpgPath := filepath.Join(dir, "ok.jpg")
	var jbuf bytes.Buffer
	if err := jpeg.Encode(&jbuf, NewGray(12, 10, 180), nil); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	if err := os.WriteFile(jpgPath, jbuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write jpg: %v", err)
	}
	openedJPG, err := Open(jpgPath)
	if err != nil {
		t.Fatalf("Open(jpg): %v", err)
	}
	if openedJPG.Bounds().Dx() != 12 || openedJPG.Bounds().Dy() != 10 {
		t.Errorf("opened jpg = %dx%d, want 12x10", openedJPG.Bounds().Dx(), openedJPG.Bounds().Dy())
	}

	// Minimal little-endian TIFF header ("II*\x00").
	tiffPath := filepath.Join(dir, "bad.tif")
	if err := os.WriteFile(tiffPath, []byte{'I', 'I', 42, 0, 8, 0, 0, 0}, 0o600); err != nil {
		t.Fatalf("write tiff: %v", err)
	}
	if _, err := Open(tiffPath); err == nil {
		t.Fatal("Open(tiff) succeeded; TIFF decoder must not be registered")
	}
}

func TestEncodeJPEG_GrayscaleOutput(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 24, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 24; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 200, G: 100, B: 50, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := EncodeJPEG(&buf, src, 75); err != nil {
		t.Fatalf("EncodeJPEG: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	if _, ok := decoded.(*image.Gray); !ok {
		t.Errorf("decoded type = %T, want *image.Gray", decoded)
	}
	if decoded.Bounds().Dx() != 24 || decoded.Bounds().Dy() != 36 {
		t.Errorf("decoded bounds = %v, want 24x36", decoded.Bounds())
	}
}

func BenchmarkResize_MasterToThumb(b *testing.B) {
	src := NewGray(1600, 2400, 128)
	b.ResetTimer()
	for b.Loop() {
		_ = Resize(src, 400, 0)
	}
}

func BenchmarkResize_SupersampledToMaster(b *testing.B) {
	src := NewGray(2400, 3600, 128)
	b.ResetTimer()
	for b.Loop() {
		_ = Resize(src, 1600, 0)
	}
}
