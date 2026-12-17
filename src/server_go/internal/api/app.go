package api

import (
	"context"
	"errors"
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"transit-server/internal/cache"
	"transit-server/internal/gtfs"
	"transit-server/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrForbidden is returned when the upstream API responds with HTTP 403.
var ErrForbidden = errors.New("403 Forbidden")

const (
	// circuitBreakerThreshold consecutive live-API errors switch a city to GTFS.
	circuitBreakerThreshold = 5
	// circuitBreakerCooldown is how long a tripped city stays on GTFS before
	// a single probe request is let through to the live API.
	circuitBreakerCooldown = 24 * time.Hour
)

// cityCircuit tracks consecutive live-API failures for one city. Any error
// (HTTP 403 or other status, timeout, refused connection, unreadable
// response) counts. Once tripped, the city serves GTFS schedule only;
// after the cooldown one probe goes to the API: success closes the
// circuit, failure keeps it open for another cooldown.
type cityCircuit struct {
	consecutiveFailures int
	openUntil           time.Time
}

func (cb *cityCircuit) tripped() bool {
	return cb != nil && cb.consecutiveFailures >= circuitBreakerThreshold
}

type App struct {
	cache       *cache.Cache
	apiKeys     map[string]models.APIKey
	idUIDMap    map[string]map[string]string
	allStations map[string]map[string]models.Station
	gtfsData    map[string]*gtfs.Data // city -> GTFS dataset
	circuits    map[string]*cityCircuit
	db          *pgxpool.Pool // optional Postgres connection pool
	weather     *weatherProxy
	mapReady    bool
	mu          sync.RWMutex

	// populateMu serialises PopulateMap runs; lastLiveStations is only
	// touched while holding it.
	populateMu       sync.Mutex
	lastLiveStations map[string][]gtfs.LiveStation
}

func NewApp() *App {
	return &App{
		cache:       cache.New(),
		apiKeys:     make(map[string]models.APIKey),
		idUIDMap:    make(map[string]map[string]string),
		allStations: make(map[string]map[string]models.Station),
		gtfsData:    make(map[string]*gtfs.Data),
		circuits:    make(map[string]*cityCircuit),
		weather:     newWeatherProxy(os.Getenv("WEATHER_API_KEY"), http.DefaultTransport),

		lastLiveStations: make(map[string][]gtfs.LiveStation),
	}
}

// SetDB attaches a Postgres connection pool for GTFS persistence.
func (app *App) SetDB(db *pgxpool.Pool) {
	app.mu.Lock()
	defer app.mu.Unlock()
	app.db = db
}

// isAPIDisabled reports whether the live API for city should be skipped.
// When a tripped circuit's cooldown has expired, the first caller gets
// false (it becomes the probe) and the cooldown is extended, so concurrent
// callers keep using GTFS until the probe reports back.
func (app *App) isAPIDisabled(city string) bool {
	app.mu.Lock()
	defer app.mu.Unlock()
	cb := app.circuits[city]
	if !cb.tripped() {
		return false
	}
	now := time.Now()
	if now.Before(cb.openUntil) {
		return true
	}
	cb.openUntil = now.Add(circuitBreakerCooldown)
	return false
}

// recordAPISuccess resets the circuit breaker for city.
func (app *App) recordAPISuccess(city string) {
	app.mu.Lock()
	defer app.mu.Unlock()
	cb := app.circuits[city]
	if cb == nil || cb.consecutiveFailures == 0 {
		return
	}
	if cb.tripped() {
		log.Printf("CircuitBreaker: %s live API is back, leaving GTFS-only mode", city)
	}
	cb.consecutiveFailures = 0
	cb.openUntil = time.Time{}
}

// recordAPIFailure counts a live-API error for city and switches the city to
// GTFS schedule when the threshold is reached. It logs only the transition.
func (app *App) recordAPIFailure(city string, err error) {
	app.mu.Lock()
	defer app.mu.Unlock()
	cb := app.circuits[city]
	if cb == nil {
		cb = &cityCircuit{}
		app.circuits[city] = cb
	}
	wasTripped := cb.tripped()
	cb.consecutiveFailures++
	if cb.tripped() {
		cb.openUntil = time.Now().Add(circuitBreakerCooldown)
		if !wasTripped {
			log.Printf("CircuitBreaker: %s live API disabled after %d consecutive errors (last: %v), serving GTFS schedule; retry in %s",
				city, cb.consecutiveFailures, err, circuitBreakerCooldown)
		}
	}
}

// LoadGTFS loads a GTFS dataset for the given city from a local directory.
func (app *App) LoadGTFS(city, dir string) error {
	data, err := gtfs.Load(dir)
	if err != nil {
		return err
	}
	app.mu.Lock()
	app.gtfsData[city] = data
	app.mu.Unlock()
	log.Printf("GTFS: loaded dataset for city %q from %s", city, dir)
	return nil
}

// LoadGTFSFromURL downloads a GTFS ZIP from url and loads it for the given city.
// If a Postgres pool is configured and the stored data is less than 20 hours old,
// the data is loaded from the database instead of re-downloading.
// After a successful download+parse the data is saved to the database.
func (app *App) LoadGTFSFromURL(city, url string) error {
	// Must be shorter than the 24h refresher interval: loaded_at is written
	// after the download, so with maxAge == interval every other tick found
	// the data "fresh" and re-read the DB instead of downloading (48h cycle).
	const maxAge = 20 * time.Hour

	app.mu.RLock()
	db := app.db
	app.mu.RUnlock()

	var store gtfs.DBStore

	// Try to load from DB if available and fresh
	if db != nil && store.IsDataFresh(context.Background(), db, city, maxAge) {
		log.Printf("GTFS: loading %q from database (data is fresh)", city)
		data, err := store.LoadFromDB(context.Background(), db, city)
		if err != nil {
			log.Printf("GTFS: DB load failed for %q, falling back to download: %v", city, err)
		} else {
			app.mu.Lock()
			app.gtfsData[city] = data
			app.mu.Unlock()
			log.Printf("GTFS: loaded %q from database successfully", city)
			return app.PopulateMap(false)
		}
	}

	log.Printf("GTFS: downloading %q from URL %s", city, url)
	data, err := gtfs.DownloadAndLoad(url)
	if err != nil {
		return err
	}

	app.mu.Lock()
	app.gtfsData[city] = data
	app.mu.Unlock()
	log.Printf("GTFS: refreshed dataset for city %q from URL", city)

	// Persist to DB if available
	if db != nil {
		log.Printf("GTFS: saving %q to database...", city)
		if err := store.SaveToDB(context.Background(), db, city, data); err != nil {
			log.Printf("GTFS: failed to save %q to database: %v", city, err)
			// Non-fatal: continue serving from in-memory data
		} else {
			log.Printf("GTFS: saved %q to database successfully", city)
		}
	}

	// Re-populate station map (picks up new GTFS stops)
	return app.PopulateMap(false)
}

// StartGTFSRefresher refreshes GTFS data for city from url on the given interval.
func (app *App) StartGTFSRefresher(city, url string, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			log.Printf("GTFSRefresher: updating %q from %s", city, url)
			if err := app.LoadGTFSFromURL(city, url); err != nil {
				log.Printf("GTFSRefresher: failed to update %q: %v", city, err)
			}
		}
	}()
}

