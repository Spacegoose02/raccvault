package syncclient

import (
	"bufio"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// DefaultIgnore is used when the folder has no .syncignore file.
var DefaultIgnore = []string{
	"Thumbs.db", "desktop.ini", ".DS_Store", "._*", ".Spotlight-V100/", ".Trashes/",
	"~$*", ".~lock.*#", "*.tmp", "*.swp", "*.part", "*.crdownload",
	".git/", "node_modules/", "$RECYCLE.BIN/", "System Volume Information/",
}

// Ignore holds .syncignore patterns. Syntax, one per line:
//
//	# comment
//	*.log        matches the name anywhere
//	build/       a trailing slash matches folders only
//	/secret.txt  a leading slash anchors to the synced folder
//	docs/*.pdf   a slash in the middle matches the whole relative path
//	!keep.log    re-includes something an earlier line excluded
type Ignore struct{ rules []rule }

type rule struct {
	pat      string
	dirOnly  bool
	anchored bool
	negate   bool
}

func ParseIgnore(lines []string) *Ignore {
	ig := &Ignore{}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		r := rule{}
		if strings.HasPrefix(l, "!") {
			r.negate, l = true, l[1:]
		}
		if strings.HasSuffix(l, "/") {
			r.dirOnly, l = true, strings.TrimSuffix(l, "/")
		}
		if strings.HasPrefix(l, "/") {
			r.anchored, l = true, strings.TrimPrefix(l, "/")
		} else if strings.Contains(l, "/") {
			r.anchored = true
		}
		r.pat = l
		ig.rules = append(ig.rules, r)
	}
	return ig
}

// LoadIgnore reads <local>/.syncignore, or uses the defaults.
func LoadIgnore(local string) (*Ignore, error) {
	f, err := os.Open(filepath.Join(local, ".syncignore"))
	if errors.Is(err, fs.ErrNotExist) {
		return ParseIgnore(DefaultIgnore), nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	return ParseIgnore(lines), sc.Err()
}

// Match reports whether rel (with /) is ignored. A file inside an ignored
// folder is ignored too.
func (ig *Ignore) Match(rel string, isDir bool) bool {
	parts := strings.Split(rel, "/")
	for i := range parts {
		sub := strings.Join(parts[:i+1], "/")
		dir := isDir || i < len(parts)-1
		if ig.matchOne(sub, dir) {
			return true
		}
	}
	return false
}

func (ig *Ignore) matchOne(rel string, isDir bool) bool {
	ignored := false
	base := path.Base(rel)
	for _, r := range ig.rules {
		if r.dirOnly && !isDir {
			continue
		}
		var ok bool
		if r.anchored {
			ok, _ = path.Match(r.pat, rel)
		} else {
			ok, _ = path.Match(r.pat, base)
		}
		if ok {
			ignored = !r.negate
		}
	}
	return ignored
}
