package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
	"github.com/ademant/dansal/internal/strutil"
	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/image/font"
)

// Social-media images (#2036): ready-to-post JPEGs for one event or for an
// organization's next events, in two formats — post 1080×1350 (4:5) and
// story 1080×1920 (9:16). No editor: the image is drawn from the data, with
// a QR code back to the event or org page. Generated on demand and cached
// on disk under a content hash, so any change to what is drawn produces a
// new file. Drawing helpers are shared with the generated banner
// (image_draw.go).

const (
	socialWidth       = 1080
	socialPostHeight  = 1350
	socialStoryHeight = 1920
	socialJPEGQuality = 88
	socialPad         = 64
	// socialRenderVersion is part of every cache hash: bump it when the
	// layout changes so cached files are redrawn.
	socialRenderVersion = "2"
	socialOrgDefault    = 5
)

var (
	socialPanel     = color.RGBA{0x16, 0x18, 0x1d, 0xff}
	socialMuted     = color.RGBA{0xc8, 0xcc, 0xd4, 0xff}
	socialCancelRed = color.RGBA{0xc6, 0x28, 0x28, 0xff}
)

// socialFormatHeight maps the {file} path value (post.jpg / story.jpg) to
// the format name and image height; ok false for anything else.
func socialFormatHeight(file string) (format string, height int, ok bool) {
	switch file {
	case "post.jpg":
		return "post", socialPostHeight, true
	case "story.jpg":
		return "story", socialStoryHeight, true
	}
	return "", 0, false
}

// socialOrgMax caps the org list per format: the rows must stay legible.
func socialOrgMax(format string) int {
	if format == "story" {
		return 8
	}
	return 5
}

// socialLang is the request's ?lang= when it is one of the 12, else the
// site default (the text table falls back the same way).
func socialLang(r *http.Request) string {
	if l := r.URL.Query().Get("lang"); l != "" {
		if _, ok := emailTexts[l]; ok {
			return l
		}
	}
	return emailSiteDefault
}

// socialDomain is the host shown in the footer ("more at …").
func socialDomain() string {
	if u, err := url.Parse(publicBaseURL()); err == nil && u.Host != "" {
		return u.Host
	}
	return publicBaseURL()
}

// socialTag is the part of a vocabulary tag the images draw.
type socialTag struct {
	slug, name, emoji string
	col               color.RGBA
	hasCol            bool
}

// socialTagVocab loads the tags in vocabulary order.
func socialTagVocab() []socialTag {
	rows, err := db.Query("SELECT slug, COALESCE(name,''), COALESCE(emoji,''), COALESCE(color,'') FROM tags ORDER BY sort_order, slug")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []socialTag
	for rows.Next() {
		var t socialTag
		var c string
		if rows.Scan(&t.slug, &t.name, &t.emoji, &c) == nil {
			t.col, t.hasCol = parseHexColor(c)
			out = append(out, t)
		}
	}
	return out
}

// socialEventTags returns the event's tags in vocabulary order and the
// brand colour: the colour of its first home-page tag (one with an emoji),
// else the site theme colour. Organizations have no accent colour yet; once
// they do, it goes first here.
func socialEventTags(vocab []socialTag, tags []string) ([]socialTag, color.RGBA) {
	has := map[string]bool{}
	for _, t := range tags {
		has[t] = true
	}
	var out []socialTag
	brand, found := plainBannerBackground, false
	for _, t := range vocab {
		if !has[t.slug] {
			continue
		}
		out = append(out, t)
		if !found && t.emoji != "" && t.hasCol {
			brand, found = t.col, true
		}
	}
	return out, brand
}

// socialImageFile is one source image: path and modification time (for
// the cache hash), and whether it is AI-generated (#1341: keeps the badge).
type socialImageFile struct {
	path  string
	mtime int64
	ai    bool
}

func socialStat(dir string, id int, ai bool) (socialImageFile, bool) {
	p, _, ok := imagePathForID(dir, strconv.Itoa(id))
	if !ok {
		return socialImageFile{}, false
	}
	fi, err := os.Stat(p)
	if err != nil {
		return socialImageFile{}, false
	}
	return socialImageFile{path: p, mtime: fi.ModTime().UnixNano(), ai: ai}, true
}

