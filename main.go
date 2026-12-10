package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

// version is set at build time with -ldflags "-X main.version=..."
var version = "dev"

type Config struct {
	Addr            string
	DataDir         string
	PublicURL       string
	AdminUser       string
	AdminPassword   string
	MaxUploadBytes  int64
	CleanupInterval time.Duration
	SessionTTL      time.Duration
	SecureCookies   bool

	// Forward-auth SSO (Tinyauth, Authelia, Authentik...)
	ProxyHeader       string
	TrustedProxies    string
	ProxyAdmins       string
	ProxyAdminGroups  string
	ProxyLogoutURL    string
	DisableLocalLogin bool

	ChunkBytes int64
	TrashDays  int

	LibraryRoot string // existing folders (e.g. Unraid shares) can be offered from here
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func loadConfig() Config {
	maxMB, _ := strconv.ParseInt(env("MAX_UPLOAD_MB", "0"), 10, 64)
	cleanup, err := time.ParseDuration(env("CLEANUP_INTERVAL", "10m"))
	if err != nil {
		log.Fatalf("bad CLEANUP_INTERVAL: %v", err)
	}
	ttl, err := time.ParseDuration(env("SESSION_TTL", "720h"))
	if err != nil {
		log.Fatalf("bad SESSION_TTL: %v", err)
	}
	chunkMB, _ := strconv.ParseInt(env("UPLOAD_CHUNK_MB", "16"), 10, 64)
	if chunkMB < 1 {
		chunkMB = 16
	}
	trashDays, _ := strconv.Atoi(env("TRASH_DAYS", "30"))
	return Config{
		ProxyHeader:       os.Getenv("AUTH_PROXY_HEADER"),
		TrustedProxies:    os.Getenv("TRUSTED_PROXIES"),
		ProxyAdmins:       os.Getenv("AUTH_PROXY_ADMINS"),
		ProxyAdminGroups:  os.Getenv("AUTH_PROXY_ADMIN_GROUPS"),
		ProxyLogoutURL:    os.Getenv("AUTH_LOGOUT_URL"),
		DisableLocalLogin: env("DISABLE_PASSWORD_LOGIN", "false") == "true",
		ChunkBytes:        chunkMB * 1024 * 1024,
		TrashDays:         trashDays,
		LibraryRoot:       env("LIBRARY_ROOT", "/library"),
		Addr:              env("LISTEN_ADDR", ":8080"),
		DataDir:           env("DATA_DIR", "/data"),
		PublicURL:         env("PUBLIC_URL", ""),
		AdminUser:         env("ADMIN_USER", "admin"),
		AdminPassword:     os.Getenv("ADMIN_PASSWORD"),
		MaxUploadBytes:    maxMB * 1024 * 1024,
		CleanupInterval:   cleanup,
		SessionTTL:        ttl,
		SecureCookies:     env("SECURE_COOKIES", "false") == "true",
	}
}

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "-version" || os.Args[1] == "--version") {
		fmt.Println("raccvault", version)
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "restore" || os.Args[1] == "verify-backup") {
		restoreCmd(os.Args[1], os.Args[2:])
		return
	}
	cfg := loadConfig()
	for _, d := range []string{"blobs", "thumbs", "tmp"} {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, d), 0o750); err != nil {
			log.Fatalf("create data dir: %v", err)
		}
	}
	store, err := openStore(filepath.Join(cfg.DataDir, "raccvault.db"))
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer store.Close()

	if err := store.ensureAdmin(cfg.AdminUser, cfg.AdminPassword); err != nil {
		log.Fatalf("admin setup: %v", err)
	}

	app, err := newApp(cfg, store)
	if err != nil {
		log.Fatalf("init: %v", err)
	}
	logThumbTools(app.tools)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go app.cleanupLoop(ctx)
	go app.workerLoop(ctx)
	app.jobCtx = ctx
	go app.maintenanceLoop(ctx)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           app.routes(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		app.flushAlerts()
		app.jobs.Wait()
	}()
	log.Printf("raccvault %s listening on %s (data: %s)", version, cfg.Addr, cfg.DataDir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func restoreCmd(cmd string, args []string) {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	from := fs.String("from", "", "backup folder (e.g. /backups) or a downloaded .tar")
	snapshot := fs.String("snapshot", "", "snapshot name in a backup folder (default: newest)")
	data := fs.String("data", env("DATA_DIR", "/data"), "RaccVault data folder to restore into")
	force := fs.Bool("force", false, "replace an existing database (it's kept as raccvault.db.before-restore)")
	fromS3 := fs.Bool("s3", false, "restore from S3-compatible storage, configured with S3_* environment variables")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "raccvault %s -from <backup folder or .tar> [-snapshot name] [-data /data] [-force]\n\n"+
			"verify-backup checks every stored file against its SHA-256 without changing anything.\n"+
			"restore does the same, then writes the backup into the data folder. Stop RaccVault first.\n\n", cmd)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if *fromS3 {
		cfg, err := s3FromEnv()
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(2)
		}
		staging, err := os.MkdirTemp(filepath.Dir(filepath.Clean(*data)), "raccvault-s3-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		snap, err := downloadS3Backup(context.Background(), cfg, *snapshot, staging, os.Stdout)
		if err == nil {
			err = restoreBackup(staging, snap, *data, cmd == "verify-backup", *force, os.Stdout)
		}
		os.RemoveAll(staging)
		if err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	if *from == "" {
		fs.Usage()
		os.Exit(2)
	}
	if err := restoreBackup(*from, *snapshot, *data, cmd == "verify-backup", *force, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
