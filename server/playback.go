package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// iPhones play H.264 and HEVC video in MP4 files, and little else. moviePlayer offers every
// other video in a form they do play, without changing the original:
//
//   - MP4s that are fine already are sent as they are.
//   - Fine video in another container (most MKVs) is copied into an MP4, in seconds and
//     without losing quality. Subtitles come along.
//   - Everything else (AVIs, for example) is converted while it plays, in pieces of six
//     seconds. The iPhone can skip to any piece; converting then goes on from there.
//
// Results are kept, up to maxPlaybackCache, so watching something again starts at once.

const (
	playPrefix       = "/play/"
	pieceSeconds     = 6
	maxPlaybackCache = 20 << 30
	// Bigger files would take too long to copy before they start.
	maxRemuxSize = 6 << 30
	// How far converting may be behind the piece asked for before starting over from there.
	maxPiecesBehind = 6
	keyLifetime     = 12 * time.Hour
	// Videos converted at the same time. Graphics cards only allow a few.
	maxConverting = 3
	// After this long without a request, nobody is watching.
	convertingIdle = 30 * time.Second
)

var (
	playAddress   = regexp.MustCompile(`^` + playPrefix + `[0-9a-f]{32}/[0-9a-z]+\.[0-9a-z]+$`)
	errIncomplete = errors.New("This file is incomplete or damaged on your PC, so it can't be played.")
	errConvert    = errors.New("Harbor couldn't prepare this video for iPhone.")
)

type videoInfo struct {
	seconds      float64
	video, audio string // codecs, as FFmpeg names them; empty if there is none
	pixels       string
	hevcTag      string
}

var (
	durationLine = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)
	videoLine    = regexp.MustCompile(`Stream #0:\d+.*?: Video: (\w+)(.*)`)
	audioLine    = regexp.MustCompile(`Stream #0:\d+.*?: Audio: (\w+)`)
	pixelFormat  = regexp.MustCompile(`, (yuvj?\d+p\w*|\w*rgb\w*|p0\d+\w*)`)
)

// probeVideo reads what is in a file.
func probeVideo(ffmpegPath, path string) (videoInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, _ := exec.CommandContext(ctx, ffmpegPath, "-hide_banner", "-i", path).CombinedOutput() // always "fails": no output file
	return parseProbe(string(out)), ctx.Err()
}

func parseProbe(out string) videoInfo {
	var v videoInfo
	if m := durationLine.FindStringSubmatch(out); m != nil {
		h, _ := strconv.Atoi(m[1])
		min, _ := strconv.Atoi(m[2])
		s, _ := strconv.ParseFloat(m[3], 64)
		v.seconds = float64(h*3600+min*60) + s
	}
	for _, line := range strings.Split(out, "\n") {
		if m := videoLine.FindStringSubmatch(line); m != nil && v.video == "" && !strings.Contains(line, "attached pic") {
			v.video = m[1]
			if p := pixelFormat.FindStringSubmatch(m[2]); p != nil {
				v.pixels = p[1]
			}
			if strings.Contains(m[2], "hvc1") {
				v.hevcTag = "hvc1"
			}
		}
		if m := audioLine.FindStringSubmatch(line); m != nil && v.audio == "" {
			v.audio = m[1]
		}
	}
	return v
}

type playMode int

const (
	playOriginal playMode = iota
	playRemux
	playConvert
)

func choosePlayMode(v videoInfo, ext string, size int64) playMode {
	videoOK := v.video == "h264" && (v.pixels == "yuv420p" || v.pixels == "yuvj420p") ||
		v.video == "hevc" && (v.pixels == "yuv420p" || v.pixels == "yuv420p10le")
	audioOK := false
	switch v.audio {
	case "", "aac", "ac3", "eac3", "mp3", "alac":
		audioOK = true
	}
	if !videoOK || !audioOK {
		return playConvert
	}
	switch strings.ToLower(ext) {
	case ".mp4", ".m4v", ".mov":
		if v.video == "h264" || v.hevcTag == "hvc1" {
			return playOriginal
		}
	case ".mkv":
	default:
		return playConvert // AVIs lack the timing that an MP4 needs
	}
	if size > maxRemuxSize {
		return playConvert
	}
	return playRemux
}

