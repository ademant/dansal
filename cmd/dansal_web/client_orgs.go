package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// orgsMissMinGap is the shortest interval between two cache-bypassing
// org list fetches caused by an unknown slug (#2080), so probes for random
// slugs can't turn every miss into a full list fetch.
const orgsMissMinGap = 5 * time.Second

// OrgBySlug returns the organization whose effective slug is slug, and
// whether one exists. A miss in the cached list (orgsTTL) refetches the
// list once, bypassing the cache, before reporting "not found": an org
// created through the API or admin CLI after the cache was filled must be
// reachable at once, not 404 until the cache expires (#2080).
func (c *DansalClient) OrgBySlug(ctx context.Context, slug string) (Organization, bool, error) {
	find := func() (Organization, bool, error) {
		orgs, err := c.GetOrganizations(ctx)
		if err != nil {
			return Organization{}, false, err
		}
		for _, o := range orgs {
			if effectiveSlug(o) == slug {
				return o, true, nil
			}
		}
		return Organization{}, false, nil
	}
	if o, ok, err := find(); ok || err != nil {
		return o, ok, err
	}
	c.mu.Lock()
	refresh := time.Since(c.orgsMissRefresh) >= orgsMissMinGap
	if refresh {
		c.orgsMissRefresh = time.Now()
		c.orgsCache.fetchedAt = time.Time{}
	}
	c.mu.Unlock()
	if !refresh {
		return Organization{}, false, nil
	}
	return find()
}

// OrgStatRecord is returned by GetOrgStats: per-org event/location/source/board-entry counts.
type OrgStatRecord struct {
	ID              int `json:"id"`
	EventCount      int `json:"event_count"`
	LocationCount   int `json:"location_count"`
	SourceCount     int `json:"source_count"`
	BoardEntryCount int `json:"board_entry_count"`
}

// GetOrgStats returns a map of org ID → counts, fetched via a single aggregation query.
func (c *DansalClient) GetOrgStats(ctx context.Context) (map[int]OrgStatRecord, error) {
	var records []OrgStatRecord
	if err := c.get(ctx, "/api/v1/organizations/stats", &records); err != nil {
		return nil, err
	}
	m := make(map[int]OrgStatRecord, len(records))
	for _, r := range records {
		m[r.ID] = r
	}
	return m, nil
}

