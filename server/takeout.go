package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const takeoutTempPattern = "harbor-takeout-*"

// takeoutJob manages a single Google Takeout import from start to finish.
// States: idle → extracting → processing → preview → importing → done | error
type takeoutJob struct {
	mu sync.Mutex

	phase    string // current state
	message  string // human-readable progress line
	progress int    // files processed so far
	total    int    // total files in current phase
	errMsg   string

	plan       *importPlan  // set at preview
	failedZips []zipFailure // ZIPs that could not be read completely
	failed     []string     // photos that could not be copied
	unsaved    int          // photos in the library whose date or other details could not be saved

	confirmCh chan bool // preview gate: true=import, false=cancel
	tempBase  string    // os.MkdirTemp root, removed on finish
}

func newTakeoutJob() *takeoutJob {
	return &takeoutJob{phase: "idle"}
}

func (t *takeoutJob) statusMap() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	plan := t.plan
	if plan == nil {
		plan = &importPlan{}
	}
	return map[string]any{
		"phase":        t.phase,
		"message":      t.message,
		"progress":     t.progress,
		"total":        t.total,
		"new_count":    len(plan.files) - plan.fillCount,
		"fill_count":   plan.fillCount,
		"dup_count":    plan.dupCount,
		"other_count":  plan.otherCount,
		"trash_count":  plan.trashCount,
		"empty_count":  plan.emptyCount,
		"unsupported":  plan.unsupported,
		"failed_zips":  t.failedZips,
		"failed_files": t.failed,
		"unsaved_details": t.unsaved,
		"album_count":  plan.albumCount,
		"fav_count":    plan.favCount,
		"detail_count": plan.detailCount,
		"error":        t.errMsg,
	}
}

func (t *takeoutJob) begin(
	inputFolder, mediaFolder, exiftoolPath string,
	db *sql.DB, thumb *Thumbnailer, broker *Broker,
) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.phase != "idle" && t.phase != "done" && t.phase != "error" {
		return fmt.Errorf("import already in progress (phase: %s)", t.phase)
	}
	t.phase = "extracting"
	t.message = "Starting…"
	t.progress = 0
	t.total = 0
	t.errMsg = ""
	t.plan = nil
	t.failedZips = nil
	t.failed = nil
	t.unsaved = 0
	t.confirmCh = make(chan bool, 1)
	t.tempBase = ""

	go t.run(inputFolder, mediaFolder, exiftoolPath, db, thumb, broker)
	return nil
}

// busy reports whether an import has started and not finished, preview included.
func (t *takeoutJob) busy() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.phase != "idle" && t.phase != "done" && t.phase != "error"
}

func (t *takeoutJob) confirm() { t.answer(true) }
func (t *takeoutJob) cancel()  { t.answer(false) }

// answer passes on the user's decision; it only counts while the preview is shown.
func (t *takeoutJob) answer(ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.phase != "preview" {
		return
	}
	select {
	case t.confirmCh <- ok:
	default:
	}
}

func (t *takeoutJob) cleanup() {
	if t.tempBase != "" {
		os.RemoveAll(t.tempBase)
		t.tempBase = ""
	}
}

func (t *takeoutJob) fail(msg string) {
	log.Printf("takeout error: %s", msg)
	t.mu.Lock()
	t.phase = "error"
	t.errMsg = msg
	t.mu.Unlock()
	t.cleanup()
}

func (t *takeoutJob) set(phase, message string) {
	t.mu.Lock()
	t.phase = phase
	t.message = message
	t.mu.Unlock()
}

func (t *takeoutJob) step(progress, total int, message string) {
	t.mu.Lock()
	t.progress = progress
	t.total = total
	t.message = message
	t.mu.Unlock()
}

