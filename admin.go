package main

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// ---------- users ----------

type userRow struct {
	*User
	TwoFactor  bool  `json:"two_factor"`
	UsedBytes  int64 `json:"used_bytes"`
	Files      int64 `json:"files"`
	QuotaBytes int64 `json:"quota_bytes"`
}

func (a *App) handleListUsers(w http.ResponseWriter, r *http.Request, u *User) {
	users, err := a.store.listUsers()
	if err != nil {
		serverError(w, err)
		return
	}
	usage, err := a.store.usageByUser()
	if err != nil {
		serverError(w, err)
		return
	}
	out := []userRow{}
	for _, x := range users {
		row := userRow{User: x, QuotaBytes: a.quotaBytes(x), TwoFactor: a.store.has2FA(x.ID)}
		if us := usage[x.ID]; us != nil {
			row.UsedBytes, row.Files = us.Bytes, us.Files
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *App) handleCreateUser(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Email    string `json:"email"`
		IsAdmin  bool   `json:"is_admin"`
		QuotaMB  *int64 `json:"quota_mb"`
	}
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	body.Username = strings.TrimSpace(body.Username)
	if !validName(body.Username) || strings.ContainsAny(body.Username, " @") {
		httpError(w, http.StatusBadRequest, "username can't be empty or contain spaces, @ or slashes")
		return
	}
	if body.Password != "" && len(body.Password) < 8 {
		httpError(w, http.StatusBadRequest, "password must be at least 8 characters (or leave it empty for SSO-only accounts)")
		return
	}
	if body.QuotaMB != nil && *body.QuotaMB < 0 {
		body.QuotaMB = nil
	}
	nu, err := a.store.createUser(body.Username, body.Password, strings.TrimSpace(body.Email), body.IsAdmin, body.QuotaMB)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	a.audit(r, u, "user.create", nu.Username, map[bool]string{true: "admin", false: "user"}[nu.IsAdmin])
	writeJSON(w, http.StatusCreated, nu)
}

func (a *App) targetUser(w http.ResponseWriter, r *http.Request) *User {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	t, err := a.store.getUser(id)
	if err != nil {
		serverError(w, err)
		return nil
	}
	if t == nil {
		httpError(w, http.StatusNotFound, "user not found")
	}
	return t
}

func (a *App) handleUpdateUser(w http.ResponseWriter, r *http.Request, u *User) {
	t := a.targetUser(w, r)
	if t == nil {
		return
	}
	var up userUpdate
	if err := decodeJSON(r, &up); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if t.ID == u.ID && ((up.IsAdmin != nil && !*up.IsAdmin) || (up.Disabled != nil && *up.Disabled)) {
		httpError(w, http.StatusBadRequest, "you can't remove your own admin role or disable yourself")
		return
	}
	oldName := t.Username
	if up.Username != nil {
		n := strings.TrimSpace(*up.Username)
		if n == t.Username {
			up.Username = nil
		} else {
			if !validName(n) || strings.ContainsAny(n, " @") {
				httpError(w, http.StatusBadRequest, "username can't be empty or contain spaces, @ or slashes")
				return
			}
			if t.AuthSource == "proxy" {
				httpError(w, http.StatusBadRequest, "header SSO users are matched by username, so they can't be renamed here; rename them in your SSO provider")
				return
			}
			up.Username = &n
		}
	}
	if up.Password != nil && *up.Password != "" {
		if msg := badPassword(*up.Password); msg != "" {
			httpError(w, http.StatusBadRequest, msg)
			return
		}
	}
	if err := a.store.updateUser(t.ID, up); err != nil {
		if errors.Is(err, errUsernameTaken) {
			httpError(w, http.StatusConflict, err.Error())
			return
		}
		serverError(w, err)
		return
	}
	if up.Password != nil && *up.Password != "" {
		// Whoever knew the old password shouldn't stay signed in.
		if err := a.passwordChanged(r, t.ID); err != nil {
			serverError(w, err)
			return
		}
	}
	var changes []string
	if up.Username != nil {
		changes = append(changes, "renamed from "+oldName+" to "+*up.Username)
	}
	if up.IsAdmin != nil {
		changes = append(changes, map[bool]string{true: "made admin", false: "admin removed"}[*up.IsAdmin])
	}
	if up.Disabled != nil {
		changes = append(changes, map[bool]string{true: "disabled", false: "enabled"}[*up.Disabled])
	}
	if up.QuotaMB != nil {
		changes = append(changes, "quota changed")
	}
	if up.Password != nil && *up.Password != "" {
		changes = append(changes, "password reset")
	}
	if up.Reset2FA {
		if err := a.store.disable2FA(t.ID); err != nil {
			serverError(w, err)
			return
		}
		changes = append(changes, "two-factor sign-in reset")
	}
	a.audit(r, u, "user.update", t.Username, strings.Join(changes, ", "))
	w.WriteHeader(http.StatusNoContent)
}

// badPassword explains why a new password can't be used, or returns "".
func badPassword(p string) string {
	if len(p) < 8 {
		return "password must be at least 8 characters"
	}
	if len(p) > 72 { // bcrypt's limit
		return "password is too long (72 characters at most)"
	}
	return ""
}

// passwordChanged signs a user out everywhere except in the browser making
// this request. API tokens keep working; they're revoked separately.
func (a *App) passwordChanged(r *http.Request, userID int64) error {
	keep := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		keep = c.Value
	}
	a.davMu.Lock()
	a.davCache = nil // remembered WebDAV passwords
	a.davMu.Unlock()
	return a.store.endSessions(userID, keep)
}

