package main

import (
	"fmt"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLightArgs(t *testing.T) {
	nvidia := []string{"-c:v", "hevc_nvenc"}
	hevc := videoInfo{seconds: 10, video: "hevc", pixels: "yuv420p", hevcTag: "hvc1", audio: "aac"}
	for _, c := range []struct {
		name    string
		info    videoInfo
		size    int64
		copied  bool
		hevcTag bool
	}{
		{"heavy", hevc, 20_000_000, false, true},
		{"light already", hevc, 1_000_000, true, true},
		{"light, but a format iPhones don't play", videoInfo{seconds: 10, video: "mpeg4", pixels: "yuv420p", audio: "mp3"}, 1_000_000, false, true},
		{"light H.264", videoInfo{seconds: 10, video: "h264", pixels: "yuv420p", audio: "aac"}, 1_000_000, true, false},
	} {
		args := lightArgs(c.info, "video.mov", c.size, nvidia)
		if slices.Contains(args, "copy") != c.copied || slices.Contains(args, "hevc_nvenc") == c.copied || slices.Contains(args, "hvc1") != c.hevcTag {
			t.Errorf("%s: %v", c.name, args)
		}
	}
}

func TestWithoutGraphicsCardTheOriginalIsSent(t *testing.T) {
	dir := t.TempDir()
	db := initDB(filepath.Join(dir, "test.db"))
	defer db.Close()
	source := filepath.Join(dir, "video.mov")
	os.WriteFile(source, []byte("video"), 0644)
	id := addMedia(t, db, source, "2024-01-01T10:00:00")
	mux := http.NewServeMux()
	registerLightVideoHandlers(mux, db, newLightVideos(filepath.Join(dir, "no-ffmpeg.exe"), filepath.Join(dir, "light"), db))

	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", fmt.Sprintf("/api/media/%d/play", id), nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), fmt.Sprint("/api/stream/", id)) {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/media/2/play", nil))
	if w.Code != 404 {
		t.Errorf("unknown video: %d", w.Code)
	}
}

// Runs only where HARBOR_TEST_FFMPEG names an ffmpeg.exe, and with a suitable graphics card.
func TestLightCopy(t *testing.T) {
	ffmpeg := os.Getenv("HARBOR_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("no FFmpeg")
	}
	dir := t.TempDir()
	db := initDB(filepath.Join(dir, "test.db"))
	defer db.Close()
	l := newLightVideos(ffmpeg, filepath.Join(dir, "light"), db)
	if l.videoEncoder() == nil {
		t.Skip("no suitable graphics card")
	}
	source := filepath.Join(dir, "video.mov")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=1440x1920:r=30:d=3", "-f", "lavfi", "-i", "sine=d=3",
		"-c:v", "libopenh264", "-b:v", "15M", "-pix_fmt", "yuv420p", "-c:a", "aac", source).CombinedOutput(); err != nil {
		t.Skipf("cannot make a test video: %s", out)
	}
	before, _ := os.ReadFile(source)
	id := addMedia(t, db, source, "2024-01-01T10:00:00")
	db.Exec(`UPDATE media SET duration = 3`)
	os.WriteFile(filepath.Join(l.dir, "999-1-1.mp4"), nil, 0644)
	os.WriteFile(filepath.Join(l.dir, "1-1-1.mp4.tmp"), nil, 0644)
	l.clean()
	if left, _ := os.ReadDir(l.dir); len(left) != 0 {
		t.Errorf("not cleaned: %v", left)
	}

	mux := http.NewServeMux()
	registerLightVideoHandlers(mux, db, l)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", fmt.Sprintf("/api/media/%d/play", id), nil))
	var answer struct{ URL string }
	json.Unmarshal(w.Body.Bytes(), &answer)
	if answer.URL != fmt.Sprintf("/api/media/%d/light", id) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	r := httptest.NewRequest("GET", answer.URL, nil)
	r.Header.Set("Range", "bytes=0-1")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != 206 || w.Header().Get("Content-Type") != "video/mp4" || w.Body.Len() != 2 {
		t.Errorf("part: %d %v", w.Code, w.Header())
	}

	made := l.find(id, source)
	info, err := probeVideo(ffmpeg, made)
	if err != nil || info.video != "hevc" || info.hevcTag != "hvc1" || info.seconds < 2.9 || info.seconds > 3.2 {
		t.Errorf("made %+v, %v", info, err)
	}
	data, _ := os.ReadFile(made)
	if index, media := bytes.Index(data, []byte("moov")), bytes.Index(data, []byte("mdat")); index < 0 || index > media {
		t.Errorf("the index is not in front: %d, %d", index, media)
	}
	if after, _ := os.ReadFile(source); !bytes.Equal(before, after) {
		t.Error("the original changed")
	}
	if n := l.makeMissing(); n != 0 {
		t.Errorf("made %d again", n)
	}

	m := &mediaRemover{db: db, light: l, trash: os.Remove}
	if err := m.remove(id); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(l.dir); len(left) != 0 {
		t.Errorf("left after deleting: %v", left)
	}
}
