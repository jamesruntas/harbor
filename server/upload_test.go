package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// testUploader has no ExifTool, so files are stored but not indexed.
func testUploader() *uploader {
	return &uploader{exiftoolPath: "missing.exe", broker: newBroker()}
}

func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}

func TestCheckOnlySkipsWhatIsSurelyThere(t *testing.T) {
	media := t.TempDir()
	write(t, filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_1.heic"), "one", taken)
	write(t, filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_2.heic"), "", taken)
	write(t, filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_3_Original.heic"), "three", taken)
	write(t, filepath.Join(media, "IMG_4.JPEG"), "four, from Google", taken)
	write(t, filepath.Join(media, "unknown.png"), "five", taken)

	at := func(name string, d time.Duration) phoneItem { return phoneItem{name, taken.Add(d).UnixMilli()} }
	cases := []struct {
		item phoneItem
		want string
	}{
		{at("IMG_1.HEIC", 400*time.Millisecond), "have"},
		{at("IMG_1.HEIC", 0), "send"}, // a second one: the library file is spoken for
		{at("IMG_2.HEIC", 0), "send"}, // 0 bytes is not a photo
		{at("IMG_3.HEIC", 0), "have"},
		{at("IMG_4.JPG", 0), "have"},
		{at("unknown.png", 15*time.Minute), "send"}, // same name, other moment
		{at("IMG_9.HEIC", 0), "send"},
		{at("IMG_5.DNG", 0), "skip"},
		{at("cm-chat-media-video-1.mov", 0), "skip"},
	}
	var items []phoneItem
	for _, c := range cases {
		items = append(items, c.item)
	}
	got, err := testUploader().check(items, media)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range cases {
		if got[i] != c.want {
			t.Errorf("%d %s: got %s, want %s", i, c.item.Name, got[i], c.want)
		}
	}
}

func TestReceive(t *testing.T) {
	media := t.TempDir()
	empty := filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_2.heic")
	write(t, empty, "", taken)
	os.Chmod(empty, 0444)
	write(t, filepath.Join(media, "from google.jpg"), "same bytes", time.Now())
	u := testUploader()

	send := func(name, content string, when time.Time) (string, string) {
		t.Helper()
		status, path, err := u.receive(strings.NewReader(content), name, when, media)
		if err != nil {
			t.Fatal(err)
		}
		return status, path
	}

	if status, path := send("IMG_1.HEIC", "new", taken); status != "added" ||
		path != filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_1.HEIC") {
		t.Errorf("new photo: %s %s", status, path)
	} else if info, _ := os.Stat(path); !info.ModTime().Equal(taken) {
		t.Errorf("capture time not kept: %v", info.ModTime())
	}
	if status, _ := send("IMG_1.HEIC", "new", taken); status != "duplicate" {
		t.Errorf("sent twice: %s", status)
	}
	if status, _ := send("IMG_7.JPG", "same bytes", taken); status != "duplicate" {
		t.Errorf("already there under another name: %s", status)
	}
	if status, path := send("IMG_1.HEIC", "different", taken); status != "added" || filepath.Base(path) != "2025-06-15T120000_IMG_1_1.HEIC" {
		t.Errorf("same name, other contents: %s %s", status, path)
	}
	if status, path := send("IMG_2.HEIC", "two", taken); status != "filled" || path != empty {
		t.Errorf("empty file: %s %s", status, path)
	}
	if got, _ := u.check([]phoneItem{{"IMG_2.HEIC", taken.UnixMilli()}}, media); !slices.Equal(got, []string{"have"}) {
		t.Errorf("after filling: %v", got)
	}

	before := countFiles(t, media)
	if _, _, err := u.receive(strings.NewReader(""), "IMG_8.HEIC", taken, media); !errors.Is(err, errEmptyUpload) {
		t.Errorf("empty upload: %v", err)
	}
	cut := &cutReader{strings.NewReader("half a vid")}
	if _, _, err := u.receive(cut, "IMG_9.MOV", taken, media); err == nil {
		t.Error("an interrupted upload must fail")
	}
	if after := countFiles(t, media); after != before {
		t.Errorf("refused uploads left files behind: %d → %d", before, after)
	}
}

// cutReader fails at the end, like a phone that loses Wi-Fi.
type cutReader struct{ r io.Reader }

func (c *cutReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil {
		return n, errors.New("connection lost")
	}
	return n, nil
}

func TestTwoEmptyFilesAreNotGuessed(t *testing.T) {
	media := t.TempDir()
	write(t, filepath.Join(media, "a", "2025-06-15T120000_IMG_1.heic"), "", taken)
	write(t, filepath.Join(media, "b", "2025-06-15T120000_IMG_1.heic"), "", taken)
	status, _, err := testUploader().receive(strings.NewReader("x"), "IMG_1.HEIC", taken, media)
	if err != nil || status != "added" {
		t.Errorf("got %s, %v", status, err)
	}
}

func TestHasComparesContents(t *testing.T) {
	media := t.TempDir()
	path := filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_1_edit.jpg")
	write(t, path, "hello", taken)
	write(t, filepath.Join(media, "empty.jpg"), "", taken)
	const hello = "5D41402ABC4B2A76B9719D911017C592"
	u := testUploader()
	for _, c := range []struct {
		size int64
		sum  string
		want bool
	}{
		{5, hello, true},
		{5, "00000000000000000000000000000000", false}, // same size, other contents
		{6, hello, false},
		{0, "d41d8cd98f00b204e9800998ecf8427e", false}, // an empty file is not a photo
	} {
		if got, err := u.has(c.size, c.sum, media); got != c.want || err != nil {
			t.Errorf("%d %s: got %v, %v", c.size, c.sum, got, err)
		}
	}
	os.Remove(path) // the listing still has it
	if got, _ := u.has(5, hello, media); got {
		t.Error("a file that is gone must be sent again")
	}
}