// socialEventImage follows the event → series → org image chain. Without
// any, the image area is drawn in the brand colour (the "generated banner"
// tier of the chain).
func socialEventImage(e Event) (socialImageFile, bool) {
	if hasImage(e.ID) {
		if f, ok := socialStat(config.Server.ImagesDir, e.ID, e.ImageAIGenerated); ok {
			return f, true
		}
	}
	if e.SeriesID != nil && hasSeriesImage(*e.SeriesID) {
		if f, ok := socialStat(seriesImagesDir, *e.SeriesID, e.SeriesImageAIGenerated); ok {
			return f, true
		}
	}
	if e.OrganizationID != nil && hasOrgImage(*e.OrganizationID) {
		ai := false
		if o, err := getOrganizationByID(db, *e.OrganizationID); err == nil {
			ai = o.ImageAIGenerated
		}
		if f, ok := socialStat(orgImagesDir, *e.OrganizationID, ai); ok {
			return f, true
		}
	}
	return socialImageFile{}, false
}

// socialOrgLogo is the org's logo: its avatar (square, made for this) when
// it has one, else its org image.
func socialOrgLogo(orgID int, ai bool) (socialImageFile, bool) {
	if orgAvatars != nil && orgAvatars.has(orgID) {
		if p, ok := orgAvatars.path(strconv.Itoa(orgID)); ok {
			if fi, err := os.Stat(p); err == nil {
				return socialImageFile{path: p, mtime: fi.ModTime().UnixNano()}, true
			}
		}
	}
	if hasOrgImage(orgID) {
		return socialStat(orgImagesDir, orgID, ai)
	}
	return socialImageFile{}, false
}

func socialLoadImage(f socialImageFile) (image.Image, error) {
	data, err := os.ReadFile(f.path)
	if err != nil {
		return nil, err
	}
	return decodeImageSafely(data)
}

func socialUnix(s string) int64 {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	return 0
}

// socialVenue is "venue, town" (either may be missing).
func socialVenue(e Event) string {
	if e.Location == nil {
		return ""
	}
	parts := []string{}
	if e.Location.Location != "" {
		parts = append(parts, e.Location.Location)
	}
	if e.Location.Town != "" && !strings.Contains(e.Location.Location, e.Location.Town) {
		parts = append(parts, e.Location.Town)
	}
	return strings.Join(parts, ", ")
}

// socialShortDate is "Sa 05.12." for the org list rows.
func socialShortDate(lang string, start int64) (string, string) {
	t := time.Unix(start, 0).In(instanceLoc())
	days := strings.Fields(emailText(lang, "tg_weekdays"))
	wd := ""
	if len(days) == 7 {
		wd = days[t.Weekday()]
	}
	return wd, t.Format("02.01.")
}

// ── event image ────────────────────────────────────────────────────────────

// socialEventSpec is everything drawn on an event image; its hash names the
// cache file.
type socialEventSpec struct {
	format    string
	height    int
	lang      string
	title     string
	when      string
	venue     string
	tags      []socialTag
	brand     color.RGBA
	cancelled bool
	img       socialImageFile
	hasImg    bool
	logo      socialImageFile
	hasLogo   bool
	qrURL     string
	domain    string
}

func buildSocialEventSpec(e Event, format string, height int, lang string) socialEventSpec {
	tags, brand := socialEventTags(socialTagVocab(), e.Tags)
	s := socialEventSpec{
		format: format, height: height, lang: lang,
		title:     e.Title,
		when:      tgWhen(lang, socialUnix(e.StartTime), socialUnix(e.EndTime)),
		venue:     socialVenue(e),
		tags:      tags,
		brand:     brand,
		cancelled: e.IsCancelled,
		qrURL:     tgEventURL(e.ID),
		domain:    socialDomain(),
	}
	s.img, s.hasImg = socialEventImage(e)
	if e.OrganizationID != nil {
		s.logo, s.hasLogo = socialOrgLogo(*e.OrganizationID, false)
	}
	return s
}

