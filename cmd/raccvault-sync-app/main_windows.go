// RaccVault Sync is the Windows app for syncing: a setup window that asks who
// you are and what to sync, and a tray icon that keeps it synced. The work is
// done by internal/syncapp and internal/syncclient.
package main

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"git.sgiu.net/underwood02/raccvault/internal/syncapp"
	"github.com/tailscale/walk"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const appName = "RaccVault Sync"

var version = "dev"

//go:embed icons/*.png
var iconFiles embed.FS

type app struct {
	*walk.Application
	run      *syncapp.Runner
	win      *mainWindow
	tray     *walk.NotifyIcon
	icons    map[string]*walk.Icon
	host     string
	home     string
	icon     string // tray icon showing now
	pauseAct *walk.Action
	nowAct   *walk.Action
	statAct  *walk.Action
	dialog   walk.Form // setup window that's open
	stale    atomic.Bool
	hinted   bool
	stop     context.CancelFunc // ends syncing
	quitting bool
	lastBad  string
}

func main() {
	background := slices.Contains(os.Args[1:], "-background")
	show, first := singleInstance(!background)
	if !first {
		return
	}
	if err := start(background, show); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	text, _ := windows.UTF16PtrFromString(err.Error())
	title, _ := windows.UTF16PtrFromString(appName)
	windows.MessageBox(0, text, title, windows.MB_ICONERROR)
	os.Exit(1)
}

// singleInstance reports whether this is the only copy running. If not, and
// wantShow is set, the running one is told to show its window.
func singleInstance(wantShow bool) (show windows.Handle, first bool) {
	name, _ := windows.UTF16PtrFromString(`Local\RaccVaultSyncShow`)
	h, err := windows.CreateEvent(nil, 0, 0, name)
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		if wantShow {
			windows.SetEvent(h)
		}
		return h, false
	}
	return h, true
}

func start(background bool, show windows.Handle) error {
	wa, err := walk.InitApp()
	if err != nil {
		return err
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	run, err := syncapp.NewRunner(syncapp.Store{Path: filepath.Join(dir, appName, "config.json"), Seal: seal, Unseal: unseal})
	if err != nil {
		return err
	}
	run.Agent = "raccvault-sync-app/" + version
	a := &app{Application: wa, run: run, icons: map[string]*walk.Icon{}}
	a.host, _ = os.Hostname()
	a.home, _ = os.UserHomeDir()
	for _, n := range []string{"synced", "syncing", "paused", "problem"} {
		b, err := iconFiles.ReadFile("icons/" + n + ".png")
		if err != nil {
			return err
		}
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			return err
		}
		if a.icons[n], err = walk.NewIconFromImageForDPI(img, 192); err != nil {
			return err
		}
	}
	if err := a.makeWindow(); err != nil {
		return err
	}
	if err := a.makeTray(); err != nil {
		return err
	}
	defer a.tray.Dispose()
	fixAutostart()

	run.Changed = func() {
		// Many changes in a row redraw once.
		if a.stale.CompareAndSwap(false, true) {
			time.AfterFunc(100*time.Millisecond, func() { a.Synchronize(a.refresh) })
		}
	}
	a.refresh()

	ctx, cancel := context.WithCancel(context.Background())
	a.stop = cancel
	go run.Run(ctx)
	go func() {
		for {
			if ev, err := windows.WaitForSingleObject(show, windows.INFINITE); err != nil || ev != windows.WAIT_OBJECT_0 {
				return
			}
			a.Synchronize(a.open)
		}
	}()
	if c := run.Config(); !background || c.Token == "" {
		a.Synchronize(a.open)
	}
	a.Run()
	cancel()
	return nil
}

// quit lets a sync that's under way stop cleanly, but doesn't hang on it.
func (a *app) quit() {
	if a.quitting {
		return
	}
	a.quitting = true
	a.stop()
	go func() {
		done := make(chan struct{})
		go func() { a.run.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(8 * time.Second):
		}
		time.Sleep(300 * time.Millisecond) // for walk's layouts, see runDialog
		a.Exit(0)
	}()
}

// open shows the main window, or whatever is left of the setup.
func (a *app) open() {
	if a.quitting {
		return
	}
	if a.dialog != nil {
		front(a.dialog)
		return
	}
	c := a.run.Config()
	if c.Token == "" && len(c.Folders) == 0 {
		if !a.signIn(nil) {
			a.quit()
			return
		}
		c = a.run.Config()
	}
	if c.Token != "" && len(c.Folders) == 0 {
		a.addFolder(nil, true)
	}
	a.win.Show()
	front(a.win)
	a.refresh()
}

func front(f walk.Form) {
	h := windows.HWND(f.Handle())
	procShowWindow.Call(uintptr(h), 9) // SW_RESTORE
	procSetForegroundWindow.Call(uintptr(h))
}

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	procShowWindow          = user32.NewProc("ShowWindow")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

