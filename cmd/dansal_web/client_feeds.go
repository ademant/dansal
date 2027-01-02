package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

type FetchSource struct {
	ID             int      `json:"id"`
	URL            string   `json:"url"`
	Type           string   `json:"type"`
	Tags           []string `json:"tags"`
	DanceIDs       []int    `json:"dance_ids,omitempty"`
	OrganizationID *int     `json:"organization_id,omitempty"`
	LastFetchedAt  string   `json:"last_fetched_at,omitempty"`
	LastResult     string   `json:"last_result,omitempty"`
	CreatedAt      string   `json:"created_at"`
	TemplateID     *int     `json:"template_id,omitempty"`
	TemplateMode   string   `json:"template_mode,omitempty"`
	TemplateData   string   `json:"template_data,omitempty"`
	KuferConfig    string   `json:"kufer_config,omitempty"`
	Licence        string   `json:"licence,omitempty"`
	Attribution    string   `json:"attribution,omitempty"`
	TermsURL       string   `json:"terms_url,omitempty"`
	// AttributionDefault (#2151): the credit used while Attribution is empty;
	// prefills the admin form.
	AttributionDefault string `json:"attribution_default,omitempty"`
	OptOut             bool   `json:"opt_out,omitempty"`
	// Robots* (#1545): robots.txt restriction state. RobotsAck* is the recorded
	// acceptance (empty RobotsAckAt = not accepted); RobotsRule is set on the
	// single-feed view when robots.txt currently disallows the URL.
	RobotsAckAt     string `json:"robots_ack_at,omitempty"`
	RobotsAckBy     string `json:"robots_ack_by,omitempty"`
	RobotsAckReason string `json:"robots_ack_reason,omitempty"`
	RobotsAckRule   string `json:"robots_ack_rule,omitempty"`
	RobotsRule      string `json:"robots_rule,omitempty"`
	// PublishMode (#2026): "auto" or "review" (new events stay unpublished
	// until an admin publishes or rejects them).
	PublishMode string `json:"publish_mode,omitempty"`
	// MissingAction (#2028): "flag" or "cancel".
	MissingAction string `json:"missing_action,omitempty"`
	// SitemapPath (#2391), type sitemap-ical: event page path prefix.
	SitemapPath string `json:"sitemap_path,omitempty"`
	// FetchIntervalHours (#2395): hours between scheduled fetches.
	FetchIntervalHours int `json:"fetch_interval_hours,omitempty"`
}

// KuferConfig mirrors cmd/dansal's type of the same name — the JSON shape
// stored in fetch_sources.kufer_config for type="kufer" sources (#932).
type KuferConfig struct {
	Keywords     []string `json:"keywords"`
	SearchURL    string   `json:"search_url,omitempty"`
	SearchMethod string   `json:"search_method,omitempty"`
}

// NewFetchSource is the body of CreateFetchSource (#2419). Empty optional
// fields are left out, so the API applies its defaults.
type NewFetchSource struct {
	URL            string   `json:"url"`
	Type           string   `json:"type"`
	Tags           []string `json:"tags"`
	OrganizationID *int     `json:"organization_id,omitempty"`
	PublishMode    string   `json:"publish_mode,omitempty"`   // #2026
	MissingAction  string   `json:"missing_action,omitempty"` // #2028
	SitemapPath    string   `json:"sitemap_path,omitempty"`   // #2391
	// FetchIntervalHours (#2395); 0 = default.
	FetchIntervalHours int    `json:"fetch_interval_hours,omitempty"`
	KuferConfig        string `json:"kufer_config,omitempty"`
	// RobotsAck confirms a feed robots.txt disallows, with the reason.
	RobotsAck       bool   `json:"robots_ack,omitempty"`
	RobotsAckReason string `json:"-"`
	// TemplateID: mode and data are sent only together with it.
	TemplateID   *int   `json:"template_id,omitempty"`
	TemplateMode string `json:"-"`
	TemplateData string `json:"-"`
}

// MarshalJSON adds the fields that only go with another one.
func (n NewFetchSource) MarshalJSON() ([]byte, error) {
	type plain NewFetchSource
	out := struct {
		plain
		RobotsAckReason *string `json:"robots_ack_reason,omitempty"`
		TemplateMode    *string `json:"template_mode,omitempty"`
		TemplateData    *string `json:"template_data,omitempty"`
	}{plain: plain(n)}
	if n.RobotsAck {
		out.RobotsAckReason = &n.RobotsAckReason
	}
	if n.TemplateID != nil {
		out.TemplateMode, out.TemplateData = &n.TemplateMode, &n.TemplateData
	}
	return json.Marshal(out)
}

