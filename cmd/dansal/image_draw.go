package main

import (
	"image"
	"image/color"
	"image/draw"
	"strings"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// Drawing helpers shared by the generated event banner (#1082, #1897) and
// the social-media images (#2036): fonts (bannerFontRegular/Bold, parsed in
// event_banner.go), text measuring, wrapping and placement, image fitting.
// Keep them here rather than growing a second copy per image type.

// prepareBannerCanvas returns img resized to fit targetW wide (aspect ratio
// preserved, never upscaled) as a drawable *image.RGBA.
func prepareBannerCanvas(img image.Image, targetW int) *image.RGBA {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= targetW {
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(dst, dst.Bounds(), img, b.Min, draw.Src)
		return dst
	}
	scale := float64(targetW) / float64(w)
	newH := int(float64(h) * scale)
	dst := image.NewRGBA(image.Rect(0, 0, targetW, newH))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), img, b, draw.Over, nil)
	return dst
}

// truncateRunes shortens s to at most max runes, appending an ellipsis if it
// was cut, so an unusually long event title can't blow out the banner layout.
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// bannerFace builds a font.Face at size points/72dpi from an already-parsed
// embedded font.
func bannerFace(f *opentype.Font, size float64) (font.Face, error) {
	return opentype.NewFace(f, &opentype.FaceOptions{
		Size:    size,
		DPI:     72,
		Hinting: font.HintingFull,
	})
}

// drawCenteredLine draws text horizontally centered on dst with its
// baseline at y.
func drawCenteredLine(dst *image.RGBA, face font.Face, text string, y int, col color.Color) {
	d := &font.Drawer{Dst: dst, Src: image.NewUniform(col), Face: face}
	w := d.MeasureString(text).Ceil()
	x := max((dst.Bounds().Dx()-w)/2, 8)
	d.Dot = fixed.Point26_6{X: fixed.I(x), Y: fixed.I(y)}
	d.DrawString(text)
}

// drawTextAt draws text with its baseline at (x, y).
func drawTextAt(dst draw.Image, face font.Face, text string, x, y int, col color.Color) int {
	d := &font.Drawer{Dst: dst, Src: image.NewUniform(col), Face: face}
	d.Dot = fixed.Point26_6{X: fixed.I(x), Y: fixed.I(y)}
	d.DrawString(text)
	return d.Dot.X.Ceil()
}

// textWidth measures text in face.
func textWidth(face font.Face, text string) int {
	return font.MeasureString(face, text).Ceil()
}

// fitRunes shortens text (adding "…") until it fits maxW.
func fitRunes(face font.Face, text string, maxW int) string {
	if textWidth(face, text) <= maxW {
		return text
	}
	r := []rune(text)
	for len(r) > 0 {
		r = r[:len(r)-1]
		if t := strings.TrimRight(string(r), " ") + "…"; textWidth(face, t) <= maxW {
			return t
		}
	}
	return "…"
}

// wrapText breaks text into at most maxLines lines of width maxW, on spaces
// (an over-long word is cut). When the text doesn't fit, the last line ends
// in an ellipsis.
func wrapText(face font.Face, text string, maxW, maxLines int) []string {
	words := strings.Fields(text)
	var lines []string
	for len(words) > 0 && len(lines) < maxLines {
		n := 1
		for n < len(words) && textWidth(face, strings.Join(words[:n+1], " ")) <= maxW {
			n++
		}
		line := strings.Join(words[:n], " ")
		words = words[n:]
		if len(lines) == maxLines-1 && len(words) > 0 {
			line = fitRunes(face, line+" "+strings.Join(words, " "), maxW)
			if !strings.HasSuffix(line, "…") {
				line = fitRunes(face, line+"…", maxW)
			}
			words = nil
		} else {
			line = fitRunes(face, line, maxW)
		}
		lines = append(lines, line)
	}
	return lines
}

// drawCover scales src to cover r (cropping the overflow, centred).
func drawCover(dst draw.Image, r image.Rectangle, src image.Image) {
	sb := src.Bounds()
	sw, sh := float64(sb.Dx()), float64(sb.Dy())
	scale := max(float64(r.Dx())/sw, float64(r.Dy())/sh)
	cw, ch := int(float64(r.Dx())/scale), int(float64(r.Dy())/scale)
	x0 := sb.Min.X + (sb.Dx()-cw)/2
	y0 := sb.Min.Y + (sb.Dy()-ch)/2
	xdraw.CatmullRom.Scale(dst, r, src, image.Rect(x0, y0, x0+cw, y0+ch), draw.Src, nil)
}

// drawContain scales src to fit inside r (aspect kept), aligned left and
// vertically centred; returns the area drawn.
func drawContain(dst draw.Image, r image.Rectangle, src image.Image) image.Rectangle {
	sb := src.Bounds()
	scale := min(float64(r.Dx())/float64(sb.Dx()), float64(r.Dy())/float64(sb.Dy()))
	w, h := int(float64(sb.Dx())*scale), int(float64(sb.Dy())*scale)
	out := image.Rect(r.Min.X, r.Min.Y+(r.Dy()-h)/2, r.Min.X+w, r.Min.Y+(r.Dy()-h)/2+h)
	xdraw.CatmullRom.Scale(dst, out, src, sb, draw.Over, nil)
	return out
}

// fillRect paints r with col (alpha blended).
func fillRect(dst draw.Image, r image.Rectangle, col color.Color) {
	draw.Draw(dst, r, image.NewUniform(col), image.Point{}, draw.Over)
}

// parseHexColor reads #rgb/#rrggbb; ok false otherwise.
func parseHexColor(s string) (color.RGBA, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "#")
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return color.RGBA{}, false
	}
	var v [3]uint8
	for i := range 3 {
		var n uint8
		for _, c := range s[i*2 : i*2+2] {
			n <<= 4
			switch {
			case c >= '0' && c <= '9':
				n |= uint8(c - '0')
			case c >= 'a' && c <= 'f':
				n |= uint8(c-'a') + 10
			case c >= 'A' && c <= 'F':
				n |= uint8(c-'A') + 10
			default:
				return color.RGBA{}, false
			}
		}
		v[i] = n
	}
	return color.RGBA{v[0], v[1], v[2], 0xff}, true
}

// mustFace is bannerFace for sizes known to work.
func mustFace(f *opentype.Font, size float64) font.Face {
	face, err := bannerFace(f, size)
	if err != nil {
		panic(err)
	}
	return face
}
