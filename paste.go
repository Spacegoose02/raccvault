package main

import (
	"encoding/json"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// Pastes: turn a piece of text into a file and a share link in one step.
// The share page shows short text inline, with a copy button.

const (
	maxPasteBytes  = 1 << 20   // what /api/pastes accepts
	maxInlineBytes = 256 << 10 // what share pages show inline
	pasteFolder    = "Pastes"
)

func (a *App) handleCreatePaste(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Text           string  `json:"text"`
		Name           string  `json:"name"`
		FolderID       *string `json:"folder_id"` // omitted: the Pastes folder
		ExpiresInHours float64 `json:"expires_in_hours"`
		Password       string  `json:"password"`
		MaxDownloads   int64   `json:"max_downloads"`
		NoLink         bool    `json:"no_link"`
		Keep           bool    `json:"keep"` // keep the file after the link expires
	}
	// JSON escaping can make text longer, so allow some room before the
	// real limit is checked on the decoded text.
	raw, err := io.ReadAll(io.LimitReader(r.Body, 3*maxPasteBytes+1))
	if err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if len(raw) > 3*maxPasteBytes {
		httpError(w, http.StatusRequestEntityTooLarge, "text is over 1 MB; upload it as a file instead")
		return
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		httpError(w, http.StatusBadRequest, "there's no text to save")
		return
	}
	if len(body.Text) > maxPasteBytes {
		httpError(w, http.StatusRequestEntityTooLarge, "text is over 1 MB; upload it as a file instead")
		return
	}
	if !utf8.ValidString(body.Text) {
		httpError(w, http.StatusBadRequest, "text must be UTF-8")
		return
	}
	if body.MaxDownloads < 0 {
		httpError(w, http.StatusBadRequest, "invalid max_downloads")
		return
	}
	exp, err := parseHours(body.ExpiresInHours)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid expiry")
		return
	}
	name := strings.TrimSpace(body.Name)
	generated := name == ""
	if generated {
		name = "Paste " + time.Now().Format("2006-01-02 1504")
	}
	if path.Ext(name) == "" {
		name += ".txt"
	}
	if !validName(name) {
		httpError(w, http.StatusBadRequest, "invalid name")
		return
	}

	var folderID *string
	if body.FolderID != nil {
		var ok bool
		if folderID, ok = a.destFolder(w, *body.FolderID, u); !ok {
			return
		}
	} else {
		id, err := a.ensureFolder(u.ID, nil, pasteFolder)
		if err != nil {
			serverError(w, err)
			return
		}
		folderID = &id
	}
	if !a.checkQuota(w, u.ID, int64(len(body.Text))) {
		return
	}
	var fileExp *int64
	if !body.NoLink && !body.Keep {
		fileExp = exp // the text goes when its link does
	}
	p, err := a.stage(strings.NewReader(body.Text), name)
	if err != nil {
		uploadErr(w, err)
		return
	}
	// Two unnamed pastes in the same minute get the same generated name. They
	// must stay separate files, or the first link would show the second text.
	f, err := a.commitStaged(p, u.ID, folderID, fileExp, generated)
	if err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "file.paste", f.Name, humanSize(f.Size))
	a.alertQuota(u.ID, f.Size)
	out := map[string]any{"file": f}
	if !body.NoLink {
		sh := &Share{ID: randomToken(9), Token: randomToken(16), CreatedAt: now(), FileID: &f.ID, OwnerID: &u.ID, ExpiresAt: exp}
		if body.MaxDownloads > 0 {
			sh.MaxDownloads = &body.MaxDownloads
		}
		if body.Password != "" {
			if err := setSharePassword(sh, body.Password); err != nil {
				httpError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		if err := a.store.insertShare(sh); err != nil {
			serverError(w, err)
			return
		}
		a.audit(r, u, "share.create", f.Name, shareDetail(sh))
		out["share"] = sh
		out["path"] = "/s/" + sh.Token
		if pub := a.settings().PublicURL; pub != "" {
			out["url"] = pub + "/s/" + sh.Token
		}
	}
	writeJSON(w, http.StatusCreated, out)
}

// pasteText loads a share's text for showing inline, or "" when it isn't
// short text.
func (a *App) pasteText(f *File) string {
	if f == nil || f.Preview != "text" || f.Size > maxInlineBytes || f.Size == 0 {
		return ""
	}
	fh, err := a.openContent(f)
	if err != nil {
		return ""
	}
	defer fh.Close()
	b := make([]byte, f.Size)
	n, _ := fh.Read(b)
	if !utf8.Valid(b[:n]) {
		return ""
	}
	return string(b[:n])
}

// handleShareView reveals the text of a limited share (for example burn
// after reading). It's a POST so link previews and prefetchers can't use up
// the link.
func (a *App) handleShareView(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	if p.Locked || p.File == nil || p.CanPreview || p.File.Size > maxInlineBytes || p.File.Preview != "text" {
		http.Redirect(w, r, "/s/"+p.Share.Token, http.StatusSeeOther)
		return
	}
	if !a.countDownload(w, r, p.Share, p.File.Name) {
		return
	}
	p.Text = a.pasteText(p.File)
	p.Revealed = true
	if p.Share.MaxDownloads != nil {
		p.Remaining--
	}
	w.Header().Set("Cache-Control", "no-store")
	a.render(w, "share.html", p)
}
