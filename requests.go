package main

import (
	"net/http"
	"strings"
)

// File request links ("reverse shares"): anyone with the link can upload
// files into one of the owner's folders, without an account.

func (a *App) handleListRequests(w http.ResponseWriter, r *http.Request, u *User) {
	reqs, err := a.store.listRequests(u.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, reqs)
}

func (a *App) handleCreateRequest(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Title          string  `json:"title"`
		Message        string  `json:"message"`
		FolderID       string  `json:"folder_id"`
		ExpiresInHours float64 `json:"expires_in_hours"`
		MaxFiles       int64   `json:"max_files"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	body.Title = strings.TrimSpace(body.Title)
	if body.Title == "" || len(body.Title) > 200 || len(body.Message) > 2000 || body.MaxFiles < 0 {
		httpError(w, http.StatusBadRequest, "a title (max 200 chars) is required")
		return
	}
	folder, ok := a.destFolder(w, body.FolderID, u)
	if !ok {
		return
	}
	exp, err := parseHours(body.ExpiresInHours)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	req := &Request{ID: randomToken(9), Token: randomToken(16), OwnerID: u.ID, FolderID: folder,
		Title: body.Title, Message: strings.TrimSpace(body.Message), ExpiresAt: exp, CreatedAt: now()}
	if body.MaxFiles > 0 {
		req.MaxFiles = &body.MaxFiles
	}
	if err := a.store.insertRequest(req); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "request.create", req.Title, "")
	writeJSON(w, http.StatusCreated, req)
}

func (a *App) handleDeleteRequest(w http.ResponseWriter, r *http.Request, u *User) {
	req, err := a.store.getRequestBy("id", r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return
	}
	if req == nil || (req.OwnerID != u.ID && !u.IsAdmin) {
		httpError(w, http.StatusNotFound, "request not found")
		return
	}
	if err := a.store.deleteRequest(req.ID); err != nil {
		serverError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- public side ----------

type requestPage struct {
	Request     *Request
	Unavailable string
	MaxBytes    int64
}

// openRequest loads a request link and checks it still accepts uploads.
// For page loads it renders the closed page; for API calls it returns JSON.
func (a *App) openRequest(w http.ResponseWriter, r *http.Request, page bool) *Request {
	req, err := a.store.getRequestBy("token", r.PathValue("token"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	reason := ""
	switch {
	case req == nil:
		reason = "This upload link doesn't exist or was removed."
	case req.ExpiresAt != nil && *req.ExpiresAt <= now():
		reason = "This upload link has expired."
	case !req.Open():
		reason = "This upload link has reached its file limit."
	}
	if reason == "" {
		return req
	}
	if page {
		w.WriteHeader(http.StatusGone)
		a.render(w, "request.html", requestPage{Unavailable: reason})
	} else {
		httpError(w, http.StatusGone, reason)
	}
	return nil
}

func (a *App) handleRequestPage(w http.ResponseWriter, r *http.Request) {
	if req := a.openRequest(w, r, true); req != nil {
		a.render(w, "request.html", requestPage{Request: req, MaxBytes: a.settings().maxUploadBytes()})
	}
}

func (a *App) handleRequestCreateUpload(w http.ResponseWriter, r *http.Request) {
	req := a.openRequest(w, r, false)
	if req == nil {
		return
	}
	if !a.limiter.allow("request-upload:" + clientIP(r)) {
		httpError(w, http.StatusTooManyRequests, "too many uploads started, wait a minute")
		return
	}
	var body newUploadReq
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	a.startUpload(w, body, req.OwnerID, req.FolderID, &req.ID, nil)
}

func (a *App) requestUpload(w http.ResponseWriter, r *http.Request, req *Request) *Upload {
	up, err := a.store.getUpload(r.PathValue("id"))
	if err != nil {
		serverError(w, err)
		return nil
	}
	if up == nil || up.RequestID == nil || *up.RequestID != req.ID {
		httpError(w, http.StatusNotFound, "upload not found")
		return nil
	}
	return up
}

func (a *App) handleRequestUploadStatus(w http.ResponseWriter, r *http.Request) {
	req := a.openRequest(w, r, false)
	if req == nil {
		return
	}
	if up := a.requestUpload(w, r, req); up != nil {
		uploadStatus(w, up)
	}
}

func (a *App) handleRequestUploadChunk(w http.ResponseWriter, r *http.Request) {
	req := a.openRequest(w, r, false)
	if req == nil {
		return
	}
	up := a.requestUpload(w, r, req)
	if up == nil {
		return
	}
	a.receiveChunk(w, r, up, func(up *Upload, sum string) (*File, error) {
		ok, err := a.store.claimRequestSlot(req.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			a.cancelUploadLocked(up.ID)
			return nil, httpErr{http.StatusGone, "This upload link has reached its file limit."}
		}
		f, err := a.finishUpload(up, sum, &req.ID)
		if err == nil {
			a.auditAs(r, 0, f.Uploader, "request.upload", req.Title, f.Name+" ("+humanSize(f.Size)+")")
			a.alertRequestUpload(req, f)
		}
		return f, err
	})
}
