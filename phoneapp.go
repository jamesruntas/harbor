package main

import (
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
	"time"
)

// The iPhone app is not in the App Store: Expo on this PC sends it to Expo Go on the
// phone. Harbor runs Expo itself if settings.json says where the app's code is.
const expoPort = "8081"

// startPhoneApp waits for the server, then starts Expo if it is set up.
func (a *App) startPhoneApp() {
	var settings struct {
		Dir string `json:"iphone_app_dir"`
	}
	if err := json.Unmarshal([]byte(a.GetSettings()), &settings); err != nil || settings.Dir == "" {
		return
	}
	a.setPhoneApp("")
	if expoRunning() {
		log.Print("iPhone app: Expo is already running")
		return
	}
	if err := a.startExpo(settings.Dir); err != nil {
		log.Printf("iPhone app: %v", err)
		a.setPhoneApp(err.Error())
	}
}

func (a *App) startExpo(dir string) error {
	node, err := exec.LookPath("node")
	if err != nil {
		return fmt.Errorf("Node.js is not installed")
	}
	cli := filepath.Join(dir, "node_modules", "expo", "bin", "cli")
	if _, err := os.Stat(cli); err != nil {
		return fmt.Errorf("Expo was not found in %s. Run npm install there", dir)
	}

	cmd := exec.Command(node, cli, "start", "--port", expoPort)
	cmd.Dir = dir
	// Expo must not get a fixed address: it then sends the phone to the one it came by,
	// at home or through Tailscale.
	if config, err := os.UserConfigDir(); err == nil {
		if f, err := os.Create(filepath.Join(config, "Harbor", "iphone-app.log")); err == nil {
			defer f.Close() // Expo has its own handle to it
			cmd.Stdout, cmd.Stderr = f, f
		}
	}

	job, err := startHidden(cmd)
	if err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		endJob(job)
		return nil
	}
	a.expoJob = job
	go cmd.Wait()
	return nil
}

// phoneAppURLs returns what opens the app in Expo Go: at home, and from anywhere
// through Tailscale. The second is empty if this PC is not connected to Tailscale.
func (a *App) phoneAppURLs() (home, away string) {
	var pairing struct {
		LanURL       string `json:"lan_url"`
		TailscaleURL string `json:"tailscale_url"`
	}
	json.Unmarshal([]byte(a.GetPairing()), &pairing)
	expo := func(address string) string {
		u, err := url.Parse(address)
		if err != nil || u.Hostname() == "" {
			return ""
		}
		return "exp://" + u.Hostname() + ":" + expoPort
	}
	return expo(pairing.LanURL), expo(pairing.TailscaleURL)
}

func expoRunning() bool {
	client := http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + expoPort + "/status")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1000))
	return strings.Contains(string(body), "packager-status:running")
}

func (a *App) setPhoneApp(problem string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.phoneAppOn, a.phoneAppErr = true, problem
}

// GetPhoneApp tells whether the iPhone app can be opened, as a JSON string:
// {"on","running","url","remote_url","error"}. "on" is false if it is not set up on this PC.
func (a *App) GetPhoneApp() string {
	a.mu.Lock()
	on, problem := a.phoneAppOn, a.phoneAppErr
	a.mu.Unlock()
	home, away := a.phoneAppURLs()
	out, _ := json.Marshal(map[string]any{
		"on":         on,
		"running":    on && problem == "" && expoRunning(),
		"url":        home,
		"remote_url": away,
		"error":      problem,
	})
	return string(out)
}
