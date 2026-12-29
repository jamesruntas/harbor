package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

const (
	thumbScale = "200:-1"
	// Short edge 512px, so a square crop is sharp; smaller originals are not upscaled.
	gridScale = "w='if(gt(iw,ih),-2,min(512,iw))':h='if(gt(iw,ih),min(512,ih),-2)'"
	// Long edge capped at 2048px; smaller originals are not upscaled.
	previewScale = "w='min(2048,iw)':h='min(2048,ih)':force_original_aspect_ratio=decrease"
)

// Thumbnailer generates and serves scaled JPEGs via FFmpeg. It backs both the
// grid thumbnails and the large previews.
// Images are cached as {id}.jpg in cacheDir and never regenerated
// unless the cache file is deleted.
type Thumbnailer struct {
	ffmpegPath string
	cacheDir   string
	scale      string        // FFmpeg scale filter arguments
	sem        chan struct{} // limits concurrent FFmpeg processes
	startAt    func(id int64) float64 // seconds into a video to take the picture; may be nil

	mu       sync.Mutex
	inflight map[int64]chan struct{} // closed when that id finishes generating
}

func newThumbnailer(ffmpegPath, cacheDir, scale string) *Thumbnailer {
	os.MkdirAll(cacheDir, 0755)
	return &Thumbnailer{
		ffmpegPath: ffmpegPath,
		cacheDir:   cacheDir,
		scale:      scale,
		sem:        make(chan struct{}, 4),
		inflight:   map[int64]chan struct{}{},
	}
}

func (t *Thumbnailer) thumbPath(id int64) string {
	return filepath.Join(t.cacheDir, fmt.Sprintf("%d.jpg", id))
}

func (t *Thumbnailer) cached(id int64) bool {
	_, err := os.Stat(t.thumbPath(id))
	return err == nil
}

// generateAsync fires generation in a goroutine, respecting the semaphore
// limit. Safe to call from the indexer hot path.
func (t *Thumbnailer) generateAsync(id int64, sourcePath string) {
	if t.cached(id) {
		return
	}
	t.sem <- struct{}{}
	go func() {
		defer func() { <-t.sem }()
		t.generateOnce(id, sourcePath)
	}()
}

// ensure generates the image if it is not cached yet and waits for it.
// It gives up if ctx ends first, such as when the phone has scrolled on.
func (t *Thumbnailer) ensure(ctx context.Context, id int64, sourcePath string) {
	if t.cached(id) {
		return
	}
	select {
	case t.sem <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-t.sem }()
	t.generateOnce(id, sourcePath)
}

// generateOnce generates the image unless it is already cached. If another
// goroutine is generating the same id, it waits for that one instead.
func (t *Thumbnailer) generateOnce(id int64, sourcePath string) {
	t.mu.Lock()
	if done, busy := t.inflight[id]; busy {
		t.mu.Unlock()
		<-done
		return
	}
	done := make(chan struct{})
	t.inflight[id] = done
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		delete(t.inflight, id)
		t.mu.Unlock()
		close(done)
	}()

	if !t.cached(id) {
		t.generate(id, sourcePath)
	}
}

func isHEIC(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".heic" || ext == ".heif"
}

// isWebImage reports whether browsers and iPhones can show the original file.
func isWebImage(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".gif", ".webp", ".avif":
		return true
	}
	return false
}

func (t *Thumbnailer) generate(id int64, sourcePath string) {
	// iPhone HEICs are stored as a grid of 512px tiles. [0:g:0] is the assembled
	// picture; [0:v:0] would be only its top-left tile. HEICs without a grid have
	// no stream group, so fall back to the first video stream for those.
	inputs := []string{"0:v:0"}
	if isHEIC(sourcePath) {
		inputs = []string{"0:g:0", "0:v:0"}
	}

	// Write to a temp name so a half-written file is never served.
	outPath := t.thumbPath(id)
	tmpPath := filepath.Join(t.cacheDir, fmt.Sprintf("%d.tmp.jpg", id))
	defer os.Remove(tmpPath)

	for _, input := range inputs {
		// -vframes 1 extracts the first frame (works for video too).
		args := []string{"-y"}
		if t.startAt != nil {
			if at := t.startAt(id); at > 0 {
				args = append(args, "-ss", fmt.Sprintf("%.1f", at))
			}
		}
		cmd := exec.Command(t.ffmpegPath, append(args,
			"-i", sourcePath,
			"-filter_complex", "["+input+"]scale="+t.scale+"[out]",
			"-map", "[out]",
			"-vframes", "1",
			"-q:v", "3",
			tmpPath,
		)...)
		out, err := cmd.CombinedOutput()
		if err == nil {
			err = os.Rename(tmpPath, outPath)
		}
		if err == nil {
			return
		}
		log.Printf("thumbnail failed for %s [%s]: %v\n%s", sourcePath, input, err, out)
	}
}

// serve writes the image to the response, generating it first if needed.
// sourcePath may be empty, in which case only an already cached image is served.
func (t *Thumbnailer) serve(w http.ResponseWriter, r *http.Request, id int64, sourcePath string) {
	if sourcePath != "" {
		t.ensure(r.Context(), id, sourcePath)
	}
	if !t.cached(id) {
		if isWebImage(sourcePath) {
			// FFmpeg cannot decode every one of these, animated WebP for example.
			http.ServeFile(w, r, sourcePath)
			return
		}
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "max-age=31536000, immutable")
	http.ServeFile(w, r, t.thumbPath(id))
}

// refreshThumbnails deletes HEIC thumbnails made before the whole picture was
// used (they show a single tile), once, then fills in any missing thumbnails,
// newest first: all small ones, then the large ones for the phone. It works through
// them one at a time to leave FFmpeg slots free for images the user is looking at.
func refreshThumbnails(db *sql.DB, thumb, grid *Thumbnailer) {
	rows, err := db.Query(`SELECT id, path FROM media ORDER BY date_taken DESC`)
	if err != nil {
		log.Printf("thumbnails: cannot list media: %v", err)
		return
	}
	type entry struct {
		id   int64
		path string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		if rows.Scan(&e.id, &e.path) == nil {
			entries = append(entries, e)
		}
	}
	rows.Close()

	marker := filepath.Join(thumb.cacheDir, ".heic-whole-picture")
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		for _, e := range entries {
			if isHEIC(e.path) {
				os.Remove(thumb.thumbPath(e.id))
			}
		}
		if err := os.WriteFile(marker, nil, 0644); err != nil {
			log.Printf("thumbnails: cannot write %s: %v", marker, err)
		}
	}

	go func() {
		for _, t := range []*Thumbnailer{thumb, grid} {
			made := 0
			for _, e := range entries {
				// It may have been deleted since the list was made.
				if _, err := os.Stat(e.path); err == nil && !t.cached(e.id) {
					t.ensure(context.Background(), e.id, e.path)
					made++
				}
			}
			if made > 0 {
				log.Printf("thumbnails: processed %d missing images in %s", made, filepath.Base(t.cacheDir))
			}
		}
	}()
}