func (s socialEventSpec) hash() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%s|%s|%s|%s|%v|%v|%s|%d|%v|%v|%s|%d|%s|%s",
		socialRenderVersion, s.format, s.height, s.lang, s.title, s.when, s.venue, s.brand, s.cancelled,
		s.img.path, s.img.mtime, s.img.ai, s.hasLogo, s.logo.path, s.logo.mtime, s.qrURL, s.domain)
	for _, t := range s.tags {
		fmt.Fprintf(h, "|%s:%s:%v", t.slug, t.name, t.col)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// renderSocialEvent draws the event image: picture on top (with a gradient
// into the text panel), a brand-colour strip, title, time, venue, tag
// badges, and a footer with org logo, domain and QR code.
func renderSocialEvent(s socialEventSpec) (*image.RGBA, error) {
	W, H := socialWidth, s.height
	canvas := image.NewRGBA(image.Rect(0, 0, W, H))
	fillRect(canvas, canvas.Bounds(), socialPanel)

	// Lay the text out first: the picture takes what the text leaves, down
	// to a quarter of the height, so a long title never runs into the footer.
	textW := W - 2*socialPad
	titleSize, maxLines := 66.0, 3
	if s.format == "story" {
		titleSize, maxLines = 76, 4
	}
	titleFace := mustFace(bannerFontBold, titleSize)
	whenFace := mustFace(bannerFontBold, 40)
	venueFace := mustFace(bannerFontRegular, 38)
	badgeFace := mustFace(bannerFontBold, 28)
	titleLines := wrapText(titleFace, s.title, textW, maxLines)
	var venueLines []string
	if s.venue != "" {
		venueLines = wrapText(venueFace, s.venue, textW, 2)
	}
	lineH := int(titleSize * 1.22)
	textH := socialPad + 8 + len(titleLines)*lineH + 20 + 40 + len(venueLines)*54 + socialPad/2
	if len(s.tags) > 0 {
		textH += 40 + 60
	}
	footerTop := H - socialFooterHeight(s.format)
	imgH := min(H*46/100, footerTop-12-textH)
	if s.format == "story" {
		imgH = min(H*44/100, footerTop-12-textH)
	}
	imgH = max(imgH, H/4)

	imgRect := image.Rect(0, 0, W, imgH)
	fillRect(canvas, imgRect, s.brand)
	if s.hasImg {
		if src, err := socialLoadImage(s.img); err == nil {
			drawCover(canvas, imgRect, src)
		} else {
			logging.Warnf("social-image: decode %s: %v", s.img.path, err)
		}
	}
	socialGradient(canvas, imgRect, socialPanel)
	fillRect(canvas, image.Rect(0, imgH, W, imgH+12), s.brand)

	if s.hasImg && s.img.ai {
		socialPill(canvas, mustFace(bannerFontBold, 26), emailText(s.lang, "social_ai"), socialPad/2, socialPad/2, color.RGBA{0, 0, 0, 190}, color.White)
	}
	if s.cancelled {
		band := image.Rect(0, imgH/2-60, W, imgH/2+60)
		fillRect(canvas, band, socialCancelRed)
		face := mustFace(bannerFontBold, 72)
		drawCenteredLine(canvas, face, fitRunes(face, emailText(s.lang, "social_cancelled"), W-2*socialPad), imgH/2+26, color.White)
	}

	y := imgH + 12 + socialPad + 8
	for _, line := range titleLines {
		drawTextAt(canvas, titleFace, line, socialPad, y+int(titleSize), color.White)
		y += lineH
	}
	y += 20 + 40
	drawTextAt(canvas, whenFace, fitRunes(whenFace, s.when, textW), socialPad, y, socialLighten(s.brand))
	for _, line := range venueLines {
		y += 54
		drawTextAt(canvas, venueFace, line, socialPad, y, socialMuted)
	}
	if len(s.tags) > 0 {
		y += 40
		x := socialPad
		for _, t := range s.tags {
			w := textWidth(badgeFace, t.name) + 36
			if x+w > W-socialPad {
				break
			}
			bg := color.RGBA{0x3a, 0x3f, 0x4a, 0xff}
			if t.hasCol {
				bg = t.col
			}
			socialPill(canvas, badgeFace, t.name, x, y, bg, socialTextOn(bg))
			x += w + 14
		}
	}

	socialFooter(canvas, s.lang, s.domain, s.qrURL, s.logo, s.hasLogo, s.format, socialVenueBlock{})
	return canvas, nil
}

// ── org list image ─────────────────────────────────────────────────────────

type socialOrgRow struct {
	// place is the row's second line (#2094): "" when all events share one
	// room, the room when they share a building, else venue · town.
	day, date, title, place string
	cancelled               bool
}

// socialVenueBlock is the footer's venue (#2094), shown instead of "more at
// <domain>" when all events take place in one building.
type socialVenueBlock struct {
	name, address string
}

// socialPlace is a location's name and short name.
type socialPlace struct {
	name, short string
}

// socialPlaceLabel is the short name, else the name.
func socialPlaceLabel(p socialPlace) string {
	if p.short != "" {
		return p.short
	}
	return p.name
}

// socialOrgPlaces decides what the org poster says about where the events
// are (#2094), grouping by building: a room counts as its parent.
//   - one building, one room (or no rooms): the venue goes into the footer,
//     the rows get no location line;
//   - one building, several rooms: the venue in the footer, each row names
//     its room (short name, else name);
//   - several buildings (or an event without venue): each row gets the
//     building's short name (else name) · town, the footer stays generic.
//
// parents maps a room's parent_id to the building's names; the event rows
// only carry the parent's id (its address is already inherited).
func socialOrgPlaces(events []Event, parents map[int]socialPlace) (socialVenueBlock, []string) {
	places := make([]string, len(events))
	if len(events) == 0 {
		return socialVenueBlock{}, places
	}
	type bld struct {
		id    int
		place socialPlace
	}
	building := func(e Event) (bld, bool) {
		if e.Location == nil || e.LocationID == nil {
			return bld{}, false
		}
		if pid := e.Location.ParentID; pid != nil {
			p := parents[*pid]
			if p.name == "" && p.short == "" {
				p = socialPlace{name: e.Location.Location, short: e.Location.ShortName}
			}
			return bld{*pid, p}, true
		}
		return bld{*e.LocationID, socialPlace{e.Location.Location, e.Location.ShortName}}, true
	}
	first, ok := building(events[0])
	oneBuilding, oneRoom := ok, ok
	for _, e := range events[1:] {
		b, ok := building(e)
		if !ok || b.id != first.id {
			oneBuilding = false
		}
		if !ok || *e.LocationID != *events[0].LocationID {
			oneRoom = false
		}
	}
	if oneBuilding {
		loc := events[0].Location
		name := first.place.name
		if name == "" {
			name = first.place.short
		}
		var addr []string
		if loc.Address != "" {
			addr = append(addr, loc.Address)
		}
		if zt := strings.TrimSpace(loc.Zipcode + " " + loc.Town); zt != "" {
			addr = append(addr, zt)
		}
		venue := socialVenueBlock{name: name, address: strings.Join(addr, ", ")}
		if !oneRoom {
			for i, e := range events {
				places[i] = socialPlaceLabel(socialPlace{e.Location.Location, e.Location.ShortName})
			}
		}
		return venue, places
	}
	for i, e := range events {
		b, ok := building(e)
		if !ok {
			continue
		}
		label := socialPlaceLabel(b.place)
		if t := e.Location.Town; t != "" && !strings.Contains(label, t) {
			if label != "" {
				label += " · "
			}
			label += t
		}
		places[i] = label
	}
	return socialVenueBlock{}, places
}

// socialParentPlaces loads the names of the buildings the events' rooms
// belong to.
func socialParentPlaces(events []Event) map[int]socialPlace {
	out := map[int]socialPlace{}
	var ids []any
	for _, e := range events {
		if e.Location != nil && e.Location.ParentID != nil {
			if _, seen := out[*e.Location.ParentID]; !seen {
				out[*e.Location.ParentID] = socialPlace{}
				ids = append(ids, *e.Location.ParentID)
			}
		}
	}
	if len(ids) == 0 {
		return out
	}
	rows, err := db.Query("SELECT id, COALESCE(location,''), COALESCE(short_name,'') FROM locations WHERE id IN ("+sqlPlaceholders(len(ids))+")", ids...)
	if err != nil {
		logging.Warnf("social-image: parent locations: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var p socialPlace
		if rows.Scan(&id, &p.name, &p.short) == nil {
			out[id] = p
		}
	}
	return out
}

type socialOrgSpec struct {
	format  string
	height  int
	lang    string
	name    string
	rows    []socialOrgRow
	brand   color.RGBA
	logo    socialImageFile
	hasLogo bool
	qrURL   string
	domain  string
	venue   socialVenueBlock
}

func (s socialOrgSpec) hash() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|%d|%s|%s|%v|%v|%s|%d|%s|%s",
		socialRenderVersion, s.format, s.height, s.lang, s.name, s.brand, s.hasLogo, s.logo.path, s.logo.mtime, s.qrURL, s.domain)
	fmt.Fprintf(h, "|venue:%s/%s", s.venue.name, s.venue.address)
	for _, r := range s.rows {
		fmt.Fprintf(h, "|%s/%s/%s/%s/%v", r.day, r.date, r.title, r.place, r.cancelled)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// socialOrgUpcoming returns the org's next count published events that
// haven't ended, soonest first.
func socialOrgUpcoming(orgID, count int) ([]Event, error) {
	now := time.Now().Unix()
	rows, err := db.Query(eventListSelect+` WHERE e.organization_id = ? AND e.is_published = 1
		AND COALESCE(NULLIF(e.end_time,0), e.start_time) >= ? ORDER BY e.start_time ASC LIMIT ?`, orgID, now, count)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEventRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func buildSocialOrgSpec(o Organization, events []Event, parents map[int]socialPlace, format string, height int, lang string) socialOrgSpec {
	s := socialOrgSpec{
		format: format, height: height, lang: lang, name: o.Name,
		brand:  plainBannerBackground,
		qrURL:  strings.TrimRight(publicBaseURL(), "/") + "/org/" + url.PathEscape(socialOrgSlug(o)),
		domain: socialDomain(),
	}
	vocab := socialTagVocab()
	var places []string
	s.venue, places = socialOrgPlaces(events, parents)
	for i, e := range events {
		if i == 0 {
			_, s.brand = socialEventTags(vocab, e.Tags)
		}
		day, date := socialShortDate(lang, socialUnix(e.StartTime))
		s.rows = append(s.rows, socialOrgRow{day: day, date: date, title: e.Title, place: places[i], cancelled: e.IsCancelled})
	}
	s.logo, s.hasLogo = socialOrgLogo(o.ID, o.ImageAIGenerated)
	return s
}

// socialOrgSlug is the org page slug, the same rule dansal-web uses.
func socialOrgSlug(o Organization) string {
	if o.ActorName != "" {
		return o.ActorName
	}
	return strutil.OrgSlug(o.Name)
}

// renderSocialOrg draws the "upcoming events" list: org logo and name, then
// one row per event (date block, title, place), then the footer.
func renderSocialOrg(s socialOrgSpec) (*image.RGBA, error) {
	W, H := socialWidth, s.height
	canvas := image.NewRGBA(image.Rect(0, 0, W, H))
	fillRect(canvas, canvas.Bounds(), socialPanel)
	fillRect(canvas, image.Rect(0, 0, W, 16), s.brand)

	y := 16 + socialPad
	x := socialPad
	if s.hasLogo {
		if src, err := socialLoadImage(s.logo); err == nil {
			r := drawContain(canvas, image.Rect(x, y, x+160, y+160), src)
			x = r.Max.X + 32
		}
	}
	nameFace := mustFace(bannerFontBold, 56)
	lines := wrapText(nameFace, s.name, W-socialPad-x, 2)
	ny := y + 160/2 - (len(lines)*66)/2 + 50
	for _, l := range lines {
		drawTextAt(canvas, nameFace, l, x, ny, color.White)
		ny += 66
	}
	y += 160 + 48
	subFace := mustFace(bannerFontBold, 40)
	drawTextAt(canvas, subFace, fitRunes(subFace, emailText(s.lang, "social_upcoming"), W-2*socialPad), socialPad, y, socialLighten(s.brand))
	y += 36

	footerTop := H - socialFooterHeight(s.format)
	if len(s.rows) == 0 {
		face := mustFace(bannerFontRegular, 44)
		drawCenteredLine(canvas, face, emailText(s.lang, "social_none"), (y+footerTop)/2, socialMuted)
	} else {
		rowH := min((footerTop-y-24)/len(s.rows), 230)
		titleSize := min(44.0, float64(rowH)*0.24)
		titleFace := mustFace(bannerFontBold, titleSize)
		townFace := mustFace(bannerFontRegular, titleSize*0.8)
		dayFace := mustFace(bannerFontBold, titleSize*0.8)
		dateFace := mustFace(bannerFontBold, titleSize)
		blockW := int(titleSize * 3.6)
		for i, r := range s.rows {
			top := y + 24 + i*rowH
			block := image.Rect(socialPad, top, socialPad+blockW, top+rowH-24)
			fillRect(canvas, block, s.brand)
			fg := socialTextOn(s.brand)
			cy := (block.Min.Y + block.Max.Y) / 2
			drawCenteredIn(canvas, dayFace, r.day, block, cy-int(titleSize*0.15), fg)
			drawCenteredIn(canvas, dateFace, r.date, block, cy+int(titleSize*0.95), fg)
			tx := block.Max.X + 32
			tw := W - socialPad - tx
			title := r.title
			if r.cancelled {
				title = emailText(s.lang, "social_cancelled") + ": " + title
			}
			tl := wrapText(titleFace, title, tw, 2)
			ty := top + int(titleSize) + 4
			if len(tl) == 1 {
				ty += int(titleSize * 0.4)
			}
			for _, l := range tl {
				col := color.Color(color.White)
				if r.cancelled {
					col = color.RGBA{0xff, 0x8a, 0x80, 0xff}
				}
				drawTextAt(canvas, titleFace, l, tx, ty, col)
				ty += int(titleSize * 1.2)
			}
			if r.place != "" {
				drawTextAt(canvas, townFace, fitRunes(townFace, r.place, tw), tx, ty+4, socialMuted)
			}
		}
	}
	socialFooter(canvas, s.lang, s.domain, s.qrURL, socialImageFile{}, false, s.format, s.venue)
	return canvas, nil
}

// ── shared parts ───────────────────────────────────────────────────────────

func socialFooterHeight(format string) int {
	if format == "story" {
		return 420
	}
	return 300
}

// socialFooter draws the bottom band: optional org logo, "more at <domain>"
// and the QR code (white quiet zone, so phones read it on the dark panel).
// With a venue (#2094) the text is the venue name, its address and the
// domain instead.
func socialFooter(canvas *image.RGBA, lang, domain, qrURL string, logo socialImageFile, hasLogo bool, format string, venue socialVenueBlock) {
	W, H := canvas.Bounds().Dx(), canvas.Bounds().Dy()
	fh := socialFooterHeight(format)
	top := H - fh
	fillRect(canvas, image.Rect(0, top, W, H), color.RGBA{0x0e, 0x10, 0x14, 0xff})
	qrSize := fh - 2*48
	qrRect := image.Rect(W-socialPad-qrSize, top+48, W-socialPad, top+48+qrSize)
	if err := drawQR(canvas, qrRect, qrURL); err != nil {
		logging.Warnf("social-image: qr: %v", err)
	}
	x := socialPad
	if hasLogo {
		if src, err := socialLoadImage(logo); err == nil {
			lh := min(qrSize, 150)
			r := drawContain(canvas, image.Rect(x, top+(fh-lh)/2, x+lh*2, top+(fh+lh)/2), src)
			x = r.Max.X + 32
		}
	}
	maxW := qrRect.Min.X - 32 - x
	if venue.name != "" {
		nameFace := mustFace(bannerFontBold, 44)
		small := mustFace(bannerFontRegular, 30)
		drawTextAt(canvas, nameFace, fitRunes(nameFace, venue.name, maxW), x, top+fh/2-30, color.White)
		if venue.address != "" {
			drawTextAt(canvas, small, fitRunes(small, venue.address, maxW), x, top+fh/2+16, socialMuted)
		}
		drawTextAt(canvas, small, fitRunes(small, domain, maxW), x, top+fh/2+62, socialMuted)
		return
	}
	more := mustFace(bannerFontRegular, 32)
	dom := mustFace(bannerFontBold, 44)
	moreText := emailText(lang, "social_more_at")
	drawTextAt(canvas, more, fitRunes(more, moreText, maxW), x, top+fh/2-8, socialMuted)
	drawTextAt(canvas, dom, fitRunes(dom, domain, maxW), x, top+fh/2+48, color.White)
}

// drawQR renders content as a QR code into r (square), with a white quiet
// zone. Pure Go, no external service.
func drawQR(dst *image.RGBA, r image.Rectangle, content string) error {
	q, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return err
	}
	q.DisableBorder = true
	bm := q.Bitmap()
	n := len(bm)
	if n == 0 {
		return fmt.Errorf("empty qr bitmap")
	}
	fillRect(dst, r, color.White)
	quiet := 2
	mod := r.Dx() / (n + 2*quiet)
	if mod < 1 {
		return fmt.Errorf("qr area too small")
	}
	off := r.Min.X + (r.Dx()-mod*n)/2
	offY := r.Min.Y + (r.Dy()-mod*n)/2
	black := image.NewUniform(color.Black)
	for y, row := range bm {
		for x, on := range row {
			if on {
				draw.Draw(dst, image.Rect(off+x*mod, offY+y*mod, off+(x+1)*mod, offY+(y+1)*mod), black, image.Point{}, draw.Src)
			}
		}
	}
	return nil
}

// socialGradient darkens the lower 40 % of r towards col, so the picture
// runs into the text panel.
func socialGradient(dst *image.RGBA, r image.Rectangle, col color.RGBA) {
	start := r.Max.Y - r.Dy()*40/100
	for y := start; y < r.Max.Y; y++ {
		a := uint8(230 * (y - start) / (r.Max.Y - start))
		fillRect(dst, image.Rect(r.Min.X, y, r.Max.X, y+1), color.RGBA{col.R * a / 255, col.G * a / 255, col.B * a / 255, a})
	}
}

// socialPill draws text on a filled box with its top-left at (x, y).
func socialPill(dst *image.RGBA, face font.Face, text string, x, y int, bg, fg color.Color) {
	m := face.Metrics()
	h := (m.Ascent + m.Descent).Ceil() + 20
	w := textWidth(face, text) + 36
	fillRect(dst, image.Rect(x, y, x+w, y+h), bg)
	drawTextAt(dst, face, text, x+18, y+10+m.Ascent.Ceil(), fg)
}

// drawCenteredIn centres text horizontally in r with its baseline at y.
func drawCenteredIn(dst *image.RGBA, face font.Face, text string, r image.Rectangle, y int, col color.Color) {
	text = fitRunes(face, text, r.Dx()-8)
	drawTextAt(dst, face, text, r.Min.X+(r.Dx()-textWidth(face, text))/2, y, col)
}

// socialTextOn picks black or white text for background bg.
func socialTextOn(bg color.RGBA) color.Color {
	if 299*int(bg.R)+587*int(bg.G)+114*int(bg.B) > 150_000 {
		return color.RGBA{0x11, 0x11, 0x11, 0xff}
	}
	return color.White
}

// socialLighten brightens a dark brand colour so it reads on the panel.
func socialLighten(c color.RGBA) color.RGBA {
	mix := func(v uint8) uint8 { return uint8((int(v) + 255) / 2) }
	if 299*int(c.R)+587*int(c.G)+114*int(c.B) > 120_000 {
		return c
	}
	return color.RGBA{mix(c.R), mix(c.G), mix(c.B), 0xff}
}

// ── cache and handlers ─────────────────────────────────────────────────────

// socialCacheDir holds the generated files; one per (kind, id, format, lang)
// survives — writing a new hash removes the older siblings.
func socialCacheDir() string { return filepath.Join(config.Server.ImagesDir, "social") }

// socialCached returns the cache path for prefix+hash, rendering it first
// when missing.
func socialCached(prefix, hash string, render func() (*image.RGBA, error)) (string, error) {
	dir := socialCacheDir()
	safePrefix := filepath.Base(prefix)
	safePrefix = strings.ReplaceAll(safePrefix, "/", "-")
	safePrefix = strings.ReplaceAll(safePrefix, "\\", "-")
	safePrefix = strings.ReplaceAll(safePrefix, "..", "-")
	path := filepath.Join(dir, safePrefix+hash+".jpg")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	img, err := render()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".social-*.jpg")
	if err != nil {
		return "", err
	}
	if err := jpeg.Encode(tmp, img, &jpeg.Options{Quality: socialJPEGQuality}); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", err
	}
	tmp.Close()
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if old, _ := filepath.Glob(filepath.Join(dir, safePrefix+"*.jpg")); len(old) > 0 {
		for _, p := range old {
			if p != path {
				os.Remove(p)
			}
		}
	}
	return path, nil
}

