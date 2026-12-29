package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// Originals from a phone need 10 to 20 Mbit/s and have their index at the end, so they
// start slowly over Wi-Fi and worse through Tailscale. lightVideos keeps a copy of every
// video in the library for watching on the phone: at most 1080 lines and 3 Mbit/s, with
// the index in front. HEVC keeps HDR as it is. Saving to the phone, the Windows window
// and the backup all use the originals, which never change.
//
// The copies are made in the background, newest first, or at once when one is opened.
// This needs a graphics card that can do it. Without one, the originals are sent.
type lightVideos struct {
	ffmpegPath string
	dir        string
	db         *sql.DB

	encoderOnce sync.Once
	encoder     []string // nil if this PC has none

	mu     sync.Mutex
	making map[int64]chan struct{} // closed when done
	done   map[int64]bool          // made, or impossible, since Harbor started
}

const (
	lightBitrate  = 3_000_000
	lightWorkers  = 2
	lightInterval = 30 * time.Second // between looks for new videos
	lightMinFree  = 10 << 30         // of disk space to leave
	// Making a copy is about ten times as fast as watching. For a longer video, the
	// original starts sooner.
	lightWaitSeconds = 45
	lightWait        = 8 * time.Second
	belowNormal      = 0x4000 // Windows priority, so the PC stays quick meanwhile
)

func newLightVideos(ffmpegPath, dir string, db *sql.DB) *lightVideos {
	os.MkdirAll(dir, 0755)
	return &lightVideos{ffmpegPath: ffmpegPath, dir: dir, db: db, making: map[int64]chan struct{}{}, done: map[int64]bool{}}
}

// copyPath is named after the original's size and date too, so that a replaced file, or a
// number used again, is not mistaken for it.
func (l *lightVideos) copyPath(id int64, original os.FileInfo) string {
	return filepath.Join(l.dir, fmt.Sprintf("%d-%x-%x.mp4", id, original.Size(), original.ModTime().Unix()))
}

// find returns the copy of a video, or "" if there is none yet.
func (l *lightVideos) find(id int64, source string) string {
	info, err := os.Stat(source)
	if err != nil {
		return ""
	}
	path := l.copyPath(id, info)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

func (l *lightVideos) remove(id int64) {
	copies, _ := filepath.Glob(filepath.Join(l.dir, fmt.Sprintf("%d-*.mp4", id)))
	for _, path := range copies {
		os.Remove(path)
	}
}

// ensure starts making a copy unless there is one, and returns a channel that is closed
// when that is over.
func (l *lightVideos) ensure(id int64, source string) <-chan struct{} {
	l.mu.Lock()
	defer l.mu.Unlock()
	if busy, ok := l.making[id]; ok {
		return busy
	}
	finished := make(chan struct{})
	if l.done[id] && l.find(id, source) != "" {
		close(finished)
		return finished
	}
	l.making[id] = finished
	go func() {
		err := l.make(id, source)
		if err != nil {
			log.Printf("light video: %s: %v", filepath.Base(source), err)
		}
		l.mu.Lock()
		delete(l.making, id)
		// If its drive is unplugged, try again later.
		l.done[id] = !errors.Is(err, os.ErrNotExist)
		l.mu.Unlock()
		close(finished)
	}()
	return finished
}

func (l *lightVideos) make(id int64, source string) error {
	original, err := os.Stat(source)
	if err != nil {
		return err
	}
	target := l.copyPath(id, original)
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	encoder := l.videoEncoder()
	if encoder == nil {
		return nil
	}
	info, err := probeVideo(l.ffmpegPath, source)
	if err != nil || info.video == "" || info.seconds <= 0 {
		return errIncomplete
	}
	tmp := target + ".tmp"
	defer os.Remove(tmp)
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.ffmpegPath, append(lightArgs(info, source, original.Size(), encoder), tmp)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: belowNormal}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v\n%s", err, out)
	}
	l.remove(id) // of an earlier version
	return os.Rename(tmp, target)
}

// lightArgs is what FFmpeg needs, except for the name of the result.
func lightArgs(info videoInfo, source string, size int64, encoder []string) []string {
	args := []string{"-y", "-v", "error"}
	light := float64(size)*8/info.seconds <= lightBitrate && choosePlayMode(info, filepath.Ext(source), size) == playOriginal
	if !light && encoder[1] == "hevc_nvenc" {
		args = append(args, "-hwaccel", "cuda")
	}
	args = append(args, "-i", source, "-map", "0:v:0", "-map", "0:a:0?", "-sn", "-dn")
	if light {
		args = append(args, "-c", "copy") // only moves the index
	} else {
		const fit = "min(1,1080/min(iw,ih))/2)*2"
		args = append(args, "-vf", fmt.Sprintf("scale=w='trunc(iw*%s':h='trunc(ih*%s'", fit, fit), "-fpsmax", "60")
		args = append(args, encoder...)
		args = append(args, "-c:a", "aac", "-ac", "2", "-b:a", "96k")
	}
	if !light || info.video == "hevc" {
		args = append(args, "-tag:v", "hvc1") // iPhones need this name for HEVC
	}
	return append(args, "-movflags", "+faststart", "-f", "mp4")
}

