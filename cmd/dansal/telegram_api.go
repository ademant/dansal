package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
)

// telegramAPIBase is the Bot API origin; tests point it at an httptest server.
var telegramAPIBase = "https://api.telegram.org"

// tgError is a Bot API error answer ("ok": false). RetryAfter is set on 429
// (flood control), in seconds.
type tgError struct {
	Code        int
	Description string
	RetryAfter  int
}

func (e *tgError) Error() string { return "telegram API: " + e.Description }

// notModified: editMessageText with the text the message already has.
func (e *tgError) notModified() bool {
	return strings.Contains(e.Description, "message is not modified")
}

// gone: the message or chat can no longer be edited/posted to (deleted by a
// group admin, bot removed, chat migrated or deleted).
func (e *tgError) gone() bool {
	d := strings.ToLower(e.Description)
	for _, s := range []string{"message to edit not found", "message can't be edited", "chat not found", "bot was kicked", "not a member", "group chat was upgraded", "chat was deleted"} {
		if strings.Contains(d, s) {
			return true
		}
	}
	return false
}

// tgCall POSTs payload as JSON to Bot API method and decodes "result" into
// out (may be nil). The bot token comes from config.
func tgCall(method string, payload, out any) error {
	return tgCallAs(conf().Server.TelegramBotToken, method, payload, out)
}

// tgCallAs is tgCall with a token that is not the configured one yet.
func tgCallAs(token, method string, payload, out any) error {
	if token == "" {
		return fmt.Errorf("telegram_bot_token not configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	resp, err := telegramClient.Post(telegramAPIBase+"/bot"+token+"/"+method, "application/json", bytes.NewReader(body))
	if err != nil {
		// The URL holds the token; never let it reach a log line.
		return fmt.Errorf("telegram API %s: request failed", method)
	}
	defer resp.Body.Close()
	var r struct {
		OK          bool            `json:"ok"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return fmt.Errorf("telegram API %s: HTTP %d, undecodable answer", method, resp.StatusCode)
	}
	if !r.OK {
		return &tgError{Code: r.ErrorCode, Description: r.Description, RetryAfter: r.Parameters.RetryAfter}
	}
	if out != nil && len(r.Result) > 0 {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

// botUserID caches getMe's id for verifyTelegramChat; reset when the token
// changes.
var botUser struct {
	sync.Mutex
	token string
	id    int64
}

func telegramBotID(tok string) (int64, error) {
	botUser.Lock()
	defer botUser.Unlock()
	if botUser.id != 0 && botUser.token == tok {
		return botUser.id, nil
	}
	var me struct {
		ID int64 `json:"id"`
	}
	if err := tgCallAs(tok, "getMe", map[string]any{}, &me); err != nil {
		return 0, err
	}
	botUser.token, botUser.id = tok, me.ID
	return me.ID, nil
}

// verifyTelegramChat checks that the bot can post in chatID (#1944, #1945):
// a group the bot is a member of, or a channel where it is an admin allowed
// to post. Called synchronously when the chat is configured, because the
// answer decides whether the setting is saved; telegramClient's timeout
// bounds it.
func verifyTelegramChat(token, chatID string) error {
	if !tgChatIDRe.MatchString(chatID) {
		return fmt.Errorf("chat id must be numeric (e.g. -1001234567890) or @channelname")
	}
	botID, err := telegramBotID(token)
	if err != nil {
		return err
	}
	var chat struct {
		Type string `json:"type"`
	}
	if err := tgCallAs(token, "getChat", map[string]any{"chat_id": chatID}, &chat); err != nil {
		return fmt.Errorf("bot cannot see this chat (add the bot to the group first): %w", err)
	}
	var m struct {
		Status          string `json:"status"`
		CanPostMessages bool   `json:"can_post_messages"`
		CanSendMessages *bool  `json:"can_send_messages"`
	}
	if err := tgCallAs(token, "getChatMember", map[string]any{"chat_id": chatID, "user_id": botID}, &m); err != nil {
		return err
	}
	switch {
	case chat.Type == "channel":
		if m.Status != "administrator" || !m.CanPostMessages {
			return fmt.Errorf("in a channel the bot must be an administrator allowed to post messages")
		}
	case m.Status == "administrator" || m.Status == "creator" || m.Status == "member":
	case m.Status == "restricted" && m.CanSendMessages != nil && *m.CanSendMessages:
	default:
		return fmt.Errorf("the bot is not allowed to post in this chat (status %q)", m.Status)
	}
	return nil
}

// tgRetryDelay is how long to leave a chat alone after err.
func tgRetryDelay(err error) time.Duration {
	if te, ok := err.(*tgError); ok && te.RetryAfter > 0 {
		return time.Duration(te.RetryAfter) * time.Second
	}
	return 0
}
