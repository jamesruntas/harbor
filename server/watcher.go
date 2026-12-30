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

	"github.com/fsnotify/fsnotify"
)

// startWatcher watches folderPath and all its subfolders for new media files and
// indexes them automatically. A file is processed once it has been quiet for
// 2 seconds, so it is fully written first — important for Syncthing transfers.
//
// The watcher keeps a single ExifTool process alive for its lifetime,
// avoiding the per-file spawn overhead of the bulk indexer. The returned function
// ends it.
func startWatcher(folderPath string, exiftoolPath string, db *sql.DB, thumb *Thumbnailer, broker *Broker) (func(), error) {
	et, err := newExiftool(exiftoolPath)
	if err != nil {
		return nil, err
	}

	fw, err := fsnotify.NewWatcher()
	if err != nil {
		et.Close()
		return nil, fmt.Errorf("fsnotify init failed: %w", err)
	}

	if err := fw.Add(folderPath); err != nil {
		et.Close()
		fw.Close()
		return nil, fmt.Errorf("cannot watch %s: %w", folderPath, err)
	}
	watchTree(fw, folderPath, nil)

	log.Printf("watcher: watching %s (%d folders)", folderPath, len(fw.WatchList()))

	// Files are indexed while holding working, so that ExifTool ends between two of them.
	var working sync.RWMutex
	stopped := false
	stop := func() {
		fw.Close()
		working.Lock()
		defer working.Unlock()
		if !stopped {
			stopped = true
			et.Close()
		}
	}

	go func() {
		defer stop()

		var mu sync.Mutex
		pending := map[string]*time.Timer{}

		// Files that disappear are looked for once it is quiet again: a folder that is
		// moved reports every one of them.
		recheck := time.AfterFunc(time.Hour, func() {
			working.RLock()
			defer working.RUnlock()
			if !stopped && checkFiles(db, folderPath) {
				broker.publish("deleted")
			}
		})
		recheck.Stop()
		defer recheck.Stop()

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

				working.RLock()
				defer working.RUnlock()
				if stopped {
					return
				}
				if added, _ := indexFile(path, et, db, thumb); added {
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
				if event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
					// A name without an extension may have been a folder.
					if ext := strings.ToLower(filepath.Ext(event.Name)); ext == "" || supportedExts[ext] {
						recheck.Reset(3 * time.Second)
					}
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

	return stop, nil
}

// mediaWatcher watches the photo folder from Settings, whichever that is.
type mediaWatcher struct {
	exiftoolPath string
	db           *sql.DB
	thumb        *Thumbnailer
	broker       *Broker

	mu     sync.Mutex
	folder string // being watched; empty if none
	stop   func()
}

// watch switches to folder. If that is being watched already, nothing changes.
func (m *mediaWatcher) watch(folder string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.folder != "" && m.folder == folder {
		return
	}
	if m.folder != "" {
		log.Printf("watcher: no longer watching %s", m.folder)
		m.stop()
		m.folder = ""
	}
	if folder == "" {
		return
	}
	stop, err := startWatcher(folder, m.exiftoolPath, m.db, m.thumb, m.broker)
	if err != nil {
		log.Printf("watcher disabled: %v", err)
		return
	}
	m.folder, m.stop = folder, stop
}

// watching reports whether folder is being watched, or may be in a moment.
func (m *mediaWatcher) watching(folder string) bool {
	if !m.mu.TryLock() {
		return true
	}
	defer m.mu.Unlock()
	return m.folder == folder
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
