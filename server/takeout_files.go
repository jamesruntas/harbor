package main

import (
	"archive/zip"
	"crypto/sha256"
	"database/sql"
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
	"slices"
	"sort"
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

const exportPrefix = "export "

var partNumberRe = regexp.MustCompile(`(-\d+)?( ?\(\d+\))?\.zip$`)

// exportName returns the name shared by all parts of one export, such as
// takeout-20261228T200000Z-1 for takeout-20261228T200000Z-1-002.zip. Each export is
// extracted to its own folder: another one may use the same names for other photos.
func exportName(zipName string) string {
	return exportPrefix + partNumberRe.ReplaceAllString(strings.ToLower(zipName), "")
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
		if dest, err = uniquePath(filepath.Split(dest)); err != nil {
			os.Remove(tmp)
			return err
		}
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

	favorite bool
	lat, lon float64
}

// googleFolder is what the JSON files in one Takeout folder say.
type googleFolder struct {
	sidecars []sidecar
	title    string // album title, if the folder describes an album
}

type geo struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

var counterRe = regexp.MustCompile(`\(\d+\)$`)

func splitCounter(s string) (rest, counter string) {
	counter = counterRe.FindString(s)
	return strings.TrimSuffix(s, counter), counter
}

// readFolder reads every photo sidecar in dir, and its album title.
func readFolder(dir string) googleFolder {
	var out googleFolder
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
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
			Trashed   bool `json:"trashed"`
			Favorited bool `json:"favorited"`
			Geo       geo  `json:"geoData"`
			GeoExif   geo  `json:"geoDataExif"`
		}
		if json.Unmarshal(raw, &j) != nil {
			continue
		}
		secs, err := strconv.ParseInt(j.Taken.Timestamp, 10, 64)
		if err != nil {
			if j.Title != "" { // not a photo, so it describes the album
				out.title = j.Title
			}
			continue
		}
		s := sidecar{title: j.Title, taken: time.Unix(secs, 0), trashed: j.Trashed, favorite: j.Favorited}
		if j.Geo == (geo{}) {
			j.Geo = j.GeoExif
		}
		s.lat, s.lon = j.Geo.Latitude, j.Geo.Longitude
		s.base, s.counter = splitCounter(strings.TrimSuffix(name, ".json"))
		out.sidecars = append(out.sidecars, s)
	}
	return out
}

// Google names its folders in the language of the account. These are the names in the most
// common ones; isYearFolder also recognizes the year folders of others.
var (
	yearFolderRe = regexp.MustCompile(`^(photos from|fotos von|fotos aus|photos de|photos du|fotos de|fotos del|foto del|foto da|foto dal|foto's van|foto's uit) \d{4}$`)

	// Folders that hold photos but are not albums.
	notAlbums = map[string]bool{
		"takeout": true, "google photos": true, "google fotos": true, "google foto": true, "google foto's": true,
		"archive": true, "archiv": true, "archivo": true, "archivio": true, "archief": true, "arquivo": true, "archives": true,
		"failed videos": true,
	}
	trashFolders = map[string]bool{
		"trash": true, "bin": true, "papierkorb": true, "corbeille": true, "papelera": true, "cestino": true,
		"prullenbak": true, "lixeira": true, "lixo": true,
	}

	oneYear = regexp.MustCompile(`^\D*((?:19|20)\d\d)\D*$`)
)

// isAlbum reports whether a Takeout folder is an album the user made.
func isAlbum(dir string, folder googleFolder) bool {
	name := strings.ToLower(filepath.Base(dir))
	return !notAlbums[name] && !trashFolders[name] && !strings.HasPrefix(name, exportPrefix) && !isYearFolder(name, folder)
}

// isYearFolder reports whether Google sorted these photos by year. In a language that is
// not in the list it goes by this: albums come with a title, and a year folder holds only
// photos from the year in its name.
func isYearFolder(name string, folder googleFolder) bool {
	if yearFolderRe.MatchString(strings.ReplaceAll(name, "’", "'")) {
		return true
	}
	m := oneYear.FindStringSubmatch(name)
	if m == nil || folder.title != "" || len(folder.sidecars) == 0 {
		return false
	}
	for _, s := range folder.sidecars {
		// New Year's Eve can be in either year, depending on the time zone.
		if s.taken.AddDate(0, 0, -1).Format("2006") != m[1] && s.taken.AddDate(0, 0, 1).Format("2006") != m[1] {
			return false
		}
	}
	return true
}

// Google adds this to the name of an edited copy, in the language of the account.
var editedSuffixes = []string{"-edited", "-bearbeitet", "-modifié", "-editado", "-editada", "-modificato", "-modificata", "-bewerkt"}

// cutEdited returns the name of the original if stem names an edited copy.
func cutEdited(stem string) (string, bool) {
	for _, suffix := range editedSuffixes {
		if original, ok := strings.CutSuffix(stem, suffix); ok {
			return original, true
		}
	}
	return stem, false
}