// videoEncoder returns how to use this PC's graphics card, or nil if it can't make HEVC.
func (l *lightVideos) videoEncoder() []string {
	l.encoderOnce.Do(func() {
		rate := []string{"-maxrate", strconv.Itoa(lightBitrate), "-bufsize", strconv.Itoa(2 * lightBitrate)}
		for _, e := range [][]string{
			{"-c:v", "hevc_nvenc", "-preset", "p5", "-rc", "vbr", "-cq", "28", "-b:v", "0"},
			{"-c:v", "hevc_qsv", "-b:v", "2500000"},
			{"-c:v", "hevc_amf", "-rc", "vbr_peak", "-b:v", "2500000"},
		} {
			e = append(e, rate...)
			// Every FFmpeg lists them all; only trying shows which of them work here.
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "color=s=640x360:d=0.2", "-pix_fmt", "yuv420p"}, e...)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := exec.CommandContext(ctx, l.ffmpegPath, append(args, "-f", "null", "-")...).Run()
			cancel()
			if err == nil {
				log.Printf("light videos: using %s", e[1])
				l.encoder = e
				return
			}
		}
		log.Print("light videos: no suitable graphics card, so the iPhone gets the originals")
	})
	return l.encoder
}

// run makes the missing copies for as long as Harbor is open.
func (l *lightVideos) run() {
	if l.videoEncoder() == nil {
		return
	}
	l.clean()
	for {
		if made := l.makeMissing(); made > 0 {
			log.Printf("light videos: made %d", made)
		}
		time.Sleep(lightInterval)
	}
}

type lightJob struct {
	id     int64
	source string
}

func (l *lightVideos) makeMissing() int {
	rows, err := l.db.Query(`SELECT id, path FROM media WHERE duration IS NOT NULL ORDER BY date_taken DESC, id DESC`)
	if err != nil {
		log.Printf("light videos: %v", err)
		return 0
	}
	var missing []lightJob
	l.mu.Lock()
	for rows.Next() {
		var j lightJob
		if rows.Scan(&j.id, &j.source) == nil && !l.done[j.id] {
			missing = append(missing, j)
		}
	}
	l.mu.Unlock()
	rows.Close()

	made := 0
	var wg sync.WaitGroup
	slots := make(chan struct{}, lightWorkers)
	for _, j := range missing {
		if l.find(j.id, j.source) != "" {
			l.mu.Lock()
			l.done[j.id] = true
			l.mu.Unlock()
			continue
		}
		if _, err := os.Stat(j.source); err != nil {
			continue
		}
		if free := freeSpace(l.dir); free < lightMinFree {
			log.Printf("light videos: paused, only %d GB free", free>>30)
			break
		}
		made++
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-l.ensure(j.id, j.source)
			<-slots
		}()
	}
	wg.Wait()
	return made
}

// clean removes unfinished copies, and those of videos no longer in the library.
func (l *lightVideos) clean() {
	entries, err := os.ReadDir(l.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		number, _, _ := strings.Cut(e.Name(), "-")
		id, err := strconv.ParseInt(number, 10, 64)
		if err != nil {
			continue
		}
		var found int64
		gone := errors.Is(l.db.QueryRow(`SELECT id FROM media WHERE id = ?`, id).Scan(&found), sql.ErrNoRows)
		if gone || strings.HasSuffix(e.Name(), ".tmp") {
			os.Remove(filepath.Join(l.dir, e.Name()))
		}
	}
}

func freeSpace(dir string) uint64 {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0
	}
	var free uint64
	if err := windows.GetDiskFreeSpaceEx(name, &free, nil, nil); err != nil {
		return 0
	}
	return free
}

func registerLightVideoHandlers(mux *http.ServeMux, db *sql.DB, l *lightVideos) {
	find := func(w http.ResponseWriter, r *http.Request) (id int64, source string, seconds float64, ok bool) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		if db.QueryRow(`SELECT path, COALESCE(duration, 0) FROM media WHERE id = ?`, id).Scan(&source, &seconds) != nil {
			http.Error(w, "This video is no longer in the library.", http.StatusNotFound)
			return
		}
		return id, source, seconds, true
	}

	// POST /api/media/{id}/play — returns the address to watch a video from. It stays with
	// one file: a player asks for it in parts, which must not come from two different ones.
	mux.HandleFunc("POST /api/media/{id}/play", func(w http.ResponseWriter, r *http.Request) {
		id, source, seconds, ok := find(w, r)
		if !ok {
			return
		}
		if _, err := os.Stat(source); err != nil {
			http.Error(w, "Harbor can't find this file. Is its drive connected?", http.StatusNotFound)
			return
		}
		if l.find(id, source) == "" {
			finished := l.ensure(id, source)
			if seconds <= lightWaitSeconds {
				select {
				case <-finished:
				case <-time.After(lightWait):
				case <-r.Context().Done():
					return
				}
			}
		}
		url := fmt.Sprintf("/api/stream/%d", id)
		if l.find(id, source) != "" {
			url = fmt.Sprintf("/api/media/%d/light", id)
		}
		writeJSON(w, map[string]string{"url": url})
	})

	// GET /api/media/{id}/light — the copy for watching, in parts if asked for.
	mux.HandleFunc("GET /api/media/{id}/light", func(w http.ResponseWriter, r *http.Request) {
		id, source, _, ok := find(w, r)
		if !ok {
			return
		}
		path := l.find(id, source)
		if path == "" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeFile(w, r, path)
	})
}
