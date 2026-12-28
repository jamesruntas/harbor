package main

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ── ZIP extraction ────────────────────────────────────────────────────────────

// zipFailure describes a Takeout ZIP that could not be read completely.
type zipFailure struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

var partNumberRe = regexp.MustCompile(`(-\d+)?( ?\(\d+\))?\.zip$`)

// exportName returns the name shared by all parts of one export, such as
// takeout-20261228T200000Z-1 for takeout-20261228T200000Z-1-002.zip. Each export is
// extracted to its own folder: another one may use the same names for other photos.
func exportName(zipName string) string {
	return "export " + partNumberRe.ReplaceAllString(strings.ToLower(zipName), "")
}

// Characters Windows does not allow in file names. A colon is the dangerous one:
// Windows would hide the content in an alternate data stream of another file.
var windowsReserved = strings.NewReplacer(":", "_", "<", "_", ">", "_", `"`, "_", "|", "_", "?", "_", "*", "_")

// extractZip extracts a ZIP into destDir, keeping its folders. It carries on past
// damaged entries and returns an error describing everything that was not extracted.
func extractZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if errors.Is(err, zip.ErrFormat) || errors.Is(err, io.ErrUnexpectedEOF) {
		return errors.New("not a complete ZIP file, so nothing in it could be read")
	}
	if err != nil {
		return err
	}
	defer r.Close()

	base := filepath.Clean(destDir) + string(os.PathSeparator)
	files, failed := 0, 0
	var first error
	for _, f := range r.File {
		dest := filepath.Join(destDir, windowsReserved.Replace(f.Name))
		if !strings.HasPrefix(dest+string(os.PathSeparator), base) {
			log.Printf("takeout: skipping suspicious path in ZIP: %s", f.Name)
			continue
		}
		if f.FileInfo().IsDir() {
			continue
		}
		files++
		if err := extractEntry(f, dest); err != nil {
			log.Printf("takeout: %s: cannot extract %s: %v", filepath.Base(zipPath), f.Name, err)
			failed++
			if first == nil {
				first = fmt.Errorf("%s: %w", filepath.Base(dest), err)
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d files could not be read (first: %v)", failed, files, first)
	}
	return nil
}

// extractEntry writes one ZIP entry. The file only gets its real name once it is
// complete and its checksum matched, so a damaged photo is never left behind.
func extractEntry(f *zip.File, dest string) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
		return err
	}
	in, err := f.Open()
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dest + ".part"
	if _, err := writeFile(tmp, in); err != nil {
		os.Remove(tmp)
		return err
	}
	// Never write over another photo; identical ones are found as duplicates later.
	if isMediaFile(dest) {
		dest = uniquePath(filepath.Split(dest))
	}
	return os.Rename(tmp, dest)
}

// writeFile writes r to path, flushes it to disk and returns its SHA-256.
func writeFile(path string, r io.Reader) (string, error) {
	out, err := os.Create(path)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(out, h), r)
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ── Google's JSON sidecars ────────────────────────────────────────────────────

// sidecar is the JSON file Google puts next to a photo. It holds the original file
// name and capture time, which the photo itself often lacks.
type sidecar struct {
	base    string // lower-case file name without the (n) counter and .json
	counter string // "(1)" when Google numbered files with the same name
	title   string
	taken   time.Time
	trashed bool
}

var counterRe = regexp.MustCompile(`\(\d+\)$`)

func splitCounter(s string) (rest, counter string) {
	counter = counterRe.FindString(s)
	return strings.TrimSuffix(s, counter), counter
}

// readSidecars reads every photo sidecar in dir.
func readSidecars(dir string) []sidecar {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []sidecar
	for _, e := range entries {
		name := strings.ToLower(e.Name())
		if e.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			log.Printf("takeout: cannot read %s: %v", e.Name(), err)
			continue
		}
		var j struct {
			Title string `json:"title"`
			Taken struct {
				Timestamp string `json:"timestamp"`
			} `json:"photoTakenTime"`
			Trashed bool `json:"trashed"`
		}
		if json.Unmarshal(raw, &j) != nil {
			continue
		}
		secs, err := strconv.ParseInt(j.Taken.Timestamp, 10, 64)
		if err != nil {
			continue // album metadata and the like
		}
		s := sidecar{title: j.Title, taken: time.Unix(secs, 0), trashed: j.Trashed}
		s.base, s.counter = splitCounter(strings.TrimSuffix(name, ".json"))
		out = append(out, s)
	}
	return out
}

