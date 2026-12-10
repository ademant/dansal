package main

import (
	"fmt"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

// Printable timetable (#2104): GET /events/{id}/timetable.svg draws one day
// on an A4 page in plain Go. Text stays <text> (system font) so the file can
// be edited in Inkscape/Illustrator; QR codes are SVG paths; the optional
// event picture (?banner=1) is the only raster, linked by URL. Entries with
// a description get a QR code that opens it on the event page
// (/events/{id}#tt-entry-{entry}); there is no event-level QR code.
// GET /events/{id}/timetable/print puts every day on its own printed page.

type ttSVGOpts struct {
	Portrait bool
	Dark     bool
	Banner   string // absolute picture URL, "" for none
}

type ttSVGPalette struct {
	bg, fg, muted, line string
	card, stroke        map[string]string // by entry kind ("", "workshop", "break")
}

var (
	ttSVGLight = ttSVGPalette{bg: "#ffffff", fg: "#15171c", muted: "#5a6070", line: "#d5d9e0",
		card:   map[string]string{"": "#eef3fb", "workshop": "#fff4e5", "break": "#f1f2f4"},
		stroke: map[string]string{"": "#1a6eb5", "workshop": "#d9822b", "break": "#b0b6c0"}}
	ttSVGDark = ttSVGPalette{bg: "#15171c", fg: "#eef0f6", muted: "#aab0c0", line: "#3a3f4a",
		card:   map[string]string{"": "#1f2a3a", "workshop": "#3a2e1f", "break": "#2a2d33"},
		stroke: map[string]string{"": "#6aabf5", "workshop": "#f0a050", "break": "#6b7280"}}
)

const ttSVGFont = `system-ui, -apple-system, 'Segoe UI', Roboto, 'Noto Sans', Arial, sans-serif`

// svgEsc escapes text for SVG content and attributes.
var svgEsc = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;").Replace

// mm formats a length in millimetres (the SVG's user unit).
func mm(v float64) string {
	return strings.TrimRight(strings.TrimRight(strconv.FormatFloat(v, 'f', 2, 64), "0"), ".")
}

// ttWrap breaks text into at most maxLines lines of about width mm at a
// font size of size mm (an estimate: the reader's font decides the real
// width; lines are clipped to the slot anyway).
func ttWrap(text string, width, size float64, bold bool, maxLines int) []string {
	cw := size * 0.52
	if bold {
		cw = size * 0.57
	}
	maxChars := max(1, int(width/cw))
	var lines []string
	cur := ""
	for _, w := range strings.Fields(text) {
		switch {
		case cur == "":
			cur = w
		case len([]rune(cur))+1+len([]rune(w)) <= maxChars:
			cur += " " + w
		default:
			lines = append(lines, cur)
			cur = w
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	for i, l := range lines {
		if r := []rune(l); len(r) > maxChars {
			lines[i] = string(r[:max(1, maxChars-1)]) + "…"
		}
	}
	if maxLines > 0 && len(lines) > maxLines {
		lines = lines[:maxLines]
		if r := []rune(lines[maxLines-1]); len(r) > 1 {
			lines[maxLines-1] = strings.TrimRight(string(r[:max(1, len(r)-1)]), " ") + "…"
		}
	}
	return lines
}

// svgQR draws content as a QR code: a white square with one path of dark
// modules, size mm wide at (x, y).
func svgQR(b *strings.Builder, content string, x, y, size float64) {
	q, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return
	}
	q.DisableBorder = true
	bm := q.Bitmap()
	n := len(bm)
	if n == 0 {
		return
	}
	mod := size / float64(n+2) // one module of quiet zone on each side
	fmt.Fprintf(b, `<g class="tt-qr"><rect x="%s" y="%s" width="%s" height="%s" fill="#ffffff"/><path fill="#000000" d="`, mm(x), mm(y), mm(size), mm(size))
	for r, row := range bm {
		for c := 0; c < len(row); {
			if !row[c] {
				c++
				continue
			}
			run := 0
			for c+run < len(row) && row[c+run] {
				run++
			}
			fmt.Fprintf(b, "M%s %sh%sv%sh-%sz", mm(x+mod*float64(c+1)), mm(y+mod*float64(r+1)), mm(mod*float64(run)), mm(mod), mm(mod*float64(run)))
			c += run
		}
	}
	b.WriteString(`"/></g>`)
}

// svgText writes one line of text.
func svgText(b *strings.Builder, x, y, size float64, weight, fill, anchor, text string) {
	extra := ""
	if anchor != "" {
		extra = ` text-anchor="` + anchor + `"`
	}
	fmt.Fprintf(b, `<text x="%s" y="%s" font-size="%s" font-weight="%s" fill="%s"%s>%s</text>`, mm(x), mm(y), mm(size), weight, fill, extra, svgEsc(text))
}

// renderTimetableSVG draws one day. subtitle is the date and venue line.
func renderTimetableSVG(title, subtitle, footer string, day ttViewDay, o ttSVGOpts) string {
	W, H := 297.0, 210.0
	if o.Portrait {
		W, H = 210, 297
	}
	pal := ttSVGLight
	if o.Dark {
		pal = ttSVGDark
	}
	const M = 12.0
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%smm" height="%smm" viewBox="0 0 %s %s" font-family="%s">`, mm(W), mm(H), mm(W), mm(H), ttSVGFont)
	fmt.Fprintf(&b, `<title>%s</title>`, svgEsc(title+" — "+day.Label))
	fmt.Fprintf(&b, `<rect width="%s" height="%s" fill="%s"/>`, mm(W), mm(H), pal.bg)

	y := M
	if o.Banner != "" {
		bh := 32.0
		if o.Portrait {
			bh = 40
		}
		fmt.Fprintf(&b, `<image href="%s" x="%s" y="%s" width="%s" height="%s" preserveAspectRatio="xMidYMid slice"/>`, svgEsc(o.Banner), mm(M), mm(y), mm(W-2*M), mm(bh))
		y += bh + 4
	}
	for i, l := range ttWrap(title, W-2*M, 8, true, 2) {
		svgText(&b, M, y+7+float64(i)*9, 8, "700", pal.fg, "", l)
		y += 9
	}
	y += 1
	svgText(&b, M, y+4.5, 4.2, "400", pal.muted, "", subtitle)
	y += 9
	svgText(&b, W-M, H-6, 3, "400", pal.muted, "end", footer)
	bottom := H - M - 2

	if len(day.Columns) > 1 {
		ttSVGGrid(&b, pal, day, M, y, W-M, bottom)
	} else if len(day.Columns) == 1 {
		ttSVGList(&b, pal, day.Columns[0].Entries, M, y, W-M, bottom)
	}
	b.WriteString(`</svg>`)
	return b.String()
}

// ttSVGGrid: rooms as columns, time running down.
func ttSVGGrid(b *strings.Builder, pal ttSVGPalette, day ttViewDay, left, top, right, bottom float64) {
	const axisW, headH = 13.0, 8.0
	colX0 := left + axisW
	cw := (right - colX0) / float64(len(day.Columns))
	gridTop := top + headH
	gridH := bottom - gridTop
	for _, m := range day.Marks {
		my := gridTop + m.Top*gridH
		fmt.Fprintf(b, `<line x1="%s" y1="%s" x2="%s" y2="%s" stroke="%s" stroke-width="0.2"/>`, mm(colX0), mm(my), mm(right), mm(my), pal.line)
		svgText(b, left, my+1.1, 3, "400", pal.muted, "", m.Label)
	}
	for i, col := range day.Columns {
		cx := colX0 + float64(i)*cw
		if i > 0 {
			fmt.Fprintf(b, `<line x1="%s" y1="%s" x2="%s" y2="%s" stroke="%s" stroke-width="0.2"/>`, mm(cx), mm(top), mm(cx), mm(bottom), pal.line)
		}
		label := col.Label
		if l := ttWrap(label, cw-2, 3.8, true, 1); len(l) > 0 {
			label = l[0]
		}
		svgText(b, cx+cw/2, top+5, 3.8, "700", pal.fg, "middle", label)
		for _, e := range col.Entries {
			ex := cx + e.Left*cw + 0.8
			ew := e.Width*cw - 1.6
			ey := gridTop + e.Top*gridH + 0.4
			eh := e.Height*gridH - 0.8
			ttSVGSlot(b, pal, e, ex, ey, ew, eh, true)
		}
	}
}

// ttSVGSlot draws one entry box: time, title, who, and a QR code to the
// description when it has one and the box can hold a readable code.
func ttSVGSlot(b *strings.Builder, pal ttSVGPalette, e ttViewEntry, x, y, w, h float64, withTime bool) {
	fmt.Fprintf(b, `<g class="tt-entry" id="tt-entry-%d">`, e.ID)
	fmt.Fprintf(b, `<clipPath id="tt-clip-%d"><rect x="%s" y="%s" width="%s" height="%s"/></clipPath>`, e.ID, mm(x), mm(y), mm(w), mm(h))
	fmt.Fprintf(b, `<rect x="%s" y="%s" width="%s" height="%s" rx="1.2" fill="%s" stroke="%s" stroke-width="0.35"/>`, mm(x), mm(y), mm(w), mm(h), pal.card[e.Kind], pal.stroke[e.Kind])
	textW := w - 2.4
	if e.URL != "" {
		if q := min(h-2, w*0.42, 18); q >= 8 {
			svgQR(b, e.URL, x+w-q-1, y+h-q-1, q)
			textW -= q + 1
		}
	}
	fmt.Fprintf(b, `<g clip-path="url(#tt-clip-%d)">`, e.ID)
	if h < 9 {
		// A short slot: time and title on one line.
		size := max(2, min(3, h*0.55))
		line := e.Start + "–" + e.End + "  " + e.Title
		if l := ttWrap(line, textW, size, true, 1); len(l) > 0 {
			svgText(b, x+1.2, y+h/2+size*0.36, size, "700", pal.fg, "", l[0])
		}
		b.WriteString(`</g></g>`)
		return
	}
	ty := y + 1.2
	if withTime {
		ty += 2.8
		svgText(b, x+1.2, ty, 2.6, "400", pal.muted, "", e.Start+"–"+e.End)
	}
	titleSize := 3.4
	maxLines := max(1, int((h-(ty-y)-1)/(titleSize*1.2)))
	if e.Who != "" {
		maxLines = max(1, maxLines-1)
	}
	for _, l := range ttWrap(e.Title, textW, titleSize, true, min(maxLines, 3)) {
		ty += titleSize * 1.2
		svgText(b, x+1.2, ty, titleSize, "700", pal.fg, "", l)
	}
	if e.Who != "" {
		ty += 3.4
		if l := ttWrap(e.Who, textW, 2.8, false, 1); len(l) > 0 {
			svgText(b, x+1.2, ty, 2.8, "400", pal.fg, "", l[0])
		}
	}
	b.WriteString(`</g></g>`)
}

// ttSVGList: a single room — one row per entry.
func ttSVGList(b *strings.Builder, pal ttSVGPalette, entries []ttViewEntry, left, top, right, bottom float64) {
	if len(entries) == 0 {
		return
	}
	rowH := min((bottom-top)/float64(len(entries)), 24)
	timeW := max(30, min(4.4, rowH*0.32)*8)
	for i, e := range entries {
		ry := top + float64(i)*rowH
		fmt.Fprintf(b, `<g class="tt-entry" id="tt-entry-%d">`, e.ID)
		if i > 0 {
			fmt.Fprintf(b, `<line x1="%s" y1="%s" x2="%s" y2="%s" stroke="%s" stroke-width="0.25"/>`, mm(left), mm(ry), mm(right), mm(ry), pal.line)
		}
		if e.Kind != "" {
			fmt.Fprintf(b, `<rect x="%s" y="%s" width="1.4" height="%s" fill="%s"/>`, mm(left), mm(ry+1), mm(rowH-2), pal.stroke[e.Kind])
		}
		size := min(4.4, rowH*0.32)
		svgText(b, left+3, ry+rowH/2+size*0.35, size, "700", pal.fg, "", e.Start+"–"+e.End)
		textW := right - left - timeW - 2
		if e.URL != "" {
			if q := min(rowH-2, 18); q >= 8 {
				svgQR(b, e.URL, right-q, ry+(rowH-q)/2, q)
				textW -= q + 2
			}
		}
		sub := strings.Join(nonEmptyStr(e.Who, e.Room), " · ")
		ty := ry + rowH/2 + size*0.35
		if sub != "" {
			ty -= size * 0.6
		}
		if l := ttWrap(e.Title, textW, size, true, 1); len(l) > 0 {
			svgText(b, left+timeW, ty, size, "700", pal.fg, "", l[0])
		}
		if sub != "" {
			if l := ttWrap(sub, textW, size*0.78, false, 1); len(l) > 0 {
				svgText(b, left+timeW, ty+size*1.25, size*0.78, "400", pal.muted, "", l[0])
			}
		}
		b.WriteString(`</g>`)
	}
}

func nonEmptyStr(in ...string) []string {
	var out []string
	for _, s := range in {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// ttPrintSetup loads a published event with a timetable and its days (past
// days included: a printout is often made afterwards too).
func ttPrintSetup(w http.ResponseWriter, r *http.Request, cfg *Config, client *DansalClient, i18n *I18n) (Event, []ttViewDay, string, ttSVGOpts, bool) {
	id, ok := intPathValueOr404(w, r, "id")
	if !ok {
		return Event{}, nil, "", ttSVGOpts{}, false
	}
	e, err := client.GetEvent(r.Context(), id)
	if err != nil || !e.IsPublished || len(e.Timetable) == 0 {
		http.NotFound(w, r)
		return Event{}, nil, "", ttSVGOpts{}, false
	}
	lang := embedLang(r, i18n)
	strs := i18n.Strings(lang)
	days := buildTTDays(e, lang, cfg.Domain, strs.T("evt_timetable_other_room"), time.Now(), false)
	if len(days) == 0 {
		http.NotFound(w, r)
		return Event{}, nil, "", ttSVGOpts{}, false
	}
	q := r.URL.Query()
	o := ttSVGOpts{Portrait: q.Get("orientation") == "portrait", Dark: q.Get("theme") == "dark"}
	if q.Get("banner") == "1" {
		switch {
		case e.ImageURL != "":
			o.Banner = "https://" + cfg.Domain + e.ImageURL
		case e.SeriesImageURL != "":
			o.Banner = "https://" + cfg.Domain + e.SeriesImageURL
		}
		// JPEG, not the stored AVIF: drawing programs can't read AVIF.
		if o.Banner != "" && !strings.Contains(o.Banner, "?") {
			o.Banner += "?format=jpeg"
		}
	}
	return e, days, lang, o, true
}

// ttSubtitle is "Sa 12.12.2026 · Kulturhaus, Leipzig".
func ttSubtitle(e Event, day ttViewDay) string {
	parts := []string{day.Label + day.Date[:4]}
	if e.Location != nil {
		v := e.Location.Location
		if e.Location.Town != "" && !strings.Contains(v, e.Location.Town) {
			v = strings.TrimPrefix(v+", "+e.Location.Town, ", ")
		}
		if v != "" {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, " · ")
}

func ttFooter(cfg *Config, e Event) string {
	return cfg.Domain + "/events/" + strconv.Itoa(e.ID)
}

// timetableSVGHandler serves GET /events/{id}/timetable.svg?day=YYYY-MM-DD
// &orientation=landscape|portrait&theme=light|dark&banner=1&lang=… (default:
// the first day).
func timetableSVGHandler(cfg *Config, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e, days, _, o, ok := ttPrintSetup(w, r, cfg, client, i18n)
		if !ok {
			return
		}
		day := days[0]
		if want := r.URL.Query().Get("day"); want != "" {
			found := false
			for _, d := range days {
				if d.Date == want {
					day, found = d, true
				}
			}
			if !found {
				http.NotFound(w, r)
				return
			}
		}
		w.Header().Set("Content-Type", "image/svg+xml; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`inline; filename="event-%d-timetable-%s.svg"`, e.ID, day.Date))
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("X-Robots-Tag", "noindex")
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>`+"\n")
		fmt.Fprint(w, renderTimetableSVG(e.Title, ttSubtitle(e, day), ttFooter(cfg, e), day, o))
	}
}

// TimetablePrintData is timetable_print.html's data.
type TimetablePrintData struct {
	Lang, Nonce, Title string
	Strings            I18nStrings
	Portrait, Dark     bool
	Pages              []template.HTML // one SVG per day
}

// timetablePrintHandler serves GET /events/{id}/timetable/print: every day
// on its own A4 page, for the browser's print dialog (or "save as PDF").
func timetablePrintHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		e, days, lang, o, ok := ttPrintSetup(w, r, cfg, client, i18n)
		if !ok {
			return
		}
		data := TimetablePrintData{Lang: lang, Nonce: nonceFromRequest(r), Title: e.Title, Strings: i18n.Strings(lang), Portrait: o.Portrait, Dark: o.Dark}
		for _, d := range days {
			// Every text in the SVG went through svgEsc.
			data.Pages = append(data.Pages, template.HTML(renderTimetableSVG(e.Title, ttSubtitle(e, d), ttFooter(cfg, e), d, o)))
		}
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		renderEmbed(w, tmpls.timetablePrint, data)
	}
}
