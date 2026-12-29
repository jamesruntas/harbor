package main

import (
	"database/sql"
	"log"
	"path/filepath"

	_ "github.com/mattn/go-sqlite3"
)

func initDB(path string) *sql.DB {
	abs, _ := filepath.Abs(path)
	log.Printf("database: %s", abs)

	db, err := sql.Open("sqlite3", path)
	if err != nil {
		log.Fatal(err)
	}
	db.Exec(`CREATE TABLE IF NOT EXISTS media (
		id         INTEGER PRIMARY KEY AUTOINCREMENT,
		path       TEXT UNIQUE,
		filename   TEXT,
		date_taken TEXT,
		latitude   REAL,
		longitude  REAL,
		make       TEXT,
		model      TEXT
	)`)
	// Added later; fails harmlessly when the column is there already.
	db.Exec(`ALTER TABLE media ADD COLUMN favorite INTEGER NOT NULL DEFAULT 0`)
	// The length of a video in seconds. None means it has not been looked at yet.
	db.Exec(`ALTER TABLE media ADD COLUMN duration REAL`)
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
	return db
}