// findSidecar returns the sidecar belonging to a media file, or nil. Google names
// it "<file>.supplemental-metadata.json" (older exports "<file>.json"), cuts long
// names short, and moves the counter: IMG(1).JPG has IMG.JPG.supplemental-metadata(1).json.
// Edited copies and Live Photo videos share the sidecar of the original photo.
func findSidecar(sidecars []sidecar, filename string) *sidecar {
	const suffix = ".supplemental-metadata"
	const cutLength = 40 // photo names shorter than this are never cut

	lookup := func(name, counter string) *sidecar {
		var best *sidecar
		for i := range sidecars {
			s := &sidecars[i]
			if s.counter != counter {
				continue
			}
			if s.base == name || s.base == name+suffix {
				return s
			}
			rest, whole := strings.CutPrefix(s.base, name)
			if whole && strings.HasPrefix(suffix, rest) || len(s.base) >= cutLength && strings.HasPrefix(name, s.base) {
				if best != nil {
					return nil // two photos could own it; no date beats a wrong one
				}
				best = s
			}
		}
		return best
	}

	name := strings.ToLower(filename)
	ext := filepath.Ext(name)
	full := strings.TrimSuffix(name, ext)
	stem, counter := splitCounter(full)

	if s := lookup(stem+ext, counter); s != nil {
		return s
	}
	if counter != "" { // the (1) may be part of the original name
		if s := lookup(name, ""); s != nil {
			return s
		}
	}
	if original, edited := strings.CutSuffix(stem, "-edited"); edited {
		return lookup(original+ext, counter)
	}
	if ext == ".mov" || ext == ".mp4" {
		for _, still := range []string{".heic", ".jpg", ".jpeg"} {
			if s := lookup(stem+still, counter); s != nil {
				return s
			}
		}
	}
	return nil
}

// ── The existing library ──────────────────────────────────────────────────────

// libraryFile is a media file already in the media folder.
type libraryFile struct {
	path  string
	taken time.Time // the phone sync sets the file time to the capture time
	size  int64
}

// library indexes the media folder for comparing against an import.
type library struct {
	bySize map[int64][]string       // non-empty files, for comparing contents
	byName map[string][]libraryFile // every file, by the names Google may use for it
	hashes map[string]string
}

var syncPrefixRe = regexp.MustCompile(`^\d{4}-\d\d-\d\dt\d{6}_`)

// nameKey makes file names comparable: lower case, and .jpeg equals .jpg.
func nameKey(name string) string {
	name = strings.ToLower(name)
	if stem, ok := strings.CutSuffix(name, ".jpeg"); ok {
		return stem + ".jpg"
	}
	return name
}

// googleNames returns the names Google may use for a file saved by the phone sync,
// which turns IMG_1.HEIC into 2025-06-01T120000_IMG_1.heic and adds _Original or
// _edit when a photo was edited.
func googleNames(filename string) []string {
	key := nameKey(filename)
	key = strings.TrimPrefix(key, syncPrefixRe.FindString(key))
	names := []string{key}
	ext := filepath.Ext(key)
	stem := strings.TrimSuffix(key, ext)
	if s, ok := strings.CutSuffix(stem, "_edit"); ok {
		names = append(names, strings.TrimSuffix(s, "_original")+"-edited"+ext)
	} else if s, ok := strings.CutSuffix(stem, "_original"); ok {
		names = append(names, s+ext)
	}
	return names
}

