package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var taken = time.Date(2025, 6, 15, 12, 0, 0, 0, time.Local)

// write creates a file with the given capture time, as the phone sync does.
func write(t *testing.T, path, content string, when time.Time) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(path, when, when)
}

// photo writes a Takeout photo with Google's sidecar next to it.
func photo(t *testing.T, path, sidecarName, title, content string, when time.Time) {
	t.Helper()
	write(t, path, content, time.Now())
	write(t, filepath.Join(filepath.Dir(path), sidecarName),
		fmt.Sprintf(`{"title":%q,"photoTakenTime":{"timestamp":"%d"}}`, title, when.Unix()), time.Now())
}

func plan(t *testing.T, export, media string) *importPlan {
	t.Helper()
	p, err := planImport(export, media, func(int, int) {})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindSidecar(t *testing.T) {
	long := strings.Repeat("a", 45)
	for _, c := range []struct{ file, sidecar string }{
		{"IMG_1.HEIC", "IMG_1.HEIC.supplemental-metadata.json"},
		{"IMG_1.JPG", "IMG_1.JPG.json"},
		{"IMG_1(1).JPG", "IMG_1.JPG.supplemental-metadata(1).json"},
		{"IMG_1(1).JPG", "IMG_1.JPG(1).json"},
		{"copy(1).jpg", "copy(1).jpg.supplemental-metadata.json"},
		{"IMG_1-edited.JPG", "IMG_1.JPG.supplemental-metadata.json"},
		{"IMG_1.MP4", "IMG_1.HEIC.supplemental-metadata.json"},
		{"IMG_20250615_120000_portrait.jpg", "IMG_20250615_120000_portrait.jpg.supplemental-.json"},
		{long + ".jpg", long + ".json"},
	} {
		dir := t.TempDir()
		photo(t, filepath.Join(dir, c.file), c.sidecar, "x", "x", taken)
		write(t, filepath.Join(dir, "metadata.json"), `{"title":"album"}`, taken)
		if s := findSidecar(readSidecars(dir), c.file); s == nil || !s.taken.Equal(taken) {
			t.Errorf("%s: sidecar %s not found", c.file, c.sidecar)
		}
	}
	// A numbered photo must not take the date of the unnumbered one.
	dir := t.TempDir()
	photo(t, filepath.Join(dir, "IMG_1.JPG"), "IMG_1.JPG.supplemental-metadata.json", "IMG_1.JPG", "x", taken)
	if s := findSidecar(readSidecars(dir), "IMG_1(1).JPG"); s != nil {
		t.Errorf("IMG_1(1).JPG took the date of IMG_1.JPG")
	}
}

func TestPlanComparesContentsNotNames(t *testing.T) {
	export, media := t.TempDir(), t.TempDir()
	year := filepath.Join(export, "Photos from 2025")
	write(t, filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_1.heic"), "same bytes", taken)
	write(t, filepath.Join(media, "2025-06", "2025-06-15T120000_IMG_2.heic"), "phone version", taken)
	write(t, filepath.Join(media, "IMG_3.JPG"), "another photo", taken.AddDate(-1, 0, 0))
	write(t, filepath.Join(media, ".stversions", "IMG_5.JPG"), "deleted", taken)

	photo(t, filepath.Join(year, "IMG_1.HEIC"), "IMG_1.HEIC.supplemental-metadata.json", "IMG_1.HEIC", "same bytes", taken)
	photo(t, filepath.Join(year, "IMG_2.HEIC"), "IMG_2.HEIC.supplemental-metadata.json", "IMG_2.HEIC", "google version", taken)
	photo(t, filepath.Join(year, "IMG_3.JPG"), "IMG_3.JPG.supplemental-metadata.json", "IMG_3.JPG", "a new photo", taken)
	photo(t, filepath.Join(year, "IMG_5.JPG"), "IMG_5.JPG.supplemental-metadata.json", "IMG_5.JPG", "deleted", taken)
	photo(t, filepath.Join(year, "a.gif"), "a.gif.supplemental-metadata.json", "a.gif", "gif", taken)
	write(t, filepath.Join(year, "hollow.jpg"), "", taken)
	photo(t, filepath.Join(export, "Trash", "IMG_6.JPG"), "IMG_6.JPG.supplemental-metadata.json", "IMG_6.JPG", "trash", taken)
	// Album folders sort first and may lack the sidecar.
	write(t, filepath.Join(export, "Album", "IMG_3.JPG"), "a new photo", taken)
	photo(t, filepath.Join(export, "Album", "IMG_7.JPG"), "IMG_7.JPG.supplemental-metadata.json", "IMG_7.JPG", "only in album", taken)

	p := plan(t, export, media)
	got := map[string]bool{}
	for _, f := range p.files {
		got[filepath.Base(f.src)] = true
		if f.taken.IsZero() {
			t.Errorf("%s lost its date", f.src)
		}
	}
	if len(p.files) != 4 || !got["IMG_2.HEIC"] || !got["IMG_3.JPG"] || !got["IMG_5.JPG"] || !got["IMG_7.JPG"] {
		t.Errorf("imports %v", got)
	}
	if p.dupCount != 2 || p.otherCount != 1 || p.trashCount != 1 || p.emptyCount != 1 || p.unsupported[".gif"] != 1 {
		t.Errorf("dup %d, other %d, trash %d, empty %d, unsupported %v", p.dupCount, p.otherCount, p.trashCount, p.emptyCount, p.unsupported)
	}
}

func TestEmptyFilesAreFilledOnlyByTheirOwnPhoto(t *testing.T) {
	export, media := t.TempDir(), t.TempDir()
	year, month := filepath.Join(export, "Photos from 2025"), filepath.Join(media, "2025-06")
	empty := func(name string, when time.Time) string {
		p := filepath.Join(month, name)
		write(t, p, "", when)
		os.Chmod(p, 0444) // as Syncthing leaves them
		return p
	}
	add := func(name, content string, when time.Time) {
		photo(t, filepath.Join(year, name), name+".supplemental-metadata.json", name, content, when)
	}
	want := map[string]string{
		empty("2025-06-15T120000_IMG_1.heic", taken):                  "one",
		empty("2025-06-15T120000_IMG_2_Original.jpg", taken):          "two",
		empty("2025-06-15T120000_IMG_3_edit.jpeg", taken):             "three edited",
		empty("2025-06-15T090000_IMG_4.mov", taken.Add(-3*time.Hour)): "abroad",
		empty("2025-06-15T120000_IMG_5.heic", taken):                  "", // same name, another day
		empty("2025-06-15T120000_IMG_6.heic", taken):                  "", // no such photo
		empty("2025-06-15T120000_IMG_7.webp", taken):                  "webp",
		empty("2025-06-15T120000_IMG_8.png", taken):                   "", // two photos fit
	}
	add("IMG_1.HEIC", "one", taken)
	add("IMG_2.JPG", "two", taken)
	add("IMG_3.JPG", "three", taken)
	write(t, filepath.Join(year, "IMG_3-edited.JPG"), "three edited", taken)
	add("IMG_4.MOV", "abroad", taken)
	add("IMG_5.HEIC", "wrong day", taken.AddDate(0, 0, 40))
	add("IMG_7.WEBP", "webp", taken)
	add("IMG_8.PNG", "eight", taken)
	photo(t, filepath.Join(year, "IMG_8(1).PNG"), "IMG_8.PNG.supplemental-metadata(1).json", "IMG_8.PNG", "eight too", taken)

	p := plan(t, export, media)
	if p.fillCount != 5 {
		t.Errorf("fills %d, want 5", p.fillCount)
	}
	for _, f := range p.files {
		if _, err := placeFile(f, media); err != nil {
			t.Errorf("%s: %v", f.src, err)
		}
	}
	for path, content := range want {
		if got, _ := os.ReadFile(path); string(got) != content {
			t.Errorf("%s: got %q, want %q", filepath.Base(path), got, content)
		}
		if info, _ := os.Stat(path); content == "abroad" && !info.ModTime().Equal(taken) {
			t.Errorf("filled file has time %v, want %v", info.ModTime(), taken)
		}
	}
	// Nothing is lost, and running the same import again finds nothing to do.
	for _, name := range []string{"IMG_3.JPG", "IMG_5.HEIC", "IMG_8.PNG", "IMG_8(1).PNG"} {
		if _, err := os.Stat(filepath.Join(media, name)); err != nil {
			t.Errorf("not added as a new photo: %v", err)
		}
	}
	if again := plan(t, export, media); len(again.files) != 0 {
		t.Errorf("second import would add %d files", len(again.files))
	}
	if left, _ := filepath.Glob(filepath.Join(media, "*", ".harbor*")); len(left) > 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

func TestPlaceFileNeverOverwrites(t *testing.T) {
	export, media := t.TempDir(), t.TempDir()
	src, existing := filepath.Join(export, "IMG_1.JPG"), filepath.Join(media, "IMG_1.JPG")
	write(t, src, "new", taken)
	write(t, existing, "mine", taken)

	if _, err := placeFile(importFile{src: src, fill: existing}, media); err != errNotEmpty {
		t.Errorf("replacing a file with content: got %v", err)
	}
	dest, err := placeFile(importFile{src: src}, media)
	if err != nil || dest == existing {
		t.Errorf("went to %s, %v", dest, err)
	}
	if got, _ := os.ReadFile(existing); string(got) != "mine" {
		t.Errorf("existing photo changed to %q", got)
	}
}

func TestExtractZipReportsDamage(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for _, name := range []string{"good.jpg", "bad.jpg", "video-1:2.mov"} {
		w, _ := z.CreateHeader(&zip.FileHeader{Name: "Takeout/" + name, Method: zip.Store})
		w.Write([]byte("content of " + name))
	}
	z.Close()
	whole := buf.Bytes()
	damaged := bytes.Replace(whole, []byte("content of bad"), []byte("CONTENT of bad"), 1)

	extract := func(name string, data []byte) (string, error) {
		path, out := filepath.Join(dir, name), filepath.Join(dir, name+"-out")
		os.WriteFile(path, data, 0644)
		return filepath.Join(out, "Takeout"), extractZip(path, out)
	}

	out, err := extract("whole.zip", whole)
	if err != nil {
		t.Errorf("whole ZIP: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(out, "video-1_2.mov")); len(got) == 0 {
		t.Error("file with a colon in its name was lost")
	}

	out, err = extract("damaged.zip", damaged)
	if err == nil || !strings.Contains(err.Error(), "1 of 3 files") || !strings.Contains(err.Error(), "bad.jpg") {
		t.Errorf("damaged ZIP: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "good.jpg")); err != nil {
		t.Errorf("good file not extracted: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(out, "bad*")); len(left) > 0 {
		t.Errorf("damaged photo left behind: %v", left)
	}

	if _, err = extract("cut.zip", whole[:len(whole)/2]); err == nil || !strings.Contains(err.Error(), "not a complete ZIP") {
		t.Errorf("unfinished download: %v", err)
	}

	// Two ZIPs may use one name for different photos.
	for i := 0; i < 2; i++ {
		var b bytes.Buffer
		z := zip.NewWriter(&b)
		w, _ := z.Create("same.jpg")
		fmt.Fprintf(w, "photo %d", i)
		z.Close()
		p := filepath.Join(dir, fmt.Sprintf("export%d.zip", i))
		os.WriteFile(p, b.Bytes(), 0644)
		if err := extractZip(p, filepath.Join(dir, "both")); err != nil {
			t.Fatal(err)
		}
	}
	if both, _ := filepath.Glob(filepath.Join(dir, "both", "*.jpg")); len(both) != 2 {
		t.Errorf("kept %d of 2 photos", len(both))
	}
}

func TestExportName(t *testing.T) {
	first := exportName("takeout-20261228T200000Z-1-001.zip")
	for _, part := range []string{"takeout-20261228T200000Z-1-002.zip", "takeout-20261228T200000Z-1-002 (1).zip", "Takeout-20261228T200000Z-1-010.ZIP"} {
		if exportName(part) != first {
			t.Errorf("%s is not seen as part of the same export", part)
		}
	}
	if exportName("takeout-20261230T200000Z-1-001.zip") == first {
		t.Error("two exports are seen as one")
	}
}
