package main

import (
	"database/sql"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	exiftool "github.com/barasher/go-exiftool"
)

const exifDate = "2006:01:02 15:04:05"

// ownDate is the date in a file as it is written there. Photos use DateTimeOriginal,
// most videos only CreateDate. Dates that can't be right count as none: some cameras
// write blanks, and videos saved from other apps often have zeros.
func ownDate(get func(string) string) string {
	for _, field := range []string{"DateTimeOriginal", "CreateDate"} {
		date := get(field)
		if plausibleDate(date) {
			return date
		}
		if len(date) == len("2024:03:15 14:22") && plausibleDate(date+":00") {
			return date + ":00"
		}
	}
	return ""
}

// noTime ends the date of a photo of which only the day is known.
const noTime = " 00:00:00"

// The date in names such as IMG_20240315_142201.jpg, PXL_20240315_142201123.jpg,
// IMG-20240315-WA0001.jpg, Screenshot 2024-03-15 at 14.22.01.png.
var nameDates = []*regexp.Regexp{
	regexp.MustCompile(`(?:^|[^0-9A-Za-z])((?:19|20)\d\d)([01]\d)([0-3]\d)[-_ T]?([0-2]\d)([0-5]\d)([0-5]\d)(?:\d{3})?(?:[^0-9A-Za-z]|$)`),
	regexp.MustCompile(`(?:^|[^0-9A-Za-z])((?:19|20)\d\d)[-_.]([01]\d)[-_.]([0-3]\d)(?:[-_ T.]| at )([0-2]\d)[-_.]?([0-5]\d)[-_.]?([0-5]\d)(?:[^0-9A-Za-z]|$)`),
	regexp.MustCompile(`(?:^|[^0-9A-Za-z])((?:19|20)\d\d)([01]\d)([0-3]\d)(?:[^0-9A-Za-z]|$)`),
	regexp.MustCompile(`(?:^|[^0-9A-Za-z])((?:19|20)\d\d)[-_.]([01]\d)[-_.]([0-3]\d)(?:[^0-9A-Za-z]|$)`),
}

// dateFromName reads the date that phones and apps put into file names, or returns "".
func dateFromName(path string) string {
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	for _, re := range nameDates {
		m := re.FindStringSubmatch(name)
		if m == nil {
			continue
		}
		date := m[1] + ":" + m[2] + ":" + m[3] + noTime
		if len(m) > 4 {
			date = m[1] + ":" + m[2] + ":" + m[3] + " " + m[4] + ":" + m[5] + ":" + m[6]
		}
		if plausibleDate(date) {
			return date
		}
	}
	return ""
}

// datesFromNames dates the photos in the library that have no date of their own but one
// in their name.
func datesFromNames(db *sql.DB) {
	rows, err := db.Query(`SELECT id, filename FROM media WHERE NOT ` + hasDate)
	if err != nil {
		log.Printf("dates: cannot list media: %v", err)
		return
	}
	dates := map[int64]string{}
	for rows.Next() {
		var id int64
		var filename string
		if rows.Scan(&id, &filename) == nil {
			if date := dateFromName(filename); date != "" {
				dates[id] = date
			}
		}
	}
	rows.Close()
	for id, date := range dates {
		if _, err := db.Exec(`UPDATE media SET date_taken = ? WHERE id = ?`, date, id); err != nil {
			log.Printf("dates: %v", err)
			return
		}
	}
	if len(dates) > 0 {
		log.Printf("dates: read %d from file names", len(dates))
	}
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
		if date != "" && date == ownDate(get) {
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
