package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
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

// isGone reports whether a file that can't be found was deleted or moved, rather than
// being on a drive that is unplugged: the folder that held it must still be there.
func isGone(path, mediaFolder string) bool {
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if isUnder(path, mediaFolder) {
		return isFolder(mediaFolder)
	}
	return isFolder(filepath.Dir(path))
}

// isUnder compares the paths as they are written.
func isUnder(path, folder string) bool {
	prefix := strings.TrimRight(filepath.Clean(folder), `\`) + `\`
	return folder != "" && len(path) > len(prefix) && strings.EqualFold(path[:len(prefix)], prefix)
}

// If this many files are missing and not one is left, their folder is probably empty
// only because a drive is not mounted there.
const tooManyGone = 20

// checkFiles compares the library with the files on disk and reports whether it changed.
// Entries whose file is 0 bytes are dropped; if one is filled in later, the watcher or
// the next index run adds it again. Entries whose file is gone are hidden, and shown again
// when it is back. The files themselves are left alone.
func checkFiles(db *sql.DB, mediaFolder string) bool {
	rows, err := db.Query(`SELECT id, path, missing FROM media`)
	if err != nil {
		log.Printf("files: cannot list media: %v", err)
		return false
	}
	var empty, gone, back []int64
	found := 0
	for rows.Next() {
		var id int64
		var path string
		var missing bool
		if rows.Scan(&id, &path, &missing) != nil {
			continue
		}
		info, err := os.Stat(path)
		switch {
		case err == nil && info.Size() == 0:
			empty = append(empty, id)
		case err == nil:
			found++
			if missing {
				back = append(back, id)
			}
		case !missing && isGone(path, mediaFolder):
			gone = append(gone, id)
		}
	}
	rows.Close()
	if found == 0 && len(gone) >= tooManyGone {
		log.Printf("files: none of the library's %d files can be found, so nothing is hidden", len(gone))
		gone = nil
	}
	if len(empty)+len(gone)+len(back) == 0 {
		return false
	}

	tx, err := db.Begin()
	if err != nil {
		log.Printf("files: %v", err)
		return false
	}
	defer tx.Rollback()
	for _, change := range []struct {
		query string
		ids   []int64
	}{
		{`DELETE FROM media WHERE id = ?`, empty},
		{`UPDATE media SET missing = 1 WHERE id = ?`, gone},
		{`UPDATE media SET missing = 0 WHERE id = ?`, back},
	} {
		for _, id := range change.ids {
			if _, err := tx.Exec(change.query, id); err != nil {
				log.Printf("files: %v", err)
				return false
			}
		}
	}
	if err := tx.Commit(); err != nil {
		log.Printf("files: %v", err)
		return false
	}
	log.Printf("files: hid %d entries whose file is 0 bytes and %d whose file is gone, %d are back", len(empty), len(gone), len(back))
	return true
}

var errEmptyFile = errors.New("the file is empty")

// indexFile extracts metadata for a single file and writes it to the DB.
// Returns true if the library shows a photo that it did not show before.
// Shared by the bulk indexer (indexFolder) and the file watcher.
func indexFile(path string, et *exiftool.Exiftool, db *sql.DB, thumb *Thumbnailer) (bool, error) {
	if !supportedExts[strings.ToLower(filepath.Ext(path))] {
		return false, nil
	}
	if info, err := os.Stat(path); err != nil {
		log.Printf("skipped (unreadable): %s: %v", filepath.Base(path), err)
		return false, err
	} else if info.Size() == 0 {
		log.Printf("skipped (empty): %s", filepath.Base(path))
		return false, errEmptyFile
	}

	var getString func(string) string
	var getFloat func(string) float64

	results := et.ExtractMetadata(path)
	if len(results) == 0 || results[0].Err != nil {
		var err error
		if len(results) > 0 {
			err = results[0].Err
		}
		log.Printf("exiftool error for %s: %v — inserting with empty metadata", filepath.Base(path), err)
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

	date := dateTaken(path, getString)
	if date == "" {
		date = dateFromName(path)
	}
	if moved, err := followMove(db, path, date); moved || err != nil {
		return moved, err
	}

	result, err := db.Exec(`INSERT OR IGNORE INTO media
		(path, filename, date_taken, latitude, longitude, make, model, duration)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		path,
		filepath.Base(path),
		date,
		getFloat("GPSLatitude"),
		getFloat("GPSLongitude"),
		getString("Make"),
		getString("Model"),
		duration,
	)
	if err != nil {
		log.Printf("db insert error for %s: %v", filepath.Base(path), err)
		return false, err
	}

	n, _ := result.RowsAffected()
	if n == 0 {
		result, err := db.Exec(`UPDATE media SET missing = 0 WHERE path = ? COLLATE NOCASE AND missing = 1`, path)
		if err != nil {
			return false, err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			log.Printf("back again: %s", filepath.Base(path))
			return true, nil
		}
		log.Printf("skipped (already in db): %s", filepath.Base(path))
		return false, nil
	}

	log.Printf("indexed: %s", filepath.Base(path))
	id, err := result.LastInsertId()
	if err != nil {
		return true, nil // its picture is made when somebody looks at it
	}
	thumb.generateAsync(id, path)
	return true, nil
}

