package syncapp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"git.sgiu.net/underwood02/raccvault/internal/syncclient"
)

// State is how a folder, or the app as a whole, is doing.
type State int

const (
	Waiting State = iota // not synced yet since the app started
	Syncing
	Synced
	Problem
	Paused
	SignedOut
)

// FolderStatus is what the window shows for one folder.
type FolderStatus struct {
	Folder
	State State
	Text  string
	Last  time.Time // last complete sync
	// MassDelete is set when so many files are missing here that the app
	// wants to hear it's intended before deleting them on the server.
	MassDelete *syncclient.MassDeleteError
}

// Status is a snapshot of everything.
type Status struct {
	State    State
	Text     string
	Server   string
	Username string
	Folders  []FolderStatus
	Activity []string // newest first
}

const keepActivity = 200

// Runner keeps all folders synced until its context ends.
type Runner struct {
	Store   Store
	Every   time.Duration
	Agent   string
	Changed func() // called from any goroutine when Status has changed

	mu       sync.Mutex
	cfg      Config
	status   map[string]*FolderStatus // by local path
	activity []string
	expired  bool // the server refused the token
	allow    map[string]bool
	stopRun  context.CancelFunc // stops the sync that's running now

	running sync.Mutex // held while a folder syncs
	wake    chan struct{}
}

// NewRunner loads the saved settings.
func NewRunner(st Store) (*Runner, error) {
	cfg, err := st.Load()
	if err != nil {
		return nil, err
	}
	return &Runner{Store: st, Every: time.Minute, cfg: cfg,
		status: map[string]*FolderStatus{}, allow: map[string]bool{}, wake: make(chan struct{}, 1)}, nil
}

func (r *Runner) changed() {
	if r.Changed != nil {
		r.Changed()
	}
}

// Config returns a copy of the settings.
func (r *Runner) Config() Config {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cfg
	c.Folders = slices.Clone(c.Folders)
	return c
}

// update changes the settings and saves them, or leaves them if that fails.
func (r *Runner) update(f func(*Config)) error {
	r.mu.Lock()
	c := r.cfg
	c.Folders = slices.Clone(c.Folders)
	f(&c)
	err := r.Store.Save(c)
	if err == nil {
		r.cfg = c
	}
	r.mu.Unlock()
	r.changed()
	return err
}

// SyncNow starts a sync round without waiting for the next minute.
func (r *Runner) SyncNow() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runner) interrupt() {
	r.mu.Lock()
	if r.stopRun != nil {
		r.stopRun()
	}
	r.mu.Unlock()
}

// SetPaused stops or resumes syncing. A sync that's running stops too.
func (r *Runner) SetPaused(p bool) error {
	err := r.update(func(c *Config) { c.Paused = p })
	if p {
		r.interrupt()
	} else {
		r.SyncNow()
	}
	return err
}

// SignedIn stores the account after a successful sign-in.
func (r *Runner) SignedIn(server, username, token string) error {
	if err := r.update(func(c *Config) { c.Server, c.Username, c.Token = server, username, token }); err != nil {
		return err
	}
	r.mu.Lock()
	r.expired = false
	r.mu.Unlock()
	r.changed()
	r.SyncNow()
	return nil
}

// SignOut forgets the account and its folders. No files are touched.
func (r *Runner) SignOut() error {
	err := r.update(func(c *Config) { *c = Config{} })
	r.interrupt()
	return err
}

func (r *Runner) client(c Config) *syncclient.Client {
	return &syncclient.Client{Server: c.Server, Token: c.Token, Agent: r.Agent}
}

// RemoteFolders lists the account's folders to choose from.
func (r *Runner) RemoteFolders(ctx context.Context) ([]string, error) {
	return r.client(r.Config()).Folders(ctx)
}

// Add links a local folder to a server folder ("" is everything), creating
// either if it's missing, and starts syncing them.
func (r *Runner) Add(ctx context.Context, local, remote string) error {
	local = filepath.Clean(local)
	c := r.Config()
	if err := CheckLocal(local, c.Folders); err != nil {
		return err
	}
	id := ""
	if remote != "" {
		var err error
		if id, err = r.client(c).Folder(ctx, "", remote); err != nil {
			return errors.New("can't open that folder in RaccVault: " + friendly(err))
		}
	}
	// The token stays in the app's own settings, encrypted. A folder set up
	// with the terminal version keeps the token that version needs.
	link := syncclient.Config{Server: c.Server, Remote: remote, RemoteID: id, User: c.Username}
	if old, err := syncclient.LoadConfig(local); err == nil && old.Server == c.Server {
		link.Token = old.Token
	}
	if err := syncclient.Link(local, link); err != nil {
		return err
	}
	f := Folder{Local: local, Remote: remote, RemoteID: id}
	if err := r.update(func(c *Config) { c.Folders = append(c.Folders, f) }); err != nil {
		return err
	}
	r.SyncNow()
	return nil
}

// Remove stops syncing a folder. Its files stay on both sides.
func (r *Runner) Remove(local string) error {
	err := r.update(func(c *Config) {
		c.Folders = slices.DeleteFunc(c.Folders, func(f Folder) bool { return f.Local == local })
	})
	if err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.status, local)
	r.mu.Unlock()
	r.interrupt() // carries on with the others
	r.SyncNow()
	return nil
}

// AllowDelete confirms that the files missing from a folder are to be deleted
// on the server too, once.
func (r *Runner) AllowDelete(local string) {
	r.mu.Lock()
	r.allow[local] = true
	r.mu.Unlock()
	r.SyncNow()
}

