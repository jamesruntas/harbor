package main

import (
	"log"
	"os"
	"path/filepath"
)

// failStart ends the server and says why. Harbor's window shows what follows
// "cannot start: ".
func failStart(format string, args ...any) {
	log.Fatalf("cannot start: "+format, args...)
}

// appDataDir returns (and creates if needed) %AppData%\Harbor.
// All mutable data lives here so the app can install to %ProgramFiles%
// without needing write access there after first install.
func appDataDir() string {
	base, err := os.UserConfigDir() // %AppData% on Windows
	if err != nil {
		failStart("Windows does not say where AppData is: %v", err)
	}
	dir := filepath.Join(base, "Harbor")
	if err := os.MkdirAll(dir, 0755); err != nil {
		failStart("The folder %s can't be created: %v", dir, err)
	}
	return dir
}
