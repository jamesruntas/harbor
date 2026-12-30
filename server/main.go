package main

import (
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
)

const (
	port      = "4242"
	localAddr = "0.0.0.0:" + port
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
		failStart("Harbor can't find its own folder: %v", err)
	}
	return filepath.Join(filepath.Dir(exe), "tools", name)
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

	// First, so that a second server ends before it touches the library.
	listener, err := net.Listen("tcp", localAddr)
	if err != nil {
		failStart("Port %s is used by another program, or by another Harbor. Close it and start Harbor again.", port)
	}

	cfg := newSettingsStore()
	s := cfg.get()
	// The default folder does not exist on a new PC.
	if home, err := os.UserHomeDir(); err == nil && s.MediaFolder == filepath.Join(home, "Pictures", "Harbor") {
		if err := os.MkdirAll(s.MediaFolder, 0755); err != nil {
			log.Printf("media folder: %v", err)
		}
	}

	exiftoolPath := resolveToolPath("exiftool.exe", s.ToolsDir)
	ffmpegPath   := resolveToolPath("ffmpeg.exe", s.ToolsDir)
	log.Printf("tools: exiftool=%s  ffmpeg=%s", exiftoolPath, ffmpegPath)
	log.Printf("media folder: %s", s.MediaFolder)

	dbPath        := filepath.Join(dataDir, "harbor.db")
	thumbDir      := filepath.Join(dataDir, "thumbnails")
	gridDir       := filepath.Join(dataDir, "grid-thumbnails")
	previewDir    := filepath.Join(dataDir, "previews")

	db         := initDB(dbPath)
	thumb      := newThumbnailer(ffmpegPath, thumbDir, thumbScale)
	grid       := newThumbnailer(ffmpegPath, gridDir, gridScale)
	preview    := newThumbnailer(ffmpegPath, previewDir, previewScale)
	broker     := newBroker()
	bj         := newBackupJob(dataDir, db)
	movies     := newMovieLibrary(db, ffmpegPath, dataDir, broker)
	light      := newLightVideos(ffmpegPath, filepath.Join(dataDir, "light-videos"), db)

	if s.MediaFolder != "" {
		removeStaleUploads(s.MediaFolder)
	}
	checkFiles(db, s.MediaFolder)
	refreshThumbnails(db, thumb, grid)

	// The first look at a tool can take long, so the window does not wait for it.
	watch := &mediaWatcher{exiftoolPath: exiftoolPath, db: db, thumb: thumb, broker: broker}
	ij := &job{status: "idle"}
	open := func() {
		// Pick up what arrived while Harbor was closed. The watcher is running already,
		// so nothing slips in between.
		folder := cfg.get().MediaFolder
		watch.watch(folder)
		ij.start(folder, true, exiftoolPath, db, thumb, broker)
	}
	tools := &toolCheck{exiftoolPath: exiftoolPath, ffmpegPath: ffmpegPath, dir: s.ToolsDir}
	go func() {
		open()
		broker.publish("problems")
		tools.run(func() { broker.publish("problems") }, open)
	}()

	os.RemoveAll(filepath.Join(dataDir, "movie-thumbnails")) // now in movie-stills
	if s.MoviesFolder != "" {
		movies.start(s.MoviesFolder)
	}

	go light.run()

	mux := http.NewServeMux()
	registerHandlers(mux, exiftoolPath, cfg, db, thumb, grid, preview, movies, light, broker, ij, bj, watch, tools)
	handler := AuthMiddleware(cfg.get().APIToken, mux)

	// For the window, and for the iPhone over home Wi-Fi or this PC's Tailscale.
	log.Printf("server listening on %s", localAddr)
	if ip := getTailscaleIP(); ip != "" {
		log.Printf("reachable through Tailscale at http://%s:%s", ip, port)
	}
	log.Fatalf("server error: %v", http.Serve(listener, handler))
}
