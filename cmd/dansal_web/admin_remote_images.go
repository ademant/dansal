package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// /admin/remote-images (#2034): fediverse photos posted with an event
// hashtag, waiting for (or having) admin approval. Admin only.

// RemoteImage mirrors the API's RemoteImage.
type RemoteImage struct {
	ID         int    `json:"id"`
	EventID    int    `json:"event_id"`
	EventTitle string `json:"event_title"`
	EventStart string `json:"event_start"`
	URL        string `json:"url"`
	Alt        string `json:"alt"`
	Actor      string `json:"actor"`
	NoteID     string `json:"note_id"`
	Status     string `json:"status"`
	CreatedAt  int64  `json:"created_at"`
}

func (c *DansalClient) ListRemoteImages(ctx context.Context, status, token string) ([]RemoteImage, error) {
	var out []RemoteImage
	err := c.do(ctx, http.MethodGet, "/api/v1/remote-images?status="+url.QueryEscape(status), token, nil, &out, http.StatusOK)
	return out, err
}

func (c *DansalClient) ApproveRemoteImage(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/api/v1/remote-images/%d/approve", id), token, nil, nil, http.StatusNoContent)
}

func (c *DansalClient) DeleteRemoteImage(ctx context.Context, id int, token string) error {
	return c.do(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/remote-images/%d", id), token, nil, nil, http.StatusNoContent)
}

type AdminRemoteImagesData struct {
	Status string
	Images []RemoteImage
	Error  string
}

func adminRemoteImagesHandler(cfg *Config, tmpls *Templates, client *DansalClient, i18n *I18n) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		status := r.URL.Query().Get("status")
		if status != "approved" {
			status = "pending"
		}
		data := AdminRemoteImagesData{Status: status}
		imgs, err := client.ListRemoteImages(r.Context(), status, getSessionToken(r))
		if err != nil {
			data.Error = err.Error()
		}
		data.Images = imgs
		renderTemplate(w, tmpls.adminRemoteImages, tmplData(r, cfg, i18n, i18n.T(r, "rimg_title"), data))
	}
}

func adminRemoteImageActionHandler(client *DansalClient, approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := requireAdmin(w, r); !ok {
			return
		}
		id, ok := intPathValueOr404(w, r, "id")
		if !ok {
			return
		}
		do := client.DeleteRemoteImage
		if approve {
			do = client.ApproveRemoteImage
		}
		if err := do(r.Context(), id, getSessionToken(r)); err != nil {
			http.Error(w, "remote image: "+err.Error(), http.StatusBadGateway)
			return
		}
		http.Redirect(w, r, safeReferer(r, "/admin/remote-images"), http.StatusSeeOther)
	}
}
