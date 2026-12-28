package main

import (
	"database/sql"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	exiftool "github.com/barasher/go-exiftool"
)

var supportedExts = map[string]bool{
	".jpg": true, ".jpeg": true, ".png": true,
	".heic": true, ".mp4": true, ".mov": true,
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
		getString = func(key string) string {
			if v, ok := m.Fields[key]; ok {
				return fmt.Sprintf("%v", v)
			}
			return ""
		}
		getFloat = func(key string) float64 {
			if v, ok := m.Fields[key]; ok {
				if n, ok := v.(float64); ok {
					return n
				}
			}
			return 0
		}
	}

	// Videos use CreateDate; photos use DateTimeOriginal. Check both.
	dateTaken := getString("DateTimeOriginal")
	if dateTaken == "" {
		dateTaken = getString("CreateDate")
	}

	result, err := db.Exec(`INSERT OR IGNORE INTO media
		(path, filename, date_taken, latitude, longitude, make, model)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		path,
		filepath.Base(path),
		dateTaken,
		getFloat("GPSLatitude"),
		getFloat("GPSLongitude"),
		getString("Make"),
		getString("Model"),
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

func indexFolder(folderPath string, exiftoolPath string, db *sql.DB, thumb *Thumbnailer, onFile func()) error {
	et, err := exiftool.NewExiftool(exiftool.SetExiftoolBinaryPath(exiftoolPath))
	if err != nil {
		return fmt.Errorf("exiftool init failed: %w", err)
	}
	defer et.Close()

	removeEmptyFiles(db)

	return filepath.Walk(folderPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if path != folderPath && isHiddenDir(info.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if indexFile(path, et, db, thumb) {
			onFile()
		}
		return nil
	})
}
