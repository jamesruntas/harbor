package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

var movieExts = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true,
	".m4v": true, ".wmv": true, ".flv": true, ".webm": true,
}

var coverExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true}

// movieLibrary is everything in the movies folder. The videos are in the database; how
// they are sorted into shows and movies is worked out from their names each time.
type movieLibrary struct {
	db     *sql.DB
	stills *Thumbnailer // a picture from within each video
	player *moviePlayer
	broker *Broker

	job job

	mu     sync.Mutex
	folder string
	covers []coverFile
}

func newMovieLibrary(db *sql.DB, ffmpegPath, dataDir string, broker *Broker) *movieLibrary {
	stills := newThumbnailer(ffmpegPath, filepath.Join(dataDir, "movie-stills"), "480:-2,thumbnail=40")
	// The beginning is often black or a logo.
	stills.startAt = func(id int64) float64 {
		var seconds float64
		db.QueryRow(`SELECT duration FROM movies WHERE id = ?`, id).Scan(&seconds)
		return seconds * 0.2
	}
	return &movieLibrary{
		db:     db,
		stills: stills,
		player: newMoviePlayer(ffmpegPath, filepath.Join(dataDir, "playback")),
		broker: broker,
		job:    job{status: "idle"},
	}
}

// start looks for new, changed and removed videos in the background. It returns false if
// it is doing so already.
func (l *movieLibrary) start(folder string) bool {
	l.job.mu.Lock()
	defer l.job.mu.Unlock()
	if l.job.status == "running" {
		return false
	}
	l.job.status, l.job.indexed, l.job.errMsg = "running", 0, ""
	l.mu.Lock()
	l.folder = folder
	l.mu.Unlock()
	go func() {
		added, err := l.scan(folder)
		l.job.mu.Lock()
		l.job.indexed = added
		l.job.status = "done"
		if err != nil {
			l.job.status, l.job.errMsg = "error", err.Error()
			log.Printf("movies: %v", err)
		}
		l.job.mu.Unlock()
		l.broker.publish("movies-done")
		if err == nil {
			l.inspectNew()
		}
	}()
	return true
}

// startSoon starts once a search that is under way has ended.
func (l *movieLibrary) startSoon(folder string) {
	for !l.start(folder) {
		time.Sleep(time.Second)
	}
}

// scan makes the database match the folder and returns how many videos are new.
func (l *movieLibrary) scan(folder string) (int, error) {
	if _, err := os.ReadDir(folder); err != nil {
		log.Printf("movies: %v", err)
		return 0, fmt.Errorf("The movies folder can't be opened: %s", folder) // unplugged, maybe
	}
	known := map[string]int64{}
	stamp := map[string]string{}
	rows, err := l.db.Query(`SELECT id, path, size, modified_at FROM movies`)
	if err != nil {
		return 0, err
	}
	for rows.Next() {
		var id, size int64
		var path, modified string
		if rows.Scan(&id, &path, &size, &modified) == nil {
			known[path] = id
			stamp[path] = fmt.Sprint(size, modified)
		}
	}
	rows.Close()

	var covers []coverFile
	added, complete := 0, true
	seen := map[string]bool{}
	err = filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Printf("movies: skipped %s: %v", path, err)
			complete = false
			return nil
		}
		ext := strings.ToLower(filepath.Ext(path))
		if d.IsDir() || !(movieExts[ext] || coverExts[ext]) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			complete = false
			return nil
		}
		if coverExts[ext] {
			if c, ok := readCover(folder, path, info); ok {
				covers = append(covers, c)
			}
			return nil
		}
		seen[path] = true
		modified := info.ModTime().UTC().Format("2006-01-02T15:04:05Z")
		id, old := known[path]
		switch {
		case !old:
			_, err = l.db.Exec(`INSERT INTO movies (path, filename, size, modified_at) VALUES (?, ?, ?, ?)`,
				path, filepath.Base(path), info.Size(), modified)
			added++
		case stamp[path] != fmt.Sprint(info.Size(), modified): // replaced, or finished copying
			_, err = l.db.Exec(`UPDATE movies SET size = ?, modified_at = ?, duration = NULL, broken = 0 WHERE id = ?`,
				info.Size(), modified, id)
			os.Remove(l.stills.thumbPath(id))
		}
		if err != nil {
			log.Printf("movies: database error for %s: %v", filepath.Base(path), err)
		}
		return nil
	})
	if err != nil {
		return added, err
	}
	if complete {
		removed := 0
		for path, id := range known {
			if !seen[path] {
				l.db.Exec(`DELETE FROM movies WHERE id = ?`, id)
				os.Remove(l.stills.thumbPath(id))
				removed++
			}
		}
		if added+removed > 0 {
			log.Printf("movies: %d new, %d gone", added, removed)
		}
	}
	l.mu.Lock()
	l.covers = covers
	l.mu.Unlock()
	return added, nil
}

