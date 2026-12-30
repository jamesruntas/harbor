package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
}

// settingsStore wraps Settings with a mutex for concurrent API access.
type settingsStore struct {
	mu   sync.RWMutex
	data Settings
	path string
}

func newSettingsStore() *settingsStore {
	return openSettings(filepath.Join(appDataDir(), "settings.json"))
}

func openSettings(p string) *settingsStore {
	var defaults Settings
	if home, err := os.UserHomeDir(); err == nil {
		defaults.MediaFolder = filepath.Join(home, "Pictures", "Harbor")
	}

	raw, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			// Starting with defaults would replace the user's folders and token.
			failStart("%s can't be read: %v", p, err)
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

	s, err := parseSettings(raw, defaults)
	if err != nil {
		failStart("There is a mistake in %s: %v. Correct it and start Harbor again. Nothing in the file was changed.", p, err)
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

// parseSettings reads settings.json. Paths typed by hand often have single backslashes,
// which JSON reads as something else or not at all; those are understood too.
func parseSettings(raw []byte, defaults Settings) (Settings, error) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")) // added by some Windows editors
	s := defaults
	err := json.Unmarshal(raw, &s)
	if err == nil && !s.garbled() {
		return s, nil
	}
	repaired := defaults
	if json.Unmarshal(doubleBackslashes(raw), &repaired) == nil && !repaired.garbled() {
		log.Print("settings: read paths with single backslashes")
		return repaired, nil
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		line := 1 + bytes.Count(raw[:min(int(syntax.Offset), len(raw))], []byte("\n"))
		return s, fmt.Errorf("line %d, %v", line, err)
	}
	if err == nil {
		err = errors.New("a path has a single backslash where there should be two")
	}
	return s, err
}

// garbled reports whether a path has control characters: "C:\tools" with one backslash
// is read as C:, a tab, and ools.
func (s Settings) garbled() bool {
	return strings.ContainsFunc(s.MediaFolder+s.MoviesFolder+s.BackupDest+s.ToolsDir+s.IPhoneAppDir, func(r rune) bool { return r < ' ' })
}

var (
	jsonUnicode = regexp.MustCompile(`^\\u[0-9a-fA-F]{4}`)
	jsonEnd     = regexp.MustCompile(`^\\"\s*[,}\r\n]`)
)

// doubleBackslashes doubles the backslashes that stand alone in JSON text.
func doubleBackslashes(raw []byte) []byte {
	var out []byte
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' || jsonUnicode.Match(raw[i:]) {
			out = append(out, raw[i])
			continue
		}
		if i+1 < len(raw) && raw[i+1] == '\\' {
			out = append(out, '\\', '\\')
			if i > 0 && raw[i-1] == '"' && i+2 < len(raw) && raw[i+2] != '\\' {
				out = append(out, '\\', '\\') // a network path: \\server\share
			}
			i++
			continue
		}
		if i+1 < len(raw) && raw[i+1] == '"' && !jsonEnd.Match(raw[i:]) {
			out = append(out, '\\')
			continue
		}
		out = append(out, '\\', '\\')
	}
	return out
}

// cleanFolder turns what the user typed into a plain path. "Copy as path" in Windows
// adds quotes.
func cleanFolder(path string) string {
	path = strings.Trim(path, " \t\r\n\"")
	if path == "" {
		return ""
	}
	if len(path) == 2 && path[1] == ':' {
		path += `\`
	}
	return filepath.Clean(path)
}

// checkFolders tidies the folders in next and explains what is wrong with a changed one.
// The others stay as they are, because their drive may just be unplugged.
func checkFolders(current Settings, next *Settings) error {
	for _, f := range []struct {
		old   string
		path  *string
		check func(path string) error
	}{
		{current.MediaFolder, &next.MediaFolder, func(p string) error {
			if p == "" {
				return errors.New("Choose a folder for your photos.")
			}
			return folderExists(p)
		}},
		{current.MoviesFolder, &next.MoviesFolder, folderExists},
		{current.BackupDest, &next.BackupDest, func(p string) error {
			// The backup makes the folder itself, but not the drive.
			if root := filepath.VolumeName(p) + `\`; p != "" && !isFolder(root) {
				return fmt.Errorf("The drive for the backup is not there: %s", root)
			}
			return nil
		}},
		{current.ToolsDir, &next.ToolsDir, func(p string) error {
			for _, name := range []string{"exiftool.exe", "ffmpeg.exe"} {
				if p != "" && !isFile(filepath.Join(p, name)) {
					return fmt.Errorf("There is no %s in %s", name, p)
				}
			}
			return nil
		}},
	} {
		if *f.path == f.old && f.old != "" {
			continue
		}
		clean := cleanFolder(*f.path)
		if f.old != "" && strings.EqualFold(clean, cleanFolder(f.old)) {
			*f.path = f.old // the library knows its photos by this spelling
			continue
		}
		if clean != "" && !filepath.IsAbs(clean) {
			return fmt.Errorf(`Enter the whole path, such as D:\Photos, instead of %s`, clean)
		}
		if err := f.check(clean); err != nil {
			return err
		}
		*f.path = clean
	}
	return nil
}

func folderExists(path string) error {
	if path != "" && !isFolder(path) {
		return fmt.Errorf("This folder does not exist: %s", path)
	}
	return nil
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
