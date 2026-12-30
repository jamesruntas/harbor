package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	exiftool "github.com/barasher/go-exiftool"
)

// How long a tool may take to say its version. A virus scanner can hold it up.
const toolTimeout = 20 * time.Second

// tryTool starts a tool with one argument to see whether it works at all.
func tryTool(path, arg string) error {
	ctx, cancel := context.WithTimeout(context.Background(), toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, arg)
	cmd.WaitDelay = time.Second // a program it started may still hold its output
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// checkExiftool explains what is wrong with ExifTool, or returns nil. It must be asked
// first: without its second folder, ExifTool never answers and indexing would hang.
func checkExiftool(path string) error {
	dir := filepath.Dir(path)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("There is no exiftool.exe in %s, so Harbor can't add photos. Choose your tools folder in Settings.", dir)
	}
	if err := tryTool(path, "-ver"); err != nil {
		if _, statErr := os.Stat(filepath.Join(dir, "exiftool_files")); statErr != nil {
			return fmt.Errorf("ExifTool needs its exiftool_files folder next to it, in %s. Until then Harbor can't add photos.", dir)
		}
		return fmt.Errorf("ExifTool in %s does not start (%v), so Harbor can't add photos.", dir, err)
	}
	return nil
}

func checkFFmpeg(path string) error {
	dir := filepath.Dir(path)
	if !isFile(path) {
		return fmt.Errorf("There is no ffmpeg.exe in %s, so pictures stay blank and videos can't be converted. Choose your tools folder in Settings.", dir)
	}
	if err := tryTool(path, "-version"); err != nil {
		return fmt.Errorf("FFmpeg in %s does not start (%v), so pictures stay blank and videos can't be converted.", dir, err)
	}
	return nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

var workingExiftool sync.Map // paths that have answered

// newExiftool starts ExifTool with signed decimal coordinates (-74.006 rather than
// 74 deg 0' 21.60" W), the form the database stores.
func newExiftool(path string) (*exiftool.Exiftool, error) {
	if _, ok := workingExiftool.Load(path); !ok {
		if err := checkExiftool(path); err != nil {
			return nil, err
		}
		workingExiftool.Store(path, true)
	}
	return exiftool.NewExiftool(exiftool.SetExiftoolBinaryPath(path), exiftool.CoordFormant("%+.6f"))
}

// toolCheck keeps an eye on ExifTool and FFmpeg until both work.
type toolCheck struct {
	exiftoolPath, ffmpegPath string
	dir                      string // tools_dir when Harbor started, which stays in use

	mu       sync.Mutex
	problems []error
}

const toolRetry = 15 * time.Second

// run checks the tools, again and again while something is wrong. onChange is called when
// the problems change, onFixed once ExifTool works after it did not.
func (t *toolCheck) run(onChange, onFixed func()) {
	hadNoExiftool := false
	for {
		exifErr, ffErr := checkExiftool(t.exiftoolPath), checkFFmpeg(t.ffmpegPath)
		var now []error
		for _, err := range []error{exifErr, ffErr} {
			if err != nil {
				now = append(now, err)
			}
		}
		t.mu.Lock()
		changed := fmt.Sprint(now) != fmt.Sprint(t.problems)
		t.problems = now
		t.mu.Unlock()
		if changed {
			for _, err := range now {
				log.Printf("tools: %v", err)
			}
			onChange()
		}
		if hadNoExiftool && exifErr == nil {
			log.Print("tools: ExifTool works now")
			onFixed()
		}
		hadNoExiftool = exifErr != nil
		if len(now) == 0 {
			return
		}
		time.Sleep(toolRetry)
	}
}

func (t *toolCheck) current() []error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.problems
}
