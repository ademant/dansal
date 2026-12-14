package main

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"github.com/gen2brain/gav1d/avif"
)

// avifFixture encodes a 64×48 image whose left half is opaque red and whose
// right half is fully transparent.
func avifFixture(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 64, 48))
	for y := range 48 {
		for x := range 64 {
			if x < 32 {
				img.SetNRGBA(x, y, color.NRGBA{R: 220, G: 20, B: 20, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := avif.Encode(&buf, img, avif.EncodeOptions{Quality: 50, Speed: 6}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestDecodeImageSafelyAVIF (#2161): gav1d output is recognised as AVIF,
// decodes through image.Decode with its alpha, and broken input is rejected
// with errUndecodableImage instead of panicking.
func TestDecodeImageSafelyAVIF(t *testing.T) {
	data := avifFixture(t)
	if !isAVIF(data) {
		t.Fatalf("isAVIF(gav1d output) = false; ftyp %q", data[:min(32, len(data))])
	}
	img, err := decodeImageSafely(data)
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 64 || b.Dy() != 48 {
		t.Fatalf("bounds %v", b)
	}
	if _, _, _, a := img.At(10, 10).RGBA(); a>>8 < 250 {
		t.Errorf("opaque half alpha = %d", a>>8)
	}
	if _, _, _, a := img.At(50, 10).RGBA(); a>>8 > 5 {
		t.Errorf("transparent half alpha = %d", a>>8)
	}
	if r, g, _, _ := img.At(10, 10).RGBA(); r>>8 < 180 || g>>8 > 70 {
		t.Errorf("opaque half colour r=%d g=%d, want red", r>>8, g>>8)
	}

	broken := map[string][]byte{
		"truncated":       data[:len(data)/2],
		"header only":     data[:40],
		"garbage payload": append(append([]byte{}, data[:32]...), bytes.Repeat([]byte{0xff}, 400)...),
	}
	for name, b := range broken {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeImageSafely(b); !errors.Is(err, errUndecodableImage) {
				t.Errorf("err = %v, want errUndecodableImage", err)
			}
		})
	}
}

// TestEncodeImageVariantAVIF (#2161): with image_format avif the stored file
// is an AVIF that decodes again, plus the JPEG sibling (#1054).
func TestEncodeImageVariantAVIF(t *testing.T) {
	oldConfig := config
	t.Cleanup(func() { config = oldConfig })
	config = &Config{}
	config.Server.ImageFormat = "avif"

	src, err := decodeImageSafely(avifFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := encodeImageVariant(src, dir, 7, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "7.avif"))
	if err != nil {
		t.Fatal(err)
	}
	if !isAVIF(data) {
		t.Fatal("stored 7.avif is not AVIF")
	}
	if _, err := decodeImageSafely(data); err != nil {
		t.Fatalf("stored AVIF does not decode: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "7.jpeg")); err != nil {
		t.Errorf("JPEG sibling missing: %v", err)
	}
}