func (app *App) LoadAPIKeysFromEnv(keys map[string]map[string]string) error {
	if app.apiKeys == nil {
		app.apiKeys = make(map[string]models.APIKey)
	}

	for city, keySet := range keys {
		// Validate required fields
		if keySet["name"] == "" || keySet["url"] == "" || keySet["key"] == "" {
			return fmt.Errorf("missing required fields for city '%s'", city)
		}

		// API version: explicit value wins; otherwise v2 needs encryption
		// keys, so cities without them (ns, nis) use the plain v1 API.
		apiVersion := keySet["api"]
		if apiVersion == "" {
			if keySet["v2_key"] != "" && keySet["v2_iv"] != "" {
				apiVersion = "v2"
			} else {
				apiVersion = "v1"
			}
		}
		if apiVersion == "v2" && (keySet["v2_key"] == "" || keySet["v2_iv"] == "") {
			return fmt.Errorf("city '%s' uses API v2 but v2_key/v2_iv are not set", city)
		}

		app.apiKeys[city] = models.APIKey{
			Name:  keySet["name"],
			URL:   keySet["url"],
			Key:   keySet["key"],
			API:   apiVersion,
			V2Key: keySet["v2_key"],
			V2IV:  keySet["v2_iv"],
		}

		log.Printf("Loaded API keys for city '%s' (API version: %s)", city, apiVersion)
	}

	return nil
}