func serveSocialFile(w http.ResponseWriter, r *http.Request, path, hash, name string) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("ETag", `"`+hash+`"`)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeFile(w, r, path)
}

// socialFileName is a readable download name: "<slug>-post.jpg".
func socialFileName(title, format string) string {
	slug := strutil.Slugify(title)
	if r := []rune(slug); len(r) > 60 {
		slug = strings.TrimRight(string(r[:60]), "-")
	}
	if slug == "" {
		slug = "event"
	}
	return slug + "-" + format + ".jpg"
}

// GET /api/v1/events/{id}/social/{file} — file is post.jpg or story.jpg.
// Public; published events only.
func getEventSocialImage(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if !validNumericPathID(w, idStr, "event") {
		return
	}
	format, height, ok := socialFormatHeight(r.PathValue("file"))
	if !ok {
		writeError(w, "Unknown format (post.jpg or story.jpg)", http.StatusNotFound)
		return
	}
	id, _ := strconv.Atoi(idStr)
	e, err := getEventByID(db, id)
	if err != nil || !e.IsPublished {
		writeError(w, "Event not found", http.StatusNotFound)
		return
	}
	lang := socialLang(r)
	spec := buildSocialEventSpec(e, format, height, lang)
	hash := spec.hash()
	path, err := socialCached(fmt.Sprintf("event-%d-%s-%s-", id, format, lang), hash, func() (*image.RGBA, error) {
		return renderSocialEvent(spec)
	})
	if err != nil {
		logging.Errorf("social-image event %d: %v", id, err)
		writeError(w, "Image generation failed", http.StatusInternalServerError)
		return
	}
	serveSocialFile(w, r, path, hash, socialFileName(e.Title, format))
}

