package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/ademant/dansal/internal/logging"
)

// telegramChannelSettings is the instance group block of telegram-get/-set
// (#1944). Status is output only.
type telegramChannelSettings struct {
	ChatID  string        `json:"chat_id"`
	Lang    string        `json:"lang"`
	Enabled bool          `json:"enabled"`
	Status  *tgChatStatus `json:"status,omitempty"`
}

func adminTelegramGet() adminResponse {
	s := conf().Server
	st := telegramChatStatus(s.TelegramChannelChatID)
	return adminResponse{OK: true, Data: map[string]any{
		"bot_token": s.TelegramBotToken,
		"bot_name":  s.TelegramBotName,
		"channel": telegramChannelSettings{
			ChatID: s.TelegramChannelChatID, Lang: s.TelegramChannelLang, Enabled: s.TelegramChannelEnabled, Status: &st,
		},
	}}
}

// telegramGroupHeartbeat reports the instance group poster for heartbeat-get.
func telegramGroupHeartbeat() ChannelStatus {
	s := conf().Server
	cs := ChannelStatus{Configured: s.TelegramChannelEnabled && s.TelegramChannelChatID != ""}
	if !cs.Configured {
		return cs
	}
	st := telegramChatStatus(s.TelegramChannelChatID)
	cs.LastChecked = st.LastRun
	cs.OK = st.LastError == ""
	cs.Error = st.LastError
	return cs
}

// validTelegramLang: "" (site default) or one of the 12 languages.
func validTelegramLang(lang string) bool {
	_, ok := emailTexts[lang]
	return lang == "" || ok
}

func adminTelegramSet(req adminRequest) adminResponse {
	cur := conf().Server
	token := cmp.Or(req.TelegramBotToken, cur.TelegramBotToken)
	greet := false
	c := req.TelegramChannel
	if c != nil {
		c.ChatID = strings.TrimSpace(c.ChatID)
		if !validTelegramLang(c.Lang) {
			return adminResponse{OK: false, Error: "unknown language " + c.Lang}
		}
		if c.Enabled && c.ChatID == "" {
			return adminResponse{OK: false, Error: "a chat id is required to enable the Telegram group"}
		}
		if c.Enabled && (c.ChatID != cur.TelegramChannelChatID || !cur.TelegramChannelEnabled) {
			// The bot must be able to post there before the setting is saved.
			if err := verifyTelegramChat(token, c.ChatID); err != nil {
				return adminResponse{OK: false, Error: "telegram group: " + err.Error()}
			}
			greet = true
		}
	}
	err := updateConf(func(n *Config) error {
		n.Server.TelegramBotToken = cmp.Or(req.TelegramBotToken, n.Server.TelegramBotToken)
		n.Server.TelegramBotName = cmp.Or(req.TelegramBotName, n.Server.TelegramBotName)
		if c != nil {
			n.Server.TelegramChannelChatID = c.ChatID
			n.Server.TelegramChannelLang = c.Lang
			n.Server.TelegramChannelEnabled = c.Enabled
		}
		return nil
	})
	if err != nil {
		return configSaveFailed(err)
	}
	if greet {
		chat, text := c.ChatID, fmt.Sprintf(emailText(c.Lang, "tg_connected"), publicBaseURL())
		go func() {
			_ = tgCallAs(token, "sendMessage", map[string]any{"chat_id": chat, "text": text}, nil)
		}()
	}
	return adminResponse{OK: true}
}

func configSaveFailed(err error) adminResponse {
	return adminResponse{OK: false, Error: "config save failed: " + err.Error()}
}

func adminMatrixGet() adminResponse {
	tokenSet := conf().Server.MatrixAccessToken != ""
	return adminResponse{OK: true, Data: map[string]any{
		"homeserver":     conf().Server.MatrixHomeserver,
		"has_token":      tokenSet,
		"event_rooms":    conf().Server.MatrixEventRooms,
		"room_lock_days": matrixRoomLockDays(),
		"room_lang":      conf().Server.MatrixRoomLang,
	}}
}

