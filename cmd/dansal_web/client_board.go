package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

type ContactPost struct {
	ID               int               `json:"id"`
	EventID          int               `json:"event_id"`
	Type             string            `json:"type"`
	City             string            `json:"city"`
	OsmID            *int64            `json:"osm_id,omitempty"`
	Lat              *float64          `json:"lat,omitempty"`
	Lon              *float64          `json:"lon,omitempty"`
	Persons          int               `json:"persons"`
	Message          string            `json:"message,omitempty"`
	Nickname         string            `json:"nickname"`
	TelegramUsername string            `json:"telegram_username,omitempty"`
	CreatedAt        string            `json:"created_at"`
	Event            *ContactPostEvent `json:"event,omitempty"`
	ImageURLs        []string          `json:"image_urls,omitempty"`
}

type ContactPostEvent struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	StartTime string `json:"start_time"`
	Town      string `json:"town,omitempty"`
	Country   string `json:"country,omitempty"`
}

func (c *DansalClient) GetContactPosts(ctx context.Context, eventID int) ([]ContactPost, error) {
	var posts []ContactPost
	return posts, c.get(ctx, fmt.Sprintf("/api/v1/events/%d/contact-posts", eventID), &posts)
}

func (c *DansalClient) GetAllContactPosts(ctx context.Context, params url.Values) ([]ContactPost, error) {
	path := "/api/v1/contact-posts"
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	var posts []ContactPost
	return posts, c.get(ctx, path, &posts)
}

