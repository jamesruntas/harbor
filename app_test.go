package main

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestWhyTheServerStopped(t *testing.T) {
	for script, want := range map[string]string{
		`echo 2026/01/02 03:04:05 cannot start: Port 4242 is in use.>&2& exit 1`: "Port 4242 is in use.",
		`echo 2026/01/02 03:04:05 something else>&2& exit 1`:                     "stopped unexpectedly",
	} {
		messages := &lastMessages{}
		cmd := exec.Command("cmd", "/c", script)
		cmd.Stderr = messages
		cmd.WaitDelay = 2 * time.Second
		job, err := startHidden(cmd)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Wait()
		endJob(job)
		if got := messages.reason(); !strings.Contains(got, want) {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	long := &lastMessages{}
	for range 5000 {
		long.Write([]byte("a line of messages\n"))
	}
	long.Write([]byte("cannot start: x"))
	if len(long.text) > 8<<10 || long.reason() != "x" {
		t.Errorf("kept %d bytes, %q", len(long.text), long.reason())
	}
}
