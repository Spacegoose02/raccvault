package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Offsite backups to S3-compatible storage. The layout mirrors a backup
// folder, so the same restore code works on a downloaded copy:
//
//	<prefix>blobs/ab/<sha256>
//	<prefix>snapshots/<name>/raccvault.db
//	<prefix>snapshots/<name>/manifest.json   (written last)

func (a *App) backupToS3(ctx context.Context, cfg S3Settings, progress func(done, total int)) (*BackupResult, error) {
	c := newS3(cfg)
	defer a.holdBlobs()()
	// The database copy is taken first and sent last: it must match the files
	// sent before it, however long that takes.
	tmp := filepath.Join(a.cfg.DataDir, "tmp", "s3-"+randomToken(6)+".db")
	defer os.Remove(tmp)
	m, err := a.snapshot(tmp)
	if err != nil {
		return nil, err
	}
	have := map[string]int64{}
	objs, err := c.list(ctx, "blobs/")
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		have[filepath.Base(o.Key)] = o.Size
	}
	name := time.Now().UTC().Format("2006-01-02T150405.000Z")
	res := &BackupResult{Snapshot: name, Problems: []string{}, Target: "s3"}
	for i, b := range m.Blobs {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		progress(i, len(m.Blobs))
		if size, ok := have[b.SHA]; ok && size == b.Size {
			res.Reused++
			continue
		}
		// Check the original before sending it, so a damaged file is
		// reported instead of being copied offsite.
		src := a.blobPath(b.SHA)
		if sum, _, err := hashPath(src); err != nil || sum != b.SHA {
			res.Problems = append(res.Problems, "damaged or missing, not backed up: "+a.store.blobOwners(b.SHA))
			continue
		}
		if err := c.putFile(ctx, "blobs/"+b.SHA[:2]+"/"+b.SHA, src); err != nil {
			return res, err
		}
		res.Copied++
		res.CopiedSize += b.Size
	}
	if err := c.putFile(ctx, "snapshots/"+name+"/raccvault.db", tmp); err != nil {
		return res, err
	}
	mb, _ := json.MarshalIndent(m, "", " ")
	if err := c.putBytes(ctx, "snapshots/"+name+"/manifest.json", mb); err != nil {
		return res, err
	}
	res.Pruned, err = pruneS3(ctx, c, cfg.Keep)
	if err != nil {
		res.Problems = append(res.Problems, "cleaning up old backups: "+err.Error())
	}
	res.Snapshots, _ = listS3Snapshots(ctx, c)
	return res, nil
}

// listS3Snapshots returns complete snapshots (with a manifest), oldest first.
func listS3Snapshots(ctx context.Context, c *s3Client) ([]string, error) {
	objs, err := c.list(ctx, "snapshots/")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, o := range objs {
		if strings.HasSuffix(o.Key, "/manifest.json") {
			out = append(out, strings.TrimSuffix(strings.TrimPrefix(o.Key, "snapshots/"), "/manifest.json"))
		}
	}
	sort.Strings(out)
	return out, nil
}

func s3Manifest(ctx context.Context, c *s3Client, snap string) (*Manifest, error) {
	body, err := c.get(ctx, "snapshots/"+snap+"/manifest.json")
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var m Manifest
	if err := json.NewDecoder(io.LimitReader(body, 256<<20)).Decode(&m); err != nil {
		return nil, err
	}
	if m.App != "raccvault" {
		return nil, errors.New("not a RaccVault backup")
	}
	return &m, nil
}

