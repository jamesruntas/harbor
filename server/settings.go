package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
)

// Settings holds user-configurable server options persisted to settings.json.
type Settings struct {
	MediaFolder  string `json:"media_folder"`
	MoviesFolder string `json:"movies_folder"`
	BackupDest   string `json:"backup_dest"`
	ToolsDir     string `json:"tools_dir"`
	APIToken     string `json:"api_token"`

	// Only changed by editing settings.json, never through the API.
	IPhoneAppDir string `json:"iphone_app_dir,omitempty"` // the harborapp folder; Harbor then runs Expo
	NoTailscale  bool   `json:"no_tailscale,omitempty"`   // home network only
}

// settingsStore wraps Settings with a mutex for concurrent API access.
type settingsStore struct {
	mu   sync.RWMutex
	data Settings
	path string
}

func newSettingsStore() *settingsStore {
	p := appDataDir() + string(os.PathSeparator) + "settings.json"

	var defaults Settings
	if home, err := os.UserHomeDir(); err == nil {
		defaults.MediaFolder = filepath.Join(home, "Pictures", "Harbor")
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			// Starting with defaults would replace the user's folders and token.
			log.Fatalf("settings: cannot read %s: %v", p, err)
		}
		// First run — generate a token and persist defaults immediately.
		b := make([]byte, 16)
		if _, err2 := rand.Read(b); err2 == nil {
			defaults.APIToken = hex.EncodeToString(b)
		}
		store := &settingsStore{data: defaults, path: p}
		store.set(defaults)
		log.Printf("settings: created %s with new API token", p)
		return store
	}

	s := defaults
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")) // added by some Windows editors
	if err := json.Unmarshal(raw, &s); err != nil {
		log.Printf("settings: parse error: %v — using defaults, the old file is kept as settings.damaged.json", err)
		os.WriteFile(filepath.Join(filepath.Dir(p), "settings.damaged.json"), raw, 0644)
		s = defaults
	}
	log.Printf("settings: loaded from %s", p)

	store := &settingsStore{data: s, path: p}
	if s.APIToken == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err == nil {
			store.data.APIToken = hex.EncodeToString(b)
			store.set(store.data) //nolint — best effort; log if it fails
			log.Printf("settings: generated new API token")
		}
	}
	return store
}

func (ss *settingsStore) get() Settings {
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	return ss.data
}

func (ss *settingsStore) set(s Settings) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// Replaced in one step, so a crash cannot leave half a file.
	tmp := ss.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, ss.path); err != nil {
		return err
	}
	ss.mu.Lock()
	ss.data = s
	ss.mu.Unlock()
	log.Printf("settings: saved to %s", ss.path)
	return nil
}