// CreateFetchSource creates a feed source; the int is how many events the
// API answered with.
func (c *DansalClient) CreateFetchSource(ctx context.Context, src NewFetchSource, token string) (int, error) {
	body, err := json.Marshal(src)
	if err != nil {
		return 0, err
	}
	var events []any
	if err := c.do(ctx, http.MethodPost, "/api/v1/feeds", token, body, &events, http.StatusOK, http.StatusCreated); err != nil {
		return 0, err
	}
	return len(events), nil
}

// GetFetchSources returns every feed source the token may see. The API's
// default page is 100 rows, which missed newer feeds (#1818, #1827).
func (c *DansalClient) GetFetchSources(ctx context.Context, token string) ([]FetchSource, error) {
	return pageAll("/api/v1/feeds", func(u string, out *[]FetchSource) error {
		return c.do(ctx, http.MethodGet, u, token, nil, out)
	})
}

func (c *DansalClient) GetFetchSource(ctx context.Context, id int, token string) (FetchSource, error) {
	var src FetchSource
	return src, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/feeds/%d", id), token, nil, &src)
}

// FetchSourceUpdate is the body for DansalClient.UpdateFetchSource. A named
// struct rather than another positional parameter, since Licence/
// Attribution/TermsURL/OptOut (#1483) would have made an already-9-parameter
// function harder to call correctly, not easier — same reasoning as
// EventInput in cmd/dansal/events.go.
type FetchSourceUpdate struct {
	Type         string
	Tags         []string
	DanceIDs     []int
	OrgID        *int
	TemplateID   *int
	TemplateMode string
	TemplateData string
	KuferConfig  string
	Licence      string
	Attribution  string
	TermsURL     string
	OptOut       bool
	PublishMode  string // #2026; "" keeps the setting
	// MissingAction (#2028); "" keeps the setting.
	MissingAction string
	// SitemapPath (#2391): sent for type sitemap-ical only.
	SitemapPath string
	// FetchIntervalHours (#2395); 0 keeps the setting.
	FetchIntervalHours int
}

func (c *DansalClient) UpdateFetchSource(ctx context.Context, id int, u FetchSourceUpdate, token string) error {
	payload := map[string]any{
		"type":            u.Type,
		"tags":            u.Tags,
		"dance_ids":       u.DanceIDs,
		"organization_id": u.OrgID,
		"template_id":     u.TemplateID,
		"template_mode":   u.TemplateMode,
		"template_data":   u.TemplateData,
		"kufer_config":    u.KuferConfig,
		"licence":         u.Licence,
		"attribution":     u.Attribution,
		"terms_url":       u.TermsURL,
		"opt_out":         u.OptOut,
	}
	if u.PublishMode != "" {
		payload["publish_mode"] = u.PublishMode
	}
	if u.MissingAction != "" {
		payload["missing_action"] = u.MissingAction
	}
	if u.Type == "sitemap-ical" {
		payload["sitemap_path"] = u.SitemapPath
	}
	if u.FetchIntervalHours > 0 {
		payload["fetch_interval_hours"] = u.FetchIntervalHours
	}
	body, _ := json.Marshal(payload)
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/api/v1/feeds/%d", id), token, body, nil)
}

func (c *DansalClient) DeleteFetchSource(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/feeds/%d", id), token, nil, nil, http.StatusNoContent)
}

type FetchRunResult struct {
	Count     int
	New       int
	Updated   int
	Unchanged int
	// TimezoneFallback and Unparsed (#1392) count events whose time was
	// anchored from the feed's VTIMEZONE or the instance zone, and events
	// dropped as unparseable. Both are surfaced in the run toast so a feed
	// silently degrading no longer looks like a clean import.
	TimezoneFallback int
	Unparsed         int
}

// fetchPollInterval is how often RunFetchSource and the run-now page check a
// running job (#1709).
var fetchPollInterval = 2 * time.Second

// errFetchStillRunning means a run was still going when the wait ended. The
// import keeps running on the API, so this is not a failure.
var errFetchStillRunning = errors.New("fetch still running")

// FetchJob is a feed run the API executes in the background (#1709).
// State is "running", "ok" or "error".
type FetchJob struct {
	JobID     int             `json:"job_id"`
	SourceID  int             `json:"source_id"`
	State     string          `json:"state"`
	Error     string          `json:"error,omitempty"`
	ErrorCode string          `json:"error_code,omitempty"`
	Result    *FetchJobResult `json:"result,omitempty"`
}

