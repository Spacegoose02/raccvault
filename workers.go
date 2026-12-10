package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Background worker: malware scans and thumbnails. It wakes on every new
// upload (kick) and once a minute to pick up anything missed.
func (a *App) workerLoop(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		a.runScans(ctx)
		a.runThumbs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-a.work:
		case <-t.C:
		}
	}
}

// ---------- malware scanning (ClamAV clamd) ----------

func (a *App) runScans(ctx context.Context) {
	s := a.settings()
	if !s.ClamAV.Enabled {
		return
	}
	for ctx.Err() == nil {
		batch, err := a.store.pendingFiles(`scan_status='pending'`, 20)
		if err != nil || len(batch) == 0 {
			return
		}
		for _, p := range batch {
			result, err := clamScan(s.ClamAV.Address, a.blobPath(p.SHA))
			switch {
			case err != nil:
				log.Printf("clamav: %s: %v", p.Name, err)
				a.store.setScan(p.ID, "error", err.Error())
				a.auditAs(nil, 0, "", "scan.error", p.Name, err.Error())
			case result != "":
				log.Printf("clamav: %s is infected: %s", p.Name, result)
				a.auditAs(nil, 0, "", "scan.infected", p.Name, result)
				a.alertMalware(a.store.fileOwner(p.ID), p.Name, result, s.ClamAV.OnInfected == "delete")
				if s.ClamAV.OnInfected == "delete" {
					a.purgeFile(p.ID)
				} else {
					a.store.setScan(p.ID, "infected", result)
				}
			default:
				a.store.setScan(p.ID, "clean", "")
			}
		}
	}
}

// clamScan streams a file to clamd with INSTREAM. It returns the signature
// name when the file is infected, or "" when clean.
func clamScan(addr, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		return "", fmt.Errorf("can't reach clamd at %s", addr)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(30 * time.Minute))
	w := bufio.NewWriterSize(conn, 64<<10)
	if _, err := w.WriteString("zINSTREAM\x00"); err != nil {
		return "", err
	}
	buf := make([]byte, 1<<20)
	var size [4]byte
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			binary.BigEndian.PutUint32(size[:], uint32(n))
			w.Write(size[:])
			if _, err := w.Write(buf[:n]); err != nil {
				return "", err
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	w.Write([]byte{0, 0, 0, 0})
	if err := w.Flush(); err != nil {
		return "", err
	}
	reply, err := bufio.NewReader(conn).ReadString(0)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	reply = strings.TrimRight(strings.TrimSpace(reply), "\x00")
	switch {
	case strings.HasSuffix(reply, "OK"):
		return "", nil
	case strings.HasSuffix(reply, "FOUND"):
		sig := strings.TrimSuffix(strings.TrimPrefix(reply, "stream: "), " FOUND")
		return sig, nil
	default:
		return "", fmt.Errorf("clamd: %s", reply)
	}
}

func (a *App) handleTestClamAV(w http.ResponseWriter, r *http.Request, u *User) {
	var body struct {
		Address string `json:"address"`
	}
	decodeJSON(r, &body)
	tmp, err := os.CreateTemp(filepath.Join(a.cfg.DataDir, "tmp"), "stream-clamtest-*")
	if err != nil {
		serverError(w, err)
		return
	}
	// The standard EICAR test string: harmless, but every scanner flags it.
	// Assembled at runtime so this source file itself never trips a scanner.
	tmp.WriteString(`X5O!P%@AP[4\PZX54(P^)7CC)7}$` + "EICAR-STANDARD-" + "ANTIVIRUS-TEST-FILE!$H+H*")
	tmp.Close()
	defer os.Remove(tmp.Name())
	sig, err := clamScan(body.Address, tmp.Name())
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	if sig == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "clamd answered but didn't detect the EICAR test file"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "Connected. Test file detected as " + sig})
}

// ---------- thumbnails ----------

const thumbSize = 320

func thumbable(name, mt string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif", ".webp":
		return true
	}
	return false
}

func (a *App) thumbPath(sha string) string {
	return filepath.Join(a.cfg.DataDir, "thumbs", sha+".jpg")
}

func (a *App) runThumbs(ctx context.Context) {
	for ctx.Err() == nil {
		batch, err := a.store.pendingFiles(`thumb=0`, 50)
		if err != nil || len(batch) == 0 {
			return
		}
		for _, p := range batch {
			state := 2 // no thumbnail
			if kind := a.thumbKind(p.Name, p.Mime); kind != "" {
				make := a.makeThumb
				if kind != "image" {
					make = func(sha string) error { return a.makeToolThumb(kind, sha) }
				}
				if err := make(p.SHA); err == nil {
					state = 1
				} else {
					log.Printf("thumbnail %s: %v", p.Name, err)
				}
			}
			a.store.setThumb(p.ID, state)
		}
	}
}

func (a *App) makeThumb(sha string) error {
	dst := a.thumbPath(sha)
	if _, err := os.Stat(dst); err == nil {
		return nil // shared with a duplicate upload
	}
	return scaleToThumb(a.blobPath(sha), dst)
}

// scaleToThumb decodes an image file and writes a thumbSize JPEG.
func scaleToThumb(srcPath, dst string) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	// Refuse decompression bombs before decoding pixels.
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return err
	}
	if cfg.Width*cfg.Height > 80_000_000 {
		return errors.New("image too large to thumbnail")
	}
	f.Seek(0, io.SeekStart)
	src, _, err := image.Decode(f)
	if err != nil {
		return err
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > h {
		w, h = thumbSize, h*thumbSize/w
	} else {
		w, h = w*thumbSize/h, thumbSize
	}
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.CatmullRom.Scale(out, out.Bounds(), src, b, draw.Over, nil)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}
	tmp := dst + ".tmp"
	fh, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if err := jpeg.Encode(fh, out, &jpeg.Options{Quality: 80}); err != nil {
		fh.Close()
		os.Remove(tmp)
		return err
	}
	fh.Close()
	return os.Rename(tmp, dst)
}

func (a *App) serveThumb(w http.ResponseWriter, r *http.Request, f *File) {
	if f.Thumb != 1 || f.Scan == "infected" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, a.thumbPath(f.SHA256))
}

func (a *App) handleOwnerThumb(w http.ResponseWriter, r *http.Request, u *User) {
	if f := a.ownedFile(w, r, u); f != nil {
		a.serveThumb(w, r, f)
	}
}

func (a *App) handleShareThumb(w http.ResponseWriter, r *http.Request) {
	p := a.loadShare(w, r)
	if p == nil {
		return
	}
	if p.Locked || !p.CanPreview {
		http.NotFound(w, r)
		return
	}
	if f := a.target(w, r, p); f != nil {
		a.serveThumb(w, r, f)
	}
}
