package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

var errBackupInside = errors.New("The backup folder can't be the photo folder or a folder inside it. Choose one on another drive.")

// BackupState describes the last successful backup. It is persisted to
// backup_state.json across server restarts.
type BackupState struct {
	LastBackupAt string `json:"last_backup_at"` // RFC3339, empty if never backed up
	Source       string `json:"source"`
	Dest         string `json:"dest"`
	LastID       int64  `json:"last_id"`     // the newest library entry when it began
	EmptyFiles   int    `json:"empty_files"` // left out because they were 0 bytes
}

// backupJob manages the single background Robocopy job.
type backupJob struct {
	mu        sync.Mutex
	status    string // "idle" | "running" | "done" | "error"
	errMsg    string
	src, dest string // of the running or last backup
	stateFile string
	state     BackupState
	db        *sql.DB
}

func newBackupJob(dataDir string, db *sql.DB) *backupJob {
	b := &backupJob{
		db:        db,
		status:    "idle",
		stateFile: filepath.Join(dataDir, "backup_state.json"),
	}
	if raw, err := os.ReadFile(b.stateFile); err == nil {
		json.Unmarshal(raw, &b.state) //nolint — best effort
	}
	return b
}

func (b *backupJob) persistState() {
	raw, _ := json.MarshalIndent(b.state, "", "  ")
	os.WriteFile(b.stateFile, raw, 0644) //nolint — best effort
}