// followMove finds the photo that was moved to path: same name and same second, and no
// longer in its old place. It keeps its albums and its favorite mark.
func followMove(db *sql.DB, path, date string) (bool, error) {
	if !plausibleDate(date) || strings.HasSuffix(date, noTime) {
		return false, nil
	}
	rows, err := db.Query(`SELECT id, path FROM media WHERE date_taken = ? AND filename = ? COLLATE NOCASE
		AND path <> ? COLLATE NOCASE`, date, filepath.Base(path), path)
	if err != nil {
		return false, err
	}
	var id int64
	old, candidates := "", 0
	for rows.Next() {
		var i int64
		var p string
		if rows.Scan(&i, &p) != nil {
			continue
		}
		// Its old folder may be gone too, but not the drive.
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) && isFolder(filepath.VolumeName(p)+`\`) {
			id, old = i, p
			candidates++
		}
	}
	rows.Close()
	if candidates != 1 {
		return false, nil
	}
	result, err := db.Exec(`UPDATE OR IGNORE media SET path = ?, filename = ?, missing = 0 WHERE id = ?`, path, filepath.Base(path), id)
	if err != nil {
		return false, err
	}
	if n, _ := result.RowsAffected(); n == 0 {
		return false, nil // already listed in the new place
	}
	log.Printf("moved: %s is now %s", old, path)
	return true, nil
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

// knownPaths returns the path of every file in the library, in lower case.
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
		known[strings.ToLower(path)] = true
	}
	return known, rows.Err()
}

// leftOut is what an index run found but did not add.
type leftOut struct {
	Empty       int            `json:"empty"`       // 0 bytes
	Unsupported map[string]int `json:"unsupported"` // extension → photos and videos Harbor can't show
	Folders     []string       `json:"folders"`     // could not be opened
	Failed      int            `json:"failed"`      // could not be read or saved
}

// indexFolder adds every media file that is not in the library yet. Known files are
// not read again, so running it at each start is cheap.
func indexFolder(folderPath string, exiftoolPath string, db *sql.DB, thumb *Thumbnailer, onFile func()) (leftOut, error) {
	left := leftOut{Unsupported: map[string]int{}, Folders: []string{}}
	if !isFolder(folderPath) {
		return left, fmt.Errorf("The photo folder can't be opened: %s", folderPath)
	}
	et, err := newExiftool(exiftoolPath)
	if err != nil {
		return left, err
	}
	defer et.Close()

	checkFiles(db, folderPath)
	backfillLocations(et, db)
	datesFromNames(db)
	known, err := knownPaths(db)
	if err != nil {
		return left, fmt.Errorf("The library can't be read: %w", err)
	}

	err = filepath.WalkDir(folderPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == folderPath {
				return err
			}
			log.Printf("index: skipped %s: %v", path, err)
			left.Folders = append(left.Folders, path)
			return nil
		}
		if d.IsDir() {
			if path != folderPath && isHiddenDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if known[strings.ToLower(path)] {
			return nil
		}
		if ext := strings.ToLower(filepath.Ext(path)); unsupportedMedia[ext] {
			left.Unsupported[ext]++
			return nil
		}
		added, err := indexFile(path, et, db, thumb)
		switch {
		case errors.Is(err, errEmptyFile):
			left.Empty++
		case err != nil:
			left.Failed++
		case added:
			onFile()
		}
		return nil
	})
	updateVideos(et, db, thumb.ffmpegPath) // last, because it takes minutes the first time
	return left, err
}
