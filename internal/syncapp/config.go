package syncapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Folder is one local folder and the server folder it's synced with.
type Folder struct {
	Local    string `json:"local"`
	Remote   string `json:"remote"` // "" is everything
	RemoteID string `json:"remote_id"`
}

// RemoteLabel names the server side for people.
func (f Folder) RemoteLabel() string {
	if f.Remote == "" {
		return Everything
	}
	return f.Remote
}

// Everything is how the whole account is shown in lists of folders.
const Everything = "Everything in RaccVault"

// Config is what the app remembers between runs.
type Config struct {
	Server   string   `json:"server"`
	Username string   `json:"username"`
	Token    string   `json:"-"`
	Sealed   []byte   `json:"token"` // Token, encrypted for this Windows user
	Folders  []Folder `json:"folders"`
	Paused   bool     `json:"paused"`
}

// Store reads and writes the config. Seal and Unseal protect the token.
type Store struct {
	Path         string
	Seal, Unseal func([]byte) ([]byte, error)
}

// Load returns an empty config if there's none yet. A token that can't be
// decrypted (settings copied from another computer) means signing in again.
func (s Store) Load() (Config, error) {
	var c Config
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s is damaged: %w", s.Path, err)
	}
	if len(c.Sealed) > 0 {
		if t, err := s.Unseal(c.Sealed); err == nil {
			c.Token = string(t)
		}
	}
	return c, nil
}

func (s Store) Save(c Config) error {
	c.Sealed = nil
	if c.Token != "" {
		b, err := s.Seal([]byte(c.Token))
		if err != nil {
			return err
		}
		c.Sealed = b
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

// CheckLocal says why dir can't be synced, given the folders that already are.
func CheckLocal(dir string, have []Folder) error {
	if !filepath.IsAbs(dir) {
		return errors.New("choose a folder on this PC")
	}
	if fi, err := os.Stat(dir); err == nil && !fi.IsDir() {
		return fmt.Errorf("%s is a file, not a folder", dir)
	}
	for _, f := range have {
		if within(dir, f.Local) || within(f.Local, dir) {
			return fmt.Errorf("%s overlaps with %s, which is already synced", dir, f.Local)
		}
	}
	// Folders full of files that are always in use, or that Windows needs.
	home, _ := os.UserHomeDir()
	for _, sys := range []string{home, os.Getenv("SystemRoot"), os.Getenv("ProgramFiles"), os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA")} {
		if sys != "" && within(sys, dir) {
			return fmt.Errorf("%s holds Windows' own files. Choose a folder inside it, like Documents", dir)
		}
	}
	for _, sys := range []string{os.Getenv("SystemRoot"), os.Getenv("ProgramFiles")} {
		if sys != "" && within(dir, sys) {
			return fmt.Errorf("%s belongs to Windows. Choose one of your own folders", dir)
		}
	}
	return nil
}

// within reports whether p is dir or inside it.
func within(p, dir string) bool {
	if runtime.GOOS == "windows" {
		p, dir = strings.ToLower(p), strings.ToLower(dir)
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// CleanRemote tidies a server folder path as typed. Everything becomes "".
func CleanRemote(p string) string {
	if strings.EqualFold(strings.TrimSpace(p), Everything) {
		return ""
	}
	var parts []string
	for _, s := range strings.Split(strings.ReplaceAll(p, `\`, "/"), "/") {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, "/")
}

// SuggestRemote is where a local folder goes unless told otherwise: under the
// computer's name, so two PCs' Documents folders don't mix.
func SuggestRemote(host, local string) string {
	base := filepath.Base(filepath.Clean(local))
	if vol := filepath.VolumeName(local); base == string(filepath.Separator) || base == "." {
		base = "Drive " + strings.TrimSuffix(vol, ":")
	}
	return host + "/" + base
}

// SuggestLocal is where a server folder goes on this PC.
func SuggestLocal(home, remote string) string {
	p := filepath.Join(home, "RaccVault")
	if remote == "" {
		return p
	}
	return filepath.Join(p, remote[strings.LastIndex(remote, "/")+1:])
}
