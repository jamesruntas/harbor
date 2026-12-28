package main

// go-sqlite3 forces linking through gcc, and TDM-GCC leaves debug sections in the
// binary that make Windows reject it as "not a valid Win32 application". Stripping
// them here means a plain `go build` produces a server.exe that runs.

// #cgo LDFLAGS: -Wl,-s
import "C"