func (a *app) makeTray() error {
	ni, err := walk.NewNotifyIcon()
	if err != nil {
		return err
	}
	a.tray = ni
	ni.MouseUp().Attach(func(_, _ int, b walk.MouseButton) {
		if b == walk.LeftButton {
			a.open()
		}
	})
	ni.MessageClicked().Attach(a.open)
	add := func(text string, f func()) *walk.Action {
		act := walk.NewAction()
		act.SetText(text)
		if f != nil {
			act.Triggered().Attach(f)
		}
		ni.ContextMenu().Actions().Add(act)
		return act
	}
	a.statAct = add(appName, nil)
	a.statAct.SetEnabled(false)
	ni.ContextMenu().Actions().Add(walk.NewSeparatorAction())
	add("&Open", a.open).SetDefault(true)
	a.nowAct = add("&Sync now", a.run.SyncNow)
	a.pauseAct = add("&Pause", a.togglePause)
	add("Open RaccVault in &browser", func() {
		if s := a.run.Config().Server; s != "" {
			shellOpen(s)
		}
	})
	ni.ContextMenu().Actions().Add(walk.NewSeparatorAction())
	add("&Quit", a.quit)
	return ni.SetVisible(true)
}

func (a *app) togglePause() {
	if err := a.run.SetPaused(!a.run.Config().Paused); err != nil {
		a.fail(a.win, err)
	}
}

func (a *app) fail(owner walk.Form, err error) {
	walk.MsgBox(owner, appName, sentence(err.Error()), walk.MsgBoxIconWarning)
}

// sentence makes an error message presentable.
func sentence(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.HasSuffix(s, ".") && !strings.HasSuffix(s, ")") {
		s += "."
	}
	return s
}

// refresh brings the tray icon and window up to date.
func (a *app) refresh() {
	a.stale.Store(false)
	if a.quitting {
		return
	}
	s := a.run.Status()
	icon := "synced"
	switch s.State {
	case syncapp.Syncing:
		icon = "syncing"
	case syncapp.Paused:
		icon = "paused"
	case syncapp.Problem, syncapp.SignedOut:
		icon = "problem"
	}
	if icon != a.icon {
		a.icon = icon
		a.tray.SetIcon(a.icons[icon])
	}
	a.tray.SetToolTip(appName + ": " + s.Text)
	a.statAct.SetText(s.Text)
	pause := "&Pause"
	if s.State == syncapp.Paused || a.run.Config().Paused {
		pause = "&Resume"
	}
	a.pauseAct.SetText(pause)
	can := s.State != syncapp.Paused && s.State != syncapp.SignedOut && len(s.Folders) > 0
	a.nowAct.SetEnabled(can)
	a.pauseAct.SetEnabled(s.State != syncapp.SignedOut)
	a.win.update(s, pause, can)
	a.announce(s)
}

// announce pops up a message once for each new problem that needs the person,
// unless they're looking at the window already.
func (a *app) announce(s syncapp.Status) {
	bad := ""
	switch {
	case s.State == syncapp.SignedOut && len(s.Folders) > 0:
		bad = "Sign in again to keep syncing."
	default:
		for _, f := range s.Folders {
			if f.MassDelete != nil {
				bad = filepath.Base(f.Local) + ": " + f.Text + "."
			}
		}
	}
	if bad != a.lastBad && bad != "" && !a.win.Visible() && a.dialog == nil {
		a.tray.ShowWarning(appName, bad)
	}
	// Checking again briefly clears the problem; that doesn't make it new.
	if bad != "" || s.State != syncapp.Syncing {
		a.lastBad = bad
	}
}

// ---------- Windows bits ----------

func shellOpen(target string) {
	verb, _ := windows.UTF16PtrFromString("open")
	p, err := windows.UTF16PtrFromString(target)
	if err == nil {
		windows.ShellExecute(0, verb, p, nil, nil, windows.SW_SHOWNORMAL)
	}
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func autostartOn() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer k.Close()
	_, _, err = k.GetStringValue(appName)
	return err == nil
}

func setAutostart(on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue(appName); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return k.SetStringValue(appName, fmt.Sprintf(`"%s" -background`, exe))
}

// fixAutostart points the startup entry at this file, in case it was moved
// or replaced by a newer download.
func fixAutostart() {
	if autostartOn() {
		setAutostart(true)
	}
}

// seal encrypts the token so only this Windows user can read it.
func seal(b []byte) ([]byte, error) { return dpapi(b, windows.CryptProtectData) }

func unseal(b []byte) ([]byte, error) {
	return dpapi(b, func(in *windows.DataBlob, _ *uint16, ent *windows.DataBlob, res uintptr, p *windows.CryptProtectPromptStruct, fl uint32, out *windows.DataBlob) error {
		return windows.CryptUnprotectData(in, nil, ent, res, p, fl, out)
	})
}

func dpapi(b []byte, f func(*windows.DataBlob, *uint16, *windows.DataBlob, uintptr, *windows.CryptProtectPromptStruct, uint32, *windows.DataBlob) error) ([]byte, error) {
	if len(b) == 0 {
		return nil, errors.New("nothing to protect")
	}
	in := windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
	var out windows.DataBlob
	if err := f(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	return bytes.Clone(unsafe.Slice(out.Data, out.Size)), nil
}
