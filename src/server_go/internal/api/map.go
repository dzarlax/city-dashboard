package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"transit-server/internal/gtfs"
	"transit-server/internal/models"
	"transit-server/internal/utils"
)

const liveStationsMaxAge = 24 * time.Hour

type CoordinatesStr struct {
	Latitude  interface{} `json:"latitude"`
	Longitude interface{} `json:"longitude"`
}

type StationResponse struct {
	Stations []struct {
		Name        string         `json:"name"`
		ID          interface{}    `json:"id"`
		StationID   interface{}    `json:"station_id"`
		Coordinates CoordinatesStr `json:"coordinates"`
	} `json:"stations"`
}

// PopulateMap rebuilds the station lookup maps for every city.
//
// The maps are built off to the side and swapped in under app.mu, so
// request handlers never see a map that is being written to (copy-on-write):
// once published, a per-city map is never mutated again. populateMu
// serialises concurrent rebuilds (map refresher + GTFS refreshers).
func (app *App) PopulateMap(force bool) error {
	app.populateMu.Lock()
	defer app.populateMu.Unlock()

	app.mu.RLock()
	gtfsSnapshot := make(map[string]*gtfs.Data, len(app.gtfsData))
	for city, gd := range app.gtfsData {
		gtfsSnapshot[city] = gd
	}
	app.mu.RUnlock()

	newStations := make(map[string]map[string]models.Station)
	newIDUID := make(map[string]map[string]string)

	// Step 1: GTFS stops form the base layer for every city.
	for city, gd := range gtfsSnapshot {
		if gd == nil {
			continue
		}
		stations := make(map[string]models.Station, len(gd.Stops))
		idUID := make(map[string]string, len(gd.Stops))
		for _, s := range gd.Stops {
			stations[s.StopID] = models.Station{
				Name:   s.Name,
				UID:    0,
				ID:     s.StopID,
				StopID: s.StopID,
				Coords: []string{
					strconv.FormatFloat(s.Lat, 'f', 10, 64),
					strconv.FormatFloat(s.Lon, 'f', 10, 64),
				},
				Vehicles: make([]models.Vehicle, 0),
			}
			idUID[s.StopID] = s.StopID
		}
		newStations[city] = stations
		newIDUID[city] = idUID
		log.Printf("PopulateMap: GTFS base — %d stations for %q", len(stations), city)
	}

	// Step 2: enrich with live API stations.
	// Fresh DB cache → live API → stale DB cache → last stations seen this run.
	for city, apiKey := range app.apiKeys {
		liveStations := app.loadLiveStationsFromDB(city, false)

		if liveStations == nil {
			liveStations = app.fetchLiveStationsFromAPI(city, apiKey)
			if liveStations != nil {
				app.saveLiveStationsToDB(city, liveStations)
			} else {
				liveStations = app.loadLiveStationsFromDB(city, true)
				if liveStations != nil {
					log.Printf("PopulateMap: using stale DB cache for %q (API unavailable)", city)
				}
			}
		}

		if liveStations == nil {
			// Without this, a transient API outage (and no DB) would re-key
			// every station by GTFS stop ID until the next refresh.
			liveStations = app.lastLiveStations[city]
			if liveStations != nil {
				log.Printf("PopulateMap: reusing last known live stations for %q", city)
			}
		}

		if liveStations == nil {
			log.Printf("PopulateMap: no live stations for %q, keeping GTFS base", city)
			continue
		}

		app.lastLiveStations[city] = liveStations
		if newStations[city] == nil {
			newStations[city] = make(map[string]models.Station)
			newIDUID[city] = make(map[string]string)
		}
		mergeLiveStations(city, newStations[city], newIDUID[city], liveStations)
	}

	app.mu.Lock()
	for city, stations := range newStations {
		app.allStations[city] = stations
		app.idUIDMap[city] = newIDUID[city]
	}
	app.mapReady = true
	app.mu.Unlock()

	return nil
}

