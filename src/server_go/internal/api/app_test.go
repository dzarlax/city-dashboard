package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"transit-server/internal/gtfs"
	"transit-server/internal/models"
)

func newTestApp(stops int) *App {
	app := NewApp()
	d := &gtfs.Data{Stops: make(map[string]*gtfs.Stop, stops)}
	for i := 0; i < stops; i++ {
		id := fmt.Sprint(i)
		d.Stops[id] = &gtfs.Stop{StopID: id, Name: "Stop " + id, Lat: 44.8 + float64(i)*1e-4, Lon: 20.46}
	}
	app.gtfsData["bg"] = d
	return app
}

// Run with -race: map rebuilds must not race with request handlers.
func TestPopulateMapConcurrentWithReads(t *testing.T) {
	app := newTestApp(200)
	if err := app.PopulateMap(true); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = app.PopulateMap(false)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := app.GetAllStations("bg", 44.8, 20.46, 500); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()

	if got := len(app.allStations["bg"]); got != 200 {
		t.Fatalf("stations after rebuilds = %d, want 200", got)
	}
}

func TestPopulateMapReusesLastLiveStations(t *testing.T) {
	app := newTestApp(2)
	app.apiKeys["bg"] = models.APIKey{Name: "bg", URL: "http://127.0.0.1:0", Key: "k", API: "v1"}
	app.lastLiveStations["bg"] = []gtfs.LiveStation{{City: "bg", StationID: "0", UID: 42, Name: "Live", Lat: "44.8", Lon: "20.46"}}

	if err := app.PopulateMap(false); err != nil {
		t.Fatal(err)
	}
	if uid := app.idUIDMap["bg"]["0"]; uid != "42" {
		t.Fatalf("idUIDMap[0] = %q, want 42 (live UID kept while API is down)", uid)
	}
	if _, ok := app.allStations["bg"]["0"]; ok {
		t.Fatal("GTFS entry for stop 0 should be replaced by the live station")
	}
}

func TestLoadAPIKeysInfersVersion(t *testing.T) {
	app := NewApp()
	err := app.LoadAPIKeysFromEnv(map[string]map[string]string{
		"bg": {"name": "bg", "url": "u", "key": "k", "v2_key": "a", "v2_iv": "b"},
		"ns": {"name": "ns", "url": "u", "key": "k"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if v := app.apiKeys["bg"].API; v != "v2" {
		t.Errorf("bg API = %q, want v2", v)
	}
	if v := app.apiKeys["ns"].API; v != "v1" {
		t.Errorf("ns API = %q, want v1", v)
	}

	err = NewApp().LoadAPIKeysFromEnv(map[string]map[string]string{
		"nis": {"name": "nis", "url": "u", "key": "k", "api": "v2"},
	})
	if err == nil {
		t.Error("expected error for v2 without encryption keys")
	}
}

func TestHandleAllStationsValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	app := newTestApp(1)
	_ = app.PopulateMap(true)
	r := gin.New()
	app.SetupRoutes(r)

	cases := map[string]int{
		"lat=44.8&lon=20.46&rad=500": http.StatusOK,
		"lat=44.8&lon=20.46&rad=1e9": http.StatusOK, // clamped, not rejected
		"lat=44.8&lon=20.46&rad=NaN": http.StatusBadRequest,
		"lat=44.8&lon=20.46&rad=-1":  http.StatusBadRequest,
		"lat=91&lon=20.46&rad=500":   http.StatusBadRequest,
		"lat=44.8&lon=200&rad=500":   http.StatusBadRequest,
	}
	for q, want := range cases {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/stations/bg/all?"+q, nil))
		if w.Code != want {
			t.Errorf("%s: status %d, want %d", q, w.Code, want)
		}
	}
}
