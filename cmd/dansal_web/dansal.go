package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

type Dance struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug,omitempty"` // #2230: /dances/{slug}
	Description string `json:"description,omitempty"`
	// #2230: published, non-cancelled events (all / not yet ended).
	EventCount    int `json:"event_count,omitempty"`
	UpcomingCount int `json:"upcoming_count,omitempty"`
}

type Tag struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Category   string `json:"category"`
	Emoji      string `json:"emoji,omitempty"`
	HomeGroup  string `json:"home_group,omitempty"`
	Color      string `json:"color,omitempty"`
	SortOrder  int    `json:"sort_order"`
	EventCount int    `json:"event_count,omitempty"`
	// Synonyms/Hashtags (#1942, #1943) come from tags.yaml; read them
	// through tag_vocab.go, not directly.
	Synonyms map[string][]string `json:"synonyms,omitempty"`
	Hashtags []string            `json:"hashtags,omitempty"`
}

type Instructor struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Bio       string `json:"bio,omitempty"`
	Website   string `json:"website,omitempty"`
	Email     string `json:"email,omitempty"`
	Mastodon  string `json:"mastodon,omitempty"`
	Instagram string `json:"instagram,omitempty"`
	Facebook  string `json:"facebook,omitempty"`
	AvatarURL string `json:"avatar_url,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt int64  `json:"updated_at,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`

	FutureEventCount int `json:"future_event_count,omitempty"`
	PastEventCount   int `json:"past_event_count,omitempty"`
}