func readCover(folder, path string, info fs.FileInfo) (coverFile, bool) {
	f, err := os.Open(path)
	if err != nil {
		return coverFile{}, false
	}
	defer f.Close()
	size, _, err := image.DecodeConfig(f)
	rel, relErr := filepath.Rel(folder, path)
	if err != nil || relErr != nil || size.Width < 100 {
		return coverFile{}, false
	}
	return coverFile{
		Path: path, Rel: filepath.ToSlash(rel), Width: size.Width, Height: size.Height,
		Version: strconv.FormatInt(info.ModTime().Unix()^info.Size()<<32, 36),
	}, true
}

// inspectNew finds out how long new videos are and whether they are whole, then takes a
// picture from each.
func (l *movieLibrary) inspectNew() {
	if !isFile(l.player.ffmpegPath) {
		return // every video would look damaged
	}
	type video struct {
		id   int64
		path string
	}
	list := func(where string) (videos []video) {
		rows, err := l.db.Query(`SELECT id, path FROM movies WHERE ` + where + ` ORDER BY path`)
		if err != nil {
			log.Printf("movies: %v", err)
			return nil
		}
		defer rows.Close()
		for rows.Next() {
			var v video
			if rows.Scan(&v.id, &v.path) == nil {
				videos = append(videos, v)
			}
		}
		return videos
	}
	if fresh := list(`duration IS NULL`); len(fresh) > 0 {
		for _, v := range fresh {
			if _, err := os.Stat(v.path); err != nil {
				continue
			}
			info, _ := probeVideo(l.player.ffmpegPath, v.path)
			broken := info.video == "" || looksEmpty(v.path)
			if broken {
				log.Printf("movies: unfinished or damaged: %s", filepath.Base(v.path))
			}
			l.db.Exec(`UPDATE movies SET duration = ?, broken = ? WHERE id = ?`, info.seconds, broken, v.id)
		}
		l.broker.publish("movies-done")
	}
	for _, v := range list(`broken = 0`) {
		if _, err := os.Stat(v.path); err == nil {
			l.stills.generateAsync(v.id, v.path)
		}
	}
}

// serveVideoState answers with what a look at the file says: ok, damaged or missing.
func serveVideoState(w http.ResponseWriter, db *sql.DB, query, id, ffmpegPath string) {
	var path string
	if err := db.QueryRow(query, id).Scan(&path); err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	state := "ok"
	if !isFile(path) {
		state = "missing"
	} else if isFile(ffmpegPath) {
		info, err := probeVideo(ffmpegPath, path)
		if err == nil && (info.video == "" || looksEmpty(path)) {
			state = "damaged"
		}
	}
	writeJSON(w, map[string]string{"state": state})
}

// looksEmpty reports whether a file is mostly zeros, as an unfinished download is: its
// size and beginning are right, but nothing else has been written.
func looksEmpty(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return false
	}
	const samples = 32
	empty := 0
	buf := make([]byte, 4096)
	for i := int64(0); i < samples; i++ {
		n, _ := f.ReadAt(buf, info.Size()*(2*i+1)/(2*samples))
		zero := true
		for _, b := range buf[:n] {
			zero = zero && b == 0
		}
		if zero {
			empty++
		}
	}
	return empty > samples/2
}

