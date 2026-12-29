package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"tailscale.com/tsnet"
	"tailscale.com/types/logger"
)

const (
	localAddr  = "0.0.0.0:4242"
	tsHostname = "harbor"
)

// resolveToolPath returns the path to a tool binary.
// Priority: settings.ToolsDir → HARBOR_TOOLS env var → tools/ next to executable.
func resolveToolPath(name string, toolsDir string) string {
	if toolsDir != "" {
		return filepath.Join(toolsDir, name)
	}
	if dir := os.Getenv("HARBOR_TOOLS"); dir != "" {
		return filepath.Join(dir, name)
	}
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("cannot resolve executable path: %v", err)
	}
	return filepath.Join(filepath.Dir(exe), "tools", name)
}

// dedupLogger returns a Logf func that prints each unique message only once.
// Prevents tsnet from spamming the auth URL every 5 seconds.
func dedupLogger() logger.Logf {
	var mu sync.Mutex
	seen := map[string]bool{}
	return func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		mu.Lock()
		first := !seen[msg]
		seen[msg] = true
		mu.Unlock()
		if first {
			log.Print(msg)
		}
	}
}

func main() {
	dataDir := appDataDir()

	// Mirror all log output to a file so production builds aren't silent on failure.
	// Tail this file to debug installer/production issues: %AppData%\Harbor\server.log
	if f, err := os.OpenFile(filepath.Join(dataDir, "server.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); err == nil {
		mw := io.MultiWriter(os.Stderr, f)
		log.SetOutput(mw)
		defer f.Close()
	}

	log.Printf("data directory: %s", dataDir)

	cfg := newSettingsStore()
	s := cfg.get()

	exiftoolPath := resolveToolPath("exiftool.exe", s.ToolsDir)
	ffmpegPath   := resolveToolPath("ffmpeg.exe", s.ToolsDir)
	log.Printf("tools: exiftool=%s  ffmpeg=%s", exiftoolPath, ffmpegPath)
	log.Printf("media folder: %s", s.MediaFolder)

	dbPath        := filepath.Join(dataDir, "harbor.db")
	thumbDir      := filepath.Join(dataDir, "thumbnails")
	gridDir       := filepath.Join(dataDir, "grid-thumbnails")
	previewDir    := filepath.Join(dataDir, "previews")
	tsnetDir      := filepath.Join(dataDir, "tsnet-state")

	db         := initDB(dbPath)
	thumb      := newThumbnailer(ffmpegPath, thumbDir, thumbScale)
	grid       := newThumbnailer(ffmpegPath, gridDir, gridScale)
	preview    := newThumbnailer(ffmpegPath, previewDir, previewScale)
	broker     := newBroker()
	bj         := newBackupJob(dataDir)
	movies     := newMovieLibrary(db, ffmpegPath, dataDir, broker)

	if s.MediaFolder != "" {
		removeStaleUploads(s.MediaFolder)
	}
	removeEmptyFiles(db)
	refreshThumbnails(db, thumb, grid)

	if err := startWatcher(s.MediaFolder, exiftoolPath, db, thumb, broker); err != nil {
		log.Printf("watcher disabled: %v", err)
	}

	// Pick up what arrived while Harbor was closed. The watcher is running already,
	// so nothing slips in between.
	ij := &job{status: "idle"}
	if s.MediaFolder != "" {
		ij.start(s.MediaFolder, exiftoolPath, db, thumb, broker)
	}

	os.RemoveAll(filepath.Join(dataDir, "movie-thumbnails")) // now in movie-stills
	if s.MoviesFolder != "" {
		movies.start(s.MoviesFolder)
	}

	mux := http.NewServeMux()
	registerHandlers(mux, exiftoolPath, cfg, db, thumb, grid, preview, movies, broker, ij, bj)
	handler := AuthMiddleware(cfg.get().APIToken, mux)

	// Local listener — used by the Wails UI
	go func() {
		log.Printf("local server listening on %s", localAddr)
		if err := http.ListenAndServe(localAddr, handler); err != nil {
			log.Fatalf("local server error: %v", err)
		}
	}()

	// tsnet listener — remote access via Tailscale (no router config needed).
	// Skipped with "no_tailscale" in settings.json, or HARBOR_NO_TSNET=1 in dev.
	if s.NoTailscale || os.Getenv("HARBOR_NO_TSNET") != "" {
		log.Print("tsnet disabled — local only")
		select {} // block forever; local server goroutine keeps running
	}

	srv := &tsnet.Server{
		Hostname: tsHostname,
		Dir:      tsnetDir, // %AppData%\Harbor\tsnet-state
		Logf:     dedupLogger(),
	}
	defer srv.Close()

	log.Print("tsnet: waiting for Tailscale auth...")
	if _, err := srv.Up(context.Background()); err != nil {
		log.Fatalf("tsnet auth failed: %v", err)
	}

	ip4, _ := srv.TailscaleIPs()
	log.Printf("tsnet ready — remote access at http://%s  (or http://%s)", ip4, tsHostname)

	ln, err := srv.Listen("tcp", ":80")
	if err != nil {
		log.Fatalf("tsnet listen error: %v", err)
	}
	defer ln.Close()

	log.Fatal(http.Serve(ln, handler))
}
