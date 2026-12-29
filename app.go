package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows"
)

const serverBase = "http://127.0.0.1:4242"

type App struct {
	ctx   context.Context
	http  *http.Client  // for the server; waits until it has started
	ready chan struct{} // closed when the server answers, or will not start

	serverJob windows.Handle

	mu          sync.Mutex
	closed      bool
	expoJob     windows.Handle
	phoneAppOn  bool
	phoneAppErr string
}

func newApp() *App {
	a := &App{ready: make(chan struct{})}
	a.http = &http.Client{Transport: afterStart{a.ready}}
	return a
}

// afterStart holds requests back until the server has started. The window opens
// sooner than that, and without this it would show an empty library and no settings.
type afterStart struct{ ready <-chan struct{} }

func (t afterStart) RoundTrip(r *http.Request) (*http.Response, error) {
	select {
	case <-t.ready:
		return http.DefaultTransport.RoundTrip(r)
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
}

// findServerBinary looks for the server binary next to the running executable
// (installed), or in the server/ folder of the project: relative to the working
// directory, or to build/bin where the window is built.
func findServerBinary() (string, error) {
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), "server.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
		candidate = filepath.Join(filepath.Dir(exe), "..", "..", "server", "server.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		candidate := filepath.Join(cwd, "server", "server.exe")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("server binary not found — build it first: cd server && go build -o server.exe .")
}

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	go func() {
		a.startServer()
		close(a.ready)
		a.startPhoneApp()
	}()
}

// How long the server may take to start. It checks the whole library first.
const serverStartTimeout = 60 * time.Second

// startServer starts the server and returns when it answers. Its messages are in
// server.log.
func (a *App) startServer() {
	if serverAnswers() {
		log.Print("startup: the server is already running")
		return
	}
	bin, err := findServerBinary()
	if err != nil {
		log.Printf("startup: %v", err)
		return
	}

	cmd := exec.Command(bin)
	cmd.Dir = filepath.Dir(bin)
	job, err := startHidden(cmd)
	if err != nil {
		log.Printf("startup: failed to start server: %v", err)
		return
	}
	a.mu.Lock()
	if a.closed {
		endJob(job)
	} else {
		a.serverJob = job
	}
	a.mu.Unlock()

	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	timeout := time.After(serverStartTimeout)
	for !serverAnswers() {
		select {
		case <-ended:
			log.Print("startup: the server stopped, see server.log")
			return
		case <-timeout:
			log.Print("startup: the server does not answer")
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	log.Printf("startup: server started (pid %d)", cmd.Process.Pid)
}

func serverAnswers() bool {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(serverBase + "/api/index/status")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	endJob(a.expoJob)
	endJob(a.serverJob)
}

// PickFolder opens a native OS folder picker dialog and returns the selected path.
func (a *App) PickFolder() string {
	path, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "Select Folder",
	})
	if err != nil || path == "" {
		return ""
	}
	// Normalise to Windows backslash separator.
	return filepath.FromSlash(strings.ReplaceAll(path, "/", "\\"))
}

