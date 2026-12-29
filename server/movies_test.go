package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func files(rels ...string) []movieFile {
	var out []movieFile
	for i, r := range rels {
		out = append(out, movieFile{ID: int64(i + 1), Rel: r})
	}
	return out
}

// outline writes a catalog as short lines that are easy to compare.
func outline(titles []*catalogTitle) string {
	var b strings.Builder
	line := func(e catalogItem) string {
		s := e.Title
		if e.numbered {
			s = fmt.Sprintf("%d %s", e.Number, s)
		}
		if e.Last > 0 {
			s = fmt.Sprintf("%d-%d %s", e.Number, e.Last, e.Title)
		}
		if e.Group != "" {
			s = e.Group + ": " + s
		}
		return s
	}
	for _, t := range titles {
		fmt.Fprintf(&b, "%s %s", t.Kind, t.Title)
		if t.Year > 0 {
			fmt.Fprintf(&b, " (%d)", t.Year)
		}
		b.WriteString("\n")
		for _, s := range t.Seasons {
			for _, e := range s.Episodes {
				fmt.Fprintf(&b, "  S%d %s\n", s.Number, line(e))
			}
		}
		for _, e := range t.Extras {
			fmt.Fprintf(&b, "  + %s\n", line(e))
		}
	}
	return b.String()
}

func TestBuildCatalog(t *testing.T) {
	for name, c := range map[string]struct {
		in   []movieFile
		want string
	}{
		"season folders and extras": {files(
			"Harbor Lights Season 1, 2 & 3 + Extras DVDRip/Season 1/Harbor Lights Season 1 Episode 00 - Pilot.avi",
			"Harbor Lights Season 1, 2 & 3 + Extras DVDRip/Season 1/Harbor Lights Season 1 Episode 02 - The Buoy.avi",
			"Harbor Lights Season 1, 2 & 3 + Extras DVDRip/Season 2/Harbor Lights Season 2 720p [grp]/Harbor Lights S02E01 Fog!.mkv",
			"Harbor Lights Season 1, 2 & 3 + Extras DVDRip/Extras/Harbor Lights Extra - Interviews - The Crew (Part 10).avi",
			"Harbor Lights Season 1, 2 & 3 + Extras DVDRip/Extras/Harbor Lights Extra - Interviews - The Crew (Part 2).avi",
			"Harbor Lights Season 1, 2 & 3 + Extras DVDRip/Extras/Harbor Lights Extra - A Day Out.avi",
		), "show Harbor Lights\n  S1 0 Pilot\n  S1 2 The Buoy\n  S2 1 Fog!\n  + A Day Out\n  + Interviews: The Crew (Part 2)\n  + Interviews: The Crew (Part 10)\n"},
		"one show in differently spelled folders": {files(
			"Salt & Pepper/2019-12-03 19-39-48.mp4",
			"Salt & Pepper/2019-11-25 18-47-33.mp4",
			"Salt & Pepper/S4-1.mp4",
			"Salt & Pepper/Salt.and.Pepper.S04E06/Salt.and.Pepper.S04E06.1080p.WEBRip.x264-GRP.mkv",
			"Salt And Pepper Season 1/salt.and.pepper.2014.s01e06.the.ship-shape!.720p.hdtv.x264.mkv",
			"Salt And Pepper Season 1/salt.and.pepper.2014.s01e10.potion.#9.720p.hdtv.x264.mkv",
		), "show Salt and Pepper\n  S1 6 The Ship-Shape!\n  S1 10 Potion #9\n  S4 1 \n  S4 6 \n  + Recorded Nov 25, 2019\n  + Recorded Dec 3, 2019\n"},
		"double episodes and specials": {files(
			"Tides/Tides.Complete.Series-720p.x264-[grp]/Specials/S00E121.The.Tides.Story.mkv",
			"Tides/Tides.Complete.Series-720p.x264-[grp]/Specials/S00E128.Tides.Interview-Long.Rope (Low quality).mkv",
			"Tides/Tides.Complete.Series-720p.x264-[grp]/Season 4/Tides.S04E05.the.Mr.Fox.720p.x264-[grp].mkv",
			"Tides/Tides.Complete.Series-720p.x264-[grp]/Season 4/Tides.S04E03E04.The.Ebb.The.Flow.720p.x264-[grp].mkv",
		), "show Tides\n  S4 3-4 The Ebb The Flow\n  S4 5 The Mr Fox\n  S0 121 The Tides Story\n  S0 128 Tides Interview-Long Rope (Low quality)\n"},
		"numbers only within season folders": {files(
			"TV Shows/Lighthouse/Season 02/03 - Storm.mkv", "TV Shows/Lighthouse/Season 02/1. Calm.mkv", "TV Shows/Lighthouse/2x02 Wind.mkv",
		), "show Lighthouse\n  S2 1 Calm\n  S2 2 Wind\n  S2 3 Storm\n"},
		"movies": {files(
			"Movies/The Long Pier (1999) [1080p]/pier.mkv", "Movies/The Long Pier (1999) [1080p]/Extras/Making Of.mkv",
			"Anchor.2049.2017.1080p.BluRay.x264.mkv", "A Complete Sailor (2024).mp4", "2001.A.Sea.Odyssey.1968.mkv",
			"Trilogy/First Wave (2001).mkv", "Trilogy/Second Wave (2003).mkv",
		), "movie 2001 A Sea Odyssey (1968)\nmovie Anchor 2049 (2017)\nmovie A Complete Sailor (2024)\nmovie First Wave (2001)\nmovie The Long Pier (1999)\n  + Making Of\nmovie Second Wave (2003)\n"},
		"episodes without a folder": {files("Dockside.S01E01.Ropes.mkv", "Dockside.S01E02.Knots.mkv"),
			"show Dockside\n  S1 1 Ropes\n  S1 2 Knots\n"},
	} {
		if got := outline(buildCatalog(c.in)); got != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, c.want)
		}
	}
}

