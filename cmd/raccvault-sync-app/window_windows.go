package main

import (
	"fmt"
	"strings"

	"git.sgiu.net/underwood02/raccvault/internal/syncapp"
	"github.com/tailscale/walk"
	. "github.com/tailscale/walk/declarative" //nolint:staticcheck // the way walk layouts are written
)

// mainWindow lists the synced folders and what has happened lately.
type mainWindow struct {
	*walk.MainWindow
	account  *walk.TextLabel
	state    *walk.TextLabel
	signIn   *walk.PushButton
	table    *walk.TableView
	folders  *folderModel
	open     *walk.PushButton
	remove   *walk.PushButton
	confirm  *walk.PushButton
	activity *walk.ListBox
	lines    []string
	pause    *walk.PushButton
	now      *walk.PushButton
	auto     *walk.CheckBox
	signOut  *walk.PushButton
}

type folderModel struct {
	walk.TableModelBase
	items []syncapp.FolderStatus
}

func (m *folderModel) RowCount() int { return len(m.items) }

func (m *folderModel) Value(row, col int) any {
	f := m.items[row]
	switch col {
	case 0:
		return f.Local
	case 1:
		return f.RemoteLabel()
	}
	if f.State == syncapp.Synced && !f.Last.IsZero() {
		return sentence(f.Text + ", checked at " + f.Last.Format("15:04"))
	}
	return sentence(f.Text)
}

func (a *app) makeWindow() error {
	w := &mainWindow{folders: &folderModel{}}
	a.win = w
	err := MainWindow{
		AssignTo: &w.MainWindow,
		Title:    appName,
		Icon:     a.icons["synced"],
		Font:     Font{Family: "Segoe UI", PointSize: 9},
		MinSize:  Size{Width: 620, Height: 420},
		Size:     Size{Width: 760, Height: 520},
		Visible:  false,
		Layout:   VBox{},
		Children: []Widget{
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				Composite{Layout: VBox{MarginsZero: true, Spacing: 2}, Children: []Widget{
					TextLabel{AssignTo: &w.state, Font: Font{Family: "Segoe UI", PointSize: 14}, Text: " ", MinSize: Size{Width: 300}},
					TextLabel{AssignTo: &w.account, Text: " ", MinSize: Size{Width: 300}},
				}},
				HSpacer{},
				PushButton{AssignTo: &w.signIn, Text: "Sign in again", OnClicked: func() { a.signIn(w) }},
				PushButton{AssignTo: &w.now, Text: "Sync now", OnClicked: a.run.SyncNow},
				PushButton{AssignTo: &w.pause, Text: "Pause", OnClicked: a.togglePause},
			}},
			TableView{AssignTo: &w.table, Model: w.folders, StretchFactor: 3,
				NotSortableByHeaderClick: true,
				Columns: []TableViewColumn{
					{Title: "On this PC", Width: 220}, {Title: "In RaccVault", Width: 170}, {Title: "Status", Width: 260}},
				OnCurrentIndexChanged: func() { w.selection() },
				OnItemActivated: func() {
					if f := w.selected(); f != nil {
						shellOpen(f.Local)
					}
				}},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				PushButton{Text: "Add folder...", OnClicked: func() {
					if a.run.Status().State == syncapp.SignedOut && !a.signIn(w) {
						return
					}
					a.addFolder(w, false)
				}},
				PushButton{AssignTo: &w.open, Text: "Open folder", Enabled: false, OnClicked: func() {
					if f := w.selected(); f != nil {
						shellOpen(f.Local)
					}
				}},
				PushButton{AssignTo: &w.remove, Text: "Stop syncing...", Enabled: false, OnClicked: func() { a.removeFolder() }},
				PushButton{AssignTo: &w.confirm, Text: "Delete in RaccVault too...", OnClicked: func() { a.confirmDelete() }},
				HSpacer{},
			}},
			TextLabel{Text: "Recent activity"},
			ListBox{AssignTo: &w.activity, Model: []string{}, StretchFactor: 2},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				CheckBox{AssignTo: &w.auto, Text: "Start with Windows", Checked: autostartOn(), OnClicked: func() {
					if err := setAutostart(w.auto.Checked()); err != nil {
						a.fail(w, err)
					}
				}},
				HSpacer{},
				PushButton{AssignTo: &w.signOut, Text: "Sign out...", OnClicked: a.signOut},
			}},
		},
	}.Create()
	if err != nil {
		return err
	}
	// Otherwise the empty toolbar covers the top of the window.
	hide(w.ToolBar())
	hide(w.StatusBar())
	hide(w.signIn)
	hide(w.confirm)
	center(w)
	// The status takes the room that's left. (LastColumnStretched does this
	// too, but fails while the window is still being made.)
	w.table.SizeChanged().Attach(func() {
		cols := w.table.Columns()
		if n := w.table.ClientBounds().Width - cols.At(0).Width() - cols.At(1).Width() - 4; n > 200 {
			cols.At(2).SetWidth(n)
		}
	})
	// Closing keeps syncing from the tray.
	w.SetExitOnClose(false)
	w.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		*canceled = true
		w.Hide()
		if !a.hinted {
			a.hinted = true
			a.tray.ShowInfo(appName, "Still syncing. Right-click the raccoon to pause or quit.")
		}
	})
	return nil
}

