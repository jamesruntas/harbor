package main

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	exiftool "github.com/barasher/go-exiftool"
)

var supportedExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true, ".heic": true, ".heif": true,
	".gif": true, ".webp": true, ".avif": true, ".bmp": true, ".tif": true, ".tiff": true,
	".mp4": true, ".mov": true, ".m4v": true, ".3gp": true, ".webm": true, ".mkv": true,
	".avi": true, ".mpg": true, ".mpeg": true, ".mts": true, ".wmv": true,
}

// newExiftool starts ExifTool with signed decimal coordinates (-74.006 rather than
// 74 deg 0' 21.60" W), the form the database stores.
func newExiftool(path string) (*exiftool.Exiftool, error) {
	return exiftool.NewExiftool(exiftool.SetExiftoolBinaryPath(path), exiftool.CoordFormant("%+.6f"))
}

// fieldReader returns a function that reads a metadata field as text.
func fieldReader(fields map[string]interface{}) func(string) string {
	return func(key string) string {
		if v, ok := fields[key]; ok {
			return fmt.Sprintf("%v", v)
		}
		return ""
	}
}

// fieldNumber reads a metadata field that ExifTool may return as text.
func fieldNumber(fields map[string]interface{}, key string) float64 {
	switch v := fields[key].(type) {
	case float64:
		return v
	case string:
		n, _ := strconv.ParseFloat(v, 64)
		return n
	}
	return 0
}

// isHiddenDir reports whether a folder is bookkeeping rather than media, such as
// Syncthing's .stversions (which holds deleted photos).
func isHiddenDir(name string) bool {
	return strings.HasPrefix(name, ".")
}

// removeEmptyFiles drops library entries whose file is 0 bytes. The files are left
// alone; if one is filled in later, the watcher or the next index run adds it again.
func removeEmptyFiles(db *sql.DB) {
	rows, err := db.Query(`SELECT id, path FROM media`)
	if err != nil {
		log.Printf("empty files: cannot list media: %v", err)
		return
	}
	var empty []int64
	for rows.Next() {
		var id int64
		var path string
		if rows.Scan(&id, &path) != nil {
			continue
		}
		// A missing file is not an empty one: its drive may just be unplugged.
		if info, err := os.Stat(path); err == nil && info.Size() == 0 {
			empty = append(empty, id)
		}
	}
	rows.Close()
	if len(empty) == 0 {
		return
	}

	tx, err := db.Begin()
	if err != nil {
		log.Printf("empty files: %v", err)
		return
	}
	defer tx.Rollback()
	for _, id := range empty {
		if _, err := tx.Exec(`DELETE FROM media WHERE id = ?`, id); err != nil {
			log.Printf("empty files: %v", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("empty files: %v", err)
		return
	}
	log.Printf("empty files: hid %d library entries whose file is 0 bytes", len(empty))
}

// indexFile extracts metadata for a single file and writes it to the DB.
// Returns true if a new row was inserted (false if skipped as duplicate).
// Shared by the bulk indexer (indexFolder) and the file watcher.
func indexFile(path string, et *exiftool.Exiftool, db *sql.DB, thumb *Thumbnailer) bool {
	if !supportedExts[strings.ToLower(filepath.Ext(path))] {
		return false
	}
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		log.Printf("skipped (empty or unreadable): %s", filepath.Base(path))
		return false
	}

	var getString func(string) string
	var getFloat func(string) float64

	results := et.ExtractMetadata(path)
	if len(results) == 0 || results[0].Err != nil {
		log.Printf("exiftool error for %s: %v — inserting with empty metadata", filepath.Base(path), results[0].Err)
		getString = func(string) string { return "" }
		getFloat = func(string) float64 { return 0 }
	} else {
		m := results[0]
		getString = fieldReader(m.Fields)
		getFloat = func(key string) float64 {
			return fieldNumber(m.Fields, key)
		}
	}

	var duration any // photos have none
	if mediaKind(path) == kindVideo {
		duration = videoLength(getString, thumb.ffmpegPath, path)
	}

	result, err := db.Exec(`INSERT OR IGNORE INTO media
		(path, filename, date_taken, latitude, longitude, make, model, duration)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		path,
		filepath.Base(path),
		dateTaken(path, getString),
		getFloat("GPSLatitude"),
		getFloat("GPSLongitude"),
		getString("Make"),
		getString("Model"),
		duration,
	)
	if err != nil {
		log.Printf("db insert error for %s: %v", filepath.Base(path), err)
		return false
	}

	n, _ := result.RowsAffected()
	if n == 0 {
		log.Printf("skipped (already in db): %s", filepath.Base(path))
		return false
	}

	log.Printf("indexed: %s", filepath.Base(path))
	var id int64
	db.QueryRow(`SELECT id FROM media WHERE path = ?`, path).Scan(&id)
	thumb.generateAsync(id, path)
	return true
}

// backfillLocations stores the location of photos indexed before Harbor could read
// coordinates. It runs once per library.
func backfillLocations(et *exiftool.Exiftool, db *sql.DB) {
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version >= 1 {
		return
	}
	rows, err := db.Query(`SELECT path FROM media WHERE COALESCE(latitude, 0) = 0 AND COALESCE(longitude, 0) = 0`)
	if err != nil {
		log.Printf("locations: cannot list media: %v", err)
		return
	}
	var paths []string
	for rows.Next() {
		var path string
		if rows.Scan(&path) == nil {
			paths = append(paths, path)
		}
	}
	rows.Close()

	found := 0
	for _, path := range paths {
		m := et.ExtractMetadata(path)
		if len(m) == 0 || m[0].Err != nil {
			continue
		}
		lat, lon := fieldNumber(m[0].Fields, "GPSLatitude"), fieldNumber(m[0].Fields, "GPSLongitude")
		if lat == 0 && lon == 0 {
			continue
		}
		if _, err := db.Exec(`UPDATE media SET latitude = ?, longitude = ? WHERE path = ?`, lat, lon, path); err != nil {
			log.Printf("locations: %v", err)
			return
		}
		found++
	}
	if _, err := db.Exec(`PRAGMA user_version = 1`); err != nil {
		log.Printf("locations: %v", err)
	}
	log.Printf("locations: added to %d photos already in the library", found)
}

// knownPaths returns the path of every file in the library.
func knownPaths(db *sql.DB) (map[string]bool, error) {
	rows, err := db.Query(`SELECT path FROM media`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := map[string]bool{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		known[path] = true
	}
	return known, rows.Err()
}

// indexFolder adds every media file that is not in the library yet. Known files are
// not read again, so running it at each start is cheap.
func indexFolder(folderPath string, exiftoolPath string, db *sql.DB, thumb *Thumbnailer, onFile func()) error {
	et, err := newExiftool(exiftoolPath)
	if err != nil {
		return fmt.Errorf("exiftool init failed: %w", err)
	}
	defer et.Close()

	removeEmptyFiles(db)
	backfillLocations(et, db)
	known, err := knownPaths(db)
	if err != nil {
		return fmt.Errorf("cannot list the library: %w", err)
	}

	err = filepath.Walk(folderPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if path != folderPath && isHiddenDir(info.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !known[path] && indexFile(path, et, db, thumb) {
			onFile()
		}
		return nil
	})
	updateVideos(et, db, thumb.ffmpegPath) // last, because it takes minutes the first time
	return err
}
