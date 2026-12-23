package main

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Backups and integrity checks.
//
// A backup folder (for example a second Unraid share mounted at /backups)
// holds content-addressed blobs once, plus one snapshot per run:
//
//	backups/blobs/ab/<sha256>
//	backups/snapshots/2026-12-10T030000Z/raccvault.db
//	backups/snapshots/2026-12-10T030000Z/manifest.json
//
// so each run only copies new files. Old snapshots are pruned, and blobs no
// kept snapshot needs are removed. "raccvault restore" puts one back.

type BackupSettings struct {
	Dir           string     `json:"dir"`            // absolute path; empty = scheduled backups off
	IntervalHours int        `json:"interval_hours"` // 0 = only when started by hand
	Keep          int        `json:"keep"`           // snapshots to keep (min 1)
	CheckDays     int        `json:"check_days"`     // integrity check every N days; 0 = off
	S3            S3Settings `json:"s3"`             // offsite copy
}

type manifestBlob struct {
	SHA  string `json:"sha256"`
	Size int64  `json:"size"`
}

type Manifest struct {
	App       string         `json:"app"`
	Version   string         `json:"version"`
	Schema    string         `json:"schema"`
	CreatedAt int64          `json:"created_at"`
	Files     int64          `json:"files"`
	Bytes     int64          `json:"bytes"`
	Blobs     []manifestBlob `json:"blobs"`
}

func (b *BackupSettings) validate(dataDir string) error {
	b.Dir = strings.TrimSpace(b.Dir)
	if b.Keep < 1 {
		b.Keep = 7
	}
	if b.IntervalHours < 0 || b.CheckDays < 0 {
		return errors.New("backup: numbers can't be negative")
	}
	if b.Dir == "" {
		return nil
	}
	if !filepath.IsAbs(b.Dir) {
		return errors.New("backup: the folder must be an absolute path like /backups")
	}
	b.Dir = filepath.Clean(b.Dir)
	fi, err := os.Stat(b.Dir)
	if err != nil || !fi.IsDir() {
		return errors.New("backup: " + b.Dir + " doesn't exist in the container; map a host folder to it first")
	}
	real, _ := filepath.EvalSymlinks(b.Dir)
	data, _ := filepath.EvalSymlinks(dataDir)
	if within(data, real) || within(real, data) {
		return errors.New("backup: the backup folder can't be inside RaccVault's data folder (or the other way round)")
	}
	return nil
}

// referencedBlobs lists every blob a file or version needs.
func (s *Store) referencedBlobs() ([]manifestBlob, int64, error) { return referencedBlobs(s.db) }

func referencedBlobs(db *sql.DB) ([]manifestBlob, int64, error) {
	rows, err := db.Query(`SELECT sha256, MAX(size) FROM (
			SELECT sha256, size FROM files UNION ALL SELECT sha256, size FROM file_versions
		) GROUP BY sha256 ORDER BY sha256`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []manifestBlob
	for rows.Next() {
		var b manifestBlob
		if err := rows.Scan(&b.SHA, &b.Size); err != nil {
			return nil, 0, err
		}
		out = append(out, b)
	}
	var files int64
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	rows.Close()
	err = db.QueryRow(`SELECT COUNT(*) FROM files`).Scan(&files)
	return out, files, err
}

// snapshotDB writes a consistent copy of the live database.
func (s *Store) snapshotDB(dst string) error {
	os.Remove(dst)
	_, err := s.db.Exec(`VACUUM INTO ?`, dst)
	return err
}

// snapshot copies the live database to dst and lists what that copy needs.
// The list comes from the copy, not the live database, so files added while a
// backup runs can't end up in one but not the other. Callers hold the blobs
// (holdBlobs) from before the snapshot until they've copied everything.
func (a *App) snapshot(dst string) (*Manifest, error) {
	if err := a.store.snapshotDB(dst); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+dst+"?mode=ro&immutable=1")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	blobs, files, err := referencedBlobs(db)
	if err != nil {
		return nil, err
	}
	var schema string
	if err := db.QueryRow(`SELECT value FROM settings WHERE key='schema_version'`).Scan(&schema); err != nil {
		return nil, err
	}
	m := &Manifest{App: "raccvault", Version: version, Schema: schema, CreatedAt: now(), Files: files, Blobs: blobs}
	for _, b := range blobs {
		m.Bytes += b.Size
	}
	return m, nil
}

