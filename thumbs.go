package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Video and PDF thumbnails, made with ffmpeg and pdftoppm when they're
// installed (the Docker image includes both). Without them, those files
// simply show an icon.

var videoExts = map[string]bool{".mp4": true, ".m4v": true, ".mov": true, ".mkv": true, ".webm": true, ".avi": true, ".wmv": true, ".mpg": true, ".mpeg": true, ".3gp": true}

type thumbTools struct {
	FFmpeg   string `json:"ffmpeg"`
	PDFToPPM string `json:"pdftoppm"`
}

func findThumbTools() thumbTools {
	var t thumbTools
	if os.Getenv("THUMBNAIL_TOOLS") == "off" {
		return t
	}
	t.FFmpeg, _ = exec.LookPath("ffmpeg")
	t.PDFToPPM, _ = exec.LookPath("pdftoppm")
	return t
}

// thumbKind says how a file can get a thumbnail: "image", "video", "pdf" or "".
func (a *App) thumbKind(name, mt string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch {
	case thumbable(name, mt):
		return "image"
	case videoExts[ext] && a.tools.FFmpeg != "":
		return "video"
	case ext == ".pdf" && a.tools.PDFToPPM != "":
		return "pdf"
	}
	return ""
}

// retryThumbs gives files that got "no thumbnail" another go when the
// available tools change (for example after upgrading to an image with ffmpeg).
func (a *App) retryThumbs() {
	sig := fmt.Sprintf("ffmpeg=%t pdf=%t", a.tools.FFmpeg != "", a.tools.PDFToPPM != "")
	if old, _ := a.store.getSetting("thumb_tools"); old == sig {
		return
	}
	var conds []string
	if a.tools.FFmpeg != "" {
		for ext := range videoExts {
			conds = append(conds, "lower(name) LIKE '%"+ext+"'")
		}
	}
	if a.tools.PDFToPPM != "" {
		conds = append(conds, "lower(name) LIKE '%.pdf'")
	}
	if len(conds) > 0 {
		a.store.db.Exec(`UPDATE files SET thumb=0 WHERE thumb=2 AND (` + strings.Join(conds, " OR ") + `)`)
	}
	a.store.setSetting("thumb_tools", sig)
}

// runTool runs an external converter with a time limit and low priority
// output handling; files are untrusted, so a stuck decoder is killed.
func runTool(timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = nil
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return errors.New(filepath.Base(name) + " timed out")
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("%s: %v %s", filepath.Base(name), err, msg)
	}
	return nil
}

// makeToolThumb renders a frame or first page to a JPEG, then scales it
// with the same code as image thumbnails.
func (a *App) makeToolThumb(kind, sha string) error {
	dst := a.thumbPath(sha)
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	tmpDir, err := os.MkdirTemp(filepath.Join(a.cfg.DataDir, "tmp"), "thumb-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	frame := filepath.Join(tmpDir, "frame.jpg")
	src := a.blobPath(sha)
	switch kind {
	case "video":
		grab := func(seek string) error {
			args := []string{"-nostdin", "-v", "error", "-y"}
			if seek != "" {
				args = append(args, "-ss", seek)
			}
			args = append(args, "-i", src, "-frames:v", "1", "-vf", "thumbnail=50,scale=640:640:force_original_aspect_ratio=decrease",
				"-f", "image2", "-c:v", "mjpeg", "-q:v", "4", frame)
			return runTool(time.Minute, a.tools.FFmpeg, args...)
		}
		// A few seconds in skips black intro frames; short clips fall back to the start.
		if err := grab("3"); err != nil || !nonEmpty(frame) {
			if err := grab(""); err != nil {
				return err
			}
		}
	case "pdf":
		if err := runTool(30*time.Second, a.tools.PDFToPPM, "-jpeg", "-f", "1", "-l", "1", "-scale-to", "640", "-singlefile", src,
			filepath.Join(tmpDir, "frame")); err != nil {
			return err
		}
	default:
		return errors.New("no thumbnailer for " + kind)
	}
	if !nonEmpty(frame) {
		return errors.New("no frame produced")
	}
	return scaleToThumb(frame, dst)
}

func nonEmpty(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Size() > 0
}

func logThumbTools(t thumbTools) {
	var have []string
	if t.FFmpeg != "" {
		have = append(have, "video (ffmpeg)")
	}
	if t.PDFToPPM != "" {
		have = append(have, "PDF (pdftoppm)")
	}
	if len(have) > 0 {
		log.Printf("thumbnails: images, %s", strings.Join(have, ", "))
	}
}
