package main

import (
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	exiftool "github.com/barasher/go-exiftool"
)

const exifDate = "2006:01:02 15:04:05"

// ownDate is the date in a file as it is written there. Photos use DateTimeOriginal,
// most videos only CreateDate.
func ownDate(get func(string) string) string {
	date := get("DateTimeOriginal")
	if date == "" {
		date = get("CreateDate")
	}
	// Videos saved from other apps often have an all-zero date, which means unknown.
	if strings.HasPrefix(date, "0000") {
		return ""
	}
	return date
}

// dateTaken is when a photo or video was taken, by the clock of that place.
//
// MP4 and MOV files keep CreateDate in UTC. iPhones add CreationDate, which has the local
// time and its offset; for other videos the time is converted to this PC's time zone.
func dateTaken(filename string, get func(string) string) string {
	own := ownDate(get)
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".mp4", ".mov", ".m4v", ".3gp":
	default:
		return own
	}
	if get("DateTimeOriginal") != "" {
		return own
	}
	if created := get("CreationDate"); len(created) >= len(exifDate) && !strings.HasPrefix(created, "0000") {
		clock, offset := created[:len(exifDate)], created[len(exifDate):]
		if _, err := time.Parse(exifDate, clock); err == nil {
			if offset == "Z" {
				return utcToLocal(clock)
			}
			return clock
		}
	}
	return utcToLocal(own)
}

func utcToLocal(date string) string {
	t, err := time.ParseInLocation(exifDate, date, time.UTC)
	if err != nil {
		return date
	}
	return t.Local().Format(exifDate)
}

// parseDuration reads what ExifTool prints: "39.68 s", "0:13:20" or "1 days 2:00:00".
func parseDuration(text string) float64 {
	text = strings.TrimSuffix(strings.TrimSpace(text), " (approx)")
	days := 0.0
	if d, rest, ok := strings.Cut(text, " days "); ok {
		days, _ = strconv.ParseFloat(d, 64)
		text = rest
	}
	total := 0.0
	for _, part := range strings.Split(strings.TrimSuffix(text, " s"), ":") {
		n, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil || n < 0 {
			return 0
		}
		total = total*60 + n
	}
	return total + days*86400
}

// videoLength falls back to FFmpeg, because some downloaded clips say 0 at the start
// of the file. It returns 0 if neither tool knows.
func videoLength(get func(string) string, ffmpegPath, path string) float64 {
	if seconds := parseDuration(get("Duration")); seconds > 0 {
		return seconds
	}
	info, _ := probeVideo(ffmpegPath, path)
	return info.seconds
}

// updateVideos stores the length of videos indexed before Harbor kept it, and corrects
// their dates, which were stored in UTC then. A video without a length has not been looked
// at yet, so this goes on where it stopped if Harbor is closed meanwhile. Dates that came
// from elsewhere, such as Google Takeout, stay as they are.
func updateVideos(et *exiftool.Exiftool, db *sql.DB, ffmpegPath string) {
	rows, err := db.Query(`SELECT id, path, filename, COALESCE(date_taken, '') FROM media WHERE duration IS NULL`)
	if err != nil {
		log.Printf("videos: cannot list media: %v", err)
		return
	}
	type video struct {
		id                   int64
		path, filename, date string
	}
	var videos []video
	for rows.Next() {
		var v video
		if rows.Scan(&v.id, &v.path, &v.filename, &v.date) == nil && mediaKind(v.filename) == kindVideo {
			videos = append(videos, v)
		}
	}
	rows.Close()
	if len(videos) == 0 {
		return
	}

	corrected, done := 0, 0
	for _, v := range videos {
		if _, err := os.Stat(v.path); err != nil {
			continue // its drive may just be unplugged: try again next time
		}
		get := func(string) string { return "" }
		if m := et.ExtractMetadata(v.path); len(m) > 0 && m[0].Err == nil {
			get = fieldReader(m[0].Fields)
		}
		date := v.date
		if date == ownDate(get) {
			date = dateTaken(v.filename, get)
		}
		if _, err := db.Exec(`UPDATE media SET duration = ?, date_taken = ? WHERE id = ?`,
			videoLength(get, ffmpegPath, v.path), date, v.id); err != nil {
			log.Printf("videos: %v", err)
			return
		}
		done++
		if date != v.date {
			corrected++
		}
	}
	log.Printf("videos: read the length of %d, corrected the time of %d", done, corrected)
}
