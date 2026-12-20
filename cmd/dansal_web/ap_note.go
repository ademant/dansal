package main

import (
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Richer fediverse Note (#2032): a status banner for cancelled and
// postponed events, the admission and the ticket link, in the instance
// language like the other Note texts.

// apNoteStrings holds the instance-language strings for Note texts. main
// stores them at startup and on SIGHUP; the Note builders have no request
// (they run in the delivery loop and the AP endpoints).
var apNoteStrings atomic.Pointer[I18nStrings]

// apNoteLang is the language code of those strings (#2257: contentMap).
var apNoteLang atomic.Pointer[string]

var apNoteStringsFallback = sync.OnceValue(func() I18nStrings {
	i := loadI18n("")
	return i.Strings(i.InstanceLang())
})

var apNoteLangFallback = sync.OnceValue(func() string {
	return loadI18n("").InstanceLang()
})

// setAPNoteStrings publishes the instance-language strings for Notes.
func setAPNoteStrings(i *I18n) {
	lang := i.InstanceLang()
	s := i.Strings(lang)
	apNoteStrings.Store(&s)
	apNoteLang.Store(&lang)
}

// noteLang is the language Notes and Event objects are declared in (#2257):
// the instance language, which the Note frame is written in. Events have no
// language of their own.
func noteLang() string {
	if l := apNoteLang.Load(); l != nil {
		return *l
	}
	return apNoteLangFallback()
}

// langMap returns {lang: s}, or nil when s or the language is empty.
func langMap(s string) map[string]string {
	lang := noteLang()
	if s == "" || lang == "" {
		return nil
	}
	return map[string]string{lang: s}
}

func noteStrings() I18nStrings {
	if s := apNoteStrings.Load(); s != nil {
		return *s
	}
	return apNoteStringsFallback()
}

// noteDate formats a Note's date/time the way buildNoteContent always has.
func noteDate(s string) (string, bool) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return "", false
	}
	return t.Format("02.01.2006 15:04"), true
}

// noteStatusBanner is the first paragraph of a cancelled or postponed
// event's Note, "" otherwise.
func noteStatusBanner(str I18nStrings, e Event) string {
	switch {
	case e.IsCancelled:
		return "<p><strong>❌ " + html.EscapeString(str.T("ap_note_cancelled")) + "</strong></p>"
	case e.PreviousStartTime != "" && e.StartTime != "":
		if d, ok := noteDate(e.StartTime); ok {
			return "<p><strong>🔁 " + html.EscapeString(str.TF("ap_note_postponed", d)) + "</strong></p>"
		}
	}
	return ""
}

// notePriceParts splits a price into currency prefix, number and suffix
// ("€" after the number, "$"/"£" before it, other codes after it).
func notePriceParts(amount float64, currency string) (pre, num, suf string) {
	num = strings.TrimSuffix(strconv.FormatFloat(amount, 'f', 2, 64), ".00")
	switch c := strings.ToUpper(currency); c {
	case "", "EUR":
		return "", num, " €"
	case "GBP":
		return "£", num, ""
	case "USD":
		return "$", num, ""
	default:
		return "", num, " " + c
	}
}

// formatNotePrice renders one amount ("12 €", "$12.50") or, when hi is
// larger, a range ("10–15 €").
func formatNotePrice(lo, hi float64, currency string) string {
	pre, a, suf := notePriceParts(lo, currency)
	if hi <= lo {
		return pre + a + suf
	}
	_, b, _ := notePriceParts(hi, currency)
	return pre + a + "–" + b + suf
}

// noteAdmission is the "🎟 …" admission line (price, sold out / few
// tickets left), "" when nothing is known.
func noteAdmission(str I18nStrings, e Event) string {
	var parts []string
	if p := e.Pricing; p != nil {
		switch p.Type {
		case "free":
			parts = append(parts, str.T("ap_note_free"))
		case "donation":
			if p.Amount > 0 {
				parts = append(parts, str.T("ap_note_donation")+" ("+formatNotePrice(p.Amount, 0, p.Currency)+")")
			} else {
				parts = append(parts, str.T("ap_note_donation"))
			}
		case "single":
			if p.Amount > 0 {
				parts = append(parts, formatNotePrice(p.Amount, 0, p.Currency))
			}
		case "multiple":
			lo, hi, seen := 0.0, 0.0, false
			for _, pr := range p.Prices {
				if !seen || pr.Amount < lo {
					lo = pr.Amount
				}
				if !seen || pr.Amount > hi {
					hi = pr.Amount
				}
				seen = true
			}
			if seen {
				parts = append(parts, formatNotePrice(lo, hi, p.Currency))
			}
		}
	}
	switch e.Availability {
	case "sold_out":
		parts = append(parts, str.T("ap_note_sold_out"))
	case "limited":
		parts = append(parts, str.T("ap_note_limited"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "<p>🎟 " + html.EscapeString(strings.Join(parts, " · ")) + "</p>"
}

// noteTicketLink links the booking URL, or the event page when dansal's own
// registration is open. Nothing for a cancelled or sold-out event.
func noteTicketLink(str I18nStrings, cfg *Config, e Event) string {
	if e.IsCancelled || e.Availability == "sold_out" {
		return ""
	}
	link := e.BookingURL
	if link == "" && e.BookingEnabled {
		link = fmt.Sprintf("https://%s/events/%d", cfg.Domain, e.ID)
	}
	if link == "" {
		return ""
	}
	return fmt.Sprintf(`<p>🎟 %s: <a href="%s" rel="nofollow noopener noreferrer" target="_blank">%s</a></p>`,
		html.EscapeString(str.T("ap_note_tickets")), html.EscapeString(link), html.EscapeString(link))
}

// noteSourceCredit is the import credit of an imported event (#2151) as a
// paragraph: "ℹ️ Source: <a href=original>Attribution</a>"; "" for other
// events. Used by the Note and the Event object.
func noteSourceCredit(str I18nStrings, e Event) string {
	if e.FetchSourceID == 0 || e.federated || e.SourceAttribution == "" {
		return ""
	}
	name := html.EscapeString(e.SourceAttribution)
	if e.SourceURL != "" {
		name = fmt.Sprintf(`<a href="%s" rel="nofollow noopener noreferrer" target="_blank">%s</a>`, html.EscapeString(e.SourceURL), name)
	}
	return fmt.Sprintf("<p>ℹ️ %s: %s</p>", html.EscapeString(str.T("evt_import_credit")), name)
}
