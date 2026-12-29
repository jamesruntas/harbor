package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsRefuseABackupInsideThePhotos(t *testing.T) {
	photos := t.TempDir()
	store := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), data: Settings{MediaFolder: photos, BackupDest: `E:\Backup`}}
	mux := http.NewServeMux()
	registerHandlers(mux, "", store, nil, nil, nil, nil, newMovieLibrary(nil, "", t.TempDir(), newBroker()), newLightVideos("", t.TempDir(), nil), newBroker(), &job{status: "idle"}, newBackupJob(t.TempDir(), nil))

	body, _ := json.Marshal(map[string]string{"backup_dest": filepath.Join(photos, "Backup")})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/settings", bytes.NewReader(body)))
	if w.Code != 400 || store.get().BackupDest != `E:\Backup` {
		t.Errorf("got %d %s, destination is now %s", w.Code, w.Body, store.get().BackupDest)
	}
}

func TestSavingSettingsKeepsWhatWasNotSent(t *testing.T) {
	store := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), data: Settings{
		MediaFolder: `D:\Photos`, BackupDest: `E:\Backup`, APIToken: "secret", IPhoneAppDir: `D:\app`,
	}}
	mux := http.NewServeMux()
	registerHandlers(mux, "", store, nil, nil, nil, nil, newMovieLibrary(nil, "", t.TempDir(), newBroker()), newLightVideos("", t.TempDir(), nil), newBroker(), &job{status: "idle"}, newBackupJob(t.TempDir(), nil))

	body := `{"media_folder":"D:\\New","api_token":"","iphone_app_dir":"D:\\other"}`
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/settings", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}

	want := Settings{MediaFolder: `D:\New`, BackupDest: `E:\Backup`, APIToken: "secret", IPhoneAppDir: `D:\app`}
	if got := store.get(); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestSettingsFileIsNeverLost(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	path := filepath.Join(appDataDir(), "settings.json")

	os.WriteFile(path, []byte("\xef\xbb\xbf"+`{"media_folder":"D:\\Photos","api_token":"secret"}`), 0644)
	if s := newSettingsStore().get(); s.MediaFolder != `D:\Photos` || s.APIToken != "secret" {
		t.Errorf("a file saved by a Windows editor was not read: %+v", s)
	}

	os.WriteFile(path, []byte(`{"media_folder":"D:\\Pho`), 0644)
	newSettingsStore()
	kept, _ := os.ReadFile(filepath.Join(appDataDir(), "settings.damaged.json"))
	if string(kept) != `{"media_folder":"D:\\Pho` {
		t.Errorf("the damaged file was not kept: %q", kept)
	}
}
