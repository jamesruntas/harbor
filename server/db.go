package main

import (
	"database/sql"
	"log"
	"path/filepath"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func initDB(path string) *sql.DB {
	abs, _ := filepath.Abs(path)
	log.Printf("database: %s", abs)

	// The watcher, uploads and an import can all write at the same moment, and wait for
	// each other for up to 30 seconds. A transaction that begins by reading can't wait:
	// it fails at once when somebody else has written meanwhile. So each one asks for
	// the right to write when it begins (immediate).
	db, err := sql.Open("sqlite3", path+"?_txlock=immediate&_busy_timeout=30000")
	if err != nil {
		failStart("The library %s can't be opened: %v", abs, err)
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS media (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		path       TEXT UNIQUE,
		filename   TEXT,
		date_taken TEXT,
		latitude   REAL,
		longitude  REAL,
		make       TEXT,
		model      TEXT
	)`)
	if err != nil {
		failStart("The library %s can't be opened: %v", abs, err)
	}
	// Added later; fails harmlessly when the column is there already.
	db.Exec(`ALTER TABLE media ADD COLUMN favorite INTEGER NOT NULL DEFAULT 0`)
	// The length of a video in seconds. None means it has not been looked at yet.
	db.Exec(`ALTER TABLE media ADD COLUMN duration REAL`)
	// The file was deleted or moved outside Harbor. Kept, in case it comes back.
	db.Exec(`ALTER TABLE media ADD COLUMN missing INTEGER NOT NULL DEFAULT 0`)
	db.Exec(`CREATE TABLE IF NOT EXISTS albums (
		id   INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS album_media (
		album_id INTEGER,
		media_id INTEGER,
		PRIMARY KEY (album_id, media_id)
	)`)
	db.Exec(`CREATE TABLE IF NOT EXISTS movies (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		path        TEXT UNIQUE,
		filename    TEXT,
		size        INTEGER,
		modified_at TEXT
	)`)
	// Added later. No duration means the file has not been looked at yet.
	db.Exec(`ALTER TABLE movies ADD COLUMN duration REAL`)
	db.Exec(`ALTER TABLE movies ADD COLUMN broken INTEGER NOT NULL DEFAULT 0`)

	// Pictures are cached by number, here, in the window and on the phone. Someone who
	// starts over with a new library would see old pictures on new photos if the numbers
	// began at 1 again.
	for _, table := range []string{"media", "movies"} {
		if _, err := db.Exec(`INSERT INTO sqlite_sequence (name, seq) SELECT ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = ?)`, table, time.Now().UnixMilli(), table); err != nil {
			log.Printf("database: %v", err)
		}
	}
	if err := ignorePathCase(db); err != nil {
		log.Printf("database: cannot merge double entries: %v", err)
	}
	return db
}

// ignorePathCase makes C:\Photos and c:\photos the same folder, as they are for Windows.
// Photos that were added under both spellings become one, with the albums of both.
func ignorePathCase(db *sql.DB) error {
	var done int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'media_path'`).Scan(&done); err != nil || done > 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, step := range []string{
		`CREATE TEMP TABLE doubles AS SELECT m.id, k.keep FROM media m
			JOIN (SELECT path, MIN(id) AS keep FROM media GROUP BY path COLLATE NOCASE HAVING COUNT(*) > 1) k
			ON m.path = k.path COLLATE NOCASE`,
		`INSERT OR IGNORE INTO album_media (album_id, media_id)
			SELECT am.album_id, d.keep FROM album_media am JOIN doubles d ON d.id = am.media_id`,
		`UPDATE media SET favorite = 1 WHERE id IN
			(SELECT d.keep FROM doubles d JOIN media m ON m.id = d.id WHERE m.favorite = 1)`,
		`DELETE FROM album_media WHERE media_id IN (SELECT id FROM doubles WHERE id <> keep)`,
		`DELETE FROM media WHERE id IN (SELECT id FROM doubles WHERE id <> keep)`,
		`DROP TABLE doubles`,
		`CREATE UNIQUE INDEX media_path ON media (path COLLATE NOCASE)`,
	} {
		if _, err := tx.Exec(step); err != nil {
			return err
		}
	}
	return tx.Commit()
}
