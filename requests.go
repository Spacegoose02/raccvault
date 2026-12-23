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
		Encrypted      bool    `json:"encrypted"`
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
	if body.Encrypted {
		if k, err := a.store.getEncKey(u.ID); err != nil {
			serverError(w, err)
			return
		} else if k == nil {
			httpError(w, http.StatusBadRequest, "set up your encryption key under Account first")
			return
		}
	}
	req := &Request{ID: randomToken(9), Token: randomToken(16), OwnerID: u.ID, FolderID: folder,
		Title: body.Title, Message: strings.TrimSpace(body.Message), ExpiresAt: exp, CreatedAt: now(), Encrypted: body.Encrypted}
	if body.MaxFiles > 0 {
		req.MaxFiles = &body.MaxFiles
	}
	if err := a.store.insertRequest(req); err != nil {
		serverError(w, err)
		return
	}
	detail := ""
	if req.Encrypted {
		detail = "encrypted"
	}
	a.audit(r, u, "request.create", req.Title, detail)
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
	PublicKey   string // encrypted links: the owner's public key (JWK)
	OwnerName   string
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
	req := a.openRequest(w, r, true)
	if req == nil {
		return
	}
	p := requestPage{Request: req, MaxBytes: a.settings().maxUploadBytes()}
	if req.Encrypted {
		k, err := a.store.getEncKey(req.OwnerID)
		if err != nil {
			serverError(w, err)
			return
		}
		if k == nil {
			w.WriteHeader(http.StatusGone)
			a.render(w, "request.html", requestPage{Unavailable: "This upload link needs its owner to set up encryption again."})
			return
		}
		p.PublicKey = string(k.Public)
		if o, _ := a.store.getUser(req.OwnerID); o != nil {
			p.OwnerName = o.DisplayName
			if p.OwnerName == "" {
				p.OwnerName = o.Username
			}
		}
	}
	a.render(w, "request.html", p)
}

func (a *App) handleRequestCreateUpload(w http.ResponseWriter, r *http.Request) {
	req := a.openRequest(w, r, false)
	if req == nil {
		return
	}
	if !a.uploads.allow(req.ID + ":" + clientIP(r)) {
		w.Header().Set("Retry-After", "5") // the upload page waits and carries on
		httpError(w, http.StatusTooManyRequests, "too many uploads started, wait a minute")
		return
	}
	var body newUploadReq
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if req.Encrypted && !isEncryptedName(body.Name) {
		httpError(w, http.StatusBadRequest, "this link only accepts files encrypted in the browser")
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
		if req.Encrypted {
			if err := a.checkEncrypted(up); err != nil {
				a.cancelUploadLocked(up.ID)
				return nil, err
			}
		}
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