func scanLibrary(mediaFolder string) (*library, error) {
	lib := &library{bySize: map[int64][]string{}, byName: map[string][]libraryFile{}, hashes: map[string]string{}}
	err := filepath.WalkDir(mediaFolder, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != mediaFolder && isHiddenDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !isMediaFile(path) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > 0 {
			lib.bySize[info.Size()] = append(lib.bySize[info.Size()], path)
		}
		f := libraryFile{path: path, taken: info.ModTime(), size: info.Size()}
		for _, name := range googleNames(d.Name()) {
			lib.byName[name] = append(lib.byName[name], f)
		}
		return nil
	})
	return lib, err
}

func (l *library) hash(path string) (string, error) {
	if h, ok := l.hashes[path]; ok {
		return h, nil
	}
	h, err := hashFile(path)
	if err == nil {
		l.hashes[path] = h
	}
	return h, err
}

// hasContent reports whether a file with exactly the same bytes is known already.
// Only files of the same size are read.
func (l *library) hasContent(path string, size int64) (bool, error) {
	if len(l.bySize[size]) == 0 {
		return false, nil
	}
	want, err := l.hash(path)
	if err != nil {
		return false, err
	}
	for _, other := range l.bySize[size] {
		if h, err := l.hash(other); err == nil && h == want {
			return true, nil
		}
	}
	return false, nil
}

// sameMoment compares capture times. The phone sync stored local time, so a photo
// taken while travelling may be off by a time zone (a multiple of 15 minutes).
func sameMoment(a, b time.Time) bool {
	diff := a.Sub(b).Abs()
	if diff > 14*time.Hour+2*time.Second {
		return false
	}
	rest := diff % (15 * time.Minute)
	return rest <= 2*time.Second || rest >= 15*time.Minute-2*time.Second
}

// ── Planning the import ───────────────────────────────────────────────────────

// Photo and video types that Google exports but Harbor cannot show.
var unsupportedMedia = map[string]bool{
	".gif": true, ".webp": true, ".dng": true, ".tif": true, ".tiff": true, ".bmp": true,
	".heif": true, ".avif": true, ".m4v": true, ".avi": true, ".mkv": true, ".3gp": true,
	".webm": true, ".mpg": true, ".mpeg": true, ".mts": true, ".wmv": true, ".mp": true,
	".cr2": true, ".nef": true, ".arw": true,
}

func isMediaFile(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return supportedExts[ext] || unsupportedMedia[ext]
}

// importFile is one photo or video to bring into the library.
type importFile struct {
	src   string
	taken time.Time // zero if Google's sidecar is missing
	names []string  // possible original names
	fill  string    // empty library file to replace; "" adds a new file
}

type importPlan struct {
	files       []importFile
	fillCount   int            // files that replace an empty one
	dupCount    int            // same contents already in the library
	otherCount  int            // same name and time as a library file, different contents
	trashCount  int            // in Google's trash
	emptyCount  int            // 0 bytes in the export itself
	unsupported map[string]int // extension → files Harbor cannot show
}

