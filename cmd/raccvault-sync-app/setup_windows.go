package main

import (
	"context"
	"errors"
	"strings"
	"time"

	"git.sgiu.net/underwood02/raccvault/internal/syncapp"
	"github.com/tailscale/walk"
	. "github.com/tailscale/walk/declarative" //nolint:staticcheck // the way walk layouts are written
)

var (
	heading = Font{Family: "Segoe UI", PointSize: 14}
	body    = Font{Family: "Segoe UI", PointSize: 9}
)

// runDialog shows a setup window and remembers it, so opening the app again
// brings it to the front instead of starting over.
//
// hidden runs before the window shows and ready right after. closed is set as
// soon as it's closing.
func (a *app) runDialog(d Dialog, dlg **walk.Dialog, owner walk.Form, closed *bool, hidden, ready func()) bool {
	if a.dialog != nil || a.quitting {
		if a.dialog != nil {
			front(a.dialog)
		}
		return false
	}
	d.AssignTo, d.Icon, d.Font, d.FixedSize = dlg, a.icons["synced"], body, true
	if err := d.Create(owner); err != nil {
		a.fail(owner, err)
		return false
	}
	a.dialog = *dlg
	defer func() { a.dialog = nil }()
	// walk works out layouts in the background, and crashes if the window goes
	// away meanwhile, say because "Setting up..." was shown just before. So
	// leave the last layout time to finish.
	(*dlg).Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		if *closed {
			return
		}
		*closed, *canceled = true, true
		(*dlg).SetEnabled(false)
		time.AfterFunc(300*time.Millisecond, func() {
			a.Synchronize(func() { (*dlg).Close((*dlg).Result()) })
		})
	})
	hidden()
	(*dlg).Starting().Attach(func() {
		a.Synchronize(func() {
			if !*closed {
				front(*dlg)
				ready()
			}
		})
		if owner == nil {
			center(*dlg)
		}
	})
	return (*dlg).Run() == walk.DlgCmdOK
}

// hide hides part of a window that isn't up yet, which SetVisible can't: it
// takes anything in a hidden window for hidden already.
func hide(w walk.Window) { procShowWindow.Call(uintptr(w.Handle()), 0) }

// setVisible works whether or not the window around w is showing.
func setVisible(w walk.Window, v bool) {
	if v || w.Visible() {
		w.SetVisible(v)
	} else {
		hide(w)
	}
}

func center(f walk.Form) {
	b := f.AsFormBase().BoundsPixels()
	w, _, _ := procGetSystemMetrics.Call(0)
	h, _, _ := procGetSystemMetrics.Call(1)
	b.X, b.Y = (int(w)-b.Width)/2, (int(h)-b.Height)/3
	f.AsFormBase().SetBoundsPixels(b)
}