// playable is one video that can be played, at an address with its own secret key. That
// way no request needs the token, which iOS does not send along with every piece, nor
// when an Apple TV takes over.
type playable struct {
	id     int64
	key    string
	source string
	dir    string // for what was made from it
	mode   playMode
	info   videoInfo

	ready chan struct{} // closed when it can be played, or when err is set
	err   error

	used atomic.Int64 // when it was last asked for, in Unix milliseconds

	mu  sync.Mutex
	run *conversion
}

// conversion is FFmpeg making the pieces from one to another.
type conversion struct {
	from, to int // to is not included
	cancel   context.CancelFunc
	stopped  atomic.Bool  // to make way for another
	waiting  atomic.Int32 // requests for a piece it is about to make
	done     chan struct{}
}

type moviePlayer struct {
	ffmpegPath string
	cacheDir   string

	encoderOnce sync.Once
	encoder     []string

	mu    sync.Mutex
	byID  map[int64]*playable
	byKey map[string]*playable

	convertingMu sync.Mutex
	converting   map[*conversion]*playable
}

func newMoviePlayer(ffmpegPath, cacheDir string) *moviePlayer {
	return &moviePlayer{ffmpegPath: ffmpegPath, cacheDir: cacheDir, byID: map[int64]*playable{}, byKey: map[string]*playable{}, converting: map[*conversion]*playable{}}
}

// open returns the address to play a video from, or "" if that is not ready within wait.
func (p *moviePlayer) open(ctx context.Context, id int64, path string, wait time.Duration) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", errors.New("Harbor can't find this file. Is its drive connected?")
	}
	// Named after the file's size and date, so a replaced file is not mistaken for it.
	dir := filepath.Join(p.cacheDir, fmt.Sprintf("%d-%x-%x", id, info.Size(), info.ModTime().Unix()))

	p.mu.Lock()
	now := time.Now()
	for key, v := range p.byKey {
		if v.lastUse().Before(now.Add(-keyLifetime)) {
			delete(p.byKey, key)
			if p.byID[v.id] == v {
				delete(p.byID, v.id)
			}
		}
	}
	v := p.byID[id]
	if v == nil || v.dir != dir || v.failed() {
		random := make([]byte, 16)
		if _, err := rand.Read(random); err != nil {
			p.mu.Unlock()
			return "", err
		}
		v = &playable{id: id, key: hex.EncodeToString(random), source: path, dir: dir, ready: make(chan struct{})}
		v.touch()
		p.byID[id], p.byKey[v.key] = v, v
		go p.prepare(v, info.Size())
	}
	p.mu.Unlock()
	v.touch()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-v.ready:
	case <-timer.C:
		return "", nil
	case <-ctx.Done():
		return "", nil
	}
	if v.err != nil {
		return "", v.err
	}
	if v.mode == playConvert {
		return playPrefix + v.key + "/index.m3u8", nil
	}
	return playPrefix + v.key + "/video.mp4", nil
}

func (v *playable) touch()             { v.used.Store(time.Now().UnixMilli()) }
func (v *playable) lastUse() time.Time { return time.UnixMilli(v.used.Load()) }

func (v *playable) failed() bool {
	select {
	case <-v.ready:
		return v.err != nil
	default:
		return false
	}
}