func (l *movieLibrary) catalog() ([]*catalogTitle, error) {
	l.mu.Lock()
	folder, covers := l.folder, l.covers
	l.mu.Unlock()

	rows, err := l.db.Query(`SELECT id, path, COALESCE(duration, 0), broken FROM movies ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []movieFile
	for rows.Next() {
		var f movieFile
		var path string
		if err := rows.Scan(&f.ID, &path, &f.Seconds, &f.Broken); err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(folder, path)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		f.Rel = filepath.ToSlash(rel)
		files = append(files, f)
	}
	titles := buildCatalog(files)
	addCovers(titles, covers)
	return titles, rows.Err()
}

func registerMovieHandlers(mux *http.ServeMux, cfg *settingsStore, db *sql.DB, l *movieLibrary) {
	idOf := func(w http.ResponseWriter, r *http.Request) (int64, bool) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
		}
		return id, err == nil
	}

	// GET /api/movies/library — every show and movie, with seasons, episodes and extras.
	mux.HandleFunc("GET /api/movies/library", func(w http.ResponseWriter, r *http.Request) {
		titles, err := l.catalog()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"titles": titles, "folder_set": cfg.get().MoviesFolder != ""})
	})

	// GET /api/movies/cover/{key}?kind=poster|backdrop, or ?season=N
	mux.HandleFunc("GET /api/movies/cover/{key}", func(w http.ResponseWriter, r *http.Request) {
		titles, err := l.catalog()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		path := ""
		for _, t := range titles {
			if t.Key != r.PathValue("key") {
				continue
			}
			switch q := r.URL.Query(); {
			case q.Has("season"):
				for _, s := range t.Seasons {
					if strconv.Itoa(s.Number) == q.Get("season") {
						path = s.cover
					}
				}
			case q.Get("kind") == "backdrop":
				path = t.backdrop
			default:
				path = t.poster
			}
		}
		if path == "" {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, path)
	})

	// POST /api/movies/{id}/play — returns an address the iPhone can play the video from.
	// 202 means it is still being prepared: ask again.
	mux.HandleFunc("POST /api/movies/{id}/play", func(w http.ResponseWriter, r *http.Request) {
		id, ok := idOf(w, r)
		if !ok {
			return
		}
		var path string
		var broken bool
		if err := db.QueryRow(`SELECT path, broken FROM movies WHERE id = ?`, id).Scan(&path, &broken); err != nil {
			http.Error(w, "This video is no longer in the library.", http.StatusNotFound)
			return
		}
		if broken {
			http.Error(w, errIncomplete.Error(), http.StatusUnprocessableEntity)
			return
		}
		url, err := l.player.open(r.Context(), id, path, 20*time.Second)
		switch {
		case err != nil:
			log.Printf("play: %s: %v", filepath.Base(path), err)
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		case url == "":
			w.WriteHeader(http.StatusAccepted)
		default:
			writeJSON(w, map[string]string{"url": url})
		}
	})
	mux.HandleFunc("GET "+playPrefix+"{key}/{file}", l.player.serve)

	// GET /api/movies?offset=N — paginated list of files.
	mux.HandleFunc("GET /api/movies", func(w http.ResponseWriter, r *http.Request) {
		const pageSize = 100
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))

		var total int
		db.QueryRow(`SELECT COUNT(*) FROM movies`).Scan(&total)

		rows, err := db.Query(
			`SELECT id, filename, size, modified_at FROM movies ORDER BY filename ASC LIMIT ? OFFSET ?`,
			pageSize, offset,
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		type MovieItem struct {
			ID         int64  `json:"id"`
			Filename   string `json:"filename"`
			Size       int64  `json:"size"`
			ModifiedAt string `json:"modified_at"`
		}
		items := []MovieItem{}
		for rows.Next() {
			var m MovieItem
			rows.Scan(&m.ID, &m.Filename, &m.Size, &m.ModifiedAt)
			items = append(items, m)
		}
		writeJSON(w, map[string]any{"items": items, "total": total})
	})

	// POST /api/movies/index — scan movies_folder, background job.
	mux.HandleFunc("POST /api/movies/index", func(w http.ResponseWriter, r *http.Request) {
		folder := cfg.get().MoviesFolder
		if folder == "" {
			http.Error(w, "Choose a movies folder in Settings first.", http.StatusBadRequest)
			return
		}
		if !l.start(folder) {
			http.Error(w, "Harbor is already searching the movies folder.", http.StatusConflict)
			return
		}
		writeJSON(w, map[string]string{"status": "started"})
	})

	// GET /api/movies/index/status — poll movie indexing progress.
	mux.HandleFunc("GET /api/movies/index/status", func(w http.ResponseWriter, r *http.Request) {
		l.job.mu.Lock()
		answer := map[string]any{"status": l.job.status, "indexed": l.job.indexed, "error": l.job.errMsg}
		l.job.mu.Unlock()
		writeJSON(w, answer)
	})

	// GET /api/movies/state/{id} — as for photos and videos.
	mux.HandleFunc("GET /api/movies/state/{id}", func(w http.ResponseWriter, r *http.Request) {
		serveVideoState(w, db, `SELECT path FROM movies WHERE id = ?`, r.PathValue("id"), l.player.ffmpegPath)
	})

	// GET /api/movies/stream/{id} — serve original movie file with range-request support.
	mux.HandleFunc("GET /api/movies/stream/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := idOf(w, r)
		if !ok {
			return
		}
		var path string
		if err := db.QueryRow(`SELECT path FROM movies WHERE id = ?`, id).Scan(&path); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		http.ServeFile(w, r, path)
	})

	// GET /api/movies/thumbnail/{id} — a picture from within the video.
	mux.HandleFunc("GET /api/movies/thumbnail/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := idOf(w, r)
		if !ok {
			return
		}
		var path string
		db.QueryRow(`SELECT path FROM movies WHERE id = ? AND broken = 0`, id).Scan(&path)
		l.stills.serve(w, r, id, path)
	})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