func TestAddCovers(t *testing.T) {
	titles := buildCatalog(files(
		"Tides/Season 1/Tides S01E01.mkv", "Tides/Season 2/Tides S02E01.mkv", "Tides/Specials/S00E01.mkv",
		"Salt Season 1/salt.s01e01.mkv", "Pier (1999)/Pier.mkv", "Plain/Plain S01E01.mkv",
	))
	cover := func(rel string, w, h int) coverFile {
		return coverFile{Path: rel, Rel: rel, Version: "v", Width: w, Height: h}
	}
	addCovers(titles, []coverFile{
		cover("Tides/banner-combo.jpg", 1000, 500), cover("Tides/cover.jpg", 700, 400),
		cover("Tides/Specials/cover-specials.jpg", 400, 600), cover("Tides/Season 2/cover-season2.jpg", 400, 600), cover("Tides/Season 1/cover-season1.jpg", 400, 600),
		cover("Salt Season 1/salt.s01e00.cover.jpg", 1600, 900),
		cover("Pier (1999)/poster.jpg", 400, 600), cover("Unknown/poster.jpg", 400, 600),
	})
	got := map[string]string{}
	for _, c := range titles {
		got[c.Title] = c.poster + "|" + c.backdrop
		for _, s := range c.Seasons {
			got[c.Title] += "|" + s.cover
		}
	}
	for title, want := range map[string]string{
		"Tides": "Tides/Season 1/cover-season1.jpg|Tides/cover.jpg|Tides/Season 1/cover-season1.jpg|Tides/Season 2/cover-season2.jpg|Tides/Specials/cover-specials.jpg",
		"Salt":  "|Salt Season 1/salt.s01e00.cover.jpg|",
		"Pier":  "Pier (1999)/poster.jpg|",
		"Plain": "||",
	} {
		if got[title] != want {
			t.Errorf("%s: got %s, want %s", title, got[title], want)
		}
	}
}

func TestChoosePlayMode(t *testing.T) {
	h264 := videoInfo{video: "h264", pixels: "yuv420p", audio: "aac"}
	with := func(change func(*videoInfo)) videoInfo { v := h264; change(&v); return v }
	for _, c := range []struct {
		v    videoInfo
		ext  string
		size int64
		want playMode
	}{
		{h264, ".mp4", 1, playOriginal},
		{h264, ".MKV", 1, playRemux},
		{h264, ".mkv", maxRemuxSize + 1, playConvert},
		{h264, ".avi", 1, playConvert},
		{with(func(v *videoInfo) { v.audio = "ac3" }), ".mkv", 1, playRemux},
		{with(func(v *videoInfo) { v.audio = "dts" }), ".mkv", 1, playConvert},
		{with(func(v *videoInfo) { v.audio = "" }), ".mkv", 1, playRemux},
		{with(func(v *videoInfo) { v.pixels = "yuv420p10le" }), ".mkv", 1, playConvert},
		{videoInfo{video: "hevc", pixels: "yuv420p10le", audio: "aac"}, ".mp4", 1, playRemux},
		{videoInfo{video: "hevc", pixels: "yuv420p10le", audio: "aac", hevcTag: "hvc1"}, ".mp4", 1, playOriginal},
		{videoInfo{video: "mpeg4", pixels: "yuv420p", audio: "mp3"}, ".avi", 1, playConvert},
	} {
		if got := choosePlayMode(c.v, c.ext, c.size); got != c.want {
			t.Errorf("%+v %s: got %d, want %d", c.v, c.ext, got, c.want)
		}
	}
	v := parseProbe("  Duration: 00:29:46.32, start: 0.000000, bitrate: 1091 kb/s\n" +
		"  Stream #0:0(eng): Video: mpeg4 (Advanced Simple Profile) (XVID / 0x44495658), yuv420p, 576x432 [SAR 1:1 DAR 4:3]\n" +
		"  Stream #0:1[0x2](eng): Audio: mp3 (mp3float) (U[0][0][0] / 0x0055), 48000 Hz\n")
	if v != (videoInfo{seconds: 1786.32, video: "mpeg4", audio: "mp3", pixels: "yuv420p"}) {
		t.Errorf("probe: %+v", v)
	}
}

