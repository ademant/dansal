package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// Per-organization Telegram group (#1945). Kept out of the public
// Organization JSON: only org members and admins see or change it.

type orgTelegramSettings struct {
	ChatID    string        `json:"chat_id"`
	Enabled   bool          `json:"enabled"`
	Lang      string        `json:"lang"`
	Available bool          `json:"available"` // a bot token is configured on this instance
	BotName   string        `json:"bot_name,omitempty"`
	Status    *tgChatStatus `json:"status,omitempty"`
}

// orgTelegramAuth returns the org id when the caller may manage it.
func orgTelegramAuth(w http.ResponseWriter, r *http.Request) (int, bool) {
	callerID, role := callerFromRequest(r)
	if role != RoleAdmin && role != RoleUser {
		writeError(w, "forbidden", http.StatusForbidden)
		return 0, false
	}
	id, ok := requireIntPathValue(w, r, "id", "invalid id")
	if !ok {
		return 0, false
	}
	if role != RoleAdmin && !isOrgMember(callerID, id) {
		writeError(w, "forbidden: not a member of this organization", http.StatusForbidden)
		return 0, false
	}
	return id, true
}

func loadOrgTelegram(id int) (orgTelegramSettings, string, error) {
	var s orgTelegramSettings
	var enabled int
	var name string
	err := db.QueryRow("SELECT name, telegram_chat_id, telegram_enabled, telegram_lang FROM organizations WHERE id=?", id).
		Scan(&name, &s.ChatID, &enabled, &s.Lang)
	s.Enabled = enabled == 1
	s.Available = conf().Server.TelegramBotToken != ""
	s.BotName = conf().Server.TelegramBotName
	return s, name, err
}

// GET /api/v1/organizations/{id}/telegram
func getOrgTelegram(w http.ResponseWriter, r *http.Request) {
	id, ok := orgTelegramAuth(w, r)
	if !ok {
		return
	}
	s, _, err := loadOrgTelegram(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "organization not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if s.ChatID != "" {
		st := telegramChatStatus(s.ChatID)
		s.Status = &st
	}
	writeJSON(w, s)
}

// PUT /api/v1/organizations/{id}/telegram {chat_id, enabled, lang}
func putOrgTelegram(w http.ResponseWriter, r *http.Request) {
	id, ok := orgTelegramAuth(w, r)
	if !ok {
		return
	}
	var req struct {
		ChatID  string `json:"chat_id"`
		Enabled bool   `json:"enabled"`
		Lang    string `json:"lang"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	req.ChatID = strings.TrimSpace(req.ChatID)
	if !validTelegramLang(req.Lang) {
		writeError(w, "unknown language", http.StatusBadRequest)
		return
	}
	cur, name, err := loadOrgTelegram(id)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, "organization not found", http.StatusNotFound)
		return
	}
	if err != nil {
		writeInternalError(w, err)
		return
	}
	if req.Enabled {
		if !cur.Available {
			writeError(w, "no Telegram bot is configured on this instance", http.StatusBadRequest)
			return
		}
		if req.ChatID == "" {
			writeError(w, "a chat id is required", http.StatusBadRequest)
			return
		}
		if req.ChatID != cur.ChatID || !cur.Enabled {
			// The answer decides whether the setting is saved, so this one
			// Telegram call runs in the handler (bounded by telegramClient's
			// timeout); the confirmation message below goes in a goroutine.
			if err := verifyTelegramChat(conf().Server.TelegramBotToken, req.ChatID); err != nil {
				writeError(w, "Telegram: "+err.Error(), http.StatusBadRequest)
				return
			}
			chat, lang := req.ChatID, req.Lang
			if lang == "" {
				lang = conf().Server.TelegramChannelLang
			}
			go func() {
				if err := tgCall("sendMessage", map[string]any{"chat_id": chat, "text": fmt.Sprintf(emailText(lang, "tg_connected"), name)}, nil); err != nil {
					logging.Warnf("telegram: confirmation to org %d chat %s: %v", id, chat, err)
				}
			}()
		}
	} else if req.ChatID != "" && !tgChatIDRe.MatchString(req.ChatID) {
		writeError(w, "chat id must be numeric (e.g. -1001234567890) or @channelname", http.StatusBadRequest)
		return
	}
	enabled := 0
	if req.Enabled {
		enabled = 1
	}
	// updated_at is left alone on purpose: it is the org form's If-Match
	// version, and this setting is saved separately from that form.
	if _, err := db.Exec("UPDATE organizations SET telegram_chat_id=?, telegram_enabled=?, telegram_lang=? WHERE id=?",
		req.ChatID, enabled, req.Lang, id); err != nil {
		writeInternalError(w, err)
		return
	}
	s, _, _ := loadOrgTelegram(id)
	writeJSON(w, s)
}