func (p *moviePlayer) prepare(v *playable, size int64) {
	defer close(v.ready)
	info, err := probeVideo(p.ffmpegPath, v.source)
	if err != nil || info.video == "" || info.seconds <= 0 {
		v.err = errIncomplete
		return
	}
	v.info = info
	v.mode = choosePlayMode(info, filepath.Ext(v.source), size)
	if v.mode == playOriginal {
		return
	}
	p.makeRoom(v.dir)
	if err := os.MkdirAll(v.dir, 0755); err != nil {
		v.err = err
		return
	}
	now := time.Now()
	os.Chtimes(v.dir, now, now) // what makeRoom goes by
	if v.mode == playRemux {
		v.err = p.remux(v, size)
	}
}

// remux copies the video as it is into an MP4.
func (p *moviePlayer) remux(v *playable, size int64) error {
	target := filepath.Join(v.dir, "video.mp4")
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	tmp := filepath.Join(v.dir, "video.tmp")
	defer os.Remove(tmp)
	args := []string{"-y", "-v", "error", "-i", v.source, "-map", "0:v:0", "-map", "0:a:0?"}
	tail := []string{"-c", "copy", "-movflags", "+faststart", "-f", "mp4"}
	if v.info.video == "hevc" {
		tail = append(tail, "-tag:v", "hvc1")
	}
	// Off until chosen in the player. Subtitles that are pictures can't go in an MP4.
	subtitles := []string{"-map", "0:s?", "-c:s", "mov_text", "-disposition:s", "0"}
	var out []byte
	var err error
	for _, extra := range [][]string{subtitles, nil} {
		cmd := append(append(append([]string{}, args...), tail...), extra...)
		if out, err = exec.Command(p.ffmpegPath, append(cmd, tmp)...).CombinedOutput(); err == nil {
			break
		}
	}
	if err != nil {
		log.Printf("play: cannot copy %s: %v\n%s", filepath.Base(v.source), err, out)
		return errConvert
	}
	// FFmpeg does not mind a file that stops halfway.
	if made, err := os.Stat(tmp); err != nil || made.Size() < size/2 {
		return errIncomplete
	}
	return os.Rename(tmp, target)
}

// makeRoom deletes the results not used for longest when there are too many.
func (p *moviePlayer) makeRoom(keep string) {
	entries, err := os.ReadDir(p.cacheDir)
	if err != nil {
		return
	}
	type result struct {
		dir  string
		size int64
		used time.Time
	}
	inUse := map[string]time.Time{}
	p.mu.Lock()
	for _, v := range p.byKey {
		inUse[v.dir] = v.lastUse()
	}
	p.mu.Unlock()
	var results []result
	var total int64
	for _, e := range entries {
		r := result{dir: filepath.Join(p.cacheDir, e.Name())}
		if info, err := e.Info(); err == nil {
			r.used = info.ModTime()
		}
		if t, ok := inUse[r.dir]; ok {
			r.used = t
		}
		files, _ := os.ReadDir(r.dir)
		for _, f := range files {
			if info, err := f.Info(); err == nil {
				r.size += info.Size()
			}
		}
		total += r.size
		results = append(results, r)
	}
	sort.Slice(results, func(a, b int) bool { return results[a].used.Before(results[b].used) })
	for _, r := range results {
		if total <= maxPlaybackCache {
			return
		}
		if r.dir == keep || time.Since(r.used) < time.Hour {
			continue
		}
		p.mu.Lock()
		for key, v := range p.byKey {
			if v.dir == r.dir {
				delete(p.byKey, key)
				delete(p.byID, v.id)
			}
		}
		p.mu.Unlock()
		if err := os.RemoveAll(r.dir); err != nil {
			log.Printf("play: %v", err)
			continue
		}
		total -= r.size
	}
}

