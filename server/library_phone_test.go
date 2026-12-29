package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func addMedia(t *testing.T, db *sql.DB, path, date string) int64 {
	t.Helper()
	r, err := db.Exec(`INSERT INTO media (path, filename, date_taken) VALUES (?, ?, ?)`, path, filepath.Base(path), date)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := r.LastInsertId()
	return id
}

func TestTimelineOrderAndVersion(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	older := addMedia(t, db, "a.jpg", "2020:01:02 03:04:05")
	junk := addMedia(t, db, "b.mp4", "156347:05:04 12:42:12")
	newer := addMedia(t, db, "c.GIF", "2024:01:02 03:04:05.123")
	none := addMedia(t, db, "d.mov", "")
	db.Exec(`UPDATE media SET favorite = 1 WHERE id = ?`, older)
	db.Exec(`UPDATE media SET duration = 0.2 WHERE id = ?`, junk)
	db.Exec(`UPDATE media SET duration = 95.6 WHERE id = ?`, none)
	future := addMedia(t, db, "e.mp4", "2136:01:01 23:59:59")

	version, items, err := timeline(db)
	if err != nil {
		t.Fatal(err)
	}
	want := []timelineItem{
		{newer, "2024:01:02 03:04:05", kindGIF, 0, 0},
		{older, "2020:01:02 03:04:05", kindPhoto, 0, 1},
		{future, "", kindVideo, 0, 0},
		{junk, "", kindVideo, 1, 0},
		{none, "", kindVideo, 96, 0},
	}
	if len(items) != len(want) {
		t.Fatalf("got %v", items)
	}
	for i := range want {
		if items[i] != want[i] {
			t.Errorf("%d: got %v, want %v", i, items[i], want[i])
		}
	}
	if again, _, _ := timeline(db); again != version {
		t.Error("version changed without a change")
	}
	db.Exec(`UPDATE media SET favorite = 1 WHERE id = ?`, newer)
	marked, _, _ := timeline(db)
	if marked == version {
		t.Error("version did not change with a new favorite")
	}
	db.Exec(`DELETE FROM media WHERE id = ?`, older)
	if after, _, _ := timeline(db); after == marked {
		t.Error("version did not change after a deletion")
	}
}

func TestDelete(t *testing.T) {
	media, bin := t.TempDir(), t.TempDir()
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	thumb := newThumbnailer("", t.TempDir(), "")

	good, stuck, kept := filepath.Join(media, "good.jpg"), filepath.Join(media, "stuck.jpg"), filepath.Join(media, "kept.jpg")
	ids := map[string]int64{}
	for _, p := range []string{good, stuck, kept} {
		os.WriteFile(p, []byte("x"), 0644)
		ids[p] = addMedia(t, db, p, "2024:01:02 03:04:05")
		os.WriteFile(thumb.thumbPath(ids[p]), nil, 0644)
	}
	missing := addMedia(t, db, filepath.Join(media, "missing.jpg"), "")

	importing := false
	cfg := &settingsStore{}
	cfg.data.MediaFolder = media
	mux := http.NewServeMux()
	registerLibraryHandlers(mux, cfg, db, &mediaRemover{db: db, thumbs: []*Thumbnailer{thumb}, trash: func(p string) error {
		if p == stuck {
			return errors.New("in use")
		}
		return os.Rename(p, filepath.Join(bin, filepath.Base(p)))
	}}, newBroker(), func() bool { return importing })

	send := func(ids ...int64) (int, []int64, int) {
		body, _ := json.Marshal(map[string]any{"ids": ids})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/media/delete", strings.NewReader(string(body))))
		var res struct {
			Deleted []int64
			Failed  []any
		}
		json.Unmarshal(w.Body.Bytes(), &res)
		return w.Code, res.Deleted, len(res.Failed)
	}
	exists := func(id int64) bool {
		var n int
		db.QueryRow(`SELECT COUNT(*) FROM media WHERE id = ?`, id).Scan(&n)
		return n == 1
	}

	importing = true
	if code, _, _ := send(ids[good]); code != 503 || !exists(ids[good]) {
		t.Errorf("during an import: %d", code)
	}
	importing = false

	cfg.data.MediaFolder = filepath.Join(media, "unplugged")
	if code, _, _ := send(missing); code != 500 || !exists(missing) {
		t.Errorf("with the drive unplugged: %d", code)
	}
	cfg.data.MediaFolder = media

	code, deleted, failed := send(ids[good], ids[stuck], missing, 9999)
	if code != 200 || len(deleted) != 3 || failed != 1 {
		t.Errorf("got %d, deleted %v, %d failed", code, deleted, failed)
	}
	if exists(ids[good]) || exists(missing) || !exists(ids[stuck]) || !exists(ids[kept]) {
		t.Error("wrong items left in the library")
	}
	if _, err := os.Stat(filepath.Join(bin, "good.jpg")); err != nil {
		t.Error("the file did not go to the bin")
	}
	if thumb.cached(ids[good]) || !thumb.cached(ids[stuck]) || !thumb.cached(ids[kept]) {
		t.Error("wrong thumbnails left")
	}

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/media/"+strconv.FormatInt(ids[kept], 10), nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"filename":"kept.jpg"`) || !strings.Contains(w.Body.String(), `"size":1`) {
		t.Errorf("details: %d %s", w.Code, w.Body)
	}
}