// handleChangePassword lets people change their own password.
func (a *App) handleChangePassword(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct{ Current, New string }
	if err := decodeJSON(r, &body); err != nil {
		httpError(w, http.StatusBadRequest, "bad request")
		return
	}
	if !u.HasPassword {
		httpError(w, http.StatusBadRequest, "you sign in through single sign-on, so there's no password to change here")
		return
	}
	if msg := badPassword(body.New); msg != "" {
		httpError(w, http.StatusBadRequest, msg)
		return
	}
	if !a.limiter.allow("password:" + strconv.FormatInt(u.ID, 10)) {
		httpError(w, http.StatusTooManyRequests, "too many attempts, try again in a minute")
		return
	}
	ok, err := a.requireReauth(u, body.Current, "")
	if err != nil {
		serverError(w, err)
		return
	}
	if !ok {
		httpError(w, http.StatusForbidden, "your current password isn't right")
		return
	}
	if err := a.store.updateUser(u.ID, userUpdate{Password: &body.New}); err != nil {
		serverError(w, err)
		return
	}
	if err := a.passwordChanged(r, u.ID); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "password.change", u.Username, "")
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handleDeleteUser(w http.ResponseWriter, r *http.Request, u *User) {
	t := a.targetUser(w, r)
	if t == nil {
		return
	}
	if t.ID == u.ID {
		httpError(w, http.StatusBadRequest, "you can't delete your own account")
		return
	}
	ids, err := a.store.userFileIDs(t.ID)
	if err != nil {
		serverError(w, err)
		return
	}
	for _, id := range ids {
		a.purgeFile(id)
	}
	if err := a.store.deleteUser(t.ID); err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "user.delete", t.Username, strconv.Itoa(len(ids))+" files deleted")
	w.WriteHeader(http.StatusNoContent)
}

// ---------- dashboard ----------

func (a *App) handleStats(w http.ResponseWriter, r *http.Request, u *User) {
	st, err := a.store.stats()
	if err != nil {
		serverError(w, err)
		return
	}
	free, total := diskSpace(a.cfg.DataDir)
	recent, _ := a.store.listAudit(0, "file.upload", "", 8)
	writeJSON(w, http.StatusOK, map[string]any{"stats": st, "disk_free": free, "disk_total": total, "recent_uploads": recent})
}

// ---------- audit log ----------

func (a *App) handleAudit(w http.ResponseWriter, r *http.Request, u *User) {
	q := r.URL.Query()
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	entries, err := a.store.listAudit(before, q.Get("action"), q.Get("user"), 100)
	if err != nil {
		serverError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entries)
}