// FetchJobResult is the outcome of a run that finished with State "ok".
type FetchJobResult struct {
	Events           []json.RawMessage `json:"events"`
	New              int               `json:"new"`
	Updated          int               `json:"updated"`
	Unchanged        int               `json:"unchanged"`
	TimezoneFallback int               `json:"timezone_fallback"`
	Unparsed         int               `json:"unparsed"`
}

// StartFetchSource starts a run of feed source id on the API and returns its
// job without waiting for the import (#1709). Poll it with GetFetchJob.
func (c *DansalClient) StartFetchSource(ctx context.Context, id int, token string) (FetchJob, error) {
	var job FetchJob
	err := c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/feeds/%d/fetch", id), token, nil, &job, http.StatusAccepted)
	return job, err
}

// GetFetchJob returns the current state of a run started by StartFetchSource.
func (c *DansalClient) GetFetchJob(ctx context.Context, id, jobID int, token string) (FetchJob, error) {
	var job FetchJob
	err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/feeds/%d/fetch/%d", id, jobID), token, nil, &job, http.StatusOK)
	return job, err
}

// RunFetchSource starts a run and waits for it by polling, up to
// FetchRunTimeout (#1395). The timeout only ends the wait: the import is a job
// on the API and keeps running, so the caller gets errFetchStillRunning rather
// than a cancelled import (#1709).
func (c *DansalClient) RunFetchSource(ctx context.Context, id int, token string) (FetchRunResult, error) {
	job, err := c.StartFetchSource(ctx, id, token)
	if err != nil {
		return FetchRunResult{}, err
	}
	timeout := c.FetchRunTimeout
	if timeout <= 0 {
		timeout = fastCallTimeout
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(fetchPollInterval)
	defer ticker.Stop()
	for job.State == "running" {
		select {
		case <-ctx.Done():
			return FetchRunResult{}, ctx.Err()
		case <-deadline.C:
			return FetchRunResult{}, errFetchStillRunning
		case <-ticker.C:
		}
		if job, err = c.GetFetchJob(ctx, id, job.JobID, token); err != nil {
			return FetchRunResult{}, err
		}
	}
	return fetchRunResultFromJob(job)
}

// fetchRunResultFromJob turns a finished job into the run result. A feed
// refused for robots.txt keeps its robots_not_acknowledged code so callers can
// send the admin to the acceptance form (#1545).
func fetchRunResultFromJob(job FetchJob) (FetchRunResult, error) {
	switch job.State {
	case "ok":
		var res FetchRunResult
		if r := job.Result; r != nil {
			res = FetchRunResult{Count: len(r.Events), New: r.New, Updated: r.Updated, Unchanged: r.Unchanged,
				TimezoneFallback: r.TimezoneFallback, Unparsed: r.Unparsed}
		}
		return res, nil
	case "error":
		if job.ErrorCode == "robots_not_acknowledged" {
			return FetchRunResult{}, &apiHTTPError{StatusCode: http.StatusConflict, Message: job.Error, ErrorCode: job.ErrorCode}
		}
		return FetchRunResult{}, errors.New(job.Error)
	}
	return FetchRunResult{}, errFetchStillRunning
}

func (c *DansalClient) BulkDeleteFetchSources(ctx context.Context, ids []int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids})
	return c.do(ctx, http.MethodPost, "/api/v1/feeds/bulk-delete", token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) BulkRunFetchSources(ctx context.Context, ids []int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids})
	// Same FetchRunTimeout-or-fastCallTimeout fallback as RunFetchSource
	// (#1395): a bulk run drives the identical per-source import work, so a
	// slow-but-legitimate feed can be cut off here too if this still used
	// the shared fastCallTimeout (#1400).
	timeout := c.FetchRunTimeout
	if timeout <= 0 {
		timeout = fastCallTimeout
	}
	return c.doWithTimeout(ctx, timeout, http.MethodPost, "/api/v1/feeds/bulk-fetch", token, body, nil, http.StatusOK, http.StatusCreated)
}

func (c *DansalClient) BulkAssignFetchSourceOrg(ctx context.Context, ids []int, orgID *int, token string) error {
	body, _ := json.Marshal(map[string]any{"ids": ids, "organization_id": orgID})
	return c.do(ctx, http.MethodPost, "/api/v1/feeds/bulk-assign-org", token, body, nil, http.StatusNoContent)
}

// CategoryAlias mirrors the JSON returned by /api/v1/category-aliases: a
// mapping from a raw feed category string (e.g. "Bal Folk Termine") to a
// known tag slug (e.g. "bal-folk"), set up via the import preview UI or the
// /admin/category-mappings page (#1093).
type CategoryAlias struct {
	Category string `json:"category"`
	TagSlug  string `json:"tag_slug"`
}

