//go:build linux

package pipelines

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// tokenStore keeps ScreenCast restore tokens, one file per display key, in
// $XDG_STATE_HOME/distance (default ~/.local/state/distance). A token lets the
// portal skip its consent dialog next time. Files are 0600 in a 0700 dir and
// are replaced atomically (write temp, fsync, rename), so a crash never leaves
// a half-written token and concurrent sessions for different displays never
// touch each other's file.
type tokenStore struct{ dir string }

func defaultTokenStore() tokenStore {
	if d := os.Getenv("XDG_STATE_HOME"); d != "" && filepath.IsAbs(d) {
		return tokenStore{filepath.Join(d, "distance")}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return tokenStore{}
	}
	return tokenStore{filepath.Join(home, ".local", "state", "distance")}
}

func (s tokenStore) path(key string) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '_'
	}, key)
	return filepath.Join(s.dir, "portal-screencast-"+clean+".token")
}

// load returns the token for key, or "" when there is none (or it is junk).
func (s tokenStore) load(key string) string {
	if s.dir == "" {
		return ""
	}
	b, err := os.ReadFile(s.path(key))
	if err != nil {
		return ""
	}
	tok := strings.TrimSpace(string(b))
	if !validToken(tok) {
		return ""
	}
	return tok
}

func validToken(t string) bool {
	if t == "" || len(t) > 4096 {
		return false
	}
	return !strings.ContainsAny(t, "\x00\r\n")
}

func (s tokenStore) save(key, token string) error {
	if s.dir == "" {
		return fmt.Errorf("no state directory (HOME unset)")
	}
	if !validToken(token) {
		return fmt.Errorf("refusing to store an invalid restore token")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, ".portal-token-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.WriteString(token + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path(key)); err != nil {
		return err
	}
	ok = true
	return nil
}

func (s tokenStore) drop(key string) {
	if s.dir != "" {
		os.Remove(s.path(key))
	}
}