type Organization struct {
	ID           int    `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	ActorName    string `json:"actor_name,omitempty"`
	Website      string `json:"website,omitempty"`
	Instagram    string `json:"instagram,omitempty"`
	Mastodon     string `json:"mastodon,omitempty"`
	Facebook     string `json:"facebook,omitempty"`
	ContactEmail string `json:"contact_email,omitempty"`
	ContactName  string `json:"contact_name,omitempty"`
	WikidataID   string `json:"wikidata_id,omitempty"`
	// RelayOptOut (#2010): not boosted by the instance relay nor sent to tag
	// followers. No omitempty: the edit form always sends the current value.
	RelayOptOut      bool       `json:"relay_opt_out"`
	CreatedAt        string     `json:"created_at"`
	UpdatedAt        int64      `json:"updated_at,omitempty"`
	UpdatedBy        string     `json:"updated_by,omitempty"`
	ImageURL         string     `json:"image_url,omitempty"`
	ImageMediaType   string     `json:"image_media_type,omitempty"`
	ImageAIGenerated bool       `json:"image_ai_generated,omitempty"`
	AvatarURL        string     `json:"avatar_url,omitempty"`
	NotesMd          string     `json:"notes_md,omitempty"`
	FetchSourceIDs   []int      `json:"fetch_source_ids,omitempty"`
	ChatLinks        []ChatLink `json:"chat_links,omitempty"`
	// Media is the external link list (#1361), read from the single-
	// organization GET; see orgWrite for how writes send it.
	Media []MediaLink `json:"media,omitempty"`
	// HomeTown/HomeRegion/HomeCountryCode (#1936): read-only, resolved by
	// the API; the event page's JSON-LD fallback uses them via
	// orgFallbackPlace, never directly.
	HomeTown        string `json:"home_town,omitempty"`
	HomeRegion      string `json:"home_region,omitempty"`
	HomeCountryCode string `json:"home_country_code,omitempty"`
	// FutureEventCount (#1954): published events not yet started; only set
	// by GetOrganizationsWithEventCounts (?with_event_counts=true).
	FutureEventCount int `json:"future_event_count,omitempty"`
}

// ChatLink is one entry in an organization's chat_links: a community
// chat/list invite (Telegram, Signal, WhatsApp, Threema, Matrix room, or
// Mailman/Postorius mailing list) — distinct from the identity-linking
// mastodon/instagram/facebook fields (see #925).
type ChatLink struct {
	Platform string `json:"platform"`
	URL      string `json:"url"`
}

// ChatPlatformInfo is the web-side display registry entry for a chat_links
// platform: slug (stored/matched value) plus its display label.
type ChatPlatformInfo struct {
	Slug  string
	Label string
}

// chatLinkPlatformOrder is the canonical display order for organization
// chat_links platforms. Must stay in sync with validChatLinkPlatforms in
// cmd/dansal/chat_links.go — adding a platform is one entry in each, no DB
// migration needed (#925).
var chatLinkPlatformOrder = []ChatPlatformInfo{
	{Slug: "telegram", Label: "Telegram"},
	{Slug: "signal", Label: "Signal"},
	{Slug: "whatsapp", Label: "WhatsApp"},
	{Slug: "threema", Label: "Threema"},
	{Slug: "matrix", Label: "Matrix"},
	{Slug: "mailing_list", Label: "Mailing list"},
}

// musicianWrite is the request body for musician create/update. Media is
// declared again here as a pointer (it shadows the embedded field of the same
// JSON name): nil is omitted so callers that never touched links leave the
// stored list alone, while a non-nil pointer — even to an empty slice — is
// sent, which is how the edit form clears every link.
type orgWrite struct {
	Organization
	Media *[]MediaLink `json:"media,omitempty"`
}

func (c *DansalClient) GetOrganizations(ctx context.Context) ([]Organization, error) {
	return cachedList(ctx, c, &c.orgsCache, orgsTTL, "/api/v1/organizations", true)
}

// GetOrganizationsWithEventCounts fetches all organizations with their
// published upcoming/past event counts (#1954) — for the public /organizations
// directory. Not cached: the counts change with every publish.
func (c *DansalClient) GetOrganizationsWithEventCounts(ctx context.Context) ([]Organization, error) {
	return pageAll("/api/v1/organizations?with_event_counts=true", func(u string, out *[]Organization) error {
		return c.get(ctx, u, out)
	})
}

// GetOrganizationDetail always fetches the single-organization endpoint, which
// (unlike the cached list GetOrganization prefers) carries the external media
// links (#1361). Use it where those links are shown or edited.
func (c *DansalClient) GetOrganizationDetail(ctx context.Context, id int) (Organization, error) {
	var org Organization
	if err := c.get(ctx, fmt.Sprintf("/api/v1/organizations/%d", id), &org); err != nil {
		return Organization{}, err
	}
	return org, nil
}

func (c *DansalClient) GetOrganization(ctx context.Context, id int) (Organization, error) {
	orgs, err := c.GetOrganizations(ctx)
	if err == nil {
		for _, o := range orgs {
			if o.ID == id {
				return o, nil
			}
		}
	}
	var org Organization
	if err := c.get(ctx, fmt.Sprintf("/api/v1/organizations/%d", id), &org); err != nil {
		return Organization{}, err
	}
	return org, nil
}

func (c *DansalClient) UploadOrgImage(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/image", id), data, filename, token)
}

func (c *DansalClient) CreateOrganization(ctx context.Context, org Organization, token string) (Organization, error) {
	body, _ := json.Marshal(orgWrite{Organization: org, Media: mediaPtr(org.Media)})
	var out Organization
	if err := c.do(ctx, http.MethodPost, "/api/v1/organizations", token, body, &out, http.StatusCreated); err != nil {
		return Organization{}, err
	}
	c.invalidateOrgs()
	return out, nil
}

func (c *DansalClient) UpdateOrganization(ctx context.Context, id int, org Organization, token string) error {
	body, _ := json.Marshal(orgWrite{Organization: org, Media: mediaPtr(org.Media)})
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/organizations/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateOrgs()
	return nil
}

func (c *DansalClient) DeleteOrganization(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/organizations/%d", id), token, nil, nil, http.StatusOK, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateOrgs()
	return nil
}

func (c *DansalClient) GetMusiciansByOrg(ctx context.Context, orgID int) ([]Musician, error) {
	var ms []Musician
	return ms, c.get(ctx, fmt.Sprintf("/api/v1/musicians?organization_id=%d", orgID), &ms)
}

func (c *DansalClient) DeleteOrgImage(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/image", id), token)
}

func (c *DansalClient) UploadOrgAvatar(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/avatar", id), data, filename, token)
}

func (c *DansalClient) DeleteOrgAvatar(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/organizations/%d/avatar", id), token)
}

type OrgMember struct {
	OrganizationID int    `json:"organization_id"`
	UserID         int    `json:"user_id"`
	Email          string `json:"email,omitempty"`
	DisplayName    string `json:"display_name,omitempty"`
	Role           string `json:"role,omitempty"`
}

func (c *DansalClient) GetOrganizationMembers(ctx context.Context, orgID int, token string) ([]OrgMember, error) {
	var members []OrgMember
	return members, c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/organizations/%d/members", orgID), token, nil, &members)
}

// GetOrganizationMembersBulk fetches members for multiple orgs in one request,
// returning a map of org ID → member list.
func (c *DansalClient) GetOrganizationMembersBulk(ctx context.Context, orgIDs []int, token string) (map[int][]OrgMember, error) {
	if len(orgIDs) == 0 {
		return map[int][]OrgMember{}, nil
	}
	parts := make([]string, len(orgIDs))
	for i, id := range orgIDs {
		parts[i] = strconv.Itoa(id)
	}
	var result map[int][]OrgMember
	return result, c.do(ctx, http.MethodGet,
		"/api/v1/organizations/members?org_ids="+strings.Join(parts, ","), token, nil, &result)
}

// GetUserOrganizationIDs returns the IDs of all organizations the given user belongs to.
func (c *DansalClient) GetUserOrganizationIDs(ctx context.Context, userID int, token string) ([]int, error) {
	var result struct {
		OrganizationIDs []int `json:"organization_ids"`
	}
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/users/%d/organizations", userID), token, nil, &result); err != nil {
		return nil, err
	}
	return result.OrganizationIDs, nil
}

func (c *DansalClient) AddOrgMember(ctx context.Context, orgID, userID int, token string) error {
	body, _ := json.Marshal(map[string]int{"user_id": userID})
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/organizations/%d/members", orgID), token, body, nil, http.StatusCreated)
}

func (c *DansalClient) RemoveOrgMember(ctx context.Context, orgID, userID int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/organizations/%d/members/%d", orgID, userID), token, nil, nil, http.StatusNoContent)
}

// OrgTelegram is an organization's own Telegram group (#1945).
type OrgTelegram struct {
	ChatID    string `json:"chat_id"`
	Enabled   bool   `json:"enabled"`
	Lang      string `json:"lang"`
	Available bool   `json:"available"`
	BotName   string `json:"bot_name,omitempty"`
	Status    *struct {
		LastPostAt  *time.Time `json:"last_post_at,omitempty"`
		LastError   string     `json:"last_error,omitempty"`
		LastErrorAt *time.Time `json:"last_error_at,omitempty"`
	} `json:"status,omitempty"`
}

func (c *DansalClient) GetOrgTelegram(ctx context.Context, orgID int, token string) (*OrgTelegram, error) {
	var t OrgTelegram
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/organizations/%d/telegram", orgID), token, nil, &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// PutOrgTelegram saves the settings; the API checks with Telegram that the
// bot can post in the chat first, hence the longer timeout.
func (c *DansalClient) PutOrgTelegram(ctx context.Context, orgID int, token string, t OrgTelegram) (*OrgTelegram, error) {
	body, _ := json.Marshal(map[string]any{"chat_id": t.ChatID, "enabled": t.Enabled, "lang": t.Lang})
	var out OrgTelegram
	if err := c.doWithTimeout(ctx, 45*time.Second, http.MethodPut, fmt.Sprintf("/api/v1/organizations/%d/telegram", orgID), token, body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