// albumNames gives each album folder its name: the title from Google, or the folder
// name when there is no title or a different album has the same one.
func albumNames(folders map[string]googleFolder) map[string]string {
	dirs := make([]string, 0, len(folders))
	for dir := range folders {
		if isAlbum(dir, folders[dir]) {
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	names := map[string]string{}
	owner := map[string]string{} // title → folder name using it
	for _, dir := range dirs {
		base, title := filepath.Base(dir), folders[dir].title
		if used, taken := owner[title]; title == "" || taken && used != base {
			title = base
		}
		owner[title] = base
		names[dir] = title
	}
	return names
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
	if original, edited := cutEdited(stem); edited {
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

// nameKey makes file names comparable: lower case, .jpeg equals .jpg, and edited copies
// end in -edited.
func nameKey(name string) string {
	name = strings.ToLower(name)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if ext == ".jpeg" {
		ext = ".jpg"
	}
	if original, edited := cutEdited(stem); edited {
		stem = original + "-edited"
	}
	return stem + ext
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
		if path != mediaFolder && errors.Is(err, fs.ErrPermission) {
			// Harbor may not look into this folder, now or later. Any other error could be
			// a drive that fails, and photos not seen now would be stored twice.
			log.Printf("library: skipped %s: %v", path, err)
			return nil
		}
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

// findContent returns a known file with exactly the same bytes, or "". Only files of
// the same size are read.
func (l *library) findContent(path string, size int64) (string, error) {
	if len(l.bySize[size]) == 0 {
		return "", nil
	}
	want, err := l.hash(path)
	if err != nil {
		return "", err
	}
	for _, other := range l.bySize[size] {
		if h, err := l.hash(other); err == nil && h == want {
			return other, nil
		}
	}
	return "", nil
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
	".dng": true, ".cr2": true, ".cr3": true, ".nef": true, ".arw": true, ".raf": true, ".orf": true, ".rw2": true, ".mp": true,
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

// photoDetails is what Google knows about a photo beyond the file itself. Every copy
// in the export adds to it: the one in the year folder and those in albums.
type photoDetails struct {
	taken    time.Time
	favorite bool
	lat, lon float64
	albums   []string
}

func (d *photoDetails) add(s *sidecar, album string) {
	if s != nil {
		if d.taken.IsZero() {
			d.taken = s.taken
		}
		d.favorite = d.favorite || s.favorite
		if d.lat == 0 && d.lon == 0 {
			d.lat, d.lon = s.lat, s.lon
		}
	}
	if album != "" && !slices.Contains(d.albums, album) {
		d.albums = append(d.albums, album)
	}
}

type importPlan struct {
	files       []importFile
	details     map[string]*photoDetails // by importFile.src, or by path for library files
	albumCount  int                      // albums with at least one photo Harbor can show
	favCount    int                      // favourites
	detailCount int                      // library files that Google has such details for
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
	folders := map[string]googleFolder{}
	err = filepath.WalkDir(extractDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isMediaFile(path) {
			return err
		}
		dir := filepath.Dir(path)
		if _, ok := folders[dir]; !ok {
			folders[dir] = readFolder(dir)
		}
		if side := findSidecar(folders[dir].sidecars, d.Name()); side != nil {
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
	albums := albumNames(folders)
	plan := &importPlan{unsupported: map[string]int{}, details: map[string]*photoDetails{}}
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
			edited := strings.Contains(file.names[0], "-edited")
			if title != file.names[0] && !edited && filepath.Ext(title) == filepath.Ext(file.names[0]) {
				file.names = append(file.names, title)
			}
		}

		folder := strings.ToLower(filepath.Base(filepath.Clean(dir)))
		if trashFolders[folder] || side != nil && side.trashed {
			plan.trashCount++
			continue
		}
		same, err := lib.findContent(path, info.Size())
		if err != nil {
			return nil, err
		}
		target := path
		if same != "" {
			target = same
		}
		if plan.details[target] == nil {
			plan.details[target] = &photoDetails{}
		}
		plan.details[target].add(side, albums[filepath.Clean(dir)])
		if same != "" {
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
			delete(plan.details, f.src)
			continue
		}
		if f.fill == "" && matchesExisting(f, lib) {
			plan.otherCount++
		}
		keep = append(keep, f)
	}
	plan.files = keep
	plan.countDetails()
	return plan, nil
}

func (p *importPlan) countDetails() {
	isNew := map[string]bool{}
	for _, f := range p.files {
		isNew[f.src] = true
	}
	albums := map[string]bool{}
	for path, d := range p.details {
		for _, a := range d.albums {
			albums[a] = true
		}
		if d.favorite {
			p.favCount++
		}
		if !isNew[path] && (d.favorite || len(d.albums) > 0 || d.lat != 0 || d.lon != 0) {
			p.detailCount++
		}
	}
	p.albumCount = len(albums)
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
		var err error
		if dest, err = uniquePath(mediaFolder, filepath.Base(f.src)); err != nil {
			return "", err
		}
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

// saveDetails stores Google's albums, favourites, locations and dates for a file in
// the library. Dates and locations only fill gaps; what the photo itself says wins.
func saveDetails(db *sql.DB, path string, d *photoDetails) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRow(`SELECT id FROM media WHERE path = ? COLLATE NOCASE`, path).Scan(&id); err != nil {
		return err
	}
	if !d.taken.IsZero() {
		// Screenshots and saved pictures carry no date of their own. A name that says only
		// the day is less than what is known here.
		dayOnly := dateFromName(path)
		if !strings.HasSuffix(dayOnly, noTime) {
			dayOnly = ""
		}
		if _, err := tx.Exec(`UPDATE media SET date_taken = ? WHERE id = ? AND (NOT `+hasDate+` OR date_taken = ?)`,
			d.taken.Format(exifDate), id, dayOnly); err != nil {
			return err
		}
	}
	if d.lat != 0 || d.lon != 0 {
		if _, err := tx.Exec(`UPDATE media SET latitude = ?, longitude = ?
			WHERE id = ? AND COALESCE(latitude, 0) = 0 AND COALESCE(longitude, 0) = 0`, d.lat, d.lon, id); err != nil {
			return err
		}
	}
	if d.favorite {
		if _, err := tx.Exec(`UPDATE media SET favorite = 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for _, album := range d.albums {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO albums (name) VALUES (?)`, album); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO album_media (album_id, media_id)
			SELECT id, ? FROM albums WHERE name = ?`, id, album); err != nil {
			return err
		}
	}
	return tx.Commit()
}