func (t *takeoutJob) run(
	inputFolder, mediaFolder, exiftoolPath string,
	db *sql.DB, thumb *Thumbnailer, broker *Broker,
) {
	// An import cut short by closing Harbor leaves its extracted photos behind.
	stale, _ := filepath.Glob(filepath.Join(os.TempDir(), takeoutTempPattern))
	for _, dir := range stale {
		os.RemoveAll(dir)
	}
	base, err := os.MkdirTemp("", takeoutTempPattern)
	if err != nil {
		t.fail("could not create temp directory: " + err.Error())
		return
	}
	t.tempBase = base

	// ── Phase 1: find and extract ZIPs ───────────────────────────────────────

	zips, err := findZips(inputFolder)
	if err != nil {
		t.fail("could not scan folder: " + err.Error())
		return
	}
	if len(zips) == 0 {
		t.fail("no ZIP files found in the selected folder")
		return
	}
	for i, z := range zips {
		name := filepath.Base(z)
		t.step(i+1, len(zips), fmt.Sprintf("Extracting %s (%d of %d)…", name, i+1, len(zips)))
		if err := extractZip(z, filepath.Join(base, exportName(name))); err != nil {
			log.Printf("takeout: %s failed: %v", name, err)
			t.mu.Lock()
			t.failedZips = append(t.failedZips, zipFailure{Name: name, Reason: err.Error()})
			t.mu.Unlock()
		}
	}

	// ── Phase 2: compare with the library ────────────────────────────────────

	t.set("processing", "Comparing with your library…")
	plan, err := planImport(base, mediaFolder, func(done, total int) {
		t.step(done, total, fmt.Sprintf("Comparing %d of %d with your library…", done, total))
	})
	if err != nil {
		t.fail("could not compare the photos: " + err.Error())
		return
	}
	log.Printf("takeout: %d to import (%d fill empty files, %d differ from a file with the same name and time), %d already in the library, %d in trash, %d empty in the export, unsupported %v, %d failed ZIPs",
		len(plan.files), plan.fillCount, plan.otherCount, plan.dupCount, plan.trashCount, plan.emptyCount, plan.unsupported, len(t.failedZips))

	t.mu.Lock()
	t.phase = "preview"
	t.message = ""
	t.plan = plan
	t.mu.Unlock()

	// ── Phase 3: wait for user to confirm or cancel ──────────────────────────

	if confirmed := <-t.confirmCh; !confirmed {
		t.set("idle", "")
		t.cleanup()
		return
	}

	// ── Phase 4: copy into the media folder and index ────────────────────────

	t.set("importing", "Starting…")
	et, err := newExiftool(exiftoolPath)
	if err != nil {
		t.fail("ExifTool could not start: " + err.Error())
		return
	}
	defer et.Close()
	removeEmptyFiles(db) // so a filled file is indexed as new

	added, filled := 0, 0
	for i, f := range plan.files {
		t.step(i+1, len(plan.files), fmt.Sprintf("Importing %d of %d…", i+1, len(plan.files)))
		dest, err := placeFile(f, mediaFolder)
		if err != nil {
			name := filepath.Base(f.src)
			log.Printf("takeout: cannot import %s: %v", name, err)
			t.mu.Lock()
			t.failed = append(t.failed, name+": "+err.Error())
			t.mu.Unlock()
			continue
		}
		if f.fill != "" {
			filled++
		} else {
			added++
		}
		indexFile(dest, et, db, thumb)
		if d := plan.details[f.src]; d != nil {
			plan.details[dest] = d
			delete(plan.details, f.src)
		}
	}
	for _, f := range plan.files {
		delete(plan.details, f.src) // could not be copied
	}

	t.set("importing", "Saving dates, albums, favourites and locations…")
	unsaved := 0
	for path, d := range plan.details {
		err := saveDetails(db, path, d)
		if errors.Is(err, sql.ErrNoRows) { // on disk, but not in the library yet
			indexFile(path, et, db, thumb)
			err = saveDetails(db, path, d)
		}
		if err != nil {
			log.Printf("takeout: cannot save the details of %s: %v", filepath.Base(path), err)
			unsaved++
		}
	}
	t.mu.Lock()
	t.unsaved = unsaved
	t.mu.Unlock()

	message := fmt.Sprintf("%d photos and videos added, %d empty files filled in.", added, filled)
	log.Printf("takeout: finished: %s %d failed, %d without their details", message, len(t.failed), unsaved)
	t.cleanup()
	t.set("done", message)
	broker.publish("index-done")
}

// findZips returns all .zip files in dir (non-recursive).
func findZips(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.ToLower(filepath.Ext(e.Name())) == ".zip" {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}