// CreateContactPost submits a board post and returns (telegramVerifyURL, error).
// telegramVerifyURL is non-empty only when the post was submitted with a Telegram username.
// baseURL is forwarded so the API can generate correct public links in emails.
// CreateContactPost submits a board post and returns (telegramVerifyURL, firstPost, error).
// firstPost is true when this was the first live post for the event (AP notification needed).
func (c *DansalClient) CreateContactPost(ctx context.Context, eventID int, post map[string]any, baseURL, sessionToken, bsToken string) (string, bool, error) {
	body, _ := json.Marshal(post)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+fmt.Sprintf("/api/v1/events/%d/contact-posts", eventID),
		bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	if sessionToken != "" {
		req.Header.Set("Authorization", "Bearer "+sessionToken)
	}
	if bsToken != "" {
		req.Header.Set("X-Board-Session", bsToken)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return "", false, apiErr(resp)
	}
	var result struct {
		TelegramVerifyURL string `json:"telegram_verify_url"`
		FirstPost         bool   `json:"first_post"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", false, err
	}
	return result.TelegramVerifyURL, result.FirstPost, nil
}

func (c *DansalClient) DeleteContactPost(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/contact-posts/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteContactPostByManageToken(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/contact-posts/token/"+token, nil)
	if err != nil {
		return err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("not found")
	}
	if resp.StatusCode == http.StatusGone {
		return fmt.Errorf("expired")
	}
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// ContactPostImageInfo holds the ID and URL of a single contact-post image.
// ID is included so the manage page can build per-image delete URLs.
type ContactPostImageInfo struct {
	ID  int    `json:"id"`
	URL string `json:"url"`
}

// ContactManageResult holds the state of a contact post fetched by manage token.
type ContactManageResult struct {
	ID            int                    `json:"id"`
	EventID       int                    `json:"event_id"`
	Type          string                 `json:"type"`
	City          string                 `json:"city"`
	Persons       int                    `json:"persons"`
	Message       string                 `json:"message"`
	Nickname      string                 `json:"nickname"`
	EmailVerified bool                   `json:"email_verified"`
	ExpiresAt     string                 `json:"expires_at"`
	Expired       bool                   `json:"expired"`
	JustVerified  bool                   `json:"just_verified"`
	FirstPost     bool                   `json:"first_post"`
	Images        []ContactPostImageInfo `json:"images,omitempty"`
}

func (c *DansalClient) GetContactPostByToken(ctx context.Context, token string) (ContactManageResult, error) {
	var result ContactManageResult
	return result, c.get(ctx, "/api/v1/contact-posts/manage/"+token, &result)
}

func (c *DansalClient) UpdateContactPost(ctx context.Context, id int, token string, fields map[string]any) error {
	body, _ := json.Marshal(fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch,
		fmt.Sprintf("%s/api/v1/contact-posts/%d?token=%s", c.BaseURL, id, token),
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/merge-patch+json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return apiErr(resp)
	}
	return nil
}

// BoardSessionInfo holds the email and expiry returned by GET /api/v1/board-sessions/me.
type BoardSessionInfo struct {
	Email     string `json:"email"`
	Nickname  string `json:"nickname"`
	ExpiresAt string `json:"expires_at"`
}

// CreateBoardSession calls POST /api/v1/board-sessions with manageToken as proof
// of email ownership and returns the session token and its expiry string.
func (c *DansalClient) CreateBoardSession(ctx context.Context, manageToken string) (token, expiresAt string, err error) {
	body, _ := json.Marshal(map[string]string{"manage_token": manageToken})
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/board-sessions", bytes.NewReader(body))
	if e != nil {
		return "", "", e
	}
	req.Header.Set("Content-Type", "application/json")
	c.setInternalHeader(req)
	resp, e := c.HTTP.Do(req)
	if e != nil {
		return "", "", e
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", apiErr(resp)
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if e := json.NewDecoder(resp.Body).Decode(&out); e != nil {
		return "", "", e
	}
	return out.Token, out.ExpiresAt, nil
}

// GetBoardSessionMe validates a board session cookie token and returns its info.
// bsToken is the raw token from the dsw_board cookie.
func (c *DansalClient) GetBoardSessionMe(ctx context.Context, bsToken string) (BoardSessionInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/board-sessions/me", nil)
	if err != nil {
		return BoardSessionInfo{}, err
	}
	req.Header.Set("X-Board-Session", bsToken)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return BoardSessionInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return BoardSessionInfo{}, errNotFound
	}
	var info BoardSessionInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return BoardSessionInfo{}, err
	}
	return info, nil
}

// DeleteBoardSession removes the session identified by bsToken from the server.
func (c *DansalClient) DeleteBoardSession(ctx context.Context, bsToken string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+"/api/v1/board-sessions/me", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Board-Session", bsToken)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// RequestBoardSessionRenew asks the API to send a one-time renew link to email.
// Always succeeds (enumeration resistance); errors are suppressed.
func (c *DansalClient) RequestBoardSessionRenew(ctx context.Context, email, baseURL string) error {
	body, _ := json.Marshal(map[string]string{"email": email, "base_url": baseURL})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/board-sessions/renew-request", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// UseBoardSessionRenew consumes a single-use renew token (POSTed in the body,
// #1968) and returns a new board session token and expiry.
func (c *DansalClient) UseBoardSessionRenew(ctx context.Context, renewToken string) (token, expiresAt string, err error) {
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := c.do(ctx, http.MethodPost, "/api/v1/board-sessions/renew", "", tokenBody(renewToken), &out); err != nil {
		return "", "", err
	}
	return out.Token, out.ExpiresAt, nil
}

type Booking struct {
	ID        int    `json:"id"`
	EventID   int    `json:"event_id"`
	Name      string `json:"name"`
	Email     string `json:"email,omitempty"`
	Persons   int    `json:"persons"`
	Message   string `json:"message,omitempty"`
	Status    string `json:"status"`
	QRToken   string `json:"qr_token,omitempty"`
	CreatedAt string `json:"created_at"`
}

func (c *DansalClient) GetBookings(ctx context.Context, eventID int, token string) ([]Booking, error) {
	var out []Booking
	return out, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/events/%d/bookings", eventID), token, nil, &out)
}

func (c *DansalClient) UpdateBookingStatus(ctx context.Context, bookingID int, status, token string) error {
	body, _ := json.Marshal(map[string]string{"status": status})
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/bookings/%d/status", bookingID), token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteBooking(ctx context.Context, bookingID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/bookings/%d", bookingID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) CheckinBooking(ctx context.Context, qrToken, authToken string) (Booking, error) {
	var b Booking
	return b, c.do(ctx, http.MethodGet, "/api/v1/bookings/checkin/"+qrToken, authToken, nil, &b)
}

func (c *DansalClient) CreateBooking(ctx context.Context, eventID int, fields map[string]any, baseURL string) error {
	body, _ := json.Marshal(fields)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+fmt.Sprintf("/api/v1/events/%d/bookings", eventID),
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req) // so the API trusts X-Base-URL (#1972)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("booking_disabled")
	}
	if resp.StatusCode != http.StatusCreated {
		return apiErr(resp)
	}
	return nil
}

type BookingVerifyResult struct {
	QRToken    string `json:"qr_token"`
	CheckinURL string `json:"checkin_url"`
}

func (c *DansalClient) VerifyBooking(ctx context.Context, token string) (BookingVerifyResult, error) {
	var result BookingVerifyResult
	return result, c.do(ctx, http.MethodPost, "/api/v1/bookings/verify", "", tokenBody(token), &result)
}

// ContactPoster creates a pending contact request and returns (telegramVerifyURL, error).
func (c *DansalClient) ContactPoster(ctx context.Context, id int, email, telegram, message, baseURL, sessionToken string) (string, error) {
	body, _ := json.Marshal(map[string]string{"email": email, "telegram": telegram, "message": message})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+fmt.Sprintf("/api/v1/contact-posts/%d/contact", id),
		bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	if sessionToken != "" {
		req.Header.Set("Authorization", "Bearer "+sessionToken)
	}
	c.setInternalHeader(req) // so the API trusts X-Base-URL (#1972)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusNoContent {
		return "", apiErr(resp)
	}
	if resp.StatusCode == http.StatusNoContent {
		return "", nil
	}
	var result map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if tgURL, ok := result["telegram_verify_url"].(string); ok {
		return tgURL, nil
	}
	return "", nil
}

// ResendManage asks the API to email manage links for all live posts at email.
// The API always returns 200 (enumeration resistance); errors here are network
// or server failures. baseURL is forwarded as X-Base-URL so the API can
// construct correct public links in the email.
func (c *DansalClient) ResendManage(ctx context.Context, email, baseURL string) error {
	body, _ := json.Marshal(map[string]string{"email": email})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/api/v1/contact-posts/resend-manage",
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		req.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// UploadContactPostImage uploads imgData as a new image for postID, authorized
// by the post's manage token. Returns the new image ID and URL on success.
func (c *DansalClient) UploadContactPostImage(ctx context.Context, postID int, token string, imgData []byte, filename string) (ContactPostImageInfo, error) {
	body, contentType, err := multipartForm(filename, imgData)
	if err != nil {
		return ContactPostImageInfo{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		fmt.Sprintf("%s/api/v1/contact-posts/%d/images?token=%s", c.BaseURL, postID, url.QueryEscape(token)),
		bytes.NewReader(body))
	if err != nil {
		return ContactPostImageInfo{}, err
	}
	req.Header.Set("Content-Type", contentType)
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return ContactPostImageInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return ContactPostImageInfo{}, apiErr(resp)
	}
	var info ContactPostImageInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return ContactPostImageInfo{}, err
	}
	return info, nil
}

// DeleteContactPostImage deletes a single image from postID, authorized by token.
func (c *DansalClient) DeleteContactPostImage(ctx context.Context, postID, imgID int, token string) error {
	return c.do(ctx, http.MethodDelete,
		fmt.Sprintf("/api/v1/contact-posts/%d/images/%d?token=%s", postID, imgID, url.QueryEscape(token)),
		"", nil, nil, http.StatusNoContent)
}
