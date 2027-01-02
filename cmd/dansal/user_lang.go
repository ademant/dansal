package main

import (
	"net/http"
	"sync"

	"github.com/ademant/dansal/internal/logging"
)

// users.lang (#2439): the language an account last used the site in, so a
// notification meant for that person (a disputed change) is written in it.
// dansal-web sends it as X-Dansal-Lang on its signed-in calls; only one of
// the 12 email languages is stored, and only when it changed.

// userLangs caches the stored value per user ID, so the write happens once.
var userLangs sync.Map // int → string

func rememberUserLang(r *http.Request) {
	lang := r.Header.Get("X-Dansal-Lang")
	if lang == "" {
		return
	}
	if _, ok := emailTexts[lang]; !ok {
		return
	}
	id, _ := callerFromRequest(r)
	if id <= 0 {
		return
	}
	if v, ok := userLangs.Load(id); ok && v == lang {
		return
	}
	if _, err := db.Exec("UPDATE users SET lang=? WHERE id=? AND lang IS NOT ?", lang, id, lang); err != nil {
		logging.Warnf("users.lang %d: %v", id, err)
		return
	}
	userLangs.Store(id, lang)
}
