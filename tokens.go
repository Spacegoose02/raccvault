package main

import (
	"net/http"
	"strings"
)

func (a *App) handleListTokens(w http.ResponseWriter, r *http.Request, u *User) {
	list, err := a.store.listTokens(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (a *App) handleCreateToken(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Name          string  `json:"name"`
		ReadOnly      bool    `json:"read_only"`
		ExpiresInDays float64 `json:"expires_in_days"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	body.Name = headerSafe(strings.TrimSpace(body.Name))
	if body.Name == "" || len(body.Name) > 100 {
		httpError(w, http.StatusBadRequest, "give the token a name (up to 100 characters), like \"backup script\"")
		return
	}
	exp, err := parseHours(body.ExpiresInDays * 24)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	t, err := a.store.createToken(u.ID, body.Name, body.ReadOnly, exp)
	if err != nil {
		serverError(w, err)
		return
	}
	detail := "full access"
	if t.ReadOnly {
		detail = "read-only"
	}
	a.audit(r, u, "token.create", t.Name, detail)
	writeJSON(w, http.StatusCreated, t)
}

func (a *App) handleDeleteToken(w http.ResponseWriter, r *http.Request, u *User) {
	ok, err := a.store.deleteToken(u.ID, r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return
	}
	if !ok {
		httpError(w, http.StatusNotFound, "token not found")
		return
	}
	a.audit(r, u, "token.revoke", r.PathValue("id"), "")
	w.WriteHeader(http.StatusNoContent)
}
