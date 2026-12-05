package main

import (
	"encoding/json"
	"errors"
	"net/http"
)

// Org Telegram group proxy (#1945) for the org edit page's fieldset.

func orgTelegramGuard(w http.ResponseWriter, r *http.Request, client *DansalClient) (int, bool) {
	su, ok := requireLogin(w, r)
	if !ok {
		return 0, false
	}
	id, ok := intPathValueOr400(w, r, "id", "invalid id")
	if !ok {
		return 0, false
	}
	if !canManageOrg(su, id, memberOrgSet(r, client, su)) {
		forbidden(w, r)
		return 0, false
	}
	return id, true
}

// GET /admin/orgs/{id}/telegram
func adminOrgTelegramGetHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := orgTelegramGuard(w, r, client)
		if !ok {
			return
		}
		t, err := client.GetOrgTelegram(r.Context(), id, getSessionToken(r))
		if err != nil {
			http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
			return
		}
		writeJSONResponse(w, http.StatusOK, t)
	}
}

// POST /admin/orgs/{id}/telegram — JSON {chat_id, enabled, lang}. A
// verification failure comes back as 400 {"error": "..."} for the form.
func adminOrgTelegramSaveHandler(client *DansalClient) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := orgTelegramGuard(w, r, client)
		if !ok {
			return
		}
		var in OrgTelegram
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
			writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
			return
		}
		t, err := client.PutOrgTelegram(r.Context(), id, getSessionToken(r), in)
		if err != nil {
			var ae *apiHTTPError
			if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest {
				writeJSONResponse(w, http.StatusBadRequest, map[string]string{"error": ae.Message})
				return
			}
			writeJSONResponse(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSONResponse(w, http.StatusOK, t)
	}
}