// loadLiveStationsFromDB tries to load cached live stations from the database.
// If allowStale is false, returns nil when data is older than liveStationsMaxAge.
// If allowStale is true, returns any cached data regardless of age.
func (app *App) loadLiveStationsFromDB(city string, allowStale bool) []gtfs.LiveStation {
	app.mu.RLock()
	db := app.db
	app.mu.RUnlock()

	if db == nil {
		return nil
	}

	var store gtfs.DBStore
	ctx := context.Background()

	if !allowStale && !store.AreLiveStationsFresh(ctx, db, city, liveStationsMaxAge) {
		return nil
	}

	stations, err := store.LoadLiveStations(ctx, db, city)
	if err != nil {
		log.Printf("PopulateMap: failed to load live stations from DB for %q: %v", city, err)
		return nil
	}

	if len(stations) == 0 {
		return nil
	}

	log.Printf("PopulateMap: loaded %d live stations from DB for %q (stale=%v)", len(stations), city, allowStale)
	return stations
}

// fetchLiveStationsFromAPI fetches the station list from the external live API.
func (app *App) fetchLiveStationsFromAPI(city string, apiKey models.APIKey) []gtfs.LiveStation {
	log.Printf("PopulateMap: fetching live station list from API for %q", city)

	url := fmt.Sprintf("%s/publicapi/v1/networkextended.php?action=get_cities_extended", apiKey.URL)
	response, err := app.getRequest(url, apiKey.Key)
	if err != nil {
		log.Printf("PopulateMap: live API failed for %q: %v", city, err)
		return nil
	}

	var stationsResp StationResponse
	decoder := json.NewDecoder(strings.NewReader(string(response)))
	decoder.UseNumber()
	if err := decoder.Decode(&stationsResp); err != nil {
		log.Printf("PopulateMap: failed to parse live stations for %q: %v", city, err)
		return nil
	}

	var result []gtfs.LiveStation
	for _, station := range stationsResp.Stations {
		stationID := utils.InterfaceToString(station.StationID)
		if stationID == "" || stationID == "0" {
			continue
		}

		uid := utils.InterfaceToInt(station.ID)
		if uid == 0 {
			continue
		}

		lat := utils.FormatFloat(station.Coordinates.Latitude)
		lon := utils.FormatFloat(station.Coordinates.Longitude)
		if lat == "" || lon == "" {
			continue
		}

		result = append(result, gtfs.LiveStation{
			City:      city,
			StationID: stationID,
			UID:       uid,
			Name:      station.Name,
			Lat:       lat,
			Lon:       lon,
		})
	}

	log.Printf("PopulateMap: fetched %d live stations from API for %q", len(result), city)
	return result
}

// saveLiveStationsToDB persists live stations to the database (non-blocking).
func (app *App) saveLiveStationsToDB(city string, stations []gtfs.LiveStation) {
	app.mu.RLock()
	db := app.db
	app.mu.RUnlock()

	if db == nil {
		return
	}

	var store gtfs.DBStore
	if err := store.SaveLiveStations(context.Background(), db, city, stations); err != nil {
		log.Printf("PopulateMap: failed to save live stations to DB for %q: %v", city, err)
	}
}

// mergeLiveStations merges live station data on top of a station map that
// is still being built (not yet published, so no locking is needed).
func mergeLiveStations(city string, stations map[string]models.Station, idUID map[string]string, live []gtfs.LiveStation) {
	for _, s := range live {
		// The live API keys stations by UID; drop the GTFS entry keyed by stop ID.
		delete(stations, s.StationID)

		uidStr := fmt.Sprint(s.UID)
		idUID[s.StationID] = uidStr
		stations[uidStr] = models.Station{
			Name:     s.Name,
			UID:      s.UID,
			ID:       s.StationID,
			StopID:   s.StationID,
			Coords:   []string{s.Lat, s.Lon},
			Vehicles: make([]models.Vehicle, 0),
		}
	}

	log.Printf("PopulateMap: merged %d live stations for %q (total: %d)",
		len(live), city, len(stations))
}
