package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (a *App) cleanupLoop(ctx context.Context) {
	a.cleanup()
	t := time.NewTicker(a.cfg.CleanupInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.cleanup()
		}
	}
}

func (a *App) cleanup() {
	expired, err := a.store.expiredFileIDs()
	if err != nil {
		log.Printf("cleanup: %v", err)
		return
	}
	for _, id := range expired {
		a.purgeFile(id)
	}
	var trashFolders, trashFiles []string
	s := a.settings()
	if s.AuditDays > 0 {
		a.store.purgeAudit(time.Now().AddDate(0, 0, -s.AuditDays).Unix())
	}
	if s.TrashDays > 0 {
		before := time.Now().AddDate(0, 0, -s.TrashDays).Unix()
		if trashFolders, trashFiles, err = a.store.expiredTrash(before); err != nil {
			log.Printf("cleanup trash: %v", err)
		}
		for _, id := range trashFolders {
			a.purgeFolder(id)
		}
		for _, id := range trashFiles {
			a.purgeFile(id)
		}
	}
	// Chunked uploads untouched for 7 days are abandoned.
	stale, err := a.store.staleUploads(time.Now().AddDate(0, 0, -7).Unix())
	if err != nil {
		log.Printf("cleanup uploads: %v", err)
	}
	for _, id := range stale {
		a.cancelUpload(id)
	}
	sessions, shares, err := a.store.purgeExpired()
	if err != nil {
		log.Printf("cleanup purge: %v", err)
	}
	// Remove stream temp files abandoned by crashes or dropped connections.
	tmpDir := filepath.Join(a.cfg.DataDir, "tmp")
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), "stream-") && !strings.HasPrefix(e.Name(), "dav-") {
				continue
			}
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > 24*time.Hour {
				os.Remove(filepath.Join(tmpDir, e.Name()))
			}
		}
	}
	if n := len(expired) + len(trashFolders) + len(trashFiles) + len(stale); n > 0 || sessions > 0 || shares > 0 {
		log.Printf("cleanup: %d expired files, %d trashed folders, %d trashed files, %d stale uploads, %d sessions, %d old shares",
			len(expired), len(trashFolders), len(trashFiles), len(stale), sessions, shares)
	}
}