// GetSettings returns the server's current settings as a JSON string.
func (a *App) GetSettings() string {
	resp, err := a.http.Get(serverBase + "/api/settings")
	if err != nil {
		return `{"error":"server unreachable"}`
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// SaveSettings sends updated settings to the server and returns the saved state.
// Expects a JSON string matching the Settings struct: {"media_folder":"...","tools_dir":"..."}.
func (a *App) SaveSettings(jsonStr string) string {
	resp, err := a.http.Post(
		serverBase+"/api/settings",
		"application/json",
		strings.NewReader(jsonStr),
	)
	if err != nil {
		return fmt.Sprintf(`{"error":"%v"}`, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// GetPairing returns what the iPhone app needs to connect, as the JSON string that
// goes into the pairing QR code: {"lan_url","tailscale_url","token"}.
func (a *App) GetPairing() string {
	resp, err := a.http.Get(serverBase + "/api/pairing")
	if err != nil {
		return `{"error":"server unreachable"}`
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(body))
}

// GetMonths returns the list of year/month buckets as a JSON string.
func (a *App) GetMonths() string {
	resp, err := a.http.Get(serverBase + "/api/months")
	if err != nil {
		return "[]"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// CallServer sends one request to the server and returns the JSON answer. Errors come
// back as {"error": "..."}. The page can't do this itself: it runs at another address.
func (a *App) CallServer(method, path, body string) string {
	fail := func(message string) string {
		answer, _ := json.Marshal(map[string]string{"error": message})
		return string(answer)
	}
	if !strings.HasPrefix(path, "/api/") {
		return fail("not a Harbor request")
	}
	req, err := http.NewRequest(method, serverBase+path, strings.NewReader(body))
	if err != nil {
		return fail(err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.http.Do(req)
	if err != nil {
		return fail("Harbor's server does not answer.")
	}
	defer resp.Body.Close()
	answer, err := io.ReadAll(resp.Body)
	if err != nil {
		return fail(err.Error())
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fail(strings.TrimSpace(string(answer)))
	}
	return string(answer)
}

// StartTakeout begins a Google Takeout import from a folder of ZIPs.
func (a *App) StartTakeout(folder string) string {
	body := strings.NewReader(`{"folder":"` + strings.ReplaceAll(folder, `\`, `\\`) + `"}`)
	resp, err := a.http.Post(serverBase+"/api/takeout/start", "application/json", body)
	if err != nil {
		return fmt.Sprintf(`{"error":"%v"}`, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// GetTakeoutStatus returns the current takeout job state as a JSON string.
func (a *App) GetTakeoutStatus() string {
	resp, err := a.http.Get(serverBase + "/api/takeout/status")
	if err != nil {
		return `{"phase":"error","error":"server unreachable"}`
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// ConfirmTakeout approves the import preview and starts copying files.
func (a *App) ConfirmTakeout() string {
	resp, err := a.http.Post(serverBase+"/api/takeout/confirm", "", nil)
	if err != nil {
		return fmt.Sprintf(`{"error":"%v"}`, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// CancelTakeout cancels the import at the preview stage and cleans up.
func (a *App) CancelTakeout() string {
	resp, err := a.http.Post(serverBase+"/api/takeout/cancel", "", nil)
	if err != nil {
		return fmt.Sprintf(`{"error":"%v"}`, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// GetMovies returns one page of indexed movies as a JSON string.
func (a *App) GetMovies(offset int) string {
	resp, err := a.http.Get(fmt.Sprintf("%s/api/movies?offset=%d", serverBase, offset))
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// IndexMovies triggers the server to scan the configured movies folder.
func (a *App) IndexMovies() string {
	resp, err := a.http.Post(serverBase+"/api/movies/index", "", nil)
	if err != nil {
		return fmt.Sprintf(`{"error":"%v"}`, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// GetMoviesStatus returns the current movie indexing job state as a JSON string.
func (a *App) GetMoviesStatus() string {
	resp, err := a.http.Get(serverBase + "/api/movies/index/status")
	if err != nil {
		return `{"status":"error","error":"server unreachable"}`
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// IndexFolder triggers the server to index a folder.
func (a *App) IndexFolder(path string) string {
	resp, err := a.http.PostForm(serverBase+"/api/index", url.Values{"path": {path}})
	if err != nil {
		return fmt.Sprintf("Error: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// GetIndexStatus returns the current indexing job state as a JSON string.
func (a *App) GetIndexStatus() string {
	resp, err := a.http.Get(serverBase + "/api/index/status")
	if err != nil {
		return `{"status":"error","error":"server unreachable"}`
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return string(body)
}

// GetBackupDrives returns the list of drive roots as a JSON array.
func (a *App) GetBackupDrives() string {
	resp, err := a.http.Get(serverBase + "/api/backup/drives")
	if err != nil {
		return "[]"
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// GetBackupStatus returns the current backup job state as a JSON string.
func (a *App) GetBackupStatus() string {
	resp, err := a.http.Get(serverBase + "/api/backup/status")
	if err != nil {
		return `{"status":"error","error":"server unreachable"}`
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// StartBackup triggers a Robocopy backup from media_folder to backup_dest.
func (a *App) StartBackup() string {
	resp, err := a.http.Post(serverBase+"/api/backup/start", "", nil)
	if err != nil {
		return fmt.Sprintf(`{"error":"%v"}`, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
