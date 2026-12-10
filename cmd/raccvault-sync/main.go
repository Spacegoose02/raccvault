// raccvault-sync keeps a folder on this computer in step with a folder in
// RaccVault, both ways. It runs on Windows, Linux and macOS.
//
//	raccvault-sync setup -server https://files.example.com -token rv_... -remote "Laptop/Documents" -dir ~/Vault
//	raccvault-sync once  -dir ~/Vault
//	raccvault-sync watch -dir ~/Vault -every 1m
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"git.sgiu.net/underwood02/raccvault/internal/syncclient"
)

var version = "dev"

func usage() {
	fmt.Fprint(os.Stderr, `raccvault-sync `+version+` keeps a local folder and a RaccVault folder in step.

Commands:
  setup   connect a local folder to a folder on the server
  once    sync now, then exit
  watch   keep syncing every so often (leave it running)
  status  show what's configured

Run "raccvault-sync <command> -h" for options. Create an API token in
RaccVault under Account (click your name), API tokens.
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	dir := fs.String("dir", ".", "local folder to sync")
	switch cmd {
	case "setup":
		server := fs.String("server", "", "RaccVault address, e.g. https://files.example.com")
		token := fs.String("token", os.Getenv("RACCVAULT_TOKEN"), "API token (rv_...); or set RACCVAULT_TOKEN")
		remote := fs.String("remote", "", `folder on the server, e.g. "Laptop/Documents" (created if missing)`)
		fs.Parse(args)
		must(setup(*dir, *server, *token, *remote))
	case "once", "watch":
		every := fs.Duration("every", time.Minute, "watch: time between syncs")
		massDelete := fs.Bool("allow-mass-delete", false, "allow deleting more than half the files in one run")
		quiet := fs.Bool("quiet", false, "only print errors and summaries")
		fs.Parse(args)
		eng, err := engine(*dir, *quiet)
		must(err)
		eng.AllowMassDelete = *massDelete
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		if cmd == "once" {
			res, err := eng.Run(ctx)
			log.Printf("done: %s", res)
			must(err)
			if len(res.Errors) > 0 {
				os.Exit(1)
			}
			return
		}
		log.Printf("watching %s → %s every %s (Ctrl+C to stop)", eng.Local, eng.Config.Remote, *every)
		for {
			res, err := eng.Run(ctx)
			if err != nil && ctx.Err() == nil {
				log.Printf("sync failed: %v", err)
			} else if res.String() != (syncclient.Result{}).String() {
				log.Printf("synced: %s", res)
			}
			eng.AllowMassDelete = false
			select {
			case <-ctx.Done():
				return
			case <-time.After(*every):
			}
		}
	case "status":
		fs.Parse(args)
		abs, _ := filepath.Abs(*dir)
		c, err := syncclient.LoadConfig(abs)
		if err != nil {
			fmt.Println(abs, "is not set up for syncing. Run: raccvault-sync setup -h")
			os.Exit(1)
		}
		fmt.Printf("local:  %s\nserver: %s\nremote: %s\n", abs, c.Server, c.Remote)
	case "version", "-version", "--version":
		fmt.Println("raccvault-sync", version)
	default:
		usage()
		os.Exit(2)
	}
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func setup(dir, server, token, remote string) error {
	if server == "" || token == "" || remote == "" {
		return errors.New("setup needs -server, -token and -remote")
	}
	if !strings.HasPrefix(server, "http://") && !strings.HasPrefix(server, "https://") {
		server = "https://" + server
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return err
	}
	cl := &syncclient.Client{Server: server, Token: token, Agent: "raccvault-sync/" + version}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	user, err := cl.Me(ctx)
	if err != nil {
		return fmt.Errorf("can't sign in to %s with that token: %w", server, err)
	}
	id, err := cl.Folder(ctx, "", remote)
	if err != nil {
		return fmt.Errorf("can't open %q: %w", remote, err)
	}
	if err := syncclient.SaveConfig(abs, syncclient.Config{Server: server, Token: token, Remote: remote, RemoteID: id}); err != nil {
		return err
	}
	ignore := filepath.Join(abs, ".syncignore")
	if _, err := os.Stat(ignore); errors.Is(err, os.ErrNotExist) {
		os.WriteFile(ignore, []byte("# Files and folders raccvault-sync leaves alone. One pattern per line.\n"+
			strings.Join(syncclient.DefaultIgnore, "\n")+"\n.syncignore\n"), 0o644)
	}
	fmt.Printf("Signed in as %s. %s is now linked to %s on %s.\nRun \"raccvault-sync once -dir %q\" to sync now, or \"watch\" to keep syncing.\n",
		user, abs, remote, server, abs)
	return nil
}

func engine(dir string, quiet bool) (*syncclient.Engine, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	c, err := syncclient.LoadConfig(abs)
	if err != nil {
		return nil, fmt.Errorf("%s is not set up yet; run raccvault-sync setup first", abs)
	}
	eng := &syncclient.Engine{Local: abs, Config: c,
		Client: &syncclient.Client{Server: c.Server, Token: c.Token, Agent: "raccvault-sync/" + version}}
	if !quiet {
		eng.Log = log.Printf
	}
	return eng, nil
}