func (c *DansalClient) GetCategoryAliases(ctx context.Context) ([]CategoryAlias, error) {
	var aliases []CategoryAlias
	return aliases, c.get(ctx, "/api/v1/category-aliases", &aliases)
}

func (c *DansalClient) CreateCategoryAlias(ctx context.Context, category, tagSlug, token string) error {
	body, _ := json.Marshal(CategoryAlias{Category: category, TagSlug: tagSlug})
	return c.do(ctx, http.MethodPost, "/api/v1/category-aliases", token, body, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteCategoryAlias(ctx context.Context, category, token string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/category-aliases?category="+url.QueryEscape(category), token, nil, nil, http.StatusNoContent)
}

// FetchSuggestionLocationMapping mirrors cmd/dansal's identically-named type —
// the anonymous submitter's own mapping of one unique feed location name to
// either an existing DB location or manually filled-in details for a new one
// (#1333 phase 1).
type FetchSuggestionLocationMapping struct {
	FeedName          string                      `json:"feed_name"`
	MatchedLocationID *int                        `json:"matched_location_id,omitempty"`
	NewLocation       *FetchSuggestionNewLocation `json:"new_location,omitempty"`
}

// FetchSuggestionNewLocation is the subset of EventLocationRequest's fields
// the public suggest-a-feed form collects for a feed location with no
// existing DB match.
type FetchSuggestionNewLocation struct {
	Location string `json:"location"`
	Address  string `json:"address,omitempty"`
	Zipcode  string `json:"zipcode,omitempty"`
	Town     string `json:"town,omitempty"`
	Country  string `json:"country,omitempty"`
}

// FetchSuggestionReq is the body of DansalClient.SubmitFetchSuggestion,
// mirroring cmd/dansal's FetchSuggestRequest.
type FetchSuggestionReq struct {
	Email            string                           `json:"email"`
	Phone2           string                           `json:"phone2"`
	FeedURL          string                           `json:"feed_url"`
	FeedType         string                           `json:"feed_type,omitempty"`
	OrgID            *int                             `json:"org_id,omitempty"`
	OrgName          string                           `json:"org_name,omitempty"`
	OrgActorName     string                           `json:"org_actor_name,omitempty"`
	OrgDescription   string                           `json:"org_description,omitempty"`
	OrgWebsite       string                           `json:"org_website,omitempty"`
	OrgContactEmail  string                           `json:"org_contact_email,omitempty"`
	LocationMappings []FetchSuggestionLocationMapping `json:"location_mappings,omitempty"`
}

// SubmitFetchSuggestion calls POST /api/v1/feeds/suggest. baseURL is
// forwarded as X-Base-URL (#1336) so the confirmation email's "create an
// account" link points at dansal_web's own public URL, not the API's.
func (c *DansalClient) SubmitFetchSuggestion(ctx context.Context, req FetchSuggestionReq, baseURL string) error {
	body, _ := json.Marshal(req)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/feeds/suggest", bytes.NewReader(body))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if baseURL != "" {
		httpReq.Header.Set("X-Base-URL", baseURL)
	}
	c.setInternalHeader(httpReq) // so the API trusts X-Base-URL (#1972)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return apiErr(resp)
	}
	return nil
}

// PendingFetchSuggestion mirrors cmd/dansal's identically-named type — one
// pending_fetch_suggestions row awaiting admin/org-member review (#1333
// phase 2).
type PendingFetchSuggestion struct {
	ID         int    `json:"id"`
	Email      string `json:"email"`
	FeedURL    string `json:"feed_url"`
	FeedType   string `json:"feed_type"`
	EventCount int    `json:"event_count"`
	OrgID      *int   `json:"org_id,omitempty"`
	OrgName    string `json:"org_name"`
	IsNewOrg   bool   `json:"is_new_org"`
	Status     string `json:"status"`
	CreatedAt  string `json:"created_at"`
}

// ListFetchSuggestions calls GET /api/v1/feeds/suggestions.
func (c *DansalClient) ListFetchSuggestions(ctx context.Context, token string) ([]PendingFetchSuggestion, error) {
	var suggestions []PendingFetchSuggestion
	return suggestions, c.do(ctx, http.MethodGet, "/api/v1/feeds/suggestions", token, nil, &suggestions)
}

