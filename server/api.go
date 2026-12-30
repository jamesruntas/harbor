package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
)

type MediaItem struct {
	ID        int64   `json:"id"`
	Filename  string  `json:"filename"`
	DateTaken string  `json:"date_taken"`
	Latitude  float64 `json:"latitude,omitempty"`
	Longitude float64 `json:"longitude,omitempty"`
	Make      string  `json:"make,omitempty"`
	Model     string  `json:"model,omitempty"`
	Duration  float64 `json:"duration,omitempty"` // seconds, for videos
	Favorite  bool    `json:"favorite,omitempty"`
}

type MonthBucket struct {
	Year  int `json:"year"`
	Month int `json:"month"`
	Count int `json:"count"`
}

// job tracks the state of the background indexing job.
// Only one job runs at a time — Harbor is single-user.
type job struct {
	mu      sync.Mutex
	status  string // "idle" | "running" | "done" | "error"
	indexed int
	left    leftOut
	errMsg  string
	next    string // folder to index after this run; empty if none
}

// start indexes a folder in the background. If a run is under way it returns false; with
// queue, this one then follows it.
func (j *job) start(folderPath string, queue bool, exiftoolPath string, db *sql.DB, thumb *Thumbnailer, broker *Broker) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.status == "running" {
		if queue {
			j.next = folderPath
		}
		return false
	}
	j.status = "running"
	j.indexed = 0
	j.left = leftOut{}
	j.errMsg = ""

	go func() {
		left, err := indexFolder(folderPath, exiftoolPath, db, thumb, func() {
			j.mu.Lock()
			j.indexed++
			j.mu.Unlock()
		})
		j.mu.Lock()
		j.left = left
		if err != nil {
			j.status = "error"
			j.errMsg = err.Error()
			log.Printf("index: %v", err)
		} else {
			j.status = "done"
			log.Printf("index: %d new files, left out %+v", j.indexed, left)
		}
		next := j.next
		j.next = ""
		j.mu.Unlock()
		broker.publish("index-done")
		if next != "" {
			j.start(next, true, exiftoolPath, db, thumb, broker)
		}
	}()
	return true
}

// windowOrigin is the address of the page in Harbor's window.
const windowOrigin = "http://wails.localhost"

// fromHarborItself reports whether a request comes from Harbor on this PC, which needs
// no token. Coming from this PC is not enough: any website open in its browser can send
// requests here too.
func fromHarborItself(r *http.Request) bool {
	addr, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(addr); ip == nil || !ip.IsLoopback() {
		return false
	}
	// Another name means that a website has pointed its own address at this PC. The
	// browser would let it read the answers.
	switch r.Host {
	case "127.0.0.1:" + port, "localhost:" + port, "[::1]:" + port:
	default:
		return false
	}
	// Browsers name the page that asks: in Origin for changes, in Referer for pictures.
	if origin := r.Header.Get("Origin"); origin != "" {
		return origin == windowOrigin
	}
	if referer := r.Header.Get("Referer"); referer != "" {
		return strings.HasPrefix(referer, windowOrigin+"/")
	}
	// A page can hide its name, but not that it is a page. Programs, such as harbor.exe,
	// send none of these headers, and "none" is an address the user typed.
	site := r.Header.Get("Sec-Fetch-Site")
	return site == "" || site == "none"
}

