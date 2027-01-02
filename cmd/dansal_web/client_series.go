package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
)

func (c *DansalClient) UploadSeriesImage(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/series/%d/image", id), data, filename, token)
}

func (c *DansalClient) DeleteSeriesImage(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/series/%d/image", id), token)
}

type SeriesEvent struct {
	ID           int    `json:"id"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	StartTime    string `json:"start_time"`
	EndTime      string `json:"end_time"`
	LocationID   *int   `json:"location_id,omitempty"`
	LocationName string `json:"location_name,omitempty"`
	IsCancelled  bool   `json:"is_cancelled"`
	IsPublished  bool   `json:"is_published"`
}

type EventSeries struct {
	ID                int             `json:"id"`
	Slug              string          `json:"slug"`
	Title             string          `json:"title"`
	Description       string          `json:"description"`
	ImageURL          string          `json:"image_url,omitempty"`
	ImageAIGenerated  bool            `json:"image_ai_generated,omitempty"`
	OrganizationID    *int            `json:"organization_id,omitempty"`
	MusicianID        *int            `json:"musician_id,omitempty"`
	InstructorID      *int            `json:"instructor_id,omitempty"`
	DefaultLocationID *int            `json:"default_location_id,omitempty"`
	DefaultStartTime  string          `json:"default_start_time"`
	DefaultEndTime    string          `json:"default_end_time"`
	InviteToken       string          `json:"invite_token,omitempty"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         int64           `json:"updated_at"`
	EventCount        int             `json:"event_count,omitempty"`
	Events            []SeriesEvent   `json:"events,omitempty"`
	TemplateData      json.RawMessage `json:"template_data,omitempty"`
	// Cadence (#1185): human-readable recurrence description, e.g. "every
	// 2nd + 4th Thursday, except holidays". Disclosure-only.
	Cadence string `json:"cadence,omitempty"`
}

func (c *DansalClient) GetSeriesList(ctx context.Context, token string) ([]EventSeries, error) {
	var out []EventSeries
	return out, c.do(ctx, http.MethodGet, "/api/v1/series", token, nil, &out)
}

func (c *DansalClient) GetSeriesListForInstructor(ctx context.Context, instructorID int, token string) ([]EventSeries, error) {
	path := fmt.Sprintf("/api/v1/series?instructor_id=%d", instructorID)
	var out []EventSeries
	return out, c.do(ctx, http.MethodGet, path, token, nil, &out)
}

func (c *DansalClient) GetSeriesListForMusician(ctx context.Context, musicianID int, token string) ([]EventSeries, error) {
	path := fmt.Sprintf("/api/v1/series?musician_id=%d", musicianID)
	var out []EventSeries
	return out, c.do(ctx, http.MethodGet, path, token, nil, &out)
}

func (c *DansalClient) GetSeriesByID(ctx context.Context, id int, token string) (EventSeries, error) {
	var out EventSeries
	return out, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/series/%d", id), token, nil, &out)
}

func (c *DansalClient) CreateSeries(ctx context.Context, body map[string]any, token string) (EventSeries, error) {
	b, _ := json.Marshal(body)
	var out EventSeries
	return out, c.do(ctx, http.MethodPost, "/api/v1/series", token, b, &out, http.StatusCreated)
}

func (c *DansalClient) UpdateSeries(ctx context.Context, id int, body map[string]any, token string) error {
	b, _ := json.Marshal(body)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/series/%d", id), token, b, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteSeries(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/series/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) AddSeriesDate(ctx context.Context, id int, body map[string]any, token string) error {
	b, _ := json.Marshal(body)
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/add-date", id), token, b, nil, http.StatusCreated)
}

func (c *DansalClient) RegenerateSeriesToken(ctx context.Context, id int, token string) (string, error) {
	var result map[string]string
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/token/regenerate", id), token, nil, &result); err != nil {
		return "", err
	}
	return result["invite_token"], nil
}

func (c *DansalClient) RevokeSeriesToken(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/token/revoke", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) UpdateSeriesDescriptions(ctx context.Context, seriesID int, updates []map[string]any, token string) error {
	b, _ := json.Marshal(map[string]any{"updates": updates})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/descriptions", seriesID), token, b, nil, http.StatusNoContent)
}

func (c *DansalClient) RemoveEventFromSeries(ctx context.Context, eventID int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/remove-from-series", eventID), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) ApplySeriesToEvents(ctx context.Context, seriesID int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/apply-to-events", seriesID), token, nil, nil, http.StatusNoContent)
}

// ApplySeriesToEventsMode applies the series to its events. conflict is "skip"
// (default) or "overwrite" (#1612).
func (c *DansalClient) ApplySeriesToEventsMode(ctx context.Context, seriesID int, conflict, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/apply-to-events?conflict=%s", seriesID, url.QueryEscape(conflict)), token, nil, nil, http.StatusNoContent)
}

// SeriesApplyConflicts lists the series events that a series musician would
// clash with (flagged "no live music"), without writing anything (#1612).
func (c *DansalClient) SeriesApplyConflicts(ctx context.Context, seriesID int, token string) ([]int, error) {
	var out struct {
		Conflicts []int `json:"conflicts"`
	}
	if err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/apply-to-events?dry_run=true", seriesID), token, nil, &out); err != nil {
		return nil, err
	}
	return out.Conflicts, nil
}

func (c *DansalClient) AssignEventsToSeries(ctx context.Context, seriesID int, eventIDs []int, token string) error {
	b, _ := json.Marshal(map[string]any{"ids": eventIDs})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/series/%d/assign-events", seriesID), token, b, nil, http.StatusNoContent)
}

func (c *DansalClient) GetSeriesByInviteToken(ctx context.Context, seriesToken string) (EventSeries, error) {
	var out EventSeries
	return out, c.get(ctx, "/api/v1/series-by-token/"+seriesToken, &out)
}

func (c *DansalClient) PatchSeriesEventDescription(ctx context.Context, seriesToken string, eventID int, description string) error {
	b, _ := json.Marshal(map[string]string{"description": description})
	path := fmt.Sprintf("/api/v1/series-by-token/%s/events/%d", seriesToken, eventID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, c.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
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