type Musician struct {
	ID               int    `json:"id"`
	Bandname         string `json:"bandname"`
	ShortName        string `json:"short_name,omitempty"`
	Internetsite     string `json:"internetsite,omitempty"`
	Description      string `json:"description,omitempty"`
	MBID             string `json:"mbid,omitempty"`
	WikidataID       string `json:"wikidata_id,omitempty"`
	DiscogsID        string `json:"discogs_id,omitempty"`
	Country          string `json:"country,omitempty"`
	BeginYear        int    `json:"begin_year,omitempty"`
	Biography        string `json:"biography,omitempty"`
	MembersJSON      string `json:"members_json,omitempty"`
	AlbumsJSON       string `json:"albums_json,omitempty"`
	Mastodon         string `json:"mastodon,omitempty"`
	Instagram        string `json:"instagram,omitempty"`
	Facebook         string `json:"facebook,omitempty"`
	Soundcloud       string `json:"soundcloud,omitempty"`
	Spotify          string `json:"spotify,omitempty"`
	Deezer           string `json:"deezer,omitempty"`
	Genre            string `json:"genre,omitempty"`
	Email            string `json:"email,omitempty"`
	ImageURL         string `json:"image_url,omitempty"`
	ImageAIGenerated bool   `json:"image_ai_generated,omitempty"`
	AvatarURL        string `json:"avatar_url,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	UpdatedAt        int64  `json:"updated_at,omitempty"`
	UpdatedBy        string `json:"updated_by,omitempty"`
	// Aliases are other spellings of the name (#2202); in the list too, so
	// the people search and import matching can use them.
	Aliases []string `json:"aliases,omitempty"`
	// Media is the external link list (#1360). Read from the single-musician
	// GET; on writes see musicianWrite, which decides whether it is sent.
	Media []MediaLink `json:"media,omitempty"`
	// Gallery is the uploaded picture gallery (#1362) and GalleryMax the
	// API's per-musician limit; both only on the single-musician GET. The
	// form-built Musician never carries them, so writes don't send them.
	Gallery    []GalleryImage `json:"gallery,omitempty"`
	GalleryMax int            `json:"gallery_max,omitempty"`

	FutureEventCount int    `json:"future_event_count,omitempty"`
	PastEventCount   int    `json:"past_event_count,omitempty"`
	NextEventAt      string `json:"next_event_at,omitempty"`
}

// mediaPtr returns a pointer to links when the caller populated the list
// (non-nil — even empty, which clears it) and nil otherwise, so a Location or
// Organization built without any media information never touches the stored
// links.
func mediaPtr(links []MediaLink) *[]MediaLink {
	if links == nil {
		return nil
	}
	return &links
}

type musicianWrite struct {
	Musician
	Media   *[]MediaLink `json:"media,omitempty"`
	Aliases *[]string    `json:"aliases,omitempty"` // same rule as Media (#2202)
}

func (c *DansalClient) GetMusicians(ctx context.Context) ([]Musician, error) {
	return cachedList(ctx, c, &c.musiciansCache, musiciansTTL, "/api/v1/musicians?with_event_counts=true", true)
}

func (c *DansalClient) GetMusician(ctx context.Context, id int) (Musician, error) {
	var m Musician
	return m, c.get(ctx, fmt.Sprintf("/api/v1/musicians/%d", id), &m)
}

func (c *DansalClient) CreateMusician(ctx context.Context, m Musician, token string) (Musician, error) {
	w := musicianWrite{Musician: m}
	if m.Media != nil {
		w.Media = &m.Media
	}
	if m.Aliases != nil {
		w.Aliases = &m.Aliases
	}
	body, _ := json.Marshal(w)
	var out []Musician
	if err := c.do(ctx, http.MethodPost, "/api/v1/musicians", token, body, &out, http.StatusCreated); err != nil {
		return Musician{}, err
	}
	c.invalidateMusicians()
	if len(out) == 0 {
		return Musician{}, nil
	}
	return out[0], nil
}

// SetMusicianAliases replaces a musician's name variants via PATCH, leaving
// every other field as it is (#2236).
func (c *DansalClient) SetMusicianAliases(ctx context.Context, id int, aliases []string, token string) error {
	if aliases == nil {
		aliases = []string{}
	}
	body, _ := json.Marshal(map[string]any{"aliases": aliases})
	if err := c.doMergePatch(ctx, fmt.Sprintf("/api/v1/musicians/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

func (c *DansalClient) UpdateMusician(ctx context.Context, id int, m Musician, token string) error {
	// The edit form always submits its full link list, so always send it.
	links := m.Media
	if links == nil {
		links = []MediaLink{}
	}
	// Likewise the name variants (#2202).
	aliases := m.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	body, _ := json.Marshal(musicianWrite{Musician: m, Media: &links, Aliases: &aliases})
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/musicians/%d", id), token, body, nil); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

func (c *DansalClient) DeleteMusician(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/musicians/%d", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateMusicians()
	return nil
}

func (c *DansalClient) GetInstructors(ctx context.Context) ([]Instructor, error) {
	return pageAll("/api/v1/instructors?with_event_counts=true", func(u string, out *[]Instructor) error {
		return c.get(ctx, u, out)
	})
}

func (c *DansalClient) GetInstructor(ctx context.Context, id int) (Instructor, error) {
	var out Instructor
	return out, c.get(ctx, fmt.Sprintf("/api/v1/instructors/%d", id), &out)
}

func (c *DansalClient) CreateInstructor(ctx context.Context, inst Instructor, token string) (Instructor, error) {
	body, _ := json.Marshal(inst)
	var out Instructor
	return out, c.do(ctx, http.MethodPost, "/api/v1/instructors", token, body, &out, http.StatusCreated)
}

func (c *DansalClient) UpdateInstructor(ctx context.Context, id int, inst Instructor, token string) error {
	body, _ := json.Marshal(inst)
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/instructors/%d", id), token, body, nil)
}

func (c *DansalClient) DeleteInstructor(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/instructors/%d", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) UploadMusicianImage(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/image", id), data, filename, token)
}

// ── event creation types ───────────────────────────────────────────────────

// GalleryImage is one uploaded gallery picture (#1362).
type GalleryImage struct {
	ID          int    `json:"id"`
	Caption     string `json:"caption"`
	AIGenerated bool   `json:"ai_generated"`
	URL         string `json:"url"`
	ThumbURL    string `json:"thumb_url"`
}

// GalleryItemUpdate is one entry of UpdateMusicianGallery's ordered list.
type GalleryItemUpdate struct {
	ID          int    `json:"id"`
	Caption     string `json:"caption"`
	AIGenerated bool   `json:"ai_generated"`
}

// UploadMusicianGalleryImage adds one picture to a musician's gallery.
func (c *DansalClient) UploadMusicianGalleryImage(ctx context.Context, id int, data []byte, filename, caption string, ai bool, token string) error {
	fields := []string{"caption", caption}
	if ai {
		fields = append(fields, "ai_generated", "1")
	}
	body, contentType, err := multipartForm(filename, data, fields...)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+fmt.Sprintf("/api/v1/musicians/%d/gallery-images", id), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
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

// UpdateMusicianGallery sets the gallery's order, captions and AI flags;
// pictures left out of items are deleted.
func (c *DansalClient) UpdateMusicianGallery(ctx context.Context, id int, items []GalleryItemUpdate, token string) error {
	if items == nil {
		items = []GalleryItemUpdate{}
	}
	body, _ := json.Marshal(map[string]any{"items": items})
	return c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/musicians/%d/gallery", id), token, body, nil)
}

func (c *DansalClient) DeleteMusicianImage(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/image", id), token)
}

// uploadAvatar posts a single "image" file. token may be empty for manage-token
// endpoints that identify the request via the path instead.
func (c *DansalClient) uploadAvatar(ctx context.Context, path string, data []byte, filename, token string) error {
	body, contentType, err := multipartForm(filename, data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", contentType)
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

func (c *DansalClient) UploadMusicianAvatar(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/avatar", id), data, filename, token)
}

func (c *DansalClient) UploadInstructorAvatar(ctx context.Context, id int, data []byte, filename, token string) error {
	return c.uploadAvatar(ctx, fmt.Sprintf("/api/v1/instructors/%d/avatar", id), data, filename, token)
}

func (c *DansalClient) deleteAvatar(ctx context.Context, path, token string) error {
	return c.do(ctx, http.MethodDelete, path, token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteMusicianAvatar(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/musicians/%d/avatar", id), token)
}

func (c *DansalClient) DeleteInstructorAvatar(ctx context.Context, id int, token string) error {
	return c.deleteAvatar(ctx, fmt.Sprintf("/api/v1/instructors/%d/avatar", id), token)
}

// ── contact board ────────────────────────────────────────────────────────────

// ── board sessions (#1047) ───────────────────────────────────────────────────

// ── bookings ─────────────────────────────────────────────────────────────────

// ── users & invites ───────────────────────────────────────────────────────────

func (c *DansalClient) GetDances(ctx context.Context) ([]Dance, error) {
	return cachedList(ctx, c, &c.dancesCache, dancesTTL, "/api/v1/dances", false)
}

func (c *DansalClient) GetTags(ctx context.Context) ([]Tag, error) {
	tags, err := cachedList(ctx, c, &c.tagsCache, tagsTTL, "/api/v1/tags", false)
	if err == nil {
		setTagVocab(tags) // for code without a client: AP builders (#1942)
	}
	return tags, err
}

func (c *DansalClient) GetTagMap(ctx context.Context) (map[string]Tag, error) {
	tags, err := c.GetTags(ctx)
	if err != nil {
		return nil, err
	}
	m := make(map[string]Tag, len(tags))
	for _, t := range tags {
		m[t.Slug] = t
	}
	return m, nil
}

func (c *DansalClient) CreateDance(ctx context.Context, name, token string) (Dance, error) {
	body, _ := json.Marshal(map[string]string{"name": name})
	var d Dance
	if err := c.do(ctx, http.MethodPost, "/api/v1/dances", token, body, &d, http.StatusCreated); err != nil {
		return Dance{}, err
	}
	c.invalidateDances()
	return d, nil
}

// UpdateDance replaces a dance's name and description (#1290) — full
// replace, matching the API's PUT semantics; there's no partial-update
// PATCH for this small an entity.
func (c *DansalClient) UpdateDance(ctx context.Context, id int, name, description, token string) (Dance, error) {
	body, _ := json.Marshal(Dance{Name: name, Description: description})
	var d Dance
	if err := c.do(ctx, http.MethodPut, fmt.Sprintf("/api/v1/dances/%d", id), token, body, &d, http.StatusOK); err != nil {
		return Dance{}, err
	}
	c.invalidateDances()
	return d, nil
}

func (c *DansalClient) DeleteDance(ctx context.Context, id int, token string) error {
	if err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/dances/%d", id), token, nil, nil, http.StatusNoContent); err != nil {
		return err
	}
	c.invalidateDances()
	return nil
}

// DashboardAttention holds scoped counts of items needing review.
type DashboardAttention struct {
	PendingRegistrations    int `json:"pending_registrations"`
	PendingEventSuggestions int `json:"pending_event_suggestions"`
	PossibleDuplicates      int `json:"possible_duplicates"`
	PendingEdits            int `json:"pending_edits"`
	NotVerifiedEventCount   int `json:"not_verified_event_count"`
	// Review inbox queues (#2369); the admin-only ones are 0 for others.
	Suggestions           int `json:"suggestions"`
	SuggestionsUnverified int `json:"suggestions_unverified"`
	NoLocation            int `json:"no_location"`
	ImportReview          int `json:"import_review"`
	RemoteImages          int `json:"remote_images"`
	FetchSuggestions      int `json:"fetch_suggestions"`
	BookingsWaiting       int `json:"bookings_waiting"`
}

// GetDashboardAttention returns the scoped counts of items needing review for the caller.
func (c *DansalClient) GetDashboardAttention(ctx context.Context, token string) (DashboardAttention, error) {
	var a DashboardAttention
	return a, c.do(ctx, http.MethodGet, "/api/v1/dashboard/attention", token, nil, &a)
}

// ── Event Series ──────────────────────────────────────────────────────────────

// Syndication proxy helpers (#971, #953) — used by admin event handlers.