// serve answers for the addresses that open returns, and the pieces they lead to.
func (p *moviePlayer) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	v := p.byKey[r.PathValue("key")]
	p.mu.Unlock()
	if v == nil {
		http.NotFound(w, r)
		return
	}
	v.touch()
	select {
	case <-v.ready:
	case <-r.Context().Done():
		return
	}
	file := r.PathValue("file")
	switch {
	case v.err != nil:
		http.NotFound(w, r)
	case v.mode == playOriginal && file == "video.mp4":
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeFile(w, r, v.source)
	case v.mode == playRemux && file == "video.mp4":
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeFile(w, r, filepath.Join(v.dir, "video.mp4"))
	case v.mode == playConvert && file == "index.m3u8":
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Write(playlist(v.info.seconds))
	case v.mode == playConvert && strings.HasSuffix(file, ".ts"):
		n, err := strconv.Atoi(strings.TrimSuffix(file, ".ts"))
		if err != nil || n < 0 || n >= pieceCount(v.info.seconds) {
			http.NotFound(w, r)
			return
		}
		data, err := p.piece(r.Context(), v, n)
		if err != nil {
			if r.Context().Err() == nil {
				log.Printf("play: piece %d of %s: %v", n, filepath.Base(v.source), err)
			}
			http.Error(w, "not available", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "video/mp2t")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	default:
		http.NotFound(w, r)
	}
}

// pieceCount leaves out a last piece shorter than a second: files are often a little
// shorter than they say, and it might turn out not to exist.
func pieceCount(seconds float64) int {
	return max(1, int(math.Ceil((seconds-1)/pieceSeconds)))
}

func playlist(seconds float64) []byte {
	var b bytes.Buffer
	n := pieceCount(seconds)
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n", pieceSeconds+1)
	for i := 0; i < n; i++ {
		length := math.Min(pieceSeconds, seconds-float64(i*pieceSeconds))
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%d.ts\n", length, i)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.Bytes()
}

func (v *playable) piecePath(n int) string { return filepath.Join(v.dir, fmt.Sprintf("%d.ts", n)) }

func (v *playable) hasPiece(n int) bool {
	_, err := os.Stat(v.piecePath(n))
	return err == nil
}

// piece returns one piece of a converted video, converting from there if needed.
func (p *moviePlayer) piece(ctx context.Context, v *playable, n int) ([]byte, error) {
	started := false
	for {
		// FFmpeg gives a piece its name when it is complete.
		if v.hasPiece(n) {
			return os.ReadFile(v.piecePath(n))
		}
		v.mu.Lock()
		run := v.run
		if run != nil {
			select {
			case <-run.done:
				run = nil
			default:
			}
		}
		if run == nil || n < run.from || n >= run.to || !v.near(run, n) {
			if started && run == nil && !v.run.stopped.Load() {
				v.mu.Unlock()
				if v.hasPiece(n) {
					continue
				}
				return nil, errConvert
			}
			if run != nil && run.waiting.Load() > 0 {
				// Someone else is watching another part. Let them have theirs first, or
				// two people would keep interrupting each other.
				v.mu.Unlock()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(20 * time.Millisecond):
				}
				continue
			}
			if v.run != nil {
				v.run.cancel()
				<-v.run.done
			}
			run = p.convert(v, n)
			v.run = run
			started = true
		}
		run.waiting.Add(1)
		v.mu.Unlock()
		for waiting := true; waiting && !v.hasPiece(n); {
			select {
			case <-ctx.Done():
				run.waiting.Add(-1)
				return nil, ctx.Err()
			case <-run.done:
				waiting = false
			case <-time.After(50 * time.Millisecond):
			}
		}
		run.waiting.Add(-1)
	}
}

// near reports whether a conversion will get to a piece soon.
func (v *playable) near(run *conversion, n int) bool {
	for i := n - 1; i >= run.from && i >= n-maxPiecesBehind; i-- {
		if v.hasPiece(i) {
			return true
		}
	}
	return n-run.from <= maxPiecesBehind
}

