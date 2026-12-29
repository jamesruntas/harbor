package main

import (
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// This file works out what a video is from its folder and file names alone: a movie, an
// episode of a show, or an extra. Folders can be laid out in most common ways:
//
//	Show/Season 1/Show S01E01 Title.mkv
//	Show Season 1/show.s01e01.title.720p.mkv
//	Movie (1999)/Movie.mkv, Movie (1999)/Extras/Interview.mkv, Movie (1999).mkv

const (
	kindShow  = "show"
	kindMovie = "movie"
)

// movieFile is a video in the movies folder. Rel is relative to that folder, with slashes.
type movieFile struct {
	ID      int64
	Rel     string
	Seconds float64
	Broken  bool
}

type catalogItem struct {
	ID      int64   `json:"id"`
	Title   string  `json:"title"`
	Group   string  `json:"group,omitempty"`  // what several extras have in common, such as Interviews
	Number  int     `json:"number,omitempty"` // the episode
	Last    int     `json:"last,omitempty"`   // the last one, for a file with several episodes
	Seconds float64 `json:"seconds,omitempty"`
	Broken  bool    `json:"broken,omitempty"` // an unfinished or damaged file

	numbered bool // Number is known; a pilot can be episode 0
	file     string
}

type catalogSeason struct {
	Number   int           `json:"number"` // 0 for specials
	Cover    string        `json:"cover,omitempty"`
	Episodes []catalogItem `json:"episodes"`

	cover string // path
}

// catalogTitle is a show or a movie. Poster (upright) and Backdrop (wide) are versions of
// the pictures, empty if there is none; Still is a video to take a picture from instead.
type catalogTitle struct {
	Key      string          `json:"key"`
	Kind     string          `json:"kind"`
	Title    string          `json:"title"`
	Year     int             `json:"year,omitempty"`
	Poster   string          `json:"poster,omitempty"`
	Backdrop string          `json:"backdrop,omitempty"`
	Still    int64           `json:"still,omitempty"`
	Movie    *catalogItem    `json:"movie,omitempty"`
	Seasons  []catalogSeason `json:"seasons,omitempty"`
	Extras   []catalogItem   `json:"extras,omitempty"`

	poster, backdrop string // paths
	folderVideos     int    // in the folder that the title is named after
}

var (
	episodePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s(\d{1,2})[ ._-]*e(\d{1,3})(?:[ ._-]*-?[ ._-]*e(\d{1,3}))*(?:[^a-z0-9]|$)`),
		regexp.MustCompile(`(?i)(?:^|[^a-z0-9])season[ ._-]*(\d{1,2})[ ._-]*episode[ ._-]*(\d{1,3})(?:[^a-z0-9]|$)`),
		regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(\d{1,2})x(\d{2,3})(?:[^a-z0-9]|$)`),
		regexp.MustCompile(`(?i)^s(\d{1,2})-(\d{1,3})(?:[^a-z0-9]|$)`),
	}
	leadingNumber = regexp.MustCompile(`^(?:[Ee]p?(?:isode)?[ ._-]*)?(\d{1,3})(?:[ ._-]+|$)`)
	seasonFolder  = regexp.MustCompile(`(?i)(?:^|[ ._-])(?:season|series|s)[ ._-]*(\d{1,2})$`)
	// Where the name of a show ends in a folder name.
	seasonTail     = regexp.MustCompile(`(?i)[ ._\-([]+(?:seasons?[ ._-]*\d|series[ ._-]*\d|s\d{1,2}(?:[ ._-]*e\d+)?(?:[^a-z0-9]|$)|complete[ ._-]+(?:series|seasons?|collection)(?:[^a-z0-9]|$)).*$`)
	yearInBrackets = regexp.MustCompile(`[ ._\-]*[([]((?:19|20)\d{2})[)\]]`)
	bareYear       = regexp.MustCompile(`[ ._\-]+((?:19|20)\d{2})(?:[ ._\-([]|$)`)
	releaseTail    = regexp.MustCompile(`(?i)[ ._\-([]+(?:2160p|1080[pi]|720p|576p|480p|uhd|hdtv|web[ ._-]?rip|web[ ._-]?dl|blu[ ._-]?ray|bdrip|brrip|dvd[ ._-]?rip|dvdscr|hdrip|x26[45]|h[ ._]?26[45]|hevc|xvid|divx)(?:[^a-z0-9]|$).*$`)
	recordedName   = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})[ _]\d{2}[-.]\d{2}[-.]\d{2}$`)
	extraPrefix    = regexp.MustCompile(`(?i)^(?:extras?|bonus|specials?)(?:[ _:-]+|$)`)
	dotBetween     = regexp.MustCompile(`[^ .]\.[^ .]`)
	spaces         = regexp.MustCompile(`\s+`)
	coverSeason    = regexp.MustCompile(`(?i)(?:season|(?:^|[^a-z])s)[ ._-]*(\d{1,2})(?:[^0-9]|$)`)
	coverNames     = regexp.MustCompile(`(?i)(?:^|[^a-z])(?:cover|poster|folder|front)(?:[^a-z]|$)`)
	months         = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	containerDirs  = map[string]bool{"movies": true, "films": true, "tv": true, "tv shows": true, "tv series": true, "shows": true, "series": true}
	extrasDirs     = map[string]bool{
		"extras": true, "extra": true, "featurettes": true, "behind the scenes": true, "deleted scenes": true, "interviews": true,
		"trailers": true, "shorts": true, "scenes": true, "bonus": true, "bonus features": true, "special features": true, "sample": true, "samples": true,
	}
	smallWords = map[string]bool{
		"a": true, "an": true, "and": true, "as": true, "at": true, "but": true, "by": true, "for": true, "from": true, "in": true,
		"nor": true, "of": true, "on": true, "or": true, "the": true, "to": true, "vs": true, "with": true,
	}
)

func isExtrasDir(name string) bool { return extrasDirs[strings.ToLower(plain(name))] }
func isSpecialsDir(name string) bool {
	n := strings.ToLower(plain(name))
	return n == "specials" || n == "season 0" || n == "season 00"
}

func seasonOfDir(name string) (int, bool) {
	if m := seasonFolder.FindStringSubmatch(strings.TrimSpace(name)); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n, true
	}
	return 0, false
}

// plain turns name.with.dots into words. Dots are kept in names that mostly use spaces.
func plain(s string) string {
	s = strings.Trim(s, " ._-")
	if strings.Count(s, " ") <= len(dotBetween.FindAllString(s, -1)) {
		s = strings.ReplaceAll(s, ".", " ")
	}
	s = strings.ReplaceAll(s, "_", " ")
	return strings.Trim(spaces.ReplaceAllString(s, " "), " -")
}

// readable gives names written in lower case capitals, as in a title.
func readable(s string) string {
	if s != strings.ToLower(s) {
		first := []rune(s)
		first[0] = unicode.ToUpper(first[0])
		return string(first)
	}
	words := strings.Split(s, " ")
	for i, w := range words {
		if i > 0 && i < len(words)-1 && smallWords[w] {
			continue
		}
		start := true
		words[i] = strings.Map(func(r rune) rune {
			if start && unicode.IsLetter(r) {
				start = false
				return unicode.ToUpper(r)
			}
			start = r == '-' || (start && !unicode.IsDigit(r))
			return r
		}, w)
	}
	return strings.Join(words, " ")
}

func cleanTitle(s string) string {
	return readable(plain(releaseTail.ReplaceAllString(s, "")))
}

// folderTitle returns the name and year of the show or movie a folder is about.
func folderTitle(dir string) (string, int) {
	s := releaseTail.ReplaceAllString(dir, "")
	if cut := seasonTail.ReplaceAllString(s, ""); strings.TrimSpace(cut) != "" {
		s = cut
	}
	year := 0
	years := yearInBrackets.FindAllStringSubmatchIndex(s, -1)
	if years == nil {
		for from := 0; ; { // one at a time: they can share the space between them
			m := bareYear.FindStringSubmatchIndex(s[from:])
			if m == nil {
				break
			}
			years = append(years, []int{from + m[0], from + m[1], from + m[2], from + m[3]})
			from += m[3]
		}
	}
	if len(years) > 0 { // the last one: a title can have a year in it too
		m := years[len(years)-1]
		if y, _ := strconv.Atoi(s[m[2]:m[3]]); m[0] > 0 && y <= time.Now().Year()+1 {
			year, s = y, s[:m[0]]
		}
	}
	s = readable(plain(s))
	// "The One and Only", however the folder spells it.
	words := strings.Split(strings.ReplaceAll(s, " & ", " and "), " ")
	for i := 1; i < len(words)-1; i++ {
		if l := strings.ToLower(words[i]); l == "and" || l == "of" || l == "the" {
			words[i] = l
		}
	}
	return strings.Join(words, " "), year
}

// titleKey is the same for every spelling of a title, and safe in an address.
func titleKey(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.ReplaceAll(title, "&", " and ")) {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		case r != '\'' && r != '’':
			dash = true
		}
	}
	return b.String()
}

type episodeName struct {
	season, first, last int
	before, after       string // the rest of the file name
}

func findEpisode(stem string) (episodeName, bool) {
	for _, p := range episodePatterns {
		m := p.FindStringSubmatchIndex(stem)
		if m == nil {
			continue
		}
		var e episodeName
		e.season, _ = strconv.Atoi(stem[m[2]:m[3]])
		e.first, _ = strconv.Atoi(stem[m[4]:m[5]])
		if len(m) > 6 && m[6] >= 0 {
			e.last, _ = strconv.Atoi(stem[m[6]:m[7]])
		}
		if e.last <= e.first {
			e.last = 0
		}
		end := m[1]
		if end > m[0] && end < len(stem) { // the separator belongs to what follows
			end--
		}
		e.before, e.after = stem[:m[0]], stem[end:]
		return e, true
	}
	return episodeName{}, false
}

// splitRel leaves out folders that only sort shows from movies, and returns the folder a
// title is named after (empty for a file on its own), the folders below it and the name.
func splitRel(rel string) (top string, dirs []string, stem string) {
	parts := strings.Split(rel, "/")
	file := parts[len(parts)-1]
	dirs = parts[:len(parts)-1]
	for len(dirs) > 0 && containerDirs[strings.ToLower(plain(dirs[0]))] {
		dirs = dirs[1:]
	}
	if len(dirs) > 0 {
		top, dirs = dirs[0], dirs[1:]
	}
	return top, dirs, strings.TrimSuffix(file, path.Ext(file))
}

func inExtras(dirs []string) bool {
	for _, d := range dirs {
		if isExtrasDir(d) {
			return true
		}
	}
	return false
}

func extraTitle(stem, show string) string {
	if m := recordedName.FindStringSubmatch(stem); m != nil {
		if month, _ := strconv.Atoi(m[2]); month >= 1 && month <= 12 {
			day, _ := strconv.Atoi(m[3])
			return "Recorded " + months[month-1] + " " + strconv.Itoa(day) + ", " + m[1]
		}
	}
	t := cleanTitle(stem)
	if len(t) > len(show) && strings.EqualFold(t[:len(show)], show) {
		t = strings.Trim(t[len(show):], " -")
	}
	if rest := strings.Trim(extraPrefix.ReplaceAllString(t, ""), " -"); rest != "" {
		t = rest
	}
	return t
}

// groupExtras moves what several extras start with, as in "Interviews - Part 1", to Group.
func groupExtras(extras []catalogItem) {
	count := map[string]int{}
	for _, e := range extras {
		if g, _, ok := strings.Cut(e.Title, " - "); ok {
			count[g]++
		}
	}
	for i, e := range extras {
		if g, rest, ok := strings.Cut(e.Title, " - "); ok && count[g] > 1 {
			extras[i].Group, extras[i].Title = g, strings.TrimSpace(rest)
		}
	}
	sort.SliceStable(extras, func(a, b int) bool {
		if extras[a].Group != extras[b].Group {
			return extras[a].Group < extras[b].Group
		}
		x, y := extras[a], extras[b]
		if recordedName.MatchString(x.file) && recordedName.MatchString(y.file) {
			return x.file < y.file // by date
		}
		return naturalLess(x.Title, y.Title)
	})
}

// naturalLess sorts "Part 2" before "Part 10".
func naturalLess(a, b string) bool {
	a, b = strings.ToLower(a), strings.ToLower(b)
	for a != "" && b != "" {
		na, nb := digits(a), digits(b)
		if na > 0 && nb > 0 {
			x, _ := strconv.Atoi(a[:na])
			y, _ := strconv.Atoi(b[:nb])
			if x != y {
				return x < y
			}
			a, b = a[na:], b[nb:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func digits(s string) int {
	n := 0
	for n < len(s) && n < 9 && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

// buildCatalog sorts videos into shows and movies.
func buildCatalog(files []movieFile) []*catalogTitle {
	type parsed struct {
		movieFile
		dirs    []string
		stem    string
		extra   bool
		episode *episodeName
	}
	groups := map[string][]parsed{} // by top folder; files on their own by the show they name
	var order []string
	for _, f := range files {
		top, dirs, stem := splitRel(f.Rel)
		p := parsed{movieFile: f, dirs: dirs, stem: stem, extra: inExtras(dirs)}
		if e, ok := findEpisode(stem); ok && !p.extra {
			p.episode = &e
		}
		group := "folder/" + top
		if top == "" {
			group = "file/" + stem
			if p.episode != nil && plain(p.episode.before) != "" {
				group = "folder/" + p.episode.before
			}
		}
		if _, ok := groups[group]; !ok {
			order = append(order, group)
		}
		groups[group] = append(groups[group], p)
	}

	titles := map[string]*catalogTitle{}
	get := func(kind, title string, year int) *catalogTitle {
		key := titleKey(title)
		if kind == kindMovie {
			key = "movie-" + key
			if year > 0 {
				key += "-" + strconv.Itoa(year)
			}
		}
		if titles[key] == nil {
			titles[key] = &catalogTitle{Key: key, Kind: kind, Title: title, Year: year}
		}
		return titles[key]
	}

	for _, group := range order {
		_, name, _ := strings.Cut(group, "/")
		members := groups[group]
		title, year := folderTitle(name)

		isShow := false
		for _, p := range members {
			_, inSeason := lastSeason(append([]string{name}, p.dirs...))
			isShow = isShow || p.episode != nil || (inSeason && !p.extra)
		}

		if !isShow {
			var main *catalogTitle
			var extras []parsed
			own := 0
			for _, p := range members {
				if !p.extra {
					own++
				}
			}
			for _, p := range members {
				if p.extra {
					extras = append(extras, p)
					continue
				}
				t, y := title, year
				if own > 1 { // a folder with several movies
					t, y = folderTitle(p.stem)
				}
				m := get(kindMovie, t, y)
				item := catalogItem{ID: p.ID, file: p.stem, Title: m.Title, Seconds: p.Seconds, Broken: p.Broken}
				if m.Movie == nil {
					m.Movie = &item
				} else { // the same movie twice, such as another cut
					item.Title = cleanTitle(p.stem)
					m.Extras = append(m.Extras, item)
				}
				if main == nil {
					main = m
				}
			}
			for _, p := range extras {
				item := catalogItem{ID: p.ID, file: p.stem, Title: extraTitle(p.stem, title), Seconds: p.Seconds, Broken: p.Broken}
				if main == nil { // nothing but extras
					main = get(kindMovie, title, year)
				}
				main.Extras = append(main.Extras, item)
			}
			continue
		}

		show := get(kindShow, title, 0)
		if len(members) > show.folderVideos { // the spelling most of it uses
			show.Title, show.folderVideos = title, len(members)
		}
		for _, p := range members {
			item := catalogItem{ID: p.ID, file: p.stem, Seconds: p.Seconds, Broken: p.Broken}
			season, inSeason := lastSeason(append([]string{name}, p.dirs...))
			switch {
			case p.extra:
			case p.episode != nil:
				season = p.episode.season
				item.Number, item.Last, item.numbered = p.episode.first, p.episode.last, true
				item.Title = cleanTitle(p.episode.after)
				inSeason = true
			case inSeason:
				if m := leadingNumber.FindStringSubmatchIndex(p.stem); m != nil {
					item.Number, _ = strconv.Atoi(p.stem[m[2]:m[3]])
					item.numbered = true
					item.Title = cleanTitle(p.stem[m[1]:])
				} else if season == 0 {
					item.Title = extraTitle(p.stem, title)
				} else {
					inSeason = false
				}
			}
			if p.extra || !inSeason {
				item.Title = extraTitle(p.stem, title)
				show.Extras = append(show.Extras, item)
				continue
			}
			i := 0
			for i < len(show.Seasons) && show.Seasons[i].Number != season {
				i++
			}
			if i == len(show.Seasons) {
				show.Seasons = append(show.Seasons, catalogSeason{Number: season})
			}
			show.Seasons[i].Episodes = append(show.Seasons[i].Episodes, item)
		}
	}

	all := make([]*catalogTitle, 0, len(titles))
	for _, t := range titles {
		groupExtras(t.Extras)
		sort.Slice(t.Seasons, func(a, b int) bool { // specials last
			x, y := t.Seasons[a].Number, t.Seasons[b].Number
			return x != 0 && (y == 0 || x < y)
		})
		for _, s := range t.Seasons {
			sort.SliceStable(s.Episodes, func(a, b int) bool {
				x, y := s.Episodes[a], s.Episodes[b]
				if x.numbered != y.numbered {
					return x.numbered
				}
				if x.Number != y.Number {
					return x.Number < y.Number
				}
				return naturalLess(x.Title, y.Title)
			})
		}
		t.Still = t.pickStill()
		all = append(all, t)
	}
	sort.Slice(all, func(a, b int) bool { return sortName(all[a].Title) < sortName(all[b].Title) })
	return all
}

// lastSeason returns the season the innermost season folder is for.
func lastSeason(dirs []string) (int, bool) {
	for i := len(dirs) - 1; i >= 0; i-- {
		if isSpecialsDir(dirs[i]) {
			return 0, true
		}
		if n, ok := seasonOfDir(dirs[i]); ok {
			return n, true
		}
	}
	return 0, false
}

func sortName(s string) string {
	s = strings.ToLower(s)
	for _, article := range []string{"the ", "a ", "an "} {
		s = strings.TrimPrefix(s, article)
	}
	return s
}

func (t *catalogTitle) pickStill() int64 {
	if t.Movie != nil && !t.Movie.Broken {
		return t.Movie.ID
	}
	lists := make([][]catalogItem, 0, len(t.Seasons)+1)
	for _, s := range t.Seasons {
		lists = append(lists, s.Episodes)
	}
	for _, list := range append(lists, t.Extras) {
		for _, e := range list {
			if !e.Broken && (!e.numbered || e.Number > 0) {
				return e.ID
			}
		}
	}
	return 0
}

// coverFile is a picture in the movies folder.
type coverFile struct {
	Path, Rel     string
	Version       string // changes with the file
	Width, Height int
}

// addCovers gives titles and seasons the pictures that lie next to their videos.
func addCovers(titles []*catalogTitle, covers []coverFile) {
	byKey := map[string]*catalogTitle{}
	for _, t := range titles {
		byKey[t.Key] = t
	}
	type candidate struct {
		coverFile
		season int // -1 for the whole title
		named  bool
	}
	found := map[*catalogTitle][]candidate{}
	for _, c := range covers {
		top, dirs, stem := splitRel(c.Rel)
		if inExtras(dirs) || strings.HasSuffix(strings.ToLower(stem), "-thumb") {
			continue
		}
		name, year := folderTitle(top)
		if top == "" { // next to a movie on its own: the same name
			name, year = folderTitle(stem)
		}
		t := byKey[titleKey(name)]
		for _, y := range []int{year, 0} {
			if t != nil {
				break
			}
			key := "movie-" + titleKey(name)
			if y > 0 {
				key += "-" + strconv.Itoa(y)
			}
			t = byKey[key]
		}
		if t == nil {
			continue
		}
		season := -1
		if t.Kind == kindShow {
			if n, ok := lastSeason(append([]string{top}, dirs...)); ok {
				season = n
			}
			if m := coverSeason.FindStringSubmatch(stem); m != nil {
				season, _ = strconv.Atoi(m[1])
			}
		}
		found[t] = append(found[t], candidate{c, season, coverNames.MatchString(stem)})
	}

	for t, list := range found {
		// The best first: for the whole title, then by season with specials last, and
		// those named as a cover before others.
		rank := func(c candidate) int {
			r := c.season * 2
			if c.season < 0 {
				r = -2
			} else if c.season == 0 {
				r = 1000
			}
			if !c.named {
				r++
			}
			return r
		}
		sort.SliceStable(list, func(a, b int) bool { return rank(list[a]) < rank(list[b]) })
		for _, c := range list {
			upright := c.Height >= c.Width
			if upright && t.poster == "" {
				t.poster, t.Poster = c.Path, c.Version
			}
			if !upright && t.backdrop == "" {
				t.backdrop, t.Backdrop = c.Path, c.Version
			}
			for i := range t.Seasons {
				s := &t.Seasons[i]
				if upright && s.Number == c.season && s.cover == "" {
					s.cover, s.Cover = c.Path, c.Version
				}
			}
		}
	}
}