// GET /api/v1/organizations/{id}/social/{file}?count=N — the org's next N
// published events (default 5; at most 5 for post, 8 for story).
func getOrgSocialImage(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if !validNumericPathID(w, idStr, "organization") {
		return
	}
	format, height, ok := socialFormatHeight(r.PathValue("file"))
	if !ok {
		writeError(w, "Unknown format (post.jpg or story.jpg)", http.StatusNotFound)
		return
	}
	id, _ := strconv.Atoi(idStr)
	o, err := getOrganizationByID(db, id)
	if err != nil {
		writeError(w, "Organization not found", http.StatusNotFound)
		return
	}
	count := socialOrgDefault
	if c, err := strconv.Atoi(r.URL.Query().Get("count")); err == nil {
		count = c
	}
	count = max(1, min(count, socialOrgMax(format)))
	events, err := socialOrgUpcoming(id, count)
	if err != nil {
		logging.Errorf("social-image org %d: %v", id, err)
		writeError(w, "Database error", http.StatusInternalServerError)
		return
	}
	lang := socialLang(r)
	spec := buildSocialOrgSpec(o, events, socialParentPlaces(events), format, height, lang)
	hash := spec.hash()
	path, err := socialCached(fmt.Sprintf("org-%d-%s-%s-%d-", id, format, lang, count), hash, func() (*image.RGBA, error) {
		return renderSocialOrg(spec)
	})
	if err != nil {
		logging.Errorf("social-image org %d: %v", id, err)
		writeError(w, "Image generation failed", http.StatusInternalServerError)
		return
	}
	serveSocialFile(w, r, path, hash, socialFileName(o.Name, "events-"+format))
}
