package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// album is a named set of photos. Its photos stay in the library whatever happens to it.
type album struct {
	ID    int64   `json:"id"`
	Name  string  `json:"name"`
	Items []int64 `json:"items"` // newest first
}

const maxAlbumName = 100

var (
	errAlbumName   = errors.New("An album needs a name of at most 100 characters")
	errAlbumExists = errors.New("There is already an album with this name")
	errNoAlbum     = errors.New("This album no longer exists")
)

// listAlbums returns every album with its photos, by name.
func listAlbums(db *sql.DB) ([]album, error) {
	rows, err := db.Query(`SELECT a.id, a.name, m.id FROM albums a
		LEFT JOIN album_media am ON am.album_id = a.id
		LEFT JOIN media m ON m.id = am.media_id AND m.missing = 0
		ORDER BY a.name COLLATE NOCASE, a.id, m.date_taken DESC, m.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	albums := []album{}
	for rows.Next() {
		var a album
		var item sql.NullInt64 // none for an empty album
		if err := rows.Scan(&a.ID, &a.Name, &item); err != nil {
			return nil, err
		}
		if len(albums) == 0 || albums[len(albums)-1].ID != a.ID {
			a.Items = []int64{}
			albums = append(albums, a)
		}
		if item.Valid {
			last := &albums[len(albums)-1]
			last.Items = append(last.Items, item.Int64)
		}
	}
	return albums, rows.Err()
}

// albumName tidies a name and makes sure that no other album has it.
func albumName(tx *sql.Tx, name string, own int64) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len([]rune(name)) > maxAlbumName {
		return "", errAlbumName
	}
	var other int64
	err := tx.QueryRow(`SELECT id FROM albums WHERE name = ? COLLATE NOCASE AND id != ?`, name, own).Scan(&other)
	if err == nil {
		return "", errAlbumExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return name, nil
}

func addToAlbum(tx *sql.Tx, albumID int64, items []int64) error {
	for _, item := range items {
		// Only what is in the library: it may have been deleted meanwhile.
		if _, err := tx.Exec(`INSERT OR IGNORE INTO album_media (album_id, media_id)
			SELECT ?, id FROM media WHERE id = ?`, albumID, item); err != nil {
			return err
		}
	}
	return nil
}

func createAlbum(db *sql.DB, name string, items []int64) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if name, err = albumName(tx, name, 0); err != nil {
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO albums (name) VALUES (?)`, name)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := addToAlbum(tx, id, items); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// albumChange is what to do with an album. Whatever is left out stays as it is.
type albumChange struct {
	Name   *string `json:"name"`
	Add    []int64 `json:"add"`
	Remove []int64 `json:"remove"`
}

func changeAlbum(db *sql.DB, id int64, c albumChange) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var found int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM albums WHERE id = ?`, id).Scan(&found); err != nil {
		return err
	}
	if found == 0 {
		return errNoAlbum
	}
	if c.Name != nil {
		name, err := albumName(tx, *c.Name, id)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE albums SET name = ? WHERE id = ?`, name, id); err != nil {
			return err
		}
	}
	if err := addToAlbum(tx, id, c.Add); err != nil {
		return err
	}
	for _, item := range c.Remove {
		if _, err := tx.Exec(`DELETE FROM album_media WHERE album_id = ? AND media_id = ?`, id, item); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// deleteAlbum removes the album only, never its photos.
func deleteAlbum(db *sql.DB, id int64) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM album_media WHERE album_id = ?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM albums WHERE id = ?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func setFavorite(db *sql.DB, items []int64, favorite bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range items {
		if _, err := tx.Exec(`UPDATE media SET favorite = ? WHERE id = ?`, favorite, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// registerAlbumHandlers adds the requests for albums and favorites.
func registerAlbumHandlers(mux *http.ServeMux, db *sql.DB, broker *Broker) {
	read := func(w http.ResponseWriter, r *http.Request, into any) bool {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(into); err != nil {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return false
		}
		return true
	}
	// answer reports how a change went, and tells whoever is watching about it.
	answer := func(w http.ResponseWriter, result map[string]any, err error) {
		switch {
		case errors.Is(err, errAlbumName):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, errAlbumExists):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, errNoAlbum):
			http.Error(w, err.Error(), http.StatusNotFound)
		case err != nil:
			log.Printf("albums: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
		default:
			broker.publish("albums")
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(result)
		}
	}

	// GET /api/albums — every album with the ids of its photos.
	mux.HandleFunc("GET /api/albums", func(w http.ResponseWriter, r *http.Request) {
		albums, err := listAlbums(db)
		if err != nil {
			log.Printf("albums: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]any{"albums": albums})
	})

	// POST /api/albums — make an album, with photos in it or empty.
	mux.HandleFunc("POST /api/albums", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name  string  `json:"name"`
			Items []int64 `json:"items"`
		}
		if !read(w, r, &req) {
			return
		}
		id, err := createAlbum(db, req.Name, req.Items)
		answer(w, map[string]any{"id": id}, err)
	})

	// POST /api/albums/{id} — rename an album, add photos or take them out.
	mux.HandleFunc("POST /api/albums/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		var change albumChange
		if !read(w, r, &change) {
			return
		}
		answer(w, map[string]any{"id": id}, changeAlbum(db, id, change))
	})

	// DELETE /api/albums/{id} — remove an album. Its photos stay.
	mux.HandleFunc("DELETE /api/albums/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		answer(w, map[string]any{"id": id}, deleteAlbum(db, id))
	})

	// POST /api/media/favorite — mark photos as favorites, or no longer.
	mux.HandleFunc("POST /api/media/favorite", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			IDs      []int64 `json:"ids"`
			Favorite bool    `json:"favorite"`
		}
		if !read(w, r, &req) {
			return
		}
		answer(w, map[string]any{"favorite": req.Favorite}, setFavorite(db, req.IDs, req.Favorite))
	})
}