// copyVerified copies src to dst through a temp file, checking the hash.
func copyVerified(src, dst, wantSHA string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil && hex.EncodeToString(h.Sum(nil)) != wantSHA {
		err = fmt.Errorf("%s is damaged (its SHA-256 doesn't match)", src)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

func hashPath(p string) (string, int64, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

type BackupResult struct {
	Snapshot   string   `json:"snapshot"`
	Copied     int      `json:"copied"`
	CopiedSize int64    `json:"copied_bytes"`
	Reused     int      `json:"reused"`
	Pruned     int      `json:"pruned"`
	Problems   []string `json:"problems"`
	Target     string   `json:"target,omitempty"`    // "s3" for offsite backups
	Snapshots  []string `json:"snapshots,omitempty"` // S3: what's in the bucket now
}

// backupToDir runs one incremental backup into dir.
func (a *App) backupToDir(ctx context.Context, dir string, keep int, progress func(done, total int)) (*BackupResult, error) {
	defer a.holdBlobs()()
	if err := os.MkdirAll(filepath.Join(dir, "snapshots"), 0o750); err != nil {
		return nil, err
	}
	// Names sort by time; a clash within the same millisecond gets a suffix.
	base := time.Now().UTC().Format("2006-01-02T150405.000Z")
	name, snap := base, ""
	for i := 1; ; i++ {
		snap = filepath.Join(dir, "snapshots", name)
		if err := os.Mkdir(snap, 0o750); err == nil {
			break
		} else if !os.IsExist(err) || i > 99 {
			return nil, err
		}
		name = fmt.Sprintf("%s-%02d", base, i)
	}
	res := &BackupResult{Snapshot: name, Problems: []string{}}
	fail := func(err error) (*BackupResult, error) {
		os.RemoveAll(snap) // never leave a half-written snapshot that looks complete
		return res, err
	}
	m, err := a.snapshot(filepath.Join(snap, "raccvault.db"))
	if err != nil {
		return fail(err)
	}
	for i, b := range m.Blobs {
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		progress(i, len(m.Blobs))
		dst := filepath.Join(dir, "blobs", b.SHA[:2], b.SHA)
		if fi, err := os.Stat(dst); err == nil && fi.Size() == b.Size {
			res.Reused++
			continue
		}
		if err := copyVerified(a.blobPath(b.SHA), dst, b.SHA); err != nil {
			// A damaged or missing original: record it, keep going, so the
			// rest of the data is still protected.
			res.Problems = append(res.Problems, err.Error())
			continue
		}
		res.Copied++
		res.CopiedSize += b.Size
	}
	mb, _ := json.MarshalIndent(m, "", " ")
	// The manifest is written last: a snapshot without one is incomplete.
	if err := os.WriteFile(filepath.Join(snap, "manifest.json"), mb, 0o640); err != nil {
		return fail(err)
	}
	pruned, err := pruneBackups(dir, keep)
	res.Pruned = pruned
	return res, err
}

// listSnapshots returns complete snapshots, oldest first.
func listSnapshots(dir string) []string {
	entries, _ := os.ReadDir(filepath.Join(dir, "snapshots"))
	var out []string
	for _, e := range entries {
		if e.IsDir() && pathExists(filepath.Join(dir, "snapshots", e.Name(), "manifest.json")) {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func readManifest(snapDir string) (*Manifest, error) {
	b, err := os.ReadFile(filepath.Join(snapDir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if m.App != "raccvault" {
		return nil, errors.New("not a RaccVault backup")
	}
	return &m, nil
}

// pruneBackups keeps the newest keep snapshots and deletes blobs that none
// of them need. Incomplete snapshots older than a day are removed too.
func pruneBackups(dir string, keep int) (int, error) {
	snaps := listSnapshots(dir)
	pruned := 0
	for len(snaps) > keep {
		if err := os.RemoveAll(filepath.Join(dir, "snapshots", snaps[0])); err != nil {
			return pruned, err
		}
		snaps = snaps[1:]
		pruned++
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "snapshots"))
	for _, e := range entries {
		p := filepath.Join(dir, "snapshots", e.Name())
		if info, err := e.Info(); err == nil && !pathExists(filepath.Join(p, "manifest.json")) && time.Since(info.ModTime()) > 24*time.Hour {
			os.RemoveAll(p)
		}
	}
	needed := map[string]bool{}
	for _, s := range snaps {
		m, err := readManifest(filepath.Join(dir, "snapshots", s))
		if err != nil {
			return pruned, nil // don't delete blobs when unsure what's needed
		}
		for _, b := range m.Blobs {
			needed[b.SHA] = true
		}
	}
	filepath.WalkDir(filepath.Join(dir, "blobs"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && !needed[d.Name()] {
			os.Remove(p)
		}
		return nil
	})
	return pruned, nil
}

// ---------- integrity check ----------

type CheckResult struct {
	At       int64    `json:"at"`
	Blobs    int      `json:"blobs"`
	Bytes    int64    `json:"bytes"`
	Database string   `json:"database"`
	Problems []string `json:"problems"`
}

// checkIntegrity re-reads every stored file and compares it with its SHA-256.
func (a *App) checkIntegrity(ctx context.Context, progress func(done, total int)) (*CheckResult, error) {
	defer a.holdBlobs()() // files deleted during the check aren't "missing"
	res := &CheckResult{At: now(), Problems: []string{}}
	var dbCheck string
	if err := a.store.db.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&dbCheck); err != nil {
		return nil, err
	}
	res.Database = dbCheck
	if dbCheck != "ok" {
		res.Problems = append(res.Problems, "database: "+dbCheck)
	}
	blobs, _, err := a.store.referencedBlobs()
	if err != nil {
		return nil, err
	}
	for i, b := range blobs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		progress(i, len(blobs))
		sum, n, err := hashPath(a.blobPath(b.SHA))
		res.Blobs++
		res.Bytes += n
		if err == nil && sum == b.SHA {
			continue
		}
		what := "damaged"
		if errors.Is(err, os.ErrNotExist) {
			what = "missing"
		}
		res.Problems = append(res.Problems, what+": "+a.store.blobOwners(b.SHA))
	}
	return res, nil
}

// blobOwners names the files that use a blob, for problem reports.
func (s *Store) blobOwners(sha string) string {
	rows, err := s.db.Query(`SELECT u.username, f.name FROM files f JOIN users u ON u.id=f.owner_id WHERE f.sha256=?
		UNION SELECT u.username, f.name || ' (old version)' FROM file_versions v JOIN files f ON f.id=v.file_id JOIN users u ON u.id=f.owner_id WHERE v.sha256=? LIMIT 5`, sha, sha)
	if err != nil {
		return sha
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u, n string
		rows.Scan(&u, &n)
		out = append(out, u+"/"+n)
	}
	if len(out) == 0 {
		return sha
	}
	return strings.Join(out, ", ")
}

// ---------- jobs ----------

type maintJob struct {
	mu         sync.Mutex
	Running    string           `json:"running"` // "", "backup" or "check"
	Done       int              `json:"done"`
	Total      int              `json:"total"`
	LastCheck  *CheckResult     `json:"last_check"`
	LastBack   *BackupResult    `json:"last_backup"`
	LastBackAt int64            `json:"last_backup_at"`
	LastS3     *BackupResult    `json:"last_s3"`
	LastS3At   int64            `json:"last_s3_at"`
	LastError  string           `json:"last_error"`
	tried      map[string]int64 // when each scheduled job was last started
}

// startJob runs a backup or check in the background, one at a time.
func (a *App) startJob(kind string) bool {
	j := &a.maint
	j.mu.Lock()
	if j.Running != "" {
		j.mu.Unlock()
		return false
	}
	j.Running, j.Done, j.Total, j.LastError = kind, 0, 0, ""
	j.mu.Unlock()
	a.jobs.Add(1)
	go func() {
		defer a.jobs.Done()
		a.runJob(kind)
	}()
	return true
}

func (a *App) runJob(kind string) {
	j := &a.maint
	progress := func(done, total int) {
		j.mu.Lock()
		j.Done, j.Total = done, total
		j.mu.Unlock()
	}
	ctx := a.jobCtx
	if ctx == nil {
		ctx = context.Background()
	}
	var err error
	switch kind {
	case "check":
		var res *CheckResult
		res, err = a.checkIntegrity(ctx, progress)
		if res != nil {
			j.mu.Lock()
			j.LastCheck = res
			j.mu.Unlock()
			a.store.setSetting("maint_last_check", mustJSON(res))
			detail := "all good"
			if len(res.Problems) > 0 {
				detail = plural(len(res.Problems), "problem", "problems")
				a.alertIntegrity("Integrity check found "+detail, res.Problems)
			}
			a.auditAs(nil, 0, "", "integrity.check", plural(res.Blobs, "file", "files")+" checked", detail)
		}
	case "backup":
		b := a.settings().Backup
		if b.Dir == "" && !b.S3.Enabled {
			err = errors.New("no backup folder or S3 storage set")
			break
		}
		if b.S3.Enabled {
			res, s3err := a.backupToS3(ctx, b.S3, progress)
			if s3err == nil {
				j.mu.Lock()
				j.LastS3, j.LastS3At = res, now()
				j.mu.Unlock()
				a.store.setSetting("maint_last_s3", mustJSON(map[string]any{"at": now(), "result": res}))
				detail := fmt.Sprintf("S3: %d new files (%s), %d unchanged", res.Copied, humanSize(res.CopiedSize), res.Reused)
				if len(res.Problems) > 0 {
					detail += ", " + plural(len(res.Problems), "problem", "problems")
					a.alertIntegrity("The S3 backup is missing some files", res.Problems)
				}
				a.auditAs(nil, 0, "", "backup.done", res.Snapshot, detail)
			} else {
				err = fmt.Errorf("S3 backup: %w", s3err)
			}
			if b.Dir == "" {
				break
			}
		}
		res, derr := a.backupToDir(ctx, b.Dir, b.Keep, progress)
		if derr != nil {
			err = errors.Join(err, derr)
		}
		if derr == nil {
			j.mu.Lock()
			j.LastBack, j.LastBackAt = res, now()
			j.mu.Unlock()
			a.store.setSetting("maint_last_backup", mustJSON(map[string]any{"at": now(), "result": res}))
			detail := fmt.Sprintf("%d new files (%s), %d unchanged", res.Copied, humanSize(res.CopiedSize), res.Reused)
			if len(res.Problems) > 0 {
				detail += ", " + plural(len(res.Problems), "problem", "problems")
				a.alertIntegrity("The backup is missing some files", res.Problems)
			}
			a.auditAs(nil, 0, "", "backup.done", res.Snapshot, detail)
		}
	}
	j.mu.Lock()
	j.Running = ""
	if err != nil {
		j.LastError = err.Error()
	}
	j.mu.Unlock()
	if err != nil {
		log.Printf("%s: %v", kind, err)
		a.auditAs(nil, 0, "", kind+".failed", "", err.Error())
		a.alertIntegrity(map[string]string{"backup": "Backup failed", "check": "The integrity check couldn't finish"}[kind], []string{err.Error()})
	}
}

func (a *App) alertIntegrity(title string, problems []string) {
	admins, _ := a.store.admins()
	for _, ad := range admins {
		for _, p := range problems {
			a.alert(ad.ID, "integrity", title, title, "/#admin/backup", p)
		}
	}
}

// loadMaint restores the last results after a restart.
func (a *App) loadMaint() {
	if raw, _ := a.store.getSetting("maint_last_check"); raw != "" {
		var c CheckResult
		if json.Unmarshal([]byte(raw), &c) == nil {
			a.maint.LastCheck = &c
		}
	}
	if raw, _ := a.store.getSetting("maint_last_backup"); raw != "" {
		var v struct {
			At     int64         `json:"at"`
			Result *BackupResult `json:"result"`
		}
		if json.Unmarshal([]byte(raw), &v) == nil {
			a.maint.LastBack, a.maint.LastBackAt = v.Result, v.At
		}
	}
	if raw, _ := a.store.getSetting("maint_last_s3"); raw != "" {
		var v struct {
			At     int64         `json:"at"`
			Result *BackupResult `json:"result"`
		}
		if json.Unmarshal([]byte(raw), &v) == nil {
			a.maint.LastS3, a.maint.LastS3At = v.Result, v.At
		}
	}
}

// maintenanceLoop starts scheduled backups and checks when they're due.
func (a *App) maintenanceLoop(ctx context.Context) {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if kind := a.dueJob(); kind != "" {
			a.startJob(kind)
		}
	}
}

// dueJob says which scheduled job should start now, if any. One that fails is
// tried again after an hour, not at every tick, so admins aren't flooded with
// failure emails.
func (a *App) dueJob() string {
	b := a.settings().Backup
	j := &a.maint
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.tried == nil {
		j.tried = map[string]int64{}
	}
	due := func(kind string, last, every int64) bool {
		if now()-last < every || now()-j.tried[kind] < 3600 {
			return false
		}
		j.tried[kind] = now()
		return true
	}
	if j.Running != "" {
		return ""
	}
	lastBack, lastCheck := j.LastBackAt, int64(0)
	if b.Dir == "" {
		lastBack = j.LastS3At
	}
	if j.LastCheck != nil {
		lastCheck = j.LastCheck.At
	}
	if (b.Dir != "" || b.S3.Enabled) && b.IntervalHours > 0 && due("backup", lastBack, int64(b.IntervalHours)*3600) {
		return "backup"
	}
	if b.CheckDays > 0 && due("check", lastCheck, int64(b.CheckDays)*86400) {
		return "check"
	}
	return ""
}

// ---------- endpoints ----------

func (a *App) handleMaintStatus(w http.ResponseWriter, r *http.Request, u *User) {
	j := &a.maint
	j.mu.Lock()
	defer j.mu.Unlock()
	b := a.settings().Backup
	snaps := []map[string]any{}
	if b.Dir != "" {
		for _, s := range listSnapshots(b.Dir) {
			entry := map[string]any{"name": s}
			if m, err := readManifest(filepath.Join(b.Dir, "snapshots", s)); err == nil {
				entry["files"], entry["bytes"], entry["created_at"] = m.Files, m.Bytes, m.CreatedAt
			}
			snaps = append(snaps, entry)
		}
	}
	b.S3.HasSecret, b.S3.SecretKey = b.S3.SecretKey != "", ""
	writeJSON(w, http.StatusOK, map[string]any{"running": j.Running, "done": j.Done, "total": j.Total,
		"last_s3": j.LastS3, "last_s3_at": j.LastS3At,
		"last_check": j.LastCheck, "last_backup": j.LastBack, "last_backup_at": j.LastBackAt, "last_error": j.LastError,
		"snapshots": snaps, "settings": b})
}

func (a *App) handleMaintStart(w http.ResponseWriter, r *http.Request, u *User) {
	kind := r.PathValue("kind")
	if kind != "backup" && kind != "check" {
		http.NotFound(w, r)
		return
	}
	if b := a.settings().Backup; kind == "backup" && b.Dir == "" && !b.S3.Enabled {
		httpError(w, http.StatusBadRequest, "set a backup folder or S3 storage first, or use Download backup")
		return
	}
	if !a.startJob(kind) {
		httpError(w, http.StatusConflict, "a backup or check is already running")
		return
	}
	a.audit(r, u, kind+".start", "", "")
	w.WriteHeader(http.StatusAccepted)
}

// handleBackupDownload streams a complete backup as a .tar file: the
// database snapshot, the manifest, and every blob.
func (a *App) handleBackupDownload(w http.ResponseWriter, r *http.Request, u *User) {
	defer a.holdBlobs()()
	tmp := filepath.Join(a.cfg.DataDir, "tmp", "backup-"+randomToken(6)+".db")
	defer os.Remove(tmp)
	m, err := a.snapshot(tmp)
	if err != nil {
		serverError(w, err)
		return
	}
	a.audit(r, u, "backup.download", "", humanSize(m.Bytes))
	name := "raccvault-backup-" + time.Now().UTC().Format("2006-01-02") + ".tar"
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	tw := tar.NewWriter(w)
	addFile := func(name, src string) error {
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o640, Size: fi.Size(), ModTime: fi.ModTime()}); err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		return err
	}
	mb, _ := json.MarshalIndent(m, "", " ")
	tw.WriteHeader(&tar.Header{Name: "manifest.json", Mode: 0o640, Size: int64(len(mb)), ModTime: time.Now()})
	tw.Write(mb)
	if err := addFile("raccvault.db", tmp); err != nil {
		log.Printf("backup download: %v", err)
		return
	}
	for _, b := range m.Blobs {
		if err := addFile("blobs/"+b.SHA[:2]+"/"+b.SHA, a.blobPath(b.SHA)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue // reported by the integrity check; restore will flag it
			}
			log.Printf("backup download: %v", err)
			return
		}
	}
	tw.Close()
}

// ---------- restore (command line, server stopped) ----------

// restoreBackup checks a backup (a backup folder snapshot or a downloaded
// .tar) and, unless verifyOnly, writes it into dataDir.
func restoreBackup(from, snapshot, dataDir string, verifyOnly, force bool, out io.Writer) error {
	fi, err := os.Stat(from)
	if err != nil {
		return err
	}
	src := from
	if !fi.IsDir() {
		// Unpack a .tar next to the data so moves are cheap.
		staging, err := os.MkdirTemp(filepath.Dir(filepath.Clean(dataDir)), "raccvault-restore-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(staging)
		if err := untar(from, staging); err != nil {
			return err
		}
		os.MkdirAll(filepath.Join(staging, "snapshots", "tar"), 0o750)
		os.Rename(filepath.Join(staging, "raccvault.db"), filepath.Join(staging, "snapshots", "tar", "raccvault.db"))
		os.Rename(filepath.Join(staging, "manifest.json"), filepath.Join(staging, "snapshots", "tar", "manifest.json"))
		src, snapshot = staging, "tar"
	}
	if snapshot == "" {
		snaps := listSnapshots(src)
		if len(snaps) == 0 {
			return errors.New("no complete snapshots in " + from)
		}
		snapshot = snaps[len(snaps)-1]
	}
	snapDir := filepath.Join(src, "snapshots", snapshot)
	m, err := readManifest(snapDir)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Backup %s: %d files, %s, made by RaccVault %s\n", snapshot, m.Files, humanSize(m.Bytes), m.Version)
	bad := 0
	for i, b := range m.Blobs {
		sum, _, err := hashPath(filepath.Join(src, "blobs", b.SHA[:2], b.SHA))
		if err != nil || sum != b.SHA {
			bad++
			fmt.Fprintf(out, "  missing or damaged: %s\n", b.SHA)
		}
		if (i+1)%500 == 0 {
			fmt.Fprintf(out, "  checked %d of %d\n", i+1, len(m.Blobs))
		}
	}
	if bad > 0 {
		return fmt.Errorf("%d of %d stored files are missing or damaged in this backup", bad, len(m.Blobs))
	}
	fmt.Fprintf(out, "All %d stored files check out.\n", len(m.Blobs))
	if verifyOnly {
		return nil
	}
	dbPath := filepath.Join(dataDir, "raccvault.db")
	if pathExists(dbPath) && !force {
		return errors.New(dataDir + " already has a database. Stop RaccVault and pass -force to replace it (the current one is kept as raccvault.db.before-restore)")
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "blobs"), 0o750); err != nil {
		return err
	}
	for _, b := range m.Blobs {
		dst := filepath.Join(dataDir, "blobs", b.SHA[:2], b.SHA)
		if fi, err := os.Stat(dst); err == nil && fi.Size() == b.Size {
			continue
		}
		if err := copyVerified(filepath.Join(src, "blobs", b.SHA[:2], b.SHA), dst, b.SHA); err != nil {
			return err
		}
	}
	if pathExists(dbPath) {
		os.Rename(dbPath, dbPath+".before-restore")
	}
	os.Remove(dbPath + "-wal")
	os.Remove(dbPath + "-shm")
	if err := copyFile(filepath.Join(snapDir, "raccvault.db"), dbPath); err != nil {
		return err
	}
	// Thumbnails aren't in backups; have the worker make them again.
	st, err := openStore(dbPath)
	if err != nil {
		return err
	}
	st.db.Exec(`UPDATE files SET thumb=0 WHERE thumb=1`)
	st.Close()
	fmt.Fprintf(out, "Restored into %s. Start RaccVault.\n", dataDir)
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func untar(file, dst string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", file, err)
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if h.Typeflag != tar.TypeReg || filepath.IsAbs(name) || strings.HasPrefix(name, "..") {
			continue
		}
		p := filepath.Join(dst, name)
		os.MkdirAll(filepath.Dir(p), 0o750)
		out, err := os.Create(p)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, tr)
		out.Close()
		if err != nil {
			return err
		}
	}
}
