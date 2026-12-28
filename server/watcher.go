package main

import (
	"database/sql"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	exiftool "github.com/barasher/go-exiftool"
	"github.com/fsnotify/fsnotify"
)

// startWatcher watches folderPath and all its subfolders for new media files and
// indexes them automatically. A file is processed once it has been quiet for
// 2 seconds, so it is fully written first — important for Syncthing transfers.
//
// The watcher keeps a single ExifTool process alive for its lifetime,
// avoiding the per-file spawn overhead of the bulk indexer.
func startWatcher(folderPath string, exiftoolPath string, db *sql.DB, thumb *Thumbnailer, broker *Broker) error {
	et, err := exiftool.NewExiftool(exiftool.SetExiftoolBinaryPath(exiftoolPath))
	if err != nil {
		return fmt.Errorf("watcher: exiftool init failed: %w", err)
	}

	fw, err := fsnotify.NewWatcher()
	if err != nil {
		et.Close()
		return fmt.Errorf("watcher: fsnotify init failed: %w", err)
	}

	if err := fw.Add(folderPath); err != nil {
		et.Close()
		fw.Close()
		return fmt.Errorf("watcher: cannot watch %s: %w", folderPath, err)
	}
	watchTree(fw, folderPath, nil)

	log.Printf("watcher: watching %s (%d folders)", folderPath, len(fw.WatchList()))

	go func() {
		defer et.Close()
		defer fw.Close()

		var mu sync.Mutex
		pending := map[string]*time.Timer{}

		// schedule (re)starts the quiet period for a file.
		schedule := func(path string) {
			if !supportedExts[strings.ToLower(filepath.Ext(path))] {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if t, ok := pending[path]; ok {
				t.Stop()
			}
			pending[path] = time.AfterFunc(2*time.Second, func() {
				mu.Lock()
				delete(pending, path)
				mu.Unlock()

				if indexFile(path, et, db, thumb) {
					broker.publish("new-file")
				}
			})
		}

		for {
			select {
			case event, ok := <-fw.Events:
				if !ok {
					return
				}
				if !event.Has(fsnotify.Create) && !event.Has(fsnotify.Write) {
					continue
				}
				info, err := os.Stat(event.Name)
				if err != nil {
					continue
				}
				if !info.IsDir() {
					schedule(event.Name)
				} else if event.Has(fsnotify.Create) && !isHiddenDir(info.Name()) {
					// Files can land in a new folder before it is being watched,
					// so pick up whatever is already there.
					watchTree(fw, event.Name, schedule)
				}

			case err, ok := <-fw.Errors:
				if !ok {
					return
				}
				log.Printf("watcher error: %v", err)
			}
		}
	}()

	return nil
}

// watchTree watches dir and every folder below it. onFile, if set, is called for
// each file already inside.
func watchTree(fw *fsnotify.Watcher, dir string, onFile func(string)) {
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			log.Printf("watcher: cannot read %s: %v", path, err)
			return nil
		}
		if !d.IsDir() {
			if onFile != nil {
				onFile(path)
			}
			return nil
		}
		if path != dir && isHiddenDir(d.Name()) {
			return filepath.SkipDir
		}
		if err := fw.Add(path); err != nil {
			log.Printf("watcher: cannot watch %s: %v", path, err)
		}
		return nil
	})
}
