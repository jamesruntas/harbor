package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
)

func TestRemoveEmptyFilesKeepsRealAndMissingFiles(t *testing.T) {
	dir := t.TempDir()
	db := initDB(filepath.Join(dir, "test.db"))
	defer db.Close()

	empty, full, missing := filepath.Join(dir, "empty.heic"), filepath.Join(dir, "full.heic"), filepath.Join(dir, "missing.heic")
	os.WriteFile(empty, nil, 0644)
	os.WriteFile(full, []byte("x"), 0644)
	for _, p := range []string{empty, full, missing} {
		if _, err := db.Exec(`INSERT INTO media (path, filename) VALUES (?, ?)`, p, filepath.Base(p)); err != nil {
			t.Fatal(err)
		}
	}

	removeEmptyFiles(db)

	for path, want := range map[string]int{empty: 0, full: 1, missing: 1} {
		var got int
		db.QueryRow(`SELECT COUNT(*) FROM media WHERE path = ?`, path).Scan(&got)
		if got != want {
			t.Errorf("%s: got %d rows, want %d", filepath.Base(path), got, want)
		}
	}
	if _, err := os.Stat(empty); err != nil {
		t.Errorf("empty file must stay on disk: %v", err)
	}
}

func TestWatchTreeCoversSubfoldersButNotHiddenOnes(t *testing.T) {
	dir := t.TempDir()
	month, hidden := filepath.Join(dir, "2026-03"), filepath.Join(dir, ".stversions")
	os.Mkdir(month, 0755)
	os.Mkdir(hidden, 0755)
	photo := filepath.Join(month, "a.jpg")
	os.WriteFile(photo, []byte("x"), 0644)
	os.WriteFile(filepath.Join(hidden, "deleted.jpg"), []byte("x"), 0644)

	fw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()

	var found []string
	watchTree(fw, dir, func(p string) { found = append(found, p) })

	if len(found) != 1 || found[0] != photo {
		t.Errorf("found %v, want only %s", found, photo)
	}
	watched := map[string]bool{}
	for _, p := range fw.WatchList() {
		watched[p] = true
	}
	if !watched[dir] || !watched[month] || watched[hidden] {
		t.Errorf("watching %v", fw.WatchList())
	}
}

func TestAuthRequiresHeaderFromOtherDevices(t *testing.T) {
	h := AuthMiddleware("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for _, c := range []struct {
		name, addr, url, header string
		want                    int
	}{
		{"phone with header", "192.168.1.5:1", "/", "Bearer secret", 200},
		{"phone with token in URL", "192.168.1.5:1", "/?token=secret", "", 401},
		{"phone without token", "192.168.1.5:1", "/", "", 401},
		{"desktop app", "127.0.0.1:1", "/", "", 200},
	} {
		r := httptest.NewRequest("GET", c.url, nil)
		r.RemoteAddr = c.addr
		if c.header != "" {
			r.Header.Set("Authorization", c.header)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, w.Code, c.want)
		}
	}
}
