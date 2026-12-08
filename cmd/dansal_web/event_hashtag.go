package main

import (
	"fmt"
	"regexp"
	"strings"
)

// Event hashtags (#2034): every event's fediverse posts carry
// #<prefix>_<short code>, e.g. #dansal_4f3a9c21. People who post photos of
// the event (Pixelfed) use it; a post with it from an account dansal
// follows is offered to the admins as the event's image (ap_remote_image.go).

var (
	validHashtagPrefix = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,23}$`)
	validShortCode     = regexp.MustCompile(`^[0-9a-z]{4,16}$`)
)

// eventHashtagName returns the event's hashtag without "#", "" when the
// prefix is off/invalid or the event has no short code.
func eventHashtagName(cfg *Config, shortCode string) string {
	if !validHashtagPrefix.MatchString(cfg.EventHashtagPrefix) || !validShortCode.MatchString(shortCode) {
		return ""
	}
	return cfg.EventHashtagPrefix + "_" + shortCode
}

// apEventHashtag is the Hashtag object; its href is the event page.
func apEventHashtag(cfg *Config, e Event) (APHashtag, bool) {
	name := eventHashtagName(cfg, e.ShortCode)
	if name == "" {
		return APHashtag{}, false
	}
	return APHashtag{Type: "Hashtag", Name: "#" + name, Href: fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)}, true
}

// shortCodesFromHashtags returns the short codes of the event hashtags among
// names (with or without "#", any case — servers lowercase or not).
func shortCodesFromHashtags(cfg *Config, names []string) []string {
	if !validHashtagPrefix.MatchString(cfg.EventHashtagPrefix) {
		return nil
	}
	prefix := strings.ToLower(cfg.EventHashtagPrefix) + "_"
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(n), "#"))
		code, ok := strings.CutPrefix(n, prefix)
		if ok && validShortCode.MatchString(code) && !seen[code] {
			seen[code] = true
			out = append(out, code)
		}
	}
	return out
}

// apEventImage is the event's image attachment: the uploaded image (JPEG
// variant, #1054), else an approved fediverse photo (#2034) linked as is.
func apEventImage(cfg *Config, e Event) (APDocument, bool) {
	if e.ImageURL != "" {
		return APDocument{
			Type:      "Document",
			MediaType: "image/jpeg", // honest: apImageURL points at ?format=jpeg (#1054)
			URL:       apImageURL(cfg, e.ImageURL),
			Name:      e.Title,
		}, true
	}
	if e.RemoteImageURL == "" {
		return APDocument{}, false
	}
	alt := e.RemoteImageAlt
	if alt == "" {
		alt = e.Title
	}
	return APDocument{Type: "Document", MediaType: imageMediaType(e.RemoteImageURL), URL: e.RemoteImageURL, Name: alt}, true
}

// imageMediaType guesses an image's type from its URL path; JPEG otherwise.
func imageMediaType(raw string) string {
	p := strings.ToLower(raw)
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	for ext, mt := range map[string]string{".png": "image/png", ".webp": "image/webp", ".avif": "image/avif", ".gif": "image/gif"} {
		if strings.HasSuffix(p, ext) {
			return mt
		}
	}
	return "image/jpeg"
}