// Run syncs until ctx ends.
func (r *Runner) Run(ctx context.Context) {
	for ctx.Err() == nil {
		for _, f := range r.Config().Folders {
			r.syncFolder(ctx, f)
		}
		select {
		case <-ctx.Done():
		case <-r.wake:
		case <-time.After(r.Every):
		}
	}
}

// Wait blocks until a sync that's still stopping has saved its state.
func (r *Runner) Wait() {
	r.running.Lock()
	r.running.Unlock() //nolint:staticcheck // only waiting
}

func (r *Runner) syncFolder(ctx context.Context, f Folder) {
	r.running.Lock()
	defer r.running.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	r.mu.Lock()
	c := r.cfg
	if c.Paused || c.Token == "" || r.expired || !slices.Contains(c.Folders, f) || ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	st := r.status[f.Local]
	if st == nil {
		st = &FolderStatus{Folder: f}
		r.status[f.Local] = st
	}
	before := *st
	st.State, st.Text = Syncing, "Checking for changes"
	allow := r.allow[f.Local]
	delete(r.allow, f.Local)
	r.stopRun = cancel
	r.mu.Unlock()
	r.changed()

	res, err := r.runEngine(ctx, c, f, allow)

	r.mu.Lock()
	r.stopRun = nil
	st.MassDelete = nil
	switch {
	case err != nil && ctx.Err() != nil: // paused, removed or quitting
		st.State, st.Text = before.State, before.Text
	case errors.As(err, &st.MassDelete):
		st.State = Problem
		st.Text = fmt.Sprintf("%d of %d files are missing here. Nothing was deleted in RaccVault", st.MassDelete.Gone, st.MassDelete.Total)
	case syncclient.IsUnauthorized(err):
		r.expired = true
		st.State, st.Text = Problem, "Signed out"
	case err != nil:
		st.State, st.Text = Problem, friendly(err)
	case len(res.Errors) > 0:
		st.State, st.Text = Problem, fmt.Sprintf("%s couldn't be synced: %s", files(len(res.Errors)), res.Errors[0])
	default:
		st.State, st.Text, st.Last = Synced, "Up to date", time.Now()
		if res.Skipped > 0 {
			st.Text = fmt.Sprintf("Up to date, except %s in use by another program", files(res.Skipped))
		}
	}
	if st.State == Problem && st.Text != before.Text {
		r.note(f.Local + ": " + st.Text)
	}
	r.mu.Unlock()
	r.changed()
}

func files(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

func (r *Runner) runEngine(ctx context.Context, c Config, f Folder, allow bool) (syncclient.Result, error) {
	// The link file says this is the folder that was set up. Without it, the
	// folder was deleted or another drive took its letter, and syncing would
	// start over in the wrong place.
	if _, err := os.Stat(filepath.Join(f.Local, syncclient.MetaDir, "config.json")); err != nil {
		return syncclient.Result{}, errFolderGone
	}
	eng := &syncclient.Engine{Local: f.Local, Client: r.client(c), AllowMassDelete: allow,
		Config: syncclient.Config{Server: c.Server, Remote: f.Remote, RemoteID: f.RemoteID, User: c.Username}}
	eng.Log = func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		r.mu.Lock()
		if st := r.status[f.Local]; st != nil {
			st.Text = line
		}
		r.note(line)
		r.mu.Unlock()
		r.changed()
	}
	return eng.Run(ctx)
}

var errFolderGone = errors.New("this folder is missing. Plug the drive back in, or remove the folder from the list")

// note adds a line to the activity list. r.mu must be held.
func (r *Runner) note(line string) {
	r.activity = append([]string{time.Now().Format("15:04") + "  " + line}, r.activity...)
	if len(r.activity) > keepActivity {
		r.activity = r.activity[:keepActivity]
	}
}

func friendly(err error) string {
	var ue *url.Error
	switch {
	case errors.As(err, &ue):
		return "can't reach the server, trying again every minute (" + shortNetError(err) + ")"
	case syncclient.IsUnauthorized(err):
		return "you've been signed out"
	case syncclient.IsNotFound(err):
		return "the folder was deleted in RaccVault. Restore it from the trash there, or remove it from the list"
	}
	return err.Error()
}

// Status returns a snapshot for the window and the tray icon.
func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Status{Server: r.cfg.Server, Username: r.cfg.Username, Activity: slices.Clone(r.activity)}
	count := map[State]int{}
	for _, f := range r.cfg.Folders {
		fs := FolderStatus{Folder: f, Text: "Waiting"}
		if st := r.status[f.Local]; st != nil {
			fs = *st
		}
		if r.cfg.Paused && fs.State != Syncing {
			fs.State, fs.Text = Paused, "Paused"
		}
		count[fs.State]++
		s.Folders = append(s.Folders, fs)
	}
	switch {
	case r.cfg.Token == "" || r.expired:
		s.State, s.Text = SignedOut, "Sign in to sync"
	case r.cfg.Paused:
		s.State, s.Text = Paused, "Paused"
	case len(s.Folders) == 0:
		s.State, s.Text = Waiting, "No folders yet"
	case count[Syncing] > 0:
		s.State, s.Text = Syncing, "Syncing"
	case count[Problem] > 0:
		s.State, s.Text = Problem, "Needs attention"
	case count[Waiting] > 0:
		s.State, s.Text = Waiting, "Starting"
	default:
		s.State, s.Text = Synced, "Up to date"
	}
	return s
}

// CheckToken signs in with an API token made in the web app, for servers that
// only allow single sign-on. It returns the username.
func CheckToken(ctx context.Context, server, token string) (string, error) {
	user, err := (&syncclient.Client{Server: server, Token: token, HTTP: http.DefaultClient}).Me(ctx)
	if err == nil && user == "" {
		err = errNotRaccVault
	}
	return user, err
}