// convert starts FFmpeg at a piece, up to the next one that exists already.
func (p *moviePlayer) convert(v *playable, from int) *conversion {
	total := pieceCount(v.info.seconds)
	to := from + 1
	for to < total && !v.hasPiece(to) {
		to++
	}
	start := strconv.Itoa(from * pieceSeconds)
	args := []string{"-y", "-v", "error", "-ss", start, "-i", v.source}
	if to < total {
		args = append(args, "-t", strconv.Itoa((to-from)*pieceSeconds))
	}
	args = append(args, "-map", "0:v:0", "-map", "0:a:0?", "-sn",
		"-vf", "scale=w='trunc(min(1920,iw)/2)*2':h=-2,format=yuv420p",
		"-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", pieceSeconds))
	args = append(args, p.videoEncoder()...)
	args = append(args, "-c:a", "aac", "-ac", "2", "-b:a", "160k",
		// One second later than the video itself, or the first run could not begin a little
		// before zero as the others do, and would not line up with them.
		"-output_ts_offset", strconv.Itoa(from*pieceSeconds+1), "-muxdelay", "0", "-muxpreload", "0",
		"-f", "hls", "-hls_time", strconv.Itoa(pieceSeconds), "-hls_list_size", "0", "-hls_flags", "temp_file",
		"-start_number", strconv.Itoa(from), "-hls_segment_filename", filepath.Join(v.dir, "%d.ts"),
		filepath.Join(v.dir, "made.m3u8"))

	ctx, cancel := context.WithCancel(context.Background())
	run := &conversion{from: from, to: to, cancel: cancel, done: make(chan struct{})}
	p.stopOthers(run, v)
	go func() {
		defer close(run.done)
		defer func() {
			p.convertingMu.Lock()
			delete(p.converting, run)
			p.convertingMu.Unlock()
		}()
		defer cancel()
		out, err := exec.CommandContext(ctx, p.ffmpegPath, args...).CombinedOutput()
		if err != nil && ctx.Err() == nil {
			log.Printf("play: converting %s failed: %v\n%s", filepath.Base(v.source), err, out)
		}
	}()
	return run
}

// stopOthers makes way for a conversion: it stops those of videos nobody watches any
// more, and the one unused for longest if there are still too many. What they made is kept.
func (p *moviePlayer) stopOthers(run *conversion, v *playable) {
	p.convertingMu.Lock()
	defer p.convertingMu.Unlock()
	var others []*conversion
	for c := range p.converting {
		others = append(others, c)
	}
	sort.Slice(others, func(a, b int) bool { return p.converting[others[a]].used.Load() < p.converting[others[b]].used.Load() })
	left := len(others)
	for _, c := range others {
		if left >= maxConverting || time.Since(p.converting[c].lastUse()) > convertingIdle {
			c.stopped.Store(true)
			c.cancel()
			left--
		}
	}
	p.converting[run] = v
}

// videoEncoder picks the graphics card if it can do it, or else the processor.
func (p *moviePlayer) videoEncoder() []string {
	p.encoderOnce.Do(func() {
		for _, e := range [][]string{
			{"-c:v", "h264_nvenc", "-preset", "p4", "-rc", "vbr", "-cq", "21", "-b:v", "0", "-maxrate", "15M", "-bufsize", "30M", "-forced-idr", "1"},
			{"-c:v", "h264_qsv", "-global_quality", "21", "-forced_idr", "1"},
			{"-c:v", "h264_amf", "-rc", "cqp", "-qp_i", "21", "-qp_p", "23", "-forced_idr", "1"},
			{"-c:v", "libopenh264", "-b:v", "3M", "-maxrate", "6M"},
		} {
			// Every FFmpeg lists them all; only trying shows which of them work here.
			args := append([]string{"-v", "error", "-f", "lavfi", "-i", "color=s=640x360:d=0.2", "-pix_fmt", "yuv420p"}, e...)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			err := exec.CommandContext(ctx, p.ffmpegPath, append(args, "-f", "null", "-")...).Run()
			cancel()
			if err == nil {
				log.Printf("play: converting with %s", e[1])
				p.encoder = append([]string{"-g", "600"}, e...)
				return
			}
		}
		p.encoder = []string{"-c:v", "libopenh264", "-b:v", "3M"}
	})
	return p.encoder
}
