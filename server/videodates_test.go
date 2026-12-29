package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func fields(kv ...string) func(string) string {
	m := map[string]string{}
	for i := 0; i < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return func(key string) string { return m[key] }
}

func newYork(t *testing.T) {
	t.Helper()
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	before := time.Local
	time.Local = zone
	t.Cleanup(func() { time.Local = before })
}

func TestDateTaken(t *testing.T) {
	newYork(t)
	cases := []struct {
		name, file string
		get        func(string) string
		want       string
	}{
		{"winter, last evening of the year", "a.mp4", fields("CreateDate", "2024:01:01 02:30:00"), "2023:12:31 21:30:00"},
		{"summer", "a.MOV", fields("CreateDate", "2024:07:01 02:30:00"), "2024:06:30 22:30:00"},
		{"filmed in another time zone", "a.mov", fields("CreateDate", "2024:07:01 02:30:00", "CreationDate", "2024:06:30 19:30:00-07:00"), "2024:06:30 19:30:00"},
		{"exported later", "a.mov", fields("CreateDate", "2025:03:01 12:00:00", "CreationDate", "2024:06:30 19:30:00-04:00"), "2024:06:30 19:30:00"},
		{"creation date in UTC", "a.mov", fields("CreateDate", "2025:03:01 12:00:00", "CreationDate", "2024:07:01 02:30:00Z"), "2024:06:30 22:30:00"},
		{"has a local date", "a.mp4", fields("CreateDate", "2024:07:01 02:30:00", "DateTimeOriginal", "2024:06:30 22:30:00"), "2024:06:30 22:30:00"},
		{"unknown", "a.mp4", fields("CreateDate", "0000:00:00 00:00:00"), ""},
		{"photo", "a.heic", fields("CreateDate", "2024:07:01 02:30:00"), "2024:07:01 02:30:00"},
		{"photo with a date of its own", "a.jpg", fields("CreateDate", "2024:07:01 02:30:00", "DateTimeOriginal", "2024:06:01 10:00:00"), "2024:06:01 10:00:00"},
	}
	for _, c := range cases {
		if got := dateTaken(c.file, c.get); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for text, want := range map[string]float64{
		"39.68 s": 39.68, "0:13:20": 800, "1:02:03": 3723, "0:01:05 (approx)": 65, "1 days 2:00:00": 93600, "0 s": 0, "": 0, "unknown": 0,
	} {
		if got := parseDuration(text); got != want {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
}

// With HARBOR_TEST_EXIFTOOL and HARBOR_TEST_FFMPEG, corrects a library with real files.
func TestUpdateVideos(t *testing.T) {
	exif, ffmpeg := os.Getenv("HARBOR_TEST_EXIFTOOL"), os.Getenv("HARBOR_TEST_FFMPEG")
	if exif == "" || ffmpeg == "" {
		t.Skip("needs ExifTool and FFmpeg")
	}
	newYork(t)
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.mp4")
	runTool(t, ffmpeg, "-y", "-f", "lavfi", "-i", "testsrc=duration=3:size=64x64:rate=10",
		"-metadata", "creation_time=2024-01-01T02:30:00Z", clip)
	db := initDB(filepath.Join(dir, "test.db"))
	defer db.Close()
	old := addMedia(t, db, clip, "2024:01:01 02:30:00")
	other := filepath.Join(dir, "other.mp4")
	data, _ := os.ReadFile(clip)
	os.WriteFile(other, data, 0644)
	google := addMedia(t, db, other, "2019:05:05 10:00:00")
	missing := addMedia(t, db, filepath.Join(dir, "gone.mp4"), "2020:01:01 00:00:00")

	et, err := newExiftool(exif)
	if err != nil {
		t.Fatal(err)
	}
	defer et.Close()
	for range 2 { // the second time must change nothing
		updateVideos(et, db, ffmpeg)
		for id, want := range map[int64]string{old: "2023:12:31 21:30:00", google: "2019:05:05 10:00:00", missing: "2020:01:01 00:00:00"} {
			var date string
			var duration *float64
			db.QueryRow(`SELECT date_taken, duration FROM media WHERE id = ?`, id).Scan(&date, &duration)
			if date != want {
				t.Errorf("%d: got %s, want %s", id, date, want)
			}
			if id == missing && duration != nil {
				t.Error("a missing file must be looked at again")
			}
			if id != missing && (duration == nil || *duration < 2.5 || *duration > 3.5) {
				t.Errorf("%d: wrong length", id)
			}
		}
	}
}

func runTool(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
}
