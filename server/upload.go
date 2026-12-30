package main

import (
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	exiftool "github.com/barasher/go-exiftool"
)

// Shown on the phone, so without the path, which means nothing there.
const noMediaFolder = "Harbor can't open its photo folder on the PC. Check that the drive is connected and that the folder in Harbor's Settings exists."

const uploadTempPattern = ".harbor-upload-*.tmp"

// How long a listing of the media folder is reused while the phone is uploading.
const uploadScanTTL = time.Minute

var errEmptyUpload = errors.New("the file is empty")

// phoneItem is one photo or video on the phone.
type phoneItem struct {
	Name  string `json:"name"`
	Taken int64  `json:"taken"` // capture time, milliseconds since 1970
}

// uploader receives photos from the phone. It never stores the same contents twice
// and never replaces a file, except one that is 0 bytes.
type uploader struct {
	exiftoolPath string
	db           *sql.DB
	thumb        *Thumbnailer
	broker       *Broker

	mu        sync.Mutex // one file is placed at a time
	lib       *library
	libFolder string
	libRead   time.Time
	et        *exiftool.Exiftool // started with the first upload, then kept
}

// removeStaleUploads deletes what an upload cut short by closing Harbor left behind.
func removeStaleUploads(mediaFolder string) {
	stale, _ := filepath.Glob(filepath.Join(mediaFolder, uploadTempPattern))
	for _, path := range stale {
		os.Remove(path)
	}
}

// library returns a recent listing of the media folder. The caller holds u.mu.
func (u *uploader) library(mediaFolder string) (*library, error) {
	if u.lib != nil && u.libFolder == mediaFolder && time.Since(u.libRead) < uploadScanTTL {
		return u.lib, nil
	}
	lib, err := scanLibrary(mediaFolder)
	if err != nil {
		log.Printf("upload: cannot read the media folder: %v", err)
		return nil, errors.New(noMediaFolder)
	}
	u.lib, u.libFolder, u.libRead = lib, mediaFolder, time.Now()
	return lib, nil
}

// wanted reports whether Harbor stores a file with this name at all. Media from
// Snapchat chats is left out on purpose.
func wanted(name string) bool {
	return supportedExts[strings.ToLower(filepath.Ext(name))] &&
		!strings.HasPrefix(strings.ToLower(name), "cm-chat-media-")
}

// check tells the phone what to do with each item: "have" (already in the library),
// "send", or "skip" (Harbor does not store it).
//
// "have" needs the same name and the same second, and each library file counts for one
// item only. When in doubt the answer is "send": contents are compared on arrival, so
// a needless upload costs time while a wrong "have" would cost a photo.
func (u *uploader) check(items []phoneItem, mediaFolder string) ([]string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	lib, err := u.library(mediaFolder)
	if err != nil {
		return nil, err
	}
	claimed := map[string]bool{}
	out := make([]string, len(items))
	for i, item := range items {
		if !wanted(item.Name) {
			out[i] = "skip"
			continue
		}
		out[i] = "send"
		taken := time.UnixMilli(item.Taken)
		for _, l := range lib.byName[nameKey(item.Name)] {
			if l.size == 0 || claimed[l.path] || taken.Sub(l.taken).Abs() > 2*time.Second {
				continue
			}
			if info, err := os.Stat(l.path); err == nil && info.Size() > 0 {
				claimed[l.path] = true
				out[i] = "have"
				break
			}
		}
	}
	return out, nil
}

// has reports whether the library holds a file with exactly this content.
func (u *uploader) has(size int64, sum string, mediaFolder string) (bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	lib, err := u.library(mediaFolder)
	if err != nil || size <= 0 {
		return false, err
	}
	for _, path := range lib.bySize[size] {
		// The listing may be a minute old, so look at the file itself.
		if got, n, err := md5File(path); err == nil && n == size && strings.EqualFold(got, sum) {
			return true, nil
		}
	}
	return false, nil
}