// signIn asks for the server, name and password, and a code if the account
// has two-factor sign-in. It reports whether it worked.
func (a *app) signIn(owner walk.Form) bool {
	c := a.run.Config()
	again := len(c.Folders) > 0 // same account, so the folders still fit
	var (
		dlg                      *walk.Dialog
		server, user, pass, code *walk.LineEdit
		codeRow, main            *walk.Composite
		msg                      *walk.TextLabel
		ok, cancel               *walk.PushButton
		s                        = &syncapp.SignIn{Device: a.host}
		needCode, closed         bool
	)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	submit := func() {
		addr, name, pw, digits := server.Text(), strings.TrimSpace(user.Text()), pass.Text(), code.Text()
		token := strings.TrimSpace(pw)
		isToken := strings.HasPrefix(token, "rv_")
		if !isToken && (name == "" || pw == "") {
			msg.SetText("Enter your username and password.")
			return
		}
		ok.SetEnabled(false)
		main.SetEnabled(false)
		codeRow.SetEnabled(false)
		msg.SetText("Signing in...")
		asked := needCode
		go func() {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			var tok string
			var err error
			switch {
			case asked:
				tok, err = s.Code(ctx, digits)
			case isToken:
				tok = token
				if err = s.FindServer(ctx, addr); errors.Is(err, syncapp.ErrNoPasswordLogin) {
					err = nil
				}
			default:
				if err = s.FindServer(ctx, addr); err == nil {
					tok, err = s.Password(ctx, name, pw)
				}
			}
			who := ""
			if err == nil {
				who, err = syncapp.CheckToken(ctx, s.Server, tok)
			}
			if err == nil && again && !strings.EqualFold(who, c.Username) {
				err = errors.New("this PC syncs as " + c.Username + ". To switch to " + who + ", sign out first")
			}
			a.Synchronize(func() {
				if closed {
					return
				}
				ok.SetEnabled(true)
				codeRow.SetEnabled(true)
				main.SetEnabled(!needCode)
				switch {
				case errors.Is(err, syncapp.ErrNeedCode):
					needCode = true
					main.SetEnabled(false)
					codeRow.SetVisible(true)
					msg.SetText("Enter the code from your authenticator app, or a recovery code.")
					code.SetFocus()
				case err != nil:
					msg.SetText(sentence(err.Error()))
					pass.SetFocus()
					if needCode {
						code.SetText("")
						code.SetFocus()
						if strings.Contains(err.Error(), "sign in again") { // the ticket ran out
							needCode = false
							codeRow.SetVisible(false)
							main.SetEnabled(true)
						}
					}
				default:
					if err := a.run.SignedIn(s.Server, who, tok); err != nil {
						msg.SetText(sentence(err.Error()))
						return
					}
					dlg.Accept()
				}
			})
		}()
	}

	d := Dialog{
		Title: appName, MinSize: Size{Width: 440, Height: 330},
		DefaultButton: &ok, CancelButton: &cancel,
		Layout: VBox{Margins: Margins{Left: 18, Top: 14, Right: 18, Bottom: 14}, Spacing: 8},
		Children: []Widget{
			TextLabel{Text: "Sign in to RaccVault", Font: heading},
			Composite{AssignTo: &main, Layout: Grid{Columns: 2, MarginsZero: true}, Children: []Widget{
				TextLabel{Text: "Address:", MinSize: Size{Width: 80}, TextAlignment: AlignHNearVCenter},
				LineEdit{AssignTo: &server, Text: c.Server, Enabled: !again, CueBanner: "files.example.com"},
				TextLabel{Text: "Username:", MinSize: Size{Width: 80}, TextAlignment: AlignHNearVCenter},
				LineEdit{AssignTo: &user, Text: c.Username, Enabled: !again},
				TextLabel{Text: "Password:", MinSize: Size{Width: 80}, TextAlignment: AlignHNearVCenter},
				LineEdit{AssignTo: &pass, PasswordMode: true},
				HSpacer{},
				TextLabel{Text: "Use single sign-on? Paste an API token here instead."},
			}},
			Composite{AssignTo: &codeRow, Layout: Grid{Columns: 2, MarginsZero: true}, Children: []Widget{
				TextLabel{Text: "Code:", MinSize: Size{Width: 80}, TextAlignment: AlignHNearVCenter},
				LineEdit{AssignTo: &code},
			}},
			TextLabel{AssignTo: &msg, Text: " ", MinSize: Size{Height: 48}, MaxSize: Size{Width: 400}},
			VSpacer{},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &ok, Text: "Sign in", OnClicked: submit},
				PushButton{AssignTo: &cancel, Text: "Cancel", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}
	return a.runDialog(d, &dlg, owner, &closed, func() { hide(codeRow) }, func() {
		if again {
			pass.SetFocus()
		} else {
			server.SetFocus()
		}
	})
}

// addFolder asks what to sync. first adds the choice to start with Windows.
func (a *app) addFolder(owner walk.Form, first bool) bool {
	var (
		dlg          *walk.Dialog
		up, down     *walk.RadioButton
		local        *walk.LineEdit
		browse       *walk.PushButton
		remote       *walk.ComboBox
		auto         *walk.CheckBox
		msg          *walk.TextLabel
		ok, cancel   *walk.PushButton
		form         *walk.Composite
		upload       = !first // whether it starts from a folder on this PC
		localPicked  bool     // they chose it, so don't suggest over it
		remotePicked bool
		filling      bool
		closed       bool
	)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()

	// suggest fills in the side that follows from the other one.
	suggest := func() {
		if filling {
			return
		}
		filling = true
		defer func() { filling = false }()
		if upload {
			if !localPicked {
				local.SetText("")
			}
			if !remotePicked {
				t := ""
				if local.Text() != "" {
					t = syncapp.SuggestRemote(a.host, local.Text())
				}
				remote.SetText(t)
			}
			return
		}
		if !remotePicked {
			remote.SetCurrentIndex(0)
		}
		if !localPicked {
			local.SetText(syncapp.SuggestLocal(a.home, syncapp.CleanRemote(remote.Text())))
		}
	}
	choose := func(u bool) func() {
		return func() {
			if upload != u {
				upload, localPicked, remotePicked = u, false, false
				msg.SetText(" ")
				suggest()
			}
		}
	}
	remoteChanged := func() {
		if filling {
			return
		}
		remotePicked = remote.Text() != ""
		if !upload {
			suggest()
		}
	}
	submit := func() {
		l, r := local.Text(), remote.Text()
		if strings.TrimSpace(l) == "" {
			msg.SetText("Choose a folder on this PC.")
			return
		}
		if strings.TrimSpace(r) == "" {
			msg.SetText("Choose a folder in RaccVault, or type a name for a new one.")
			return
		}
		form.SetEnabled(false)
		ok.SetEnabled(false)
		msg.SetText("Setting up...")
		go func() {
			ctx, cancel := context.WithTimeout(ctx, time.Minute)
			defer cancel()
			err := a.run.Add(ctx, strings.TrimSpace(l), syncapp.CleanRemote(r))
			a.Synchronize(func() {
				if closed {
					return
				}
				if err != nil {
					form.SetEnabled(true)
					ok.SetEnabled(true)
					msg.SetText(sentence(err.Error()))
					return
				}
				if first {
					if err := setAutostart(auto.Checked()); err != nil {
						a.fail(dlg, err)
					}
					a.win.auto.SetChecked(autostartOn())
				}
				dlg.Accept()
			})
		}()
	}

	d := Dialog{
		Title: appName, MinSize: Size{Width: 520, Height: 360},
		DefaultButton: &ok, CancelButton: &cancel,
		Layout: VBox{Margins: Margins{Left: 18, Top: 14, Right: 18, Bottom: 14}, Spacing: 8},
		Children: []Widget{
			TextLabel{Text: "What do you want to sync?", Font: heading},
			Composite{AssignTo: &form, Layout: VBox{MarginsZero: true, Spacing: 8}, Children: []Widget{
				RadioButtonGroup{Buttons: []RadioButton{
					{AssignTo: &down, Alignment: AlignHNearVCenter, Text: "My RaccVault files, onto this PC", OnClicked: choose(false)},
					{AssignTo: &up, Alignment: AlignHNearVCenter, Text: "A folder on this PC, into RaccVault", OnClicked: choose(true)},
				}},
				Composite{Layout: Grid{Columns: 3, MarginsZero: true}, Children: []Widget{
					TextLabel{Text: "On this PC:", MinSize: Size{Width: 80}, TextAlignment: AlignHNearVCenter},
					LineEdit{AssignTo: &local, Alignment: AlignHNearVCenter, OnTextChanged: func() {
						if !filling {
							localPicked = local.Text() != ""
							if upload {
								suggest()
							}
						}
					}},
					PushButton{AssignTo: &browse, Text: "Choose...", OnClicked: func() {
						fd := walk.FileDialog{Title: "Choose the folder to sync"}
						if yes, err := fd.ShowBrowseFolder(dlg); err == nil && yes {
							local.SetText(fd.FilePath)
						}
					}},
					TextLabel{Text: "In RaccVault:", MinSize: Size{Width: 80}, TextAlignment: AlignHNearVCenter},
					ComboBox{AssignTo: &remote, Editable: true, ColumnSpan: 2, Model: []string{syncapp.Everything},
						OnTextChanged: remoteChanged, OnCurrentIndexChanged: remoteChanged},
				}},
				TextLabel{Text: "Both sides are kept the same: changes and deletions on one side reach the other."},
				CheckBox{AssignTo: &auto, Alignment: AlignHNearVCenter, Text: "Start with Windows", Checked: true},
			}},
			TextLabel{AssignTo: &msg, Text: " ", MinSize: Size{Height: 48}, MaxSize: Size{Width: 480}},
			VSpacer{},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				HSpacer{},
				PushButton{AssignTo: &ok, Text: "Start syncing", OnClicked: submit},
				PushButton{AssignTo: &cancel, Text: "Cancel", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}
	return a.runDialog(d, &dlg, owner, &closed, func() {
		if !first {
			hide(auto)
		}
	}, func() {
		up.SetChecked(upload)
		down.SetChecked(!upload)
		if upload {
			local.SetFocus()
		} else {
			down.SetFocus()
		}
		suggest()
		go func() {
			list, err := a.run.RemoteFolders(ctx)
			a.Synchronize(func() {
				if closed || err != nil {
					return // they can still type a name
				}
				filling = true
				text := remote.Text()
				remote.SetModel(append([]string{syncapp.Everything}, list...))
				remote.SetText(text)
				filling = false
			})
		}()
	})
}
