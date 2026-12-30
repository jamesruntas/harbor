package main

import (
	"archive/zip"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testTools returns the folder with ExifTool and FFmpeg, or skips the test.
func testTools(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("HARBOR_TOOLS")
	if !isFile(filepath.Join(dir, "exiftool.exe")) {
		t.Skip("set HARBOR_TOOLS to the folder with exiftool.exe and ffmpeg.exe")
	}
	return dir
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; !ok(); i++ {
		if i > 300 {
			t.Fatalf("still waiting for: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestLongNamesDoNotBlockUploads(t *testing.T) {
	dir := t.TempDir()
	long := strings.Repeat("ä", 240) + ".jpg"
	first, err := uniquePath(dir, long)
	if err != nil {
		t.Fatal(err)
	}
	write(t, first, "x", taken)
	second, err := uniquePath(dir, long)
	if err != nil {
		t.Fatal(err)
	}
	write(t, second, "y", taken)
	for _, path := range []string{first, second} {
		if len([]rune(path)) > 259 || filepath.Ext(path) != ".jpg" || !isFile(path) {
			t.Errorf("bad path of %d characters: %s", len([]rune(path)), path)
		}
	}
	if first == second {
		t.Error("the second photo would replace the first")
	}
	if got, _ := uniquePath(dir, "IMG_1.jpg"); got != filepath.Join(dir, "IMG_1.jpg") {
		t.Errorf("a normal name became %s", got)
	}
	if _, err := uniquePath(dir, "a\x00.jpg"); err == nil {
		t.Error("an impossible name must be an error, not wait forever")
	}
}

func TestDatesInFileNames(t *testing.T) {
	for name, want := range map[string]string{
		"IMG_20240315_142201.jpg":                  "2024:03:15 14:22:01",
		"PXL_20240315_142201123.jpg":               "2024:03:15 14:22:01",
		"Screenshot 2024-03-15 at 14.22.01.png":    "2024:03:15 14:22:01",
		"2024-03-15T142201_IMG_1.HEIC":             "2024:03:15 14:22:01",
		"signal-2024-03-15-142201.jpg":             "2024:03:15 14:22:01",
		"IMG-20240315-WA0001.jpg":                  "2024:03:15 00:00:00",
		"2024-03-15 birthday.jpg":                  "2024:03:15 00:00:00",
		"IMG_0099.HEIC":                            "",
		"IMG_20241399_000000.jpg":                  "",
		"FB_IMG_1710512521000.jpg":                 "",
		"3f2504e0-2011-1101-89d3-9a0c0305e82c.jpg": "",
		"20240315142201998877.jpg":                 "",
		"order 12020240315.jpg":                    "",
	} {
		if got := dateFromName(filepath.Join(`D:\2019-01-01`, name)); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

func TestDatesThatCannotBeRight(t *testing.T) {
	for date, want := range map[string]string{
		"    :  :     :  :  ":       "",
		"0000:00:00 00:00:00":       "",
		"2036:02:06 06:28:15":       "",
		"2024:03:15 14:22":          "2024:03:15 14:22:00",
		"2024:03:15 14:22:01+02:00": "2024:03:15 14:22:01+02:00",
	} {
		if got := ownDate(func(key string) string {
			if key == "DateTimeOriginal" {
				return date
			}
			return ""
		}); got != want {
			t.Errorf("%q: got %q, want %q", date, got, want)
		}
	}
}

func TestSamePathInOtherLetterCase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	db := initDB(path)
	if _, err := db.Exec(`DROP INDEX media_path`); err != nil { // as before this was fixed
		t.Fatal(err)
	}
	a, b := addMedia(t, db, `D:\Photos\a.jpg`, ""), addMedia(t, db, `d:\photos\A.JPG`, "")
	other := addMedia(t, db, `D:\Photos\b.jpg`, "")
	if a < 1e12 {
		t.Errorf("a new library starts at number %d, so old pictures could show up", a)
	}
	if err := setFavorite(db, []int64{b}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := createAlbum(db, "Trip", []int64{b, other}); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = initDB(path)
	defer db.Close()
	if n := count(t, db, `SELECT COUNT(*) FROM media`); n != 2 {
		t.Errorf("%d entries, want 2", n)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM media WHERE id = ? AND favorite = 1`, a); n != 1 {
		t.Error("the favorite was lost")
	}
	if albums, _ := listAlbums(db); len(albums) != 1 || len(albums[0].Items) != 2 {
		t.Errorf("the album was lost: %v", albums)
	}
	db.Exec(`INSERT OR IGNORE INTO media (path) VALUES (?)`, `d:\PHOTOS\b.jpg`)
	if n := count(t, db, `SELECT COUNT(*) FROM media`); n != 2 {
		t.Error("the same file was added twice")
	}
}

func TestFilesThatDisappear(t *testing.T) {
	photos := filepath.Join(t.TempDir(), "Photos")
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	var paths []string
	for _, name := range []string{"a.jpg", "b.jpg"} {
		path := filepath.Join(photos, name)
		write(t, path, "x", taken)
		addMedia(t, db, path, "2024:01:02 03:04:05")
		paths = append(paths, path)
	}
	hidden := func(want int) {
		t.Helper()
		if n := count(t, db, `SELECT COUNT(*) FROM media WHERE missing = 1`); n != want {
			t.Errorf("%d hidden, want %d", n, want)
		}
		if _, items, _ := timeline(db); len(items) != 2-want {
			t.Errorf("the phone sees %d", len(items))
		}
	}
	checkFiles(db, photos)
	hidden(0)
	os.Remove(paths[0])
	if !checkFiles(db, photos) || checkFiles(db, photos) {
		t.Error("the change must be reported once")
	}
	hidden(1)
	write(t, paths[0], "x", taken)
	checkFiles(db, photos)
	hidden(0)

	// An unplugged drive is not a deletion.
	os.Rename(photos, photos+" away")
	checkFiles(db, photos)
	hidden(0)
	// Nor is a folder that is there but has nothing in it, if it held a lot.
	os.MkdirAll(photos, 0755)
	for i := range tooManyGone {
		addMedia(t, db, filepath.Join(photos, fmt.Sprint(i, ".jpg")), "")
	}
	checkFiles(db, photos)
	if n := count(t, db, `SELECT COUNT(*) FROM media WHERE missing = 1`); n != 0 {
		t.Errorf("hid the whole library: %d", n)
	}
}

func TestMovedPhotoKeepsItsAlbums(t *testing.T) {
	photos := t.TempDir()
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	old, moved, date := filepath.Join(photos, "a.jpg"), filepath.Join(photos, "Trip", "a.jpg"), "2024:01:02 03:04:05"
	write(t, old, "x", taken)
	id := addMedia(t, db, old, date)
	if ok, _ := followMove(db, moved, date); ok {
		t.Error("a copy is not a move")
	}
	os.Remove(old)
	if ok, _ := followMove(db, moved, "2024:01:02 03:04:06"); ok {
		t.Error("another photo with the same name is not a move")
	}
	if ok, err := followMove(db, moved, date); !ok || err != nil {
		t.Errorf("not followed: %v", err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM media WHERE id = ? AND path = ? AND missing = 0`, id, moved); n != 1 {
		t.Error("the entry still has the old path")
	}
}

func TestTakeoutInOtherLanguages(t *testing.T) {
	in := func(year int) []sidecar { return []sidecar{{taken: time.Date(year, 7, 1, 0, 0, 0, 0, time.Local)}} }
	for _, c := range []struct {
		folder string
		what   googleFolder
		album  bool
	}{
		{"Photos from 2024", googleFolder{}, false},
		{"Fotos von 2024", googleFolder{title: "Fotos von 2024"}, false},
		{"Foto’s van 2024", googleFolder{}, false},
		{"2024年の写真", googleFolder{sidecars: in(2024)}, false},
		{"Papierkorb", googleFolder{}, false},
		{"Archiv", googleFolder{}, false},
		{"Urlaub 2024", googleFolder{title: "Urlaub 2024", sidecars: in(2024)}, true},
		{"Urlaub 2024", googleFolder{sidecars: in(2019)}, true},
		{"Oma", googleFolder{sidecars: in(2024)}, true},
	} {
		if got := isAlbum(filepath.Join("export", c.folder), c.what); got != c.album {
			t.Errorf("%s: album %v, want %v", c.folder, got, c.album)
		}
	}

	export, media := t.TempDir(), t.TempDir()
	year := filepath.Join(export, "Google Fotos", "Fotos von 2025")
	photo(t, filepath.Join(year, "IMG_1.jpg"), "IMG_1.jpg.supplemental-metadata.json", "IMG_1.jpg", "one", taken)
	write(t, filepath.Join(year, "IMG_1-bearbeitet.jpg"), "one, edited", taken)
	photo(t, filepath.Join(export, "Google Fotos", "Papierkorb", "IMG_2.jpg"), "IMG_2.jpg.json", "IMG_2.jpg", "two", taken)
	p := plan(t, export, media)
	if len(p.files) != 2 || p.trashCount != 1 || p.albumCount != 0 {
		t.Errorf("%d files, %d in trash, %d albums", len(p.files), p.trashCount, p.albumCount)
	}
	for _, f := range p.files {
		if !f.taken.Equal(taken) {
			t.Errorf("%s has no date", filepath.Base(f.src))
		}
	}
}

func TestTakeoutFolderWithoutZips(t *testing.T) {
	dir := t.TempDir()
	if msg := noZips(dir); !strings.Contains(msg, "no ZIP files") {
		t.Error(msg)
	}
	os.Mkdir(filepath.Join(dir, "Takeout"), 0755)
	if msg := noZips(dir); !strings.Contains(msg, "already unpacked") {
		t.Error(msg)
	}
}

// A folder that Windows does not let Harbor open must not end the search.
func TestIndexGoesOn(t *testing.T) {
	tools := testTools(t)
	photos, data := t.TempDir(), t.TempDir()
	db := initDB(filepath.Join(data, "test.db"))
	defer db.Close()
	for _, name := range []string{`a\1.jpg`, `b locked\2.jpg`, `c\3.jpg`, `c\IMG_20240315_142201.jpg`} {
		write(t, filepath.Join(photos, name), "not really a photo "+name, taken)
	}
	write(t, filepath.Join(photos, "empty.jpg"), "", taken)
	write(t, filepath.Join(photos, "raw.CR2"), "x", taken)
	locked := filepath.Join(photos, "b locked")
	user := os.Getenv("USERNAME")
	if out, err := exec.Command("icacls", locked, "/deny", user+":(RD)").CombinedOutput(); err != nil {
		t.Skipf("cannot lock a folder: %v %s", err, out)
	}
	defer exec.Command("icacls", locked, "/remove:d", user).Run()

	thumb := newThumbnailer(filepath.Join(tools, "ffmpeg.exe"), filepath.Join(data, "thumbs"), thumbScale)
	added := 0
	left, err := indexFolder(photos, filepath.Join(tools, "exiftool.exe"), db, thumb, func() { added++ })
	if err != nil || added != 3 || left.Empty != 1 || left.Unsupported[".cr2"] != 1 || len(left.Folders) != 1 {
		t.Errorf("added %d, left out %+v, %v", added, left, err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM media WHERE date_taken = '2024:03:15 14:22:01'`); n != 1 {
		t.Error("the date in the file name was not used")
	}
	if lib, err := scanLibrary(photos); err != nil || len(lib.byName) == 0 {
		t.Errorf("uploads and imports stop at the locked folder: %v", err)
	}
	if _, err := indexFolder(filepath.Join(photos, "nothing"), "", db, thumb, func() {}); err == nil {
		t.Error("a missing folder must be an error")
	}
}

func TestExiftoolWithoutItsFolder(t *testing.T) {
	tools := testTools(t)
	dir := t.TempDir()
	if err := checkExiftool(filepath.Join(dir, "exiftool.exe")); err == nil || !strings.Contains(err.Error(), "no exiftool.exe") {
		t.Errorf("got %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(tools, "exiftool.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "exiftool.exe"), raw, 0755); err != nil {
		t.Fatal(err)
	}
	if err := checkExiftool(filepath.Join(dir, "exiftool.exe")); err == nil || !strings.Contains(err.Error(), "exiftool_files") {
		t.Errorf("got %v", err)
	}
	if err := checkExiftool(filepath.Join(tools, "exiftool.exe")); err != nil {
		t.Errorf("the whole one: %v", err)
	}
}

func TestWatcherFollowsTheFolder(t *testing.T) {
	tools := testTools(t)
	data, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	db := initDB(filepath.Join(data, "test.db"))
	defer db.Close()
	m := &mediaWatcher{exiftoolPath: filepath.Join(tools, "exiftool.exe"), db: db, broker: newBroker(),
		thumb: newThumbnailer(filepath.Join(tools, "ffmpeg.exe"), filepath.Join(data, "thumbs"), thumbScale)}
	defer m.watch("")
	m.watch(first)
	m.watch(filepath.Join(second, "not there"))
	if m.watching(first) || m.watching(filepath.Join(second, "not there")) {
		t.Error("nothing can be watched now")
	}
	m.watch(second)
	write(t, filepath.Join(first, "old.jpg"), "x", taken)
	path := filepath.Join(second, "new.jpg")
	write(t, path, "x", taken)
	waitFor(t, "the new photo", func() bool { return count(t, db, `SELECT COUNT(*) FROM media`) == 1 })
	os.Remove(path)
	waitFor(t, "the deleted photo to go", func() bool { return count(t, db, `SELECT COUNT(*) FROM media WHERE missing = 1`) == 1 })
	if n := count(t, db, `SELECT COUNT(*) FROM media WHERE filename = 'old.jpg'`); n != 0 {
		t.Error("the old folder is still watched")
	}
}

// Closing Harbor in the middle must leave no photo without its details.
func TestTakeoutSavesDetailsAsItGoes(t *testing.T) {
	tools := testTools(t)
	data, zips, photos := t.TempDir(), t.TempDir(), t.TempDir()
	f, _ := os.Create(filepath.Join(zips, "takeout-1.zip"))
	z := zip.NewWriter(f)
	const n = 30
	for i := range n {
		for name, text := range map[string]string{
			fmt.Sprintf("Takeout/Google Photos/Trip/IMG_%d.jpg", i):      fmt.Sprint("photo ", i),
			fmt.Sprintf("Takeout/Google Photos/Trip/IMG_%d.jpg.json", i): fmt.Sprintf(`{"title":"IMG_%d.jpg","photoTakenTime":{"timestamp":"%d"}}`, i, taken.Unix()),
		} {
			w, _ := z.Create(name)
			w.Write([]byte(text))
		}
	}
	z.Close()
	f.Close()
	db := initDB(filepath.Join(data, "test.db"))
	defer db.Close()
	thumb := newThumbnailer(filepath.Join(tools, "ffmpeg.exe"), filepath.Join(data, "thumbs"), thumbScale)
	exif := filepath.Join(tools, "exiftool.exe")
	job := newTakeoutJob(data)
	if err := job.begin(zips, filepath.Join(photos, "not there"), exif, db, thumb, newBroker()); err == nil {
		t.Fatal("must check the photo folder before it unpacks")
	}
	if err := job.begin(zips, photos, exif, db, thumb, newBroker()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the preview", func() bool { return job.statusMap()["phase"] == "preview" })
	job.confirm()
	most := 0
	waitFor(t, "the import", func() bool {
		if job.statusMap()["phase"] == "importing" && job.marker != "" && isFile(job.marker) {
			if again := newTakeoutJob(data); again.unfinished != zips {
				t.Errorf("a restart now would not offer to continue: %q", again.unfinished)
			}
		}
		most = max(most, count(t, db, `SELECT COUNT(*) FROM media m WHERE NOT EXISTS (SELECT 1 FROM album_media a WHERE a.media_id = m.id)`))
		return job.statusMap()["phase"] == "done"
	})
	if most > 1 {
		t.Errorf("%d photos had no album at one moment", most)
	}
	if got := count(t, db, `SELECT COUNT(*) FROM album_media`); got != n {
		t.Errorf("%d in the album, want %d", got, n)
	}
	if again := newTakeoutJob(data); again.unfinished != "" || isFile(job.marker) {
		t.Error("a finished import is offered again")
	}
}

func TestUndatedPhotosAreCounted(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	addMedia(t, db, "a.jpg", "2024:01:02 03:04:05")
	addMedia(t, db, "b.jpg", "")
	addMedia(t, db, "c.jpg", "    :  :     :  :  ")
	addMedia(t, db, "d.jpg", "2090:01:01 00:00:00")
	db.Exec(`INSERT INTO media (path, filename) VALUES ('e.jpg', 'e.jpg')`)
	gone := addMedia(t, db, "f.jpg", "2024:01:02 03:04:05")
	db.Exec(`UPDATE media SET missing = 1 WHERE id = ?`, gone)
	mux := http.NewServeMux()
	store := &settingsStore{path: filepath.Join(t.TempDir(), "settings.json"), data: Settings{MediaFolder: t.TempDir()}}
	registerHandlers(mux, "", store, db, nil, nil, nil, newMovieLibrary(db, "", t.TempDir(), newBroker()), newLightVideos("", t.TempDir(), db), newBroker(), &job{status: "idle"}, newBackupJob(t.TempDir(), db), nil, nil)
	get := func(path string, into any) {
		t.Helper()
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil || w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	var counts struct{ Total, Undated int }
	get("/api/counts", &counts)
	if counts.Total != 5 || counts.Undated != 4 {
		t.Errorf("got %+v", counts)
	}
	var months []MonthBucket
	get("/api/months", &months)
	if len(months) != 1 || months[0].Year != 2024 || months[0].Count != 1 {
		t.Errorf("months: %+v", months)
	}
	var page struct {
		Total int
		Items []MediaItem
	}
	get("/api/media?undated=1", &page)
	if page.Total != 4 {
		t.Errorf("%d undated", page.Total)
	}
	get("/api/media", &page)
	if page.Total != 5 || page.Items[0].Filename != "a.jpg" {
		t.Errorf("%d in all, first %s", page.Total, page.Items[0].Filename)
	}
	var problems struct{ Problems []string }
	get("/api/problems", &problems)
	if len(problems.Problems) != 0 {
		t.Errorf("problems: %v", problems)
	}
	if mediaKind("a.BMP") != kindPhoto || mediaKind("a.tiff") != kindPhoto || mediaKind("a.mov") != kindVideo {
		t.Error("BMP and TIFF are photos")
	}
}
