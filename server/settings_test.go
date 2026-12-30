package main

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	registerHandlers(mux, "", store, nil, nil, nil, nil, newMovieLibrary(nil, "", t.TempDir(), newBroker()), newLightVideos("", t.TempDir(), nil), newBroker(), &job{status: "idle"}, newBackupJob(t.TempDir(), nil), nil, nil)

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
	registerHandlers(mux, "", store, nil, nil, nil, nil, newMovieLibrary(nil, "", t.TempDir(), newBroker()), newLightVideos("", t.TempDir(), nil), newBroker(), &job{status: "idle"}, newBackupJob(t.TempDir(), nil), nil, nil)

	folder := t.TempDir()
	body := fmt.Sprintf(`{"media_folder":%q,"api_token":"","iphone_app_dir":"D:\\other"}`, `"`+folder+`\" `)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/settings", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}

	want := Settings{MediaFolder: folder, BackupDest: `E:\Backup`, APIToken: "secret", IPhoneAppDir: `D:\app`}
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

	// The server ends here, so that it can't replace the file.
	damaged := []byte("{\n\"media_folder\": \"D:\\\\Photos\"\n\"api_token\": \"secret\"}")
	if _, err := parseSettings(damaged, Settings{}); err == nil || !strings.Contains(err.Error(), "line 3") {
		t.Errorf("a missing comma: %v", err)
	}
}

func TestPathsWithSingleBackslashes(t *testing.T) {
	want := Settings{MediaFolder: `D:\Movies & TV`, ToolsDir: `C:\tools\new\`, MoviesFolder: `\\nas\films`, BackupDest: `E:\b`, APIToken: "a\"b"}
	for _, text := range []string{
		`{"media_folder":"D:\Movies \u0026 TV","tools_dir":"C:\tools\new\","movies_folder":"\\nas\films","backup_dest":"E:\b","api_token":"a\"b"}`,
		`{"media_folder":"D:\\Movies & TV","tools_dir":"C:\tools\new\",` + "\n" + `"movies_folder":"\\\\nas\\films","backup_dest":"E:\\b","api_token":"a\"b"}`,
		`{"media_folder":"D:\\Movies & TV","tools_dir":"C:\\tools\\new\\","movies_folder":"\\\\nas\\films","backup_dest":"E:\\b","api_token":"a\"b"}`,
	} {
		if got, err := parseSettings([]byte(text), Settings{}); err != nil || got != want {
			t.Errorf("%s\ngot %+v %v", text, got, err)
		}
	}
}

func TestFoldersAreCheckedWhenTheyChange(t *testing.T) {
	photos := t.TempDir()
	unplugged := Settings{MediaFolder: `Q:\Photos`, BackupDest: `Q:\Backup`}
	for _, c := range []struct {
		current, next Settings
		want          string // part of the error; empty if fine
		media         string
	}{
		{unplugged, unplugged, "", `Q:\Photos`}, // changing something else must work
		{unplugged, Settings{MediaFolder: photos}, "", photos},
		{Settings{MediaFolder: photos}, Settings{MediaFolder: strings.ToUpper(photos) + `\`}, "", photos},
		{unplugged, Settings{MediaFolder: filepath.Join(photos, "nothing")}, "does not exist", ""},
		{unplugged, Settings{MediaFolder: "Photos"}, "whole path", ""},
		{unplugged, Settings{MediaFolder: " "}, "Choose a folder", ""},
		{unplugged, Settings{MediaFolder: photos, MoviesFolder: `Q:\Movies`}, "does not exist", ""},
		{Settings{MediaFolder: photos}, Settings{MediaFolder: photos, BackupDest: "Q:"}, "drive", ""},
		{Settings{MediaFolder: photos}, Settings{MediaFolder: photos, ToolsDir: photos}, "exiftool.exe", ""},
	} {
		err := checkFolders(c.current, &c.next)
		if c.want == "" && (err != nil || c.next.MediaFolder != c.media) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: %v, want %q", c.next, err, c.want)
		}
	}
}
