package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBackupFolderInsideThePhotoFolder(t *testing.T) {
	root := t.TempDir()
	photos := filepath.Join(root, "Photos")
	os.MkdirAll(filepath.Join(photos, "2025-06"), 0755)
	link := filepath.Join(root, "link")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, photos).CombinedOutput(); err != nil {
		t.Fatalf("cannot make a link: %v %s", err, out)
	}
	for _, c := range []struct {
		dest string
		want bool
	}{
		{photos, true},
		{photos + `\`, true},
		{filepath.Join(root, "PHOTOS"), true},
		{filepath.Join(photos, "Backup"), true}, // not there yet
		{filepath.Join(photos, "2025-06", "a", "b"), true},
		{filepath.Join(root, "other", "..", "photos", "Backup"), true},
		{link, true},
		{filepath.Join(link, "Backup"), true},
		{filepath.Join(root, "Photos Backup"), false}, // only begins the same
		{filepath.Join(root, "Backup"), false},
		{root, false},
		{`Z:\not there\Backup`, false},
	} {
		if got := isInside(c.dest, photos); got != c.want {
			t.Errorf("%s: got %v, want %v", c.dest, got, c.want)
		}
	}
	if err := newBackupJob(root, nil).start(photos, filepath.Join(photos, "Backup"), newBroker()); err != errBackupInside {
		t.Errorf("the backup started: %v", err)
	}
}

func TestBackupStatusTellsTheTruth(t *testing.T) {
	root := t.TempDir()
	photos, dest := filepath.Join(root, "Photos"), filepath.Join(root, "Backup")
	db := initDB(filepath.Join(root, "test.db"))
	defer db.Close()
	add := func(path, content string) {
		t.Helper()
		write(t, path, content, taken)
		if _, err := db.Exec(`INSERT INTO media (path) VALUES (?)`, path); err != nil {
			t.Fatal(err)
		}
	}
	b := newBackupJob(root, db)
	check := func(name, src, dest string, done bool, added, elsewhere, empty int) {
		t.Helper()
		s := b.statusMap(src, dest)
		if (s["last_backup_at"] != "") != done || s["new_files"] != added || s["other_files"] != elsewhere || s["empty_files"] != empty {
			t.Errorf("%s: %v", name, s)
		}
	}
	run := func() {
		t.Helper()
		if err := b.start(photos, dest, newBroker()); err != nil {
			t.Fatal(err)
		}
		for i := 0; b.statusMap(photos, dest)["status"] == "running"; i++ {
			if i > 200 {
				t.Fatal("the backup does not end")
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	good := filepath.Join(photos, "2025-06", "a.jpg")
	add(good, "a good photo")
	check("never backed up", photos, dest, false, 0, 0, 0)
	run()
	check("backed up", photos, dest, true, 0, 0, 0)
	check("typed in another way", photos+`\`, filepath.Join(root, "BACKUP"), true, 0, 0, 0)
	check("another destination", photos, filepath.Join(root, "Backup 2"), false, 0, 0, 0)
	check("another photo folder", filepath.Join(root, "Other"), dest, false, 0, 0, 0)

	add(filepath.Join(photos, "2025-07", "b.jpg"), "new")
	add(filepath.Join(root, "Photos old", "c.jpg"), "elsewhere")
	check("new photos", photos, dest, true, 1, 1, 0)

	// The original is damaged: the backup keeps the good copy.
	write(t, good, "", taken.Add(time.Hour))
	write(t, filepath.Join(dest, "only here.jpg"), "deleted on the PC", taken)
	run()
	check("after the next backup", photos, dest, true, 0, 1, 1)
	for path, want := range map[string]string{`2025-06\a.jpg`: "a good photo", `2025-07\b.jpg`: "new", "only here.jpg": "deleted on the PC"} {
		if got, _ := os.ReadFile(filepath.Join(dest, path)); string(got) != want {
			t.Errorf("%s in the backup: %q, want %q", path, got, want)
		}
	}

	b = newBackupJob(root, db)
	check("after a restart", photos, dest, true, 0, 1, 1)

	// A file stands where the backup folder should be.
	dest = filepath.Join(root, "a file")
	write(t, dest, "x", taken)
	run()
	check("failed", photos, dest, false, 0, 0, 0)
	if s := b.statusMap(photos, dest); s["status"] != "error" || !strings.Contains(s["error"].(string), dest) {
		t.Errorf("the failure does not name the folder: %v", s)
	}
}

// The watcher finds the photos of a Takeout import and writes at the same moment.
func TestDetailsAreSavedWhileOthersWrite(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	const photos = 300
	for i := range photos {
		if _, err := db.Exec(`INSERT INTO media (path) VALUES (?)`, fmt.Sprint(i)); err != nil {
			t.Fatal(err)
		}
	}
	stop := make(chan struct{})
	var writers sync.WaitGroup
	for w := range 4 {
		writers.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					db.Exec(`INSERT OR IGNORE INTO media (path) VALUES (?)`, fmt.Sprint("new ", w, " ", i))
				}
			}
		})
	}
	for i := range photos {
		if err := saveDetails(db, fmt.Sprint(i), &photoDetails{taken: taken, favorite: true, albums: []string{"Trip"}}); err != nil {
			t.Errorf("photo %d: %v", i, err)
		}
	}
	close(stop)
	writers.Wait()
	var dated, inAlbum int
	db.QueryRow(`SELECT COUNT(*) FROM media WHERE date_taken <> '' AND favorite = 1`).Scan(&dated)
	db.QueryRow(`SELECT COUNT(*) FROM album_media`).Scan(&inAlbum)
	if dated != photos || inAlbum != photos {
		t.Errorf("%d dated and %d in the album, want %d", dated, inAlbum, photos)
	}
}