func adminMatrixSet(req adminRequest) adminResponse {
	if d := req.MatrixRoomLockDays; d != nil && (*d < 1 || *d > 365) {
		return adminResponse{OK: false, Error: "matrix_room_lock_days must be 1–365"}
	}
	if l := req.MatrixRoomLang; l != nil && *l != "" {
		if _, ok := emailTexts[*l]; !ok {
			return adminResponse{OK: false, Error: "unknown matrix_room_lang"}
		}
	}
	err := updateConf(func(n *Config) error {
		n.Server.MatrixHomeserver = cmp.Or(req.MatrixHomeserver, n.Server.MatrixHomeserver)
		n.Server.MatrixAccessToken = cmp.Or(req.MatrixAccessToken, n.Server.MatrixAccessToken)
		if req.MatrixEventRooms != nil {
			n.Server.MatrixEventRooms = *req.MatrixEventRooms
		}
		if req.MatrixRoomLockDays != nil {
			n.Server.MatrixRoomLockDays = *req.MatrixRoomLockDays
		}
		if req.MatrixRoomLang != nil {
			n.Server.MatrixRoomLang = *req.MatrixRoomLang
		}
		return nil
	})
	if err != nil {
		return configSaveFailed(err)
	}
	return adminResponse{OK: true}
}

func adminMatrixLogin(req adminRequest) adminResponse {
	hs := strings.TrimRight(strings.TrimSpace(req.MatrixHomeserver), "/")
	if hs == "" || req.MatrixUsername == "" || req.MatrixPassword == "" {
		return adminResponse{OK: false, Error: "homeserver, username and password are required"}
	}
	body, _ := json.Marshal(map[string]any{
		"type":     "m.login.password",
		"user":     req.MatrixUsername,
		"password": req.MatrixPassword,
		"identifier": map[string]string{
			"type": "m.id.user",
			"user": req.MatrixUsername,
		},
	})
	loginURL := hs + "/_matrix/client/v3/login"
	if u, err2 := url.Parse(loginURL); err2 != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return adminResponse{OK: false, Error: "invalid homeserver URL"}
	}
	resp, err := safeClient.Post(loginURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return adminResponse{OK: false, Error: fmt.Sprintf("Matrix login request failed: %v", err)}
	}
	defer resp.Body.Close()
	var result struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
		ErrCode     string `json:"errcode"`
	}
	json.NewDecoder(resp.Body).Decode(&result)
	if result.AccessToken == "" {
		msg := result.Error
		if msg == "" {
			msg = fmt.Sprintf("Matrix returned HTTP %d", resp.StatusCode)
		}
		return adminResponse{OK: false, Error: "Matrix login failed: " + msg}
	}
	if err := updateConf(func(n *Config) error {
		n.Server.MatrixHomeserver, n.Server.MatrixAccessToken = hs, result.AccessToken
		return nil
	}); err != nil {
		return adminResponse{OK: false, Error: "token obtained but config save failed: " + err.Error()}
	}
	return adminResponse{OK: true}
}

func adminHeartbeatGet() adminResponse {
	heartbeatMu.RLock()
	status := heartbeatResult
	heartbeatMu.RUnlock()
	status.IntervalMins = conf().Server.HeartbeatIntervalMins
	status.TelegramGroup = telegramGroupHeartbeat()
	return adminResponse{OK: true, Data: status}
}

func adminHeartbeatSet(req adminRequest) adminResponse {
	if req.HeartbeatIntervalMins <= 0 {
		return adminResponse{OK: false, Error: "interval must be > 0"}
	}
	if err := updateConf(func(n *Config) error {
		n.Server.HeartbeatIntervalMins = req.HeartbeatIntervalMins
		return nil
	}); err != nil {
		return configSaveFailed(err)
	}
	return adminResponse{OK: true}
}

// adminMatrixRoom (#2159): dansal-web asks for an event's board room on a
// visitor's click; created here if needed. Data: {"url": matrix.to link}.
func adminMatrixRoom(req adminRequest) adminResponse {
	u, err := ensureMatrixRoom(req.EventID, time.Now())
	switch {
	case errors.Is(err, errMatrixRoomsOff), errors.Is(err, errMatrixRoomClosed):
		return adminResponse{OK: false, Error: "unavailable"}
	case err != nil:
		logging.Errorf("matrix rooms: event %d on click: %v", req.EventID, err)
		return adminResponse{OK: false, Error: "matrix error"}
	}
	return adminResponse{OK: true, Data: map[string]string{"url": u}}
}