func md5File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := md5.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// receive stores one file and returns what happened ("added", "filled" an empty file,
// or "duplicate") and where the photo is.
func (u *uploader) receive(body io.Reader, name string, taken time.Time, mediaFolder string) (string, string, error) {
	// The temporary name keeps the watcher away until the file is complete.
	f, err := os.CreateTemp(mediaFolder, uploadTempPattern)
	if err != nil {
		return "", "", err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	sum, err := writeFile(tmp, body)
	if err != nil {
		return "", "", err
	}
	info, err := os.Stat(tmp)
	if err != nil {
		return "", "", err
	}
	if info.Size() == 0 {
		return "", "", errEmptyUpload
	}
	if err := os.Chtimes(tmp, taken, taken); err != nil {
		return "", "", err
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	lib, err := u.library(mediaFolder)
	if err != nil {
		return "", "", err
	}
	lib.hashes[tmp] = sum
	defer delete(lib.hashes, tmp)
	same, err := lib.findContent(tmp, info.Size())
	if err != nil {
		return "", "", err
	}
	if same != "" {
		// The listing may be a minute old: the file must still be there.
		if now, err := os.Stat(same); err == nil && now.Size() == info.Size() {
			return "duplicate", same, nil
		}
	}

	status := "filled"
	dest := emptyFileFor(lib, name, taken)
	if dest != "" {
		// The phone sync marks its files read-only, which blocks replacing them.
		if err := os.Chmod(dest, 0644); err != nil {
			return "", "", err
		}
	} else {
		status = "added"
		// Same folders and names as the phone sync used, so the library stays uniform.
		local := taken.Local()
		dir := filepath.Join(mediaFolder, local.Format("2006-01"))
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", "", err
		}
		if dest, err = uniquePath(dir, local.Format("2006-01-02T150405")+"_"+name); err != nil {
			return "", "", err
		}
	}
	if err := os.Rename(tmp, dest); err != nil {
		return "", "", err
	}

	lib.hashes[dest] = sum
	lib.bySize[info.Size()] = append(lib.bySize[info.Size()], dest)
	for _, n := range googleNames(filepath.Base(dest)) {
		lib.byName[n] = append(lib.byName[n], libraryFile{path: dest, taken: taken, size: info.Size()})
	}
	u.index(dest, taken)
	return status, dest, nil
}

// emptyFileFor returns the 0-byte library file this photo belongs in: same name and
// same capture time. If several fit, none is used and the photo is added instead.
func emptyFileFor(lib *library, name string, taken time.Time) string {
	found := ""
	for _, n := range googleNames(name) {
		for _, l := range lib.byName[n] {
			if l.size != 0 || l.path == found || !sameMoment(taken, l.taken) || stillEmpty(l.path) != nil {
				continue
			}
			if found != "" {
				return ""
			}
			found = l.path
		}
	}
	return found
}

// index adds a received file to the library. If ExifTool cannot start the photo is
// still safe on disk, and the next start of Harbor picks it up.
func (u *uploader) index(path string, taken time.Time) {
	if u.et == nil {
		et, err := newExiftool(u.exiftoolPath)
		if err != nil {
			log.Printf("upload: %s saved but not indexed: %v", filepath.Base(path), err)
			return
		}
		u.et = et
	}
	indexFile(path, u.et, u.db, u.thumb)
	// Screenshots and saved pictures carry no date of their own.
	if err := saveDetails(u.db, path, &photoDetails{taken: taken}); err != nil {
		log.Printf("upload: cannot save the date of %s: %v", filepath.Base(path), err)
	}
	u.broker.publish("new-file")
}

// registerUploadHandlers adds the requests the phone uses to upload. importing reports
// whether a Takeout import is under way: it has already compared its photos with the
// library, so anything arriving now could end up stored twice.
func registerUploadHandlers(mux *http.ServeMux, cfg *settingsStore, u *uploader, importing func() bool) {
	ready := func(w http.ResponseWriter) string {
		mediaFolder := cfg.get().MediaFolder
		if mediaFolder == "" {
			http.Error(w, "No photo folder is set in Harbor. Choose one in its Settings on the PC.", http.StatusInternalServerError)
			return ""
		}
		if !isFolder(mediaFolder) {
			// The phone waits and tries again.
			http.Error(w, noMediaFolder, http.StatusServiceUnavailable)
			return ""
		}
		if importing() {
			http.Error(w, "Harbor is importing from Google Takeout", http.StatusServiceUnavailable)
			return ""
		}
		return mediaFolder
	}

	// POST /api/upload/check — which of these photos does the library still need?
	mux.HandleFunc("POST /api/upload/check", func(w http.ResponseWriter, r *http.Request) {
		mediaFolder := ready(w)
		if mediaFolder == "" {
			return
		}
		var req struct {
			Items []phoneItem `json:"items"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20)).Decode(&req); err != nil {
			http.Error(w, "invalid request: "+err.Error(), http.StatusBadRequest)
			return
		}
		results, err := u.check(req.Items, mediaFolder)
		if err != nil {
			log.Printf("upload: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"results": results})
	})

	// POST /api/upload/have — is a file with exactly this content in the library? It saves
	// sending one again. MD5, because that is what the phone can work out itself.
	mux.HandleFunc("POST /api/upload/have", func(w http.ResponseWriter, r *http.Request) {
		mediaFolder := ready(w)
		if mediaFolder == "" {
			return
		}
		var req struct {
			Size int64  `json:"size"`
			MD5  string `json:"md5"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&req); err != nil || len(req.MD5) != 32 {
			http.Error(w, "size and md5 are required", http.StatusBadRequest)
			return
		}
		have, err := u.has(req.Size, req.MD5, mediaFolder)
		if err != nil {
			log.Printf("upload: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"have": have})
	})

	// POST /api/upload — receive one photo or video. The body is the file itself, so
	// videos of any size stream straight to disk.
	mux.HandleFunc("POST /api/upload", func(w http.ResponseWriter, r *http.Request) {
		mediaFolder := ready(w)
		if mediaFolder == "" {
			return
		}
		name, err := url.PathUnescape(r.Header.Get("X-Harbor-Filename"))
		name = windowsReserved.Replace(filepath.Base(name))
		ms, msErr := strconv.ParseInt(r.Header.Get("X-Harbor-Taken"), 10, 64)
		if err != nil || msErr != nil || ms <= 0 {
			http.Error(w, "X-Harbor-Filename and X-Harbor-Taken are required", http.StatusBadRequest)
			return
		}
		if !wanted(name) {
			http.Error(w, "Harbor does not store this kind of file", http.StatusUnsupportedMediaType)
			return
		}

		status, path, err := u.receive(r.Body, name, time.UnixMilli(ms), mediaFolder)
		if errors.Is(err, errEmptyUpload) {
			log.Printf("upload: refused %s: 0 bytes", name)
			http.Error(w, "The phone sent an empty file", http.StatusUnprocessableEntity)
			return
		}
		if err != nil {
			log.Printf("upload: cannot save %s: %v", name, err)
			http.Error(w, "Could not save the file: "+err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("upload: %s: %s", name, status)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"status": status, "filename": filepath.Base(path)})
	})
}