// start launches Robocopy in the background. Returns an error if already running, or if
// the backup would copy itself.
func (b *backupJob) start(src, dest string, broker *Broker) error {
	if isInside(dest, src) {
		return errBackupInside
	}
	b.mu.Lock()
	if b.status == "running" {
		b.mu.Unlock()
		return fmt.Errorf("backup already running")
	}
	b.status = "running"
	b.errMsg = ""
	b.src, b.dest = src, dest
	b.mu.Unlock()

	go func() {
		// Photos that arrive from now on may miss this backup, so they count as new.
		var lastID int64
		if err := b.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM media`).Scan(&lastID); err != nil {
			log.Printf("backup: %v", err)
		}
		empty := countEmptyFiles(src)

		// /E   = copy subdirs including empty  (NEVER /MIR — MIR deletes files not in src)
		// /MIN:1 = leave out 0-byte files. One that was a photo before must not replace
		// the good copy in the backup.
		// /R:1 /W:1 = one retry, one-second wait between retries
		// /NP /NDL /NFL = suppress per-file progress noise in the log
		args := []string{src, dest, "/E", "/MIN:1", "/R:1", "/W:1", "/NP", "/NDL", "/NFL"}
		// Closing Harbor's window ends everything it started, but a backup may finish.
		cmd := exec.Command("robocopy", args...)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
		out, err := cmd.CombinedOutput()
		if cmd.Process == nil {
			// Not allowed when something else than the window started the server.
			cmd = exec.Command("robocopy", args...)
			out, err = cmd.CombinedOutput()
		}
		exitCode := -1 // Robocopy did not run
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}

		b.mu.Lock()
		// Robocopy exit codes 0-7 = success variants; 8+ = at least one error
		if exitCode < 0 || exitCode >= 8 {
			b.status = "error"
			b.errMsg = robocopyError(string(out))
			if exitCode < 0 && err != nil {
				b.errMsg = err.Error()
			}
			log.Printf("backup: failed: %s", b.errMsg)
		} else {
			b.status = "done"
			b.state = BackupState{
				LastBackupAt: time.Now().UTC().Format(time.RFC3339),
				Source:       src,
				Dest:         dest,
				LastID:       lastID,
				EmptyFiles:   empty,
			}
			b.persistState()
		}
		b.mu.Unlock()

		log.Printf("backup: robocopy finished (exit=%d)", exitCode)
		broker.publish("backup-done")
	}()

	return nil
}

// statusMap describes the backup of src in dest. A backup of other folders says nothing
// about these, so it counts as none.
func (b *backupJob) statusMap(src, dest string) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	status, errMsg := b.status, b.errMsg
	if status != "running" && !(sameFolder(b.src, src) && sameFolder(b.dest, dest)) {
		status, errMsg = "idle", ""
	}
	state := b.state
	added, elsewhere := 0, 0
	if sameFolder(state.Source, src) && sameFolder(state.Dest, dest) {
		added, elsewhere = b.notBackedUp(src, state.LastID)
	} else {
		state = BackupState{}
	}
	return map[string]any{
		"status":         status,
		"error":          errMsg,
		"last_backup_at": state.LastBackupAt,
		"new_files":      added,     // came after the last backup
		"other_files":    elsewhere, // in the library, but not in the photo folder
		"empty_files":    state.EmptyFiles,
	}
}

// notBackedUp counts the photos and videos in the library that the backup lacks: those
// newer than it, and those in another folder than the one it copies.
func (b *backupJob) notBackedUp(src string, lastID int64) (added, elsewhere int) {
	prefix := strings.TrimRight(filepath.Clean(src), `\`) + `\`
	err := b.db.QueryRow(`SELECT COALESCE(SUM(inside AND id > ?), 0), COALESCE(SUM(NOT inside), 0)
		FROM (SELECT id, substr(path, 1, ?) = ? COLLATE NOCASE AS inside FROM media WHERE missing = 0)`,
		lastID, utf8.RuneCountInString(prefix), prefix).Scan(&added, &elsewhere)
	if err != nil {
		log.Printf("backup: cannot count new photos: %v", err)
	}
	return added, elsewhere
}

// countEmptyFiles counts the photos and videos in folder that are 0 bytes.
func countEmptyFiles(folder string) int {
	n := 0
	filepath.WalkDir(folder, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !supportedExts[strings.ToLower(filepath.Ext(path))] {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Size() == 0 {
			n++
		}
		return nil
	})
	return n
}

func sameFolder(a, b string) bool {
	return a != "" && b != "" && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// isInside reports whether folder is parent or lies in it, also through a link or under
// another drive letter. folder need not exist yet.
func isInside(folder, parent string) bool {
	f := strings.ToLower(strings.TrimRight(realPath(folder), `\`)) + `\`
	p := strings.ToLower(strings.TrimRight(realPath(parent), `\`)) + `\`
	return strings.HasPrefix(f, p)
}

// realPath returns where a path really leads. Of one that does not exist, the part that
// does is followed.
func realPath(path string) string {
	path, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	rest := ""
	for dir := path; ; {
		if real, err := finalPath(dir); err == nil {
			return filepath.Join(real, rest)
		}
		up := filepath.Dir(dir)
		if up == dir {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = up
	}
}

// finalPath asks Windows for the path of an existing file or folder without any links.
func finalPath(path string) (string, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil {
		return "", err
	}
	real := windows.UTF16ToString(buf[:n])
	if rest, ok := strings.CutPrefix(real, `\\?\UNC\`); ok {
		return `\\` + rest, nil
	}
	return strings.TrimPrefix(real, `\\?\`), nil
}

// listDrives returns all drive roots (e.g. ["C:\\", "D:\\"]) that currently exist on Windows.
func listDrives() []string {
	var drives []string
	for c := 'A'; c <= 'Z'; c++ {
		d := string(c) + ":\\"
		if _, err := os.Stat(d); err == nil {
			drives = append(drives, d)
		}
	}
	return drives
}

// robocopyFault is how Robocopy reports a problem, in any language of Windows:
// "… ERROR 5 (0x00000005) Copying File C:\Photos\a.jpg", with the reason on the next line.
var robocopyFault = regexp.MustCompile(`\d+ \(0x[0-9A-Fa-f]{8}\) (.+)`)

// robocopyError returns the last problem in Robocopy's output.
func robocopyError(out string) string {
	lines := strings.Split(out, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		m := robocopyFault.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		fault := strings.TrimSpace(m[1])
		if i+1 < len(lines) {
			if reason := strings.TrimSpace(lines[i+1]); reason != "" {
				fault += ": " + reason
			}
		}
		return fault
	}
	return "Robocopy reported a problem but gave no reason"
}
