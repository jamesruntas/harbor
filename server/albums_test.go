package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestAlbumsAndFavorites(t *testing.T) {
	db := initDB(filepath.Join(t.TempDir(), "test.db"))
	defer db.Close()
	old := addMedia(t, db, "a.jpg", "2020:01:02 03:04:05")
	recent := addMedia(t, db, "b.jpg", "2024:01:02 03:04:05")
	mux := http.NewServeMux()
	registerAlbumHandlers(mux, db, newBroker())

	send := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		data, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(string(data))))
		if w.Code != want {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body, want)
		}
		var answer map[string]any
		json.Unmarshal(w.Body.Bytes(), &answer)
		return answer
	}
	check := func(want ...album) {
		t.Helper()
		got, err := listAlbums(db)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}
	type o = map[string]any

	check()
	send("POST", "/api/albums", o{"name": "  Summer   trip ", "items": []int64{old, recent, 999, old}}, 200)
	check(album{1, "Summer trip", []int64{recent, old}})
	send("POST", "/api/albums", o{"name": "summer TRIP"}, 409)
	send("POST", "/api/albums", o{"name": "   "}, 400)
	send("POST", "/api/albums", o{"name": strings.Repeat("é", 101)}, 400)
	send("POST", "/api/albums", o{"name": "Boats"}, 200)
	check(album{2, "Boats", []int64{}}, album{1, "Summer trip", []int64{recent, old}})

	send("POST", "/api/albums/1", o{"remove": []int64{old}}, 200)
	send("POST", "/api/albums/2", o{"name": "BOATS", "add": []int64{old}}, 200) // its own name, spelled differently
	send("POST", "/api/albums/2", o{"name": "Summer trip"}, 409)
	send("POST", "/api/albums/9", o{"name": "Nothing"}, 404)
	check(album{2, "BOATS", []int64{old}}, album{1, "Summer trip", []int64{recent}})

	send("DELETE", "/api/albums/1", nil, 200)
	check(album{2, "BOATS", []int64{old}})
	var left int
	if db.QueryRow(`SELECT COUNT(*) FROM media`).Scan(&left); left != 2 {
		t.Error("deleting an album must not delete photos")
	}

	send("POST", "/api/media/favorite", o{"ids": []int64{old, recent}, "favorite": true}, 200)
	send("POST", "/api/media/favorite", o{"ids": []int64{recent}, "favorite": false}, 200)
	var favorite int64
	if db.QueryRow(`SELECT id FROM media WHERE favorite = 1`).Scan(&favorite); favorite != old {
		t.Errorf("favorite is %d, want %d", favorite, old)
	}
}
