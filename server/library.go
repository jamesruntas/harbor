package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Kinds of media in the timeline, so the phone can tell them apart without file names.
const (
	kindPhoto = iota
	kindVideo
	kindGIF
)

func mediaKind(filename string) int {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".gif":
		return kindGIF
	case ".jpg", ".jpeg", ".png", ".heic", ".heif", ".webp", ".avif", ".bmp", ".tif", ".tiff":
		return kindPhoto
	}
	return kindVideo
}

// timelineItem is [id, "2024:03:15 14:22:01", kind, seconds, favorite]. Seconds is 0 for
// photos, favorite is 0 or 1. Arrays rather than objects: the whole library goes out in
// one response.
type timelineItem [5]any

// timeline lists every photo and video, newest first, with undated ones at the end.
// The version changes whenever the list does.
func timeline(db *sql.DB) (string, []timelineItem, error) {
	rows, err := db.Query(`SELECT id, filename, COALESCE(date_taken, ''), COALESCE(duration, 0), favorite FROM media WHERE missing = 0 ORDER BY date_taken DESC, id DESC`)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	dated, undated := []timelineItem{}, []timelineItem{}
	hash := fnv.New64a()
	for rows.Next() {
		var id int64
		var filename, date string
		var duration float64
		var favorite int
		if err := rows.Scan(&id, &filename, &date, &duration, &favorite); err != nil {
			return "", nil, err
		}
		kind := mediaKind(filename)
		seconds := 0
		if duration > 0 {
			seconds = max(1, int(math.Round(duration)))
		}
		if plausibleDate(date) {
			date = date[:19]
			dated = append(dated, timelineItem{id, date, kind, seconds, favorite})
		} else {
			date = ""
			undated = append(undated, timelineItem{id, date, kind, seconds, favorite})
		}
		fmt.Fprintln(hash, id, date, kind, seconds, favorite)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	return strconv.FormatUint(hash.Sum64(), 16), append(dated, undated...), nil
}

// hasDate is plausibleDate in SQL, exact to the month.
const hasDate = `(COALESCE(date_taken, '') GLOB '[0-9][0-9][0-9][0-9]:[01][0-9]:[0-3][0-9]*'
	AND SUBSTR(date_taken, 1, 7) >= '1826:01' AND SUBSTR(date_taken, 6, 2) BETWEEN '01' AND '12'
	AND SUBSTR(date_taken, 1, 7) <= STRFTIME('%Y:%m', 'now', '+2 days'))`

// plausibleDate rejects what damaged metadata yields, such as year 2036 or 156347.
func plausibleDate(date string) bool {
	if len(date) < 19 {
		return false
	}
	t, err := time.Parse("2006:01:02 15:04:05", date[:19])
	return err == nil && t.Year() >= 1826 && t.Before(time.Now().AddDate(0, 0, 2))
}

// mediaRemover deletes library items at the user's request.
type mediaRemover struct {
	db     *sql.DB
	thumbs []*Thumbnailer          // cached images to delete along with an item
	light  *lightVideos            // copies to delete along with a video; may be nil
	trash  func(path string) error // moves a file to the Recycle Bin
}

// remove moves the file to the Recycle Bin and takes the item out of the library.
// The item stays if its file could not be moved.
func (m *mediaRemover) remove(id int64) error {
	var path string
	err := m.db.QueryRow(`SELECT path FROM media WHERE id = ?`, id).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // deleted already
	}
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		if err := m.trash(path); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM media WHERE id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM album_media WHERE media_id = ?`, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, t := range m.thumbs {
		os.Remove(t.thumbPath(id))
	}
	if m.light != nil {
		m.light.remove(id)
	}
	log.Printf("deleted: %s", path)
	return nil
}

// registerLibraryHandlers adds the requests behind the phone's photo screen. importing
// reports whether a Takeout import is under way: it has already compared its photos
// with the library, so the library must not change underneath it.
func registerLibraryHandlers(mux *http.ServeMux, cfg *settingsStore, db *sql.DB, m *mediaRemover, broker *Broker, importing func() bool) {
	// GET /api/timeline?have=<version> — the whole library in one compact list.
	mux.HandleFunc("GET /api/timeline", func(w http.ResponseWriter, r *http.Request) {
		version, items, err := timeline(db)
		if err != nil {
			log.Printf("timeline: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Query().Get("have") == version {
			json.NewEncoder(w).Encode(map[string]any{"version": version, "unchanged": true})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"version": version, "items": items})
	})

	// GET /api/media/{id} — what saving to the phone and the viewer need to know.
	mux.HandleFunc("GET /api/media/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		var item struct {
			MediaItem
			Taken int64 `json:"taken"` // the file's time, which is the capture time
			Size  int64 `json:"size"`
		}
		var path string
		err = db.QueryRow(`SELECT id, path, filename, COALESCE(date_taken, ''), COALESCE(latitude, 0), COALESCE(longitude, 0),
			COALESCE(make, ''), COALESCE(model, '') FROM media WHERE id = ?`, id).Scan(&item.ID, &path, &item.Filename,
			&item.DateTaken, &item.Latitude, &item.Longitude, &item.Make, &item.Model)
		if err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		info, err := os.Stat(path)
		if err != nil {
			http.Error(w, "The file is missing on the PC", http.StatusNotFound)
			return
		}
		item.Taken, item.Size = info.ModTime().UnixMilli(), info.Size()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(item)
	})

	// POST /api/media/delete — move photos and videos to the PC's Recycle Bin.
	mux.HandleFunc("POST /api/media/delete", func(w http.ResponseWriter, r *http.Request) {
		if importing() {
			http.Error(w, "Harbor is importing from Google Takeout", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			IDs []int64 `json:"ids"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		// If the drive is unplugged, its files are not gone.
		if !isFolder(cfg.get().MediaFolder) {
			http.Error(w, noMediaFolder, http.StatusInternalServerError)
			return
		}
		type failure struct {
			ID    int64  `json:"id"`
			Error string `json:"error"`
		}
		deleted, failed := []int64{}, []failure{}
		for _, id := range req.IDs {
			if err := m.remove(id); err != nil {
				log.Printf("delete: cannot delete item %d: %v", id, err)
				failed = append(failed, failure{id, err.Error()})
				continue
			}
			deleted = append(deleted, id)
		}
		if len(deleted) > 0 {
			broker.publish("deleted")
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"deleted": deleted, "failed": failed})
	})
}