func (app *App) SetupRoutes(router *gin.Engine) {
	api := router.Group("/api")
	{
		stations := api.Group("/stations")
		{
			stations.GET("/:city/search", app.HandleStationSearch)
			stations.GET("/:city/all", app.HandleAllStations)
		}
		gtfsGroup := api.Group("/gtfs")
		{
			gtfsGroup.GET("/:city/schedule", app.HandleGTFSSchedule)
			gtfsGroup.GET("/:city/shape", app.HandleGTFSShape)
			gtfsGroup.GET("/:city/stop-directions", app.HandleStopDirections)
		}
		api.GET("/transit-changes", app.HandleTransitChanges)
		api.GET("/status", app.HandleStatus)
		api.GET("/weather/current", app.weather.handleCurrent)
		api.GET("/weather/forecast", app.weather.handleForecast)
	}
}

func (app *App) HandleStatus(c *gin.Context) {
	app.mu.RLock()
	defer app.mu.RUnlock()

	cities := make(map[string]gin.H)
	for city := range app.apiKeys {
		cb := app.circuits[city]
		disabled := cb.tripped()
		consecutiveFailures := 0
		if cb != nil {
			consecutiveFailures = cb.consecutiveFailures
		}
		_, hasGTFS := app.gtfsData[city]
		cities[city] = gin.H{
			"apiDisabled":         disabled,
			"consecutiveFailures": consecutiveFailures,
			"gtfsLoaded":          hasGTFS,
			"stationsLoaded":      len(app.allStations[city]),
		}
	}

	c.JSON(http.StatusOK, gin.H{
		"cities": cities,
		"time":   time.Now().Format(time.RFC3339),
	})
}

func (app *App) StartCacheCleaner() {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		for range ticker.C {
			app.cache.ClearExpiredCache()
		}
	}()
}

func (app *App) StartMapRefresher(interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		for range ticker.C {
			log.Printf("MapRefresher: refreshing station map...")
			if err := app.PopulateMap(false); err != nil {
				log.Printf("MapRefresher: failed to refresh: %v", err)
			} else {
				log.Printf("MapRefresher: station map refreshed successfully")
			}
		}
	}()
}

func (app *App) getRequest(url, apiKey string) ([]byte, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
	}

	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("X-Api-Authentication", apiKey)
	req.Header.Set("User-Agent", "okhttp/4.10.0")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrForbidden
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request failed with status code %d", resp.StatusCode)
	}

	return ioutil.ReadAll(resp.Body)
}

func (app *App) postRequest(url, apiKey string, payload string) ([]byte, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
	}

	req, err := http.NewRequest("POST", url, strings.NewReader(payload))
	if err != nil {
		return nil, err
	}

	req.Header.Set("X-Api-Authentication", apiKey)
	req.Header.Set("User-Agent", "okhttp/4.10.0")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrForbidden
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request failed with status code %d", resp.StatusCode)
	}

	return ioutil.ReadAll(resp.Body)
}

func (app *App) GetStationUID(city string, query url.Values) (string, error) {
	if uid := query.Get("uid"); uid != "" {
		return uid, nil
	}

	if id := query.Get("id"); id != "" {
		app.mu.RLock()
		cityMap, exists := app.idUIDMap[city]
		app.mu.RUnlock()

		if !exists {
			return "", fmt.Errorf("map for city '%s' is not populated yet", city)
		}

		if uid, exists := cityMap[id]; exists {
			return uid, nil
		}

		return "", fmt.Errorf("invalid station ID: %s", id)
	}

	return "", fmt.Errorf("invalid query parameters")
}