// ApproveFetchSuggestion calls POST /api/v1/feeds/suggestions/{id}/approve.
// robotsAck is sent only when the reviewer has accepted a robots.txt
// restriction on the feed (#1545); the API refuses approval without it.
func (c *DansalClient) ApproveFetchSuggestion(ctx context.Context, token string, id int, robotsAck bool, robotsReason string) error {
	path := fmt.Sprintf("/api/v1/feeds/suggestions/%d/approve", id)
	var body []byte
	if robotsAck {
		body, _ = json.Marshal(map[string]any{"robots_ack": true, "robots_ack_reason": robotsReason})
	}
	return c.do(ctx, http.MethodPost, path, token, body, nil)
}

// AckRobotsFetchSource calls POST /api/v1/feeds/{id}/robots-ack: the caller
// accepts that robots.txt restricts this feed, so it is fetched manually only (#1545).
func (c *DansalClient) AckRobotsFetchSource(ctx context.Context, id int, reason, token string) error {
	body, _ := json.Marshal(map[string]any{"robots_ack_reason": reason})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/feeds/%d/robots-ack", id), token, body, nil)
}

// robotsNotAcknowledgedMessage reports whether err is the API's "robots.txt
// restricts this feed; confirm to continue" refusal, and returns its message
// (which names the matched rule) for the UI.
func robotsNotAcknowledgedMessage(err error) (string, bool) {
	var ae *apiHTTPError
	if errors.As(err, &ae) && ae.ErrorCode == "robots_not_acknowledged" {
		return ae.Message, true
	}
	return "", false
}

// RejectFetchSuggestion calls POST /api/v1/feeds/suggestions/{id}/reject.
func (c *DansalClient) RejectFetchSuggestion(ctx context.Context, token string, id int) error {
	path := fmt.Sprintf("/api/v1/feeds/suggestions/%d/reject", id)
	return c.do(ctx, http.MethodPost, path, token, nil, nil)
}

// SyndicationConfig mirrors the API's SyndicationConfig for admin UI.
type SyndicationConfig struct {
	Eventbrite       *EventbriteCfg       `json:"eventbrite,omitempty"`
	SocialDanceToday *SocialDanceTodayCfg `json:"social_dance_today,omitempty"`
}

type EventbriteCfg struct {
	Enabled     bool   `json:"enabled"`
	Token       string `json:"token"`
	OrgID       string `json:"org_id"`
	AutoPublish bool   `json:"auto_publish"`
}

type SocialDanceTodayCfg struct {
	Enabled bool   `json:"enabled"`
	APIKey  string `json:"api_key"`
	OrgSlug string `json:"org_slug"`
}

// PlatformSyncStatus is one platform's sync state from events.external_sync.
type PlatformSyncStatus struct {
	Status     string `json:"status"`
	ExternalID string `json:"external_id,omitempty"`
	URL        string `json:"url,omitempty"`
	SyncedAt   string `json:"synced_at,omitempty"`
	Error      string `json:"error,omitempty"`
}

// ExternalSync mirrors the API's ExternalSync for the admin event UI.
type ExternalSync struct {
	Eventbrite       *PlatformSyncStatus `json:"eventbrite,omitempty"`
	SocialDanceToday *PlatformSyncStatus `json:"social_dance_today,omitempty"`
}

func (c *DansalClient) GetSyndicationConfig(ctx context.Context, orgID int, token string) (*SyndicationConfig, error) {
	var cfg SyndicationConfig
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/organizations/%d/syndication", orgID), token, nil, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *DansalClient) PutSyndicationConfig(ctx context.Context, orgID int, token string, cfg SyndicationConfig) error {
	body, _ := json.Marshal(cfg)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		fmt.Sprintf("%s/api/v1/organizations/%d/syndication", c.BaseURL, orgID),
		bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	c.setInternalHeader(req)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return apiErr(resp)
	}
	return nil
}

// GetEventShareText returns the event's plain-text announcement in lang
// (#2002, GET /api/v1/events/{id}/share-text).
func (c *DansalClient) GetEventShareText(ctx context.Context, eventID int, lang, token string) (string, error) {
	var out struct {
		Text string `json:"text"`
	}
	path := fmt.Sprintf("/api/v1/events/%d/share-text?lang=%s", eventID, url.QueryEscape(lang))
	if err := c.do(ctx, http.MethodGet, path, token, nil, &out); err != nil {
		return "", err
	}
	return out.Text, nil
}

func (c *DansalClient) GetEventSyncStatus(ctx context.Context, eventID int, token string) (*ExternalSync, error) {
	var s ExternalSync
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/events/%d/syndication", eventID), token, nil, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (c *DansalClient) SyndicateTo(ctx context.Context, eventID int, platform, token string) error {
	body, _ := json.Marshal(map[string]string{"target": platform})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/events/%d/syndication", eventID), token, body, nil)
}
