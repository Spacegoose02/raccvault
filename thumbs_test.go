package main

import (
	"context"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A one-page PDF with a filled rectangle, small enough to keep inline.
const tinyPDF = "%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Kids[3 0 R]/Count 1>>endobj\n" +
	"3 0 obj<</Type/Page/Parent 2 0 R/MediaBox[0 0 200 300]/Contents 4 0 R>>endobj\n" +
	"4 0 obj<</Length 35>>stream\n0.8 0.2 0.2 rg 20 20 160 260 re f\nendstream endobj\n" +
	"trailer<</Root 1 0 R>>\n%%EOF\n"

func TestVideoAndPDFThumbnails(t *testing.T) {
	e := newTestEnv(t)
	if e.app.tools.FFmpeg == "" || e.app.tools.PDFToPPM == "" {
		t.Skip("ffmpeg and pdftoppm not installed")
	}
	clip := filepath.Join(t.TempDir(), "clip.mp4")
	if out, err := exec.Command(e.app.tools.FFmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=duration=1:size=320x180:rate=10",
		"-pix_fmt", "yuv420p", clip).CombinedOutput(); err != nil {
		t.Fatalf("make clip: %v %s", err, out)
	}
	video, _ := os.ReadFile(clip)
	c := e.adminClient()
	v := c.upload("clip.mp4", video, "")
	p := c.upload("scan.pdf", []byte(tinyPDF), "")
	junk := c.upload("broken.mp4", []byte("not a video at all"), "")
	e.app.runThumbs(context.Background())

	for _, f := range []*File{v, p} {
		got, _ := e.app.store.getFile(f.ID)
		if got.Thumb != 1 {
			t.Fatalf("%s: thumb state %d", f.Name, got.Thumb)
		}
		fh, err := os.Open(e.app.thumbPath(f.SHA256))
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := jpeg.DecodeConfig(fh)
		fh.Close()
		if err != nil || max(cfg.Width, cfg.Height) != thumbSize {
			t.Fatalf("%s thumbnail: %+v %v", f.Name, cfg, err)
		}
		r := c.get("/api/files/" + f.ID + "/thumb")
		expectStatus(t, r, 200)
	}
	if got, _ := e.app.store.getFile(junk.ID); got.Thumb != 2 {
		t.Fatalf("broken video: thumb state %d", got.Thumb)
	}
	// Leftover temp folders are cleaned up.
	if entries, _ := os.ReadDir(filepath.Join(e.dir, "tmp")); len(entries) != 0 {
		t.Fatalf("tmp not cleaned: %v", entries)
	}
}

func TestThumbnailToolsAppearing(t *testing.T) {
	e := newTestEnv(t)
	c := e.adminClient()
	e.app.tools = thumbTools{}
	f := c.upload("old.pdf", []byte(tinyPDF), "")
	e.app.runThumbs(context.Background())
	if got, _ := e.app.store.getFile(f.ID); got.Thumb != 2 {
		t.Fatalf("without tools: %d", got.Thumb)
	}
	// After an upgrade that adds pdftoppm, the PDF is queued again.
	e.app.store.setSetting("thumb_tools", "ffmpeg=false pdf=false")
	e.app.tools = thumbTools{PDFToPPM: "/usr/bin/pdftoppm"}
	e.app.retryThumbs()
	if got, _ := e.app.store.getFile(f.ID); got.Thumb != 0 {
		t.Fatalf("not requeued: %d", got.Thumb)
	}
}