// planImport compares every extracted photo with the library. It changes nothing.
func planImport(extractDir, mediaFolder string, onProgress func(done, total int)) (*importPlan, error) {
	lib, err := scanLibrary(mediaFolder)
	if err != nil {
		return nil, fmt.Errorf("cannot read the media folder: %w", err)
	}

	type candidate struct {
		path string
		side *sidecar
	}
	var dated, undated []candidate
	sidecars := map[string][]sidecar{}
	err = filepath.WalkDir(extractDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isMediaFile(path) {
			return err
		}
		dir := filepath.Dir(path)
		if _, ok := sidecars[dir]; !ok {
			sidecars[dir] = readSidecars(dir)
		}
		if side := findSidecar(sidecars[dir], d.Name()); side != nil {
			dated = append(dated, candidate{path, side})
		} else {
			undated = append(undated, candidate{path, nil})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Album folders repeat photos, sometimes without the sidecar. Dated files go
	// first so that the copy which knows its date is the one that is kept.
	candidates := append(dated, undated...)
	plan := &importPlan{unsupported: map[string]int{}}
	for i, c := range candidates {
		onProgress(i+1, len(candidates))
		path, side := c.path, c.side
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if info.Size() == 0 {
			plan.emptyCount++
			continue
		}
		dir, name := filepath.Split(path)
		file := importFile{src: path, names: []string{nameKey(name)}}
		if side != nil {
			file.taken = side.taken
			// The title is the uncut name, but for an edited copy or a Live Photo
			// video it names the original photo, not this file.
			title := nameKey(side.title)
			edited := strings.Contains(strings.ToLower(name), "-edited")
			if title != file.names[0] && !edited && filepath.Ext(title) == filepath.Ext(file.names[0]) {
				file.names = append(file.names, title)
			}
		}

		folder := strings.ToLower(filepath.Base(filepath.Clean(dir)))
		if folder == "trash" || folder == "bin" || side != nil && side.trashed {
			plan.trashCount++
			continue
		}
		dup, err := lib.hasContent(path, info.Size())
		if err != nil {
			return nil, err
		}
		if dup {
			plan.dupCount++
			continue
		}
		plan.files = append(plan.files, file)
		// Later copies of this photo, such as those in album folders, are duplicates.
		lib.bySize[info.Size()] = append(lib.bySize[info.Size()], path)
	}

	matchEmptyFiles(plan, lib)

	// Anything Harbor cannot show is left out, unless it fills an empty file.
	keep := plan.files[:0]
	for _, f := range plan.files {
		if ext := strings.ToLower(filepath.Ext(f.src)); f.fill == "" && !supportedExts[ext] {
			plan.unsupported[ext]++
			continue
		}
		if f.fill == "" && matchesExisting(f, lib) {
			plan.otherCount++
		}
		keep = append(keep, f)
	}
	plan.files = keep
	return plan, nil
}

// matchEmptyFiles pairs photos with the empty library files they belong in: same
// original name and same capture time. If more than one photo fits an empty file,
// or the other way round, it is left empty and the photo is added as a new file.
func matchEmptyFiles(plan *importPlan, lib *library) {
	fits := map[int][]string{}
	claims := map[string]int{}
	for i, f := range plan.files {
		seen := map[string]bool{}
		for _, name := range f.names {
			for _, l := range lib.byName[name] {
				if l.size == 0 && !f.taken.IsZero() && sameMoment(f.taken, l.taken) && !seen[l.path] {
					seen[l.path] = true
					fits[i] = append(fits[i], l.path)
					claims[l.path]++
				}
			}
		}
	}
	for i, empties := range fits {
		if len(empties) == 1 && claims[empties[0]] == 1 {
			plan.files[i].fill = empties[0]
			plan.fillCount++
		}
	}
}

func matchesExisting(f importFile, lib *library) bool {
	for _, name := range f.names {
		for _, l := range lib.byName[name] {
			if l.size > 0 && !f.taken.IsZero() && sameMoment(f.taken, l.taken) {
				return true
			}
		}
	}
	return false
}

// ── Writing into the library ──────────────────────────────────────────────────

var errNotEmpty = errors.New("the empty file has been filled in since the preview")

// placeFile copies f into the library and returns where it went. The copy is
// written under a temporary name and checked against the source before it gets its
// real one. Only a file that is still 0 bytes is ever replaced.
func placeFile(f importFile, mediaFolder string) (string, error) {
	dest := f.fill
	if dest == "" {
		dest = uniquePath(mediaFolder, filepath.Base(f.src))
	} else if err := stillEmpty(dest); err != nil {
		return "", err
	}

	in, err := os.Open(f.src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	tmp := filepath.Join(filepath.Dir(dest), ".harbor-import.tmp")
	defer os.Remove(tmp)
	want, err := writeFile(tmp, in)
	if err != nil {
		return "", err
	}
	if got, err := hashFile(tmp); err != nil {
		return "", err
	} else if got != want {
		return "", errors.New("the copy does not match the original")
	}
	if !f.taken.IsZero() {
		if err := os.Chtimes(tmp, f.taken, f.taken); err != nil {
			return "", err
		}
	}

	if f.fill != "" {
		if err := stillEmpty(dest); err != nil {
			return "", err
		}
		// The phone sync marks its files read-only, which blocks replacing them.
		if err := os.Chmod(dest, 0644); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		return "", err
	}
	return dest, nil
}

func stillEmpty(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Size() != 0 {
		return errNotEmpty
	}
	return nil
}