// AuthMiddleware lets Harbor's own window in and asks everyone else for the token: the
// iPhone, at home or through Tailscale, and any other page or program.
func AuthMiddleware(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The key in these addresses stands in for the token, for one video only.
		if playAddress.MatchString(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if fromHarborItself(r) || token != "" && r.Header.Get("Authorization") == "Bearer "+token {
			next.ServeHTTP(w, r)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// uniquePath returns a path that does not yet exist on disk.
// If dir/filename is taken it tries dir/base_1.ext, dir/base_2.ext, …
// Names that are too long for Windows are cut.
func uniquePath(dir, filename string) (string, error) {
	filename = shortName(dir, filename)
	ext  := filepath.Ext(filename)
	base := strings.TrimSuffix(filename, ext)
	dst  := filepath.Join(dir, filename)
	for i := 1; ; i++ {
		if _, err := os.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
			return dst, nil
		} else if err != nil {
			return "", err
		}
		dst = filepath.Join(dir, fmt.Sprintf("%s_%d%s", base, i, ext))
	}
}

// shortName cuts a file name so that the whole path stays under 260 characters, with room
// for a number. FFmpeg, ExifTool and Explorer can't open longer ones.
func shortName(dir, name string) string {
	const longest, number, least = 259, 7, 40
	length := func(s string) int { return len(utf16.Encode([]rune(s))) }
	room := max(longest-number-length(filepath.Clean(dir))-1, least)
	if length(name) <= room {
		return name
	}
	ext := filepath.Ext(name)
	base := []rune(strings.TrimSuffix(name, ext))
	for len(base) > 1 && length(string(base))+length(ext) > room {
		base = base[:len(base)-1]
	}
	return strings.TrimRight(string(base), " .") + ext
}

func registerHandlers(mux *http.ServeMux, exiftoolPath string, cfg *settingsStore, db *sql.DB, thumb, grid, preview *Thumbnailer, movies *movieLibrary, light *lightVideos, broker *Broker, j *job, bj *backupJob, watch *mediaWatcher, tools *toolCheck) {
	tj := newTakeoutJob(filepath.Dir(cfg.path))

	// GET /api/media?year=0&month=0&offset=0 — paginated media list (100 per page).
	// year=0 and month=0 mean no filter (return all). album=<id>, favorite=1 and undated=1
	// narrow it.
	mux.HandleFunc("GET /api/media", func(w http.ResponseWriter, r *http.Request) {
		const pageSize = 100
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("offset"))
		year, _   := strconv.Atoi(q.Get("year"))
		month, _  := strconv.Atoi(q.Get("month"))
		album, _  := strconv.ParseInt(q.Get("album"), 10, 64)

		// Build WHERE clause dynamically based on filters.
		where := `WHERE missing = 0 AND (? = 0 OR CAST(SUBSTR(date_taken, 1, 4) AS INTEGER) = ?)
		      AND (? = 0 OR CAST(SUBSTR(date_taken, 6, 2) AS INTEGER) = ?)`
		args := []any{year, year, month, month}
		if album != 0 {
			where += ` AND id IN (SELECT media_id FROM album_media WHERE album_id = ?)`
			args = append(args, album)
		}
		if q.Get("favorite") == "1" {
			where += ` AND favorite = 1`
		}
		if q.Get("undated") == "1" {
			where += ` AND NOT ` + hasDate
		}

		var total int
		db.QueryRow(`SELECT COUNT(*) FROM media `+where, args...).Scan(&total)

		rows, err := db.Query(
			`SELECT id, filename, COALESCE(date_taken, ''), COALESCE(latitude, 0), COALESCE(longitude, 0),
			   COALESCE(make, ''), COALESCE(model, ''), COALESCE(duration, 0), favorite
			 FROM media `+where+` ORDER BY `+hasDate+` DESC, date_taken DESC, id DESC LIMIT ? OFFSET ?`,
			append(args, pageSize, offset)...,
		)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var items []MediaItem
		for rows.Next() {
			var item MediaItem
			rows.Scan(&item.ID, &item.Filename, &item.DateTaken, &item.Latitude, &item.Longitude, &item.Make, &item.Model, &item.Duration, &item.Favorite)
			items = append(items, item)
		}
		if items == nil {
			items = []MediaItem{}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"items": items,
			"total": total,
		})
	})

	// GET /api/months — list of year/month buckets with counts, newest first.
	// date_taken format: "2024:03:15 14:22:01" — year at pos 1-4, month at pos 6-7.
	mux.HandleFunc("GET /api/months", func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Query(`
			SELECT
				CAST(SUBSTR(date_taken, 1, 4) AS INTEGER) AS year,
				CAST(SUBSTR(date_taken, 6, 2) AS INTEGER) AS month,
				COUNT(*) AS count
			FROM media
			WHERE missing = 0 AND ` + hasDate + `
			GROUP BY year, month
			ORDER BY year DESC, month DESC
		`)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer rows.Close()

		var buckets []MonthBucket
		for rows.Next() {
			var b MonthBucket
			rows.Scan(&b.Year, &b.Month, &b.Count)
			buckets = append(buckets, b)
		}
		if buckets == nil {
			buckets = []MonthBucket{}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(buckets)
	})

	// GET /api/counts — how many photos and videos there are, and how many without a date.
	mux.HandleFunc("GET /api/counts", func(w http.ResponseWriter, r *http.Request) {
		var total, undated int
		err := db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(NOT `+hasDate+`), 0) FROM media WHERE missing = 0`).Scan(&total, &undated)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]int{"total": total, "undated": undated})
	})

	// GET /api/problems — what keeps Harbor from working fully, for the window to show.
	mux.HandleFunc("GET /api/problems", func(w http.ResponseWriter, r *http.Request) {
		s := cfg.get()
		texts := []string{}
		if tools != nil {
			for _, err := range tools.current() {
				texts = append(texts, err.Error())
			}
			if s.ToolsDir != tools.dir {
				texts = append(texts, "Close Harbor and start it again to use the new tools folder.")
			}
		}
		if !isFolder(s.MediaFolder) {
			texts = append(texts, fmt.Sprintf("Your photo folder can't be opened: %s. Connect its drive or choose another folder in Settings.", s.MediaFolder))
		} else if watch != nil && len(texts) == 0 && !watch.watching(s.MediaFolder) {
			texts = append(texts, "New photos are not added by themselves right now. Click Find New Photos to try again.")
		}
		writeJSON(w, map[string]any{"problems": texts})
	})

	// openMedia starts everything that works on the photo folder.
	openMedia := func(folder string) {
		if watch == nil {
			return
		}
		watch.watch(folder)
		j.start(folder, true, exiftoolPath, db, thumb, broker)
		broker.publish("problems")
	}

	// GET /api/settings — return current settings as JSON.
	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cfg.get())
	})

	// POST /api/settings — update and persist settings.
	// Tool path changes take effect on next server restart. A new media or movies folder
	// is watched and searched at once.
	mux.HandleFunc("POST /api/settings", func(w http.ResponseWriter, r *http.Request) {
		// Whatever the request leaves out stays as it is.
		current := cfg.get()
		s := current
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		s.APIToken, s.IPhoneAppDir = current.APIToken, current.IPhoneAppDir
		if err := checkFolders(current, &s); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if s.BackupDest != "" && isInside(s.BackupDest, s.MediaFolder) {
			http.Error(w, errBackupInside.Error(), http.StatusBadRequest)
			return
		}
		if err := cfg.set(s); err != nil {
			http.Error(w, "save failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if s.MediaFolder != current.MediaFolder {
			go openMedia(s.MediaFolder)
		}
		if s.MoviesFolder != current.MoviesFolder && s.MoviesFolder != "" {
			go movies.startSoon(s.MoviesFolder)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(cfg.get())
	})

	// POST /api/index — look for new photos in media_folder, in the background.
	mux.HandleFunc("POST /api/index", func(w http.ResponseWriter, r *http.Request) {
		folder := cfg.get().MediaFolder
		if !isFolder(folder) {
			http.Error(w, "Your photo folder can't be opened: "+folder, http.StatusBadRequest)
			return
		}
		if watch != nil {
			watch.watch(folder) // in case it could not be watched before
		}
		if !j.start(folder, false, exiftoolPath, db, thumb, broker) {
			http.Error(w, "Harbor is already looking for new photos.", http.StatusConflict)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"started"}`))
	})

	// GET /api/index/status — poll indexing progress.
	mux.HandleFunc("GET /api/index/status", func(w http.ResponseWriter, r *http.Request) {
		j.mu.Lock()
		status := j.status
		indexed := j.indexed
		errMsg := j.errMsg
		left := j.left
		j.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"status":  status,
			"indexed": indexed,
			"error":   errMsg,
			"left":    left,
		})
	})

	// GET /api/events — SSE stream, pushes "new-file" and "index-done" events.
	mux.HandleFunc("GET /api/events", broker.ServeSSE)

	// GET /api/media/{id}/state — why a video does not play: "ok" means that the file is
	// whole, so its format is the reason. Or "damaged", or "missing".
	mux.HandleFunc("GET /api/media/{id}/state", func(w http.ResponseWriter, r *http.Request) {
		serveVideoState(w, db, `SELECT path FROM media WHERE id = ?`, r.PathValue("id"), movies.player.ffmpegPath)
	})

	// GET /api/stream/{id} — serve original file with range-request support (photos + videos).
	mux.HandleFunc("GET /api/stream/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		var filePath string
		if err := db.QueryRow(`SELECT path FROM media WHERE id = ?`, id).Scan(&filePath); err != nil {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		f, err := os.Open(filePath)
		if err != nil {
			http.Error(w, "file error", http.StatusInternalServerError)
			return
		}
		defer f.Close()
		fi, err := f.Stat()
		if err != nil {
			http.Error(w, "file error", http.StatusInternalServerError)
			return
		}
		http.ServeContent(w, r, filepath.Base(filePath), fi.ModTime(), f)
	})

	// serveMediaImage serves a scaled JPEG of a media item, generating it on first use.
	serveMediaImage := func(t *Thumbnailer) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
			if err != nil {
				http.Error(w, "invalid id", http.StatusBadRequest)
				return
			}
			var filePath string
			if err := db.QueryRow(`SELECT path FROM media WHERE id = ?`, id).Scan(&filePath); err != nil {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			t.serve(w, r, id, filePath)
		}
	}

	// GET /api/thumbnail/{id} — 200px wide JPEG for the grid. With ?size=large, 512px
	// on the short edge, for the phone's sharper screen.
	small, large := serveMediaImage(thumb), serveMediaImage(grid)
	mux.HandleFunc("GET /api/thumbnail/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("size") == "large" {
			large(w, r)
			return
		}
		small(w, r)
	})

	// GET /api/preview/{id} — JPEG up to 2048px for full-screen viewing. Browsers
	// cannot display HEIC originals, so viewers use this instead of /api/stream.
	mux.HandleFunc("GET /api/preview/{id}", serveMediaImage(preview))

	// ── Movies & TV ───────────────────────────────────────────────────────────

	registerMovieHandlers(mux, cfg, db, movies)

	registerLightVideoHandlers(mux, db, light)

	// ── Google Takeout import ─────────────────────────────────────────────────

	// POST /api/takeout/start — begin import from a folder of Takeout ZIPs.
	// Body: JSON {"folder": "C:\\path\\to\\zips"}
	mux.HandleFunc("POST /api/takeout/start", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Folder string `json:"folder"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Folder == "" {
			http.Error(w, "missing folder", http.StatusBadRequest)
			return
		}
		mediaFolder := cfg.get().MediaFolder
		if err := tj.begin(req.Folder, mediaFolder, exiftoolPath, db, thumb, broker); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"started"}`))
	})

	// GET /api/takeout/status — poll import progress.
	mux.HandleFunc("GET /api/takeout/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tj.statusMap())
	})

	// POST /api/takeout/confirm — user approves the preview, begins file copy.
	mux.HandleFunc("POST /api/takeout/confirm", func(w http.ResponseWriter, r *http.Request) {
		tj.confirm()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"importing"}`))
	})

	// POST /api/takeout/cancel — user cancels at preview, cleans up temp files.
	mux.HandleFunc("POST /api/takeout/cancel", func(w http.ResponseWriter, r *http.Request) {
		tj.cancel()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"cancelled"}`))
	})

	// DELETE /api/takeout/unfinished — don't offer to continue an import any more.
	mux.HandleFunc("DELETE /api/takeout/unfinished", func(w http.ResponseWriter, r *http.Request) {
		if tj.busy() {
			http.Error(w, "An import is running.", http.StatusConflict)
			return
		}
		tj.forget()
		writeJSON(w, map[string]string{"status": "ok"})
	})

	// ── iPhone upload ─────────────────────────────────────────────────────────

	registerUploadHandlers(mux, cfg, &uploader{exiftoolPath: exiftoolPath, db: db, thumb: thumb, broker: broker}, tj.busy)

	registerLibraryHandlers(mux, cfg, db, &mediaRemover{db: db, thumbs: []*Thumbnailer{thumb, grid, preview}, light: light, trash: recycle}, broker, tj.busy)

	registerAlbumHandlers(mux, db, broker)

	// ── Pairing ───────────────────────────────────────────────────────────────

	// GET /api/pairing — this PC's addresses and the token. The iPhone scans them as a
	// QR code once, and asks again later in case an address changed.
	mux.HandleFunc("GET /api/pairing", func(w http.ResponseWriter, r *http.Request) {
		remote := ""
		if ip := getTailscaleIP(); ip != "" {
			remote = "http://" + ip + ":" + port
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"lan_url":       "http://" + getLANIP() + ":" + port,
			"tailscale_url": remote,
			"token":         cfg.get().APIToken,
		})
	})

	// ── Backup ────────────────────────────────────────────────────────────────

	// GET /api/backup/drives — list drive roots currently visible on this machine.
	mux.HandleFunc("GET /api/backup/drives", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(listDrives())
	})

	// GET /api/backup/status — the running or last backup, and what the backup in the
	// folders from Settings holds.
	mux.HandleFunc("GET /api/backup/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		s := cfg.get()
		json.NewEncoder(w).Encode(bj.statusMap(s.MediaFolder, s.BackupDest))
	})

	// POST /api/backup/start — kick off a Robocopy job from media_folder → backup_dest.
	mux.HandleFunc("POST /api/backup/start", func(w http.ResponseWriter, r *http.Request) {
		s := cfg.get()
		if s.BackupDest == "" {
			http.Error(w, "backup_dest not configured", http.StatusBadRequest)
			return
		}
		if s.MediaFolder == "" {
			http.Error(w, "media_folder not configured", http.StatusBadRequest)
			return
		}
		if err := bj.start(s.MediaFolder, s.BackupDest, broker); err != nil {
			status := http.StatusConflict
			if errors.Is(err, errBackupInside) {
				status = http.StatusBadRequest
			}
			http.Error(w, err.Error(), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"started"}`))
	})

}
