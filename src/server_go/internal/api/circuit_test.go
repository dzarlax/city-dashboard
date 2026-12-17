package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"transit-server/internal/models"
)

// Any live-API error (not only 403) must switch the city to GTFS, stop
// hitting the upstream while tripped, and let one probe through after the
// cooldown.
func TestCircuitBreakerTripsOnAnyErrorAndProbes(t *testing.T) {
	var hits atomic.Int32
	var healthy atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !healthy.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	app := NewApp()
	app.apiKeys["nis"] = models.APIKey{Name: "Nis", URL: srv.URL, Key: "test", API: "v1"}

	get := func(id string) {
		q := url.Values{}
		q.Set("id", id)
		q.Set("uid", id)
		app.GetStationInfo("nis", q)
	}

	for i := 0; i < circuitBreakerThreshold; i++ {
		get(string(rune('a' + i)))
	}
	if !app.isAPIDisabled("nis") {
		t.Fatalf("circuit not tripped after %d errors", circuitBreakerThreshold)
	}
	before := hits.Load()
	for i := 0; i < 20; i++ {
		get("x")
	}
	if got := hits.Load(); got != before {
		t.Fatalf("upstream hit %d times while circuit open", got-before)
	}

	// Cooldown over, upstream still down: exactly one probe, circuit stays open.
	app.mu.Lock()
	app.circuits["nis"].openUntil = time.Now().Add(-time.Second)
	app.mu.Unlock()
	for i := 0; i < 5; i++ {
		get("y")
	}
	if got := hits.Load() - before; got != 1 {
		t.Fatalf("want 1 probe after cooldown, got %d upstream hits", got)
	}

	// Upstream recovers: next probe closes the circuit.
	healthy.Store(true)
	app.mu.Lock()
	app.circuits["nis"].openUntil = time.Now().Add(-time.Second)
	app.mu.Unlock()
	get("z")
	if app.isAPIDisabled("nis") {
		t.Fatal("circuit still open after a successful probe")
	}
	if n := app.circuits["nis"].consecutiveFailures; n != 0 {
		t.Fatalf("consecutiveFailures = %d after success, want 0", n)
	}
}