func (w *mainWindow) selected() *syncapp.FolderStatus {
	i := w.table.CurrentIndex()
	if i < 0 || i >= len(w.folders.items) {
		return nil
	}
	return &w.folders.items[i]
}

func (w *mainWindow) selection() {
	f := w.selected()
	w.open.SetEnabled(f != nil)
	w.remove.SetEnabled(f != nil)
	setVisible(w.confirm, f != nil && f.MassDelete != nil)
}

func (w *mainWindow) update(s syncapp.Status, pause string, canSync bool) {
	w.state.SetText(s.Text)
	acct := "Not signed in"
	if s.Username != "" {
		acct = s.Username + " on " + strings.TrimPrefix(strings.TrimPrefix(s.Server, "https://"), "http://")
	}
	w.account.SetText(acct)
	setVisible(w.signIn, s.State == syncapp.SignedOut)
	w.signOut.SetEnabled(s.Username != "")
	w.pause.SetText(strings.ReplaceAll(pause, "&", ""))
	w.pause.SetEnabled(s.State != syncapp.SignedOut)
	w.now.SetEnabled(canSync)

	old := w.folders.items
	w.folders.items = s.Folders
	if len(old) == len(s.Folders) {
		if len(old) > 0 {
			w.folders.PublishRowsChanged(0, len(old)-1)
		}
	} else {
		w.folders.PublishRowsReset()
		// A lone folder, or one that needs an answer, is the one they mean.
		if len(s.Folders) == 1 {
			w.table.SetCurrentIndex(0)
		}
	}
	if w.selected() == nil {
		for i, f := range s.Folders {
			if f.MassDelete != nil {
				w.table.SetCurrentIndex(i)
			}
		}
	}
	w.selection()

	if strings.Join(w.lines, "\n") != strings.Join(s.Activity, "\n") {
		w.lines = s.Activity
		w.activity.SetModel(s.Activity)
	}
}

func (a *app) removeFolder() {
	f := a.win.selected()
	if f == nil {
		return
	}
	local := f.Local
	if walk.MsgBox(a.win, appName, fmt.Sprintf("Stop syncing %s?\n\nThe files stay where they are, on this PC and in RaccVault.", local),
		walk.MsgBoxOKCancel|walk.MsgBoxIconQuestion) != walk.DlgCmdOK {
		return
	}
	if err := a.run.Remove(local); err != nil {
		a.fail(a.win, err)
	}
}

func (a *app) confirmDelete() {
	f := a.win.selected()
	if f == nil || f.MassDelete == nil {
		return
	}
	local := f.Local
	if walk.MsgBox(a.win, appName, fmt.Sprintf("%d of %d files are gone from %s.\n\nMove them to the trash in RaccVault too? "+
		"If you didn't delete them, choose Cancel and put them back first.", f.MassDelete.Gone, f.MassDelete.Total, local),
		walk.MsgBoxOKCancel|walk.MsgBoxIconWarning|walk.MsgBoxDefButton2) == walk.DlgCmdOK {
		a.run.AllowDelete(local)
	}
}

func (a *app) signOut() {
	if walk.MsgBox(a.win, appName, "Sign out and stop syncing on this PC?\n\nYour files stay where they are. "+
		"To cut off this PC's access as well, delete its token in RaccVault under Account, API tokens.",
		walk.MsgBoxOKCancel|walk.MsgBoxIconQuestion) != walk.DlgCmdOK {
		return
	}
	if err := a.run.SignOut(); err != nil {
		a.fail(a.win, err)
		return
	}
	a.win.Hide()
	a.Synchronize(a.open)
}