func TestPlaylistCoversTheWholeVideo(t *testing.T) {
	for _, seconds := range []float64{0.4, 5, 6, 6.5, 13, 1786.32} {
		text := string(playlist(seconds))
		if n := strings.Count(text, ".ts"); n != pieceCount(seconds) || !strings.HasSuffix(text, "#EXT-X-ENDLIST\n") {
			t.Errorf("%v seconds: %d pieces, want %d", seconds, n, pieceCount(seconds))
		}
		if missing := seconds - float64(pieceCount(seconds)*pieceSeconds); missing > 1 {
			t.Errorf("%v seconds: %v left out", seconds, missing)
		}
	}
}

func TestOnlyPlayAddressesSkipTheToken(t *testing.T) {
	h := AuthMiddleware("secret", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	key := strings.Repeat("a1", 16)
	for path, want := range map[string]int{
		"/play/" + key + "/index.m3u8":              200,
		"/play/" + key + "/12.ts":                   200,
		"/play/" + key + "/../../api/settings":      401,
		"/play/" + key + "/x.ts/../../api/settings": 401,
		"/play/short/index.m3u8":                    401,
		"/play/../api/settings":                     401,
		"/api/movies/library":                       401,
		"/api/movies/1/play":                        401,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.URL.Path, r.RemoteAddr = path, "192.168.1.20:5000"
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("%s: got %d, want %d", path, w.Code, want)
		}
	}
}

func TestScanFollowsTheFolder(t *testing.T) {
	folder := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(folder, name)
		os.MkdirAll(filepath.Dir(p), 0755)
		os.WriteFile(p, []byte(text), 0644)
		return p
	}
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	l := newMovieLibrary(db, "", t.TempDir(), newBroker())
	count := func() (n int) { db.QueryRow(`SELECT COUNT(*) FROM movies`).Scan(&n); return n }

	gone := write("Pier (1999).mkv", "a")
	kept := write("Tides/Tides S01E01.mkv", "b")
	write("Tides/notes.txt", "c")
	if n, err := l.scan(folder); n != 2 || err != nil {
		t.Fatalf("first scan: %d, %v", n, err)
	}
	db.Exec(`UPDATE movies SET duration = 60, broken = 1`)
	os.Remove(gone)
	os.WriteFile(kept, []byte("finished now"), 0644)
	if n, err := l.scan(folder); n != 0 || err != nil || count() != 1 {
		t.Errorf("second scan: %d new, %v, %d left", n, err, count())
	}
	var fresh int
	db.QueryRow(`SELECT COUNT(*) FROM movies WHERE duration IS NULL AND broken = 0`).Scan(&fresh)
	if fresh != 1 {
		t.Error("a changed file must be looked at again")
	}
	if _, err := l.scan(filepath.Join(folder, "unplugged")); err == nil || count() != 1 {
		t.Errorf("a missing folder must not empty the library: %v, %d left", err, count())
	}
}

func TestLooksEmpty(t *testing.T) {
	dir := t.TempDir()
	unfinished := append([]byte("header"), make([]byte, 1<<20)...)
	os.WriteFile(filepath.Join(dir, "a"), unfinished, 0644)
	os.WriteFile(filepath.Join(dir, "b"), []byte(strings.Repeat("video", 200000)), 0644)
	if !looksEmpty(filepath.Join(dir, "a")) || looksEmpty(filepath.Join(dir, "b")) {
		t.Error("only the file full of zeros is unfinished")
	}
}

// Runs only where HARBOR_TEST_FFMPEG names an ffmpeg.exe.
func TestSeveralPeopleWatchOneVideo(t *testing.T) {
	ffmpeg := os.Getenv("HARBOR_TEST_FFMPEG")
	if ffmpeg == "" {
		t.Skip("no FFmpeg")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "test.avi")
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=s=320x240:r=25:d=600", "-f", "lavfi", "-i", "sine=d=600",
		"-c:v", "mpeg4", "-c:a", "mp3", source).CombinedOutput(); err != nil {
		t.Skipf("cannot make a test video: %s", out)
	}
	p := newMoviePlayer(ffmpeg, filepath.Join(dir, "playback"))
	url, err := p.open(context.Background(), 1, source, time.Minute)
	if err != nil || !strings.HasSuffix(url, "/index.m3u8") {
		t.Fatalf("%q, %v", url, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+playPrefix+"{key}/{file}", p.serve)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for _, n := range []int{3, 4, 5, 60, 61, 90, 99} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", strings.Replace(url, "index.m3u8", fmt.Sprintf("%d.ts", n), 1), nil))
			if w.Code != 200 || w.Body.Len() < 1000 {
				t.Errorf("piece %d: %d, %d bytes", n, w.Code, w.Body.Len())
			}
		}()
	}
	wg.Wait()
	v := p.byID[1]
	v.mu.Lock()
	v.run.cancel()
	<-v.run.done
	v.mu.Unlock()
}
