package main

import (
	"bytes"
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
	s := config.Server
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
	s := config.Server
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
	oldToken := config.Server.TelegramBotToken
	if req.TelegramBotToken != "" {
		config.Server.TelegramBotToken = req.TelegramBotToken
	}
	if c := req.TelegramChannel; c != nil {
		c.ChatID = strings.TrimSpace(c.ChatID)
		if !validTelegramLang(c.Lang) {
			config.Server.TelegramBotToken = oldToken
			return adminResponse{OK: false, Error: "unknown language " + c.Lang}
		}
		s := config.Server
		changed := c.ChatID != s.TelegramChannelChatID || (c.Enabled && !s.TelegramChannelEnabled)
		if c.Enabled && c.ChatID == "" {
			config.Server.TelegramBotToken = oldToken
			return adminResponse{OK: false, Error: "a chat id is required to enable the Telegram group"}
		}
		if c.Enabled && changed {
			// The bot must be able to post there before the setting is saved.
			if err := verifyTelegramChat(c.ChatID); err != nil {
				config.Server.TelegramBotToken = oldToken
				return adminResponse{OK: false, Error: "telegram group: " + err.Error()}
			}
			chat, lang := c.ChatID, c.Lang
			go func() {
				_ = tgCall("sendMessage", map[string]any{"chat_id": chat, "text": fmt.Sprintf(emailText(lang, "tg_connected"), publicBaseURL())}, nil)
			}()
		}
		config.Server.TelegramChannelChatID = c.ChatID
		config.Server.TelegramChannelLang = c.Lang
		config.Server.TelegramChannelEnabled = c.Enabled
	}
	if req.TelegramBotName != "" {
		config.Server.TelegramBotName = req.TelegramBotName
	}
	if configFilePath != "" {
		if err := saveConfig(configFilePath); err != nil {
			return adminResponse{OK: false, Error: "config save failed: " + err.Error()}
		}
	}
	return adminResponse{OK: true}
}

func adminMatrixGet() adminResponse {
	tokenSet := config.Server.MatrixAccessToken != ""
	return adminResponse{OK: true, Data: map[string]any{
		"homeserver":     config.Server.MatrixHomeserver,
		"has_token":      tokenSet,
		"event_rooms":    config.Server.MatrixEventRooms,
		"room_lock_days": matrixRoomLockDays(),
		"room_lang":      config.Server.MatrixRoomLang,
	}}
}

func adminMatrixSet(req adminRequest) adminResponse {
	if req.MatrixHomeserver != "" {
		config.Server.MatrixHomeserver = req.MatrixHomeserver
	}
	if req.MatrixAccessToken != "" {
		config.Server.MatrixAccessToken = req.MatrixAccessToken
	}
	if req.MatrixEventRooms != nil {
		config.Server.MatrixEventRooms = *req.MatrixEventRooms
	}
	if req.MatrixRoomLockDays != nil {
		if d := *req.MatrixRoomLockDays; d < 1 || d > 365 {
			return adminResponse{OK: false, Error: "matrix_room_lock_days must be 1–365"}
		}
		config.Server.MatrixRoomLockDays = *req.MatrixRoomLockDays
	}
	if req.MatrixRoomLang != nil {
		l := *req.MatrixRoomLang
		if _, ok := emailTexts[l]; l != "" && !ok {
			return adminResponse{OK: false, Error: "unknown matrix_room_lang"}
		}
		config.Server.MatrixRoomLang = l
	}
	if configFilePath != "" {
		if err := saveConfig(configFilePath); err != nil {
			return adminResponse{OK: false, Error: "config save failed: " + err.Error()}
		}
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
	config.Server.MatrixHomeserver = hs
	config.Server.MatrixAccessToken = result.AccessToken
	if configFilePath != "" {
		if err := saveConfig(configFilePath); err != nil {
			return adminResponse{OK: false, Error: "token obtained but config save failed: " + err.Error()}
		}
	}
	return adminResponse{OK: true}
}

func adminHeartbeatGet() adminResponse {
	heartbeatMu.RLock()
	status := heartbeatResult
	heartbeatMu.RUnlock()
	status.IntervalMins = config.Server.HeartbeatIntervalMins
	status.TelegramGroup = telegramGroupHeartbeat()
	return adminResponse{OK: true, Data: status}
}

func adminHeartbeatSet(req adminRequest) adminResponse {
	if req.HeartbeatIntervalMins <= 0 {
		return adminResponse{OK: false, Error: "interval must be > 0"}
	}
	config.Server.HeartbeatIntervalMins = req.HeartbeatIntervalMins
	if configFilePath != "" {
		if err := saveConfig(configFilePath); err != nil {
			return adminResponse{OK: false, Error: "config save failed: " + err.Error()}
		}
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