// pruneS3 keeps the newest keep snapshots, removes leftovers of
// interrupted runs, and deletes blobs no kept snapshot needs.
func pruneS3(ctx context.Context, c *s3Client, keep int) (int, error) {
	snaps, err := listS3Snapshots(ctx, c)
	if err != nil {
		return 0, err
	}
	kept := map[string]bool{}
	for i, s := range snaps {
		if i >= len(snaps)-keep {
			kept[s] = true
		}
	}
	objs, err := c.list(ctx, "snapshots/")
	if err != nil {
		return 0, err
	}
	pruned := map[string]bool{}
	cutoff := time.Now().Add(-24 * time.Hour).UTC().Format("2006-01-02T150405")
	for _, o := range objs {
		snap := strings.SplitN(strings.TrimPrefix(o.Key, "snapshots/"), "/", 2)[0]
		if kept[snap] {
			continue
		}
		complete := sort.SearchStrings(snaps, snap) < len(snaps) && snaps[sort.SearchStrings(snaps, snap)] == snap
		if !complete && snap > cutoff {
			continue // may still be uploading
		}
		if err := c.del(ctx, o.Key); err != nil {
			return len(pruned), err
		}
		if complete {
			pruned[snap] = true
		}
	}
	needed := map[string]bool{}
	for s := range kept {
		m, err := s3Manifest(ctx, c, s)
		if err != nil {
			return len(pruned), nil // unsure what's needed: delete no blobs
		}
		for _, b := range m.Blobs {
			needed[b.SHA] = true
		}
	}
	if len(kept) == 0 {
		return len(pruned), nil
	}
	blobs, err := c.list(ctx, "blobs/")
	if err != nil {
		return len(pruned), err
	}
	for _, o := range blobs {
		if !needed[filepath.Base(o.Key)] {
			if err := c.del(ctx, o.Key); err != nil {
				return len(pruned), err
			}
		}
	}
	return len(pruned), nil
}

// downloadS3Backup copies one snapshot (newest by default) and the blobs it
// needs into a local folder laid out like a backup folder.
func downloadS3Backup(ctx context.Context, cfg S3Settings, snapshot, dst string, out io.Writer) (string, error) {
	c := newS3(cfg)
	if snapshot == "" {
		snaps, err := listS3Snapshots(ctx, c)
		if err != nil {
			return "", err
		}
		if len(snaps) == 0 {
			return "", errors.New("no complete backups in the bucket")
		}
		snapshot = snaps[len(snaps)-1]
	}
	m, err := s3Manifest(ctx, c, snapshot)
	if err != nil {
		return "", fmt.Errorf("snapshot %s: %w", snapshot, err)
	}
	fetch := func(key, path string) error {
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			return err
		}
		body, err := c.get(ctx, key)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		defer body.Close()
		f, err := os.Create(path)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, body); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	snapDir := filepath.Join(dst, "snapshots", snapshot)
	if err := fetch("snapshots/"+snapshot+"/raccvault.db", filepath.Join(snapDir, "raccvault.db")); err != nil {
		return "", err
	}
	if err := fetch("snapshots/"+snapshot+"/manifest.json", filepath.Join(snapDir, "manifest.json")); err != nil {
		return "", err
	}
	fmt.Fprintf(out, "Downloading %d stored files (%s) from S3…\n", len(m.Blobs), humanSize(m.Bytes))
	for i, b := range m.Blobs {
		if err := fetch("blobs/"+b.SHA[:2]+"/"+b.SHA, filepath.Join(dst, "blobs", b.SHA[:2], b.SHA)); err != nil {
			if isNotFound(err) {
				continue // reported as missing by the verify step
			}
			return "", err
		}
		if (i+1)%200 == 0 {
			fmt.Fprintf(out, "  %d of %d\n", i+1, len(m.Blobs))
		}
	}
	return snapshot, nil
}

// s3FromEnv reads S3 settings for the restore command.
func s3FromEnv() (S3Settings, error) {
	s := S3Settings{Enabled: true, Endpoint: os.Getenv("S3_ENDPOINT"), Region: os.Getenv("S3_REGION"), Bucket: os.Getenv("S3_BUCKET"),
		Prefix: os.Getenv("S3_PREFIX"), AccessKey: os.Getenv("S3_ACCESS_KEY"), SecretKey: os.Getenv("S3_SECRET_KEY"),
		PathStyle: os.Getenv("S3_PATH_STYLE") == "1" || os.Getenv("S3_PATH_STYLE") == "true"}
	if s.SecretKey == "" {
		return s, errors.New("set S3_ENDPOINT, S3_BUCKET, S3_ACCESS_KEY and S3_SECRET_KEY (and S3_REGION, S3_PREFIX, S3_PATH_STYLE=1 if needed)")
	}
	return s, s.validate()
}
