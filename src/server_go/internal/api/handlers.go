package api

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"time"

	"transit-server/internal/crypto"
	"transit-server/internal/models"
	"transit-server/internal/utils"

	"github.com/gin-gonic/gin"
)

const gtfsMaxArrivals = 10

const maxConcurrentStationFetches = 10

// Limits for /stations/:city/all. Every returned station costs one upstream
// request, so an unbounded radius would fan out into thousands of calls.
const (
	maxSearchRadiusMeters = 20000 // HA integration allows up to 20 km, web client up to 10 km
	maxStationsPerRequest = 100   // nearest N stations
)

func (app *App) HandleStationSearch(c *gin.Context) {
	city := c.Param("city")
	query := c.Request.URL.Query()

	stationInfo, err := app.GetStationInfo(city, query)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, stationInfo)
}

func (app *App) HandleAllStations(c *gin.Context) {
	city := c.Param("city")
	lat, err := strconv.ParseFloat(c.Query("lat"), 64)
	if err != nil || math.IsNaN(lat) || lat < -90 || lat > 90 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid latitude"})
		return
	}

	lon, err := strconv.ParseFloat(c.Query("lon"), 64)
	if err != nil || math.IsNaN(lon) || lon < -180 || lon > 180 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid longitude"})
		return
	}

	rad, err := strconv.ParseFloat(c.Query("rad"), 64)
	if err != nil || math.IsNaN(rad) || rad <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid radius"})
		return
	}
	rad = math.Min(rad, maxSearchRadiusMeters)

	stations, err := app.GetAllStations(city, lat, lon, rad)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, stations)
}

func (app *App) GetStationInfo(city string, query url.Values) (*models.Station, error) {
	stationID := query.Get("id")

	// Circuit breaker: skip live API, fall back to GTFS
	if app.isAPIDisabled(city) {
		uid, _ := app.GetStationUID(city, query)
		if uid == "" {
			uid = stationID // use stop ID directly for GTFS lookup
		}
		return app.gtfsFallbackStation(city, stationID, uid)
	}

	uid, err := app.GetStationUID(city, query)
	if err != nil {
		return nil, err
	}

	var station *models.Station
	if cachedStation, found := app.cache.GetCachedStation(city, stationID); found {
		// Copy: the cached pointer is shared between concurrent requests
		// and this function mutates the station below.
		stationCopy := *cachedStation.(*models.Station)
		station = &stationCopy
	}

	var vehicles []models.Vehicle
	if cachedVehicles, found := app.cache.GetCachedVehicles(city, stationID); found {
		vehicles = cachedVehicles.([]models.Vehicle)
	}

	apiKey, exists := app.apiKeys[city]
	if !exists {
		return nil, fmt.Errorf("API key not found for city: %s", city)
	}

	if station == nil || vehicles == nil {
		var stationData []byte

		if apiKey.API == "v1" {
			apiURL := fmt.Sprintf("%s/publicapi/v1/announcement/announcement.php?action=get_announcement_data&station_uid=%s",
				apiKey.URL, uid)
			respData, reqErr := app.getRequest(apiURL, apiKey.Key)
			if reqErr != nil {
				app.recordAPIFailure(city, reqErr)
				if reqErr == ErrForbidden {
					return app.gtfsFallbackStation(city, stationID, uid)
				}
				log.Printf("Request error for station %s: %v", stationID, reqErr)
			} else {
				var jsonResponse interface{}
				if jsonErr := json.Unmarshal(respData, &jsonResponse); jsonErr == nil {
					stationData = respData
				} else {
					app.recordAPIFailure(city, fmt.Errorf("response is not JSON"))
					log.Printf("Response is not JSON for station %s", stationID)
				}
			}

			// Fallback to in-memory cache for empty/error responses
			if len(stationData) == 0 {
				log.Printf("Using fallback data for station %s", stationID)
				app.mu.RLock()
				fallbackStation, fallbackExists := app.allStations[city][uid]
				app.mu.RUnlock()

				if !fallbackExists {
					return nil, fmt.Errorf("station not found in cache")
				}

				station = &models.Station{
					Name:     fallbackStation.Name,
					UID:      utils.InterfaceToInt(uid),
					ID:       stationID,
					StopID:   stationID,
					Coords:   fallbackStation.Coords,
					Vehicles: []models.Vehicle{},
				}

				cached := *station
				app.cache.SetCachedStation(city, stationID, &cached)
				app.cache.SetCachedVehicles(city, stationID, []models.Vehicle{})

				return station, nil
			}
		} else { // v2 handling
			apiURL := fmt.Sprintf("%s/publicapi/v2/api.php", apiKey.URL)
			sessionID := fmt.Sprintf("A%d", time.Now().Unix())

			jsonData := map[string]string{
				"station_uid": uid,
				"session_id":  sessionID,
			}
			jsonBytes, _ := json.Marshal(jsonData)

			base, encErr := crypto.Encrypt(string(jsonBytes), apiKey.V2Key, apiKey.V2IV)
			if encErr != nil {
				log.Printf("Encryption failed for station %s: %v", stationID, encErr)
				return nil, fmt.Errorf("v2 encryption error: %v", encErr)
			}

			payload := fmt.Sprintf("action=data_bulletin&base=%s", base)
			respData, reqErr := app.postRequest(apiURL, apiKey.Key, payload)
			if reqErr != nil {
				app.recordAPIFailure(city, reqErr)
				if reqErr == ErrForbidden {
					return app.gtfsFallbackStation(city, stationID, uid)
				}
				log.Printf("V2 request failed for station %s: %v", stationID, reqErr)
				return nil, fmt.Errorf("v2 request error: %v", reqErr)
			}

			decrypted, decErr := crypto.Decrypt(string(respData), apiKey.V2Key, apiKey.V2IV)
			if decErr != nil {
				app.recordAPIFailure(city, decErr)
				log.Printf("Decryption failed for station %s: %v", stationID, decErr)
				return nil, fmt.Errorf("v2 decryption error: %v", decErr)
			}

			var v2Response struct {
				Success bool            `json:"success"`
				Data    json.RawMessage `json:"data"`
			}
			if jsonErr := json.Unmarshal([]byte(decrypted), &v2Response); jsonErr != nil {
				app.recordAPIFailure(city, jsonErr)
				log.Printf("V2 JSON unmarshal failed for station %s: %v", stationID, jsonErr)
				return nil, fmt.Errorf("v2 unmarshal error: %v", jsonErr)
			}

			if !v2Response.Success {
				return nil, fmt.Errorf("invalid station ID")
			}

			stationData = v2Response.Data
		}

		if len(stationData) > 0 {
			app.recordAPISuccess(city)
			transformedStation, transformErr := app.transformStationResponse(stationData, city)
			if transformErr != nil {
				log.Printf("Transform error for station %s: %v", stationID, transformErr)
			} else {
				station = transformedStation
				vehicles = station.Vehicles
				log.Printf("Got fresh data for %s:%s (%d vehicles)", city, stationID, len(vehicles))

				stationWithoutVehicles := *station
				stationWithoutVehicles.Vehicles = nil
				app.cache.SetCachedStation(city, stationID, &stationWithoutVehicles)
				app.cache.SetCachedVehicles(city, stationID, vehicles)
			}
		}
	}

	// Ensure valid station object
	if station == nil {
		app.mu.RLock()
		cachedStation, cachedExists := app.allStations[city][uid]
		app.mu.RUnlock()

		if !cachedExists {
			return nil, fmt.Errorf("station not found in cache")
		}

		station = &models.Station{
			Name:     cachedStation.Name,
			UID:      utils.InterfaceToInt(uid),
			ID:       stationID,
			StopID:   stationID,
			Coords:   cachedStation.Coords,
			Vehicles: []models.Vehicle{},
		}
	}

	station.StopID = station.ID
	station.Vehicles = vehicles
	if station.Vehicles == nil {
		station.Vehicles = []models.Vehicle{}
	}

	return station, nil
}

func (app *App) GetAllStations(city string, lat, lon, rad float64) ([]models.Station, error) {
	app.mu.RLock()
	cityStations, exists := app.allStations[city]
	app.mu.RUnlock()

	if !exists || len(cityStations) == 0 {
		return []models.Station{}, nil
	}

	var nearbyStations []models.Station
	for _, station := range cityStations {
		latF, _ := strconv.ParseFloat(station.Coords[0], 64)
		lonF, _ := strconv.ParseFloat(station.Coords[1], 64)
		distance := utils.CalculateDistance(lat, lon, latF, lonF)
		if distance <= rad {
			stationCopy := station
			stationCopy.Distance = distance
			stationCopy.StopID = stationCopy.ID
			nearbyStations = append(nearbyStations, stationCopy)
		}
	}

	sort.Slice(nearbyStations, func(i, j int) bool {
		return nearbyStations[i].Distance < nearbyStations[j].Distance
	})
	if len(nearbyStations) > maxStationsPerRequest {
		nearbyStations = nearbyStations[:maxStationsPerRequest]
	}

	var wg sync.WaitGroup
	results := make([]models.Station, len(nearbyStations))
	sem := make(chan struct{}, maxConcurrentStationFetches)

	for i, station := range nearbyStations {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, station models.Station) {
			defer wg.Done()
			defer func() { <-sem }()

			query := url.Values{}
			query.Set("id", station.ID)

			realTimeData, err := app.GetStationInfo(city, query)
			if err != nil || len(realTimeData.Vehicles) == 0 {
				// Fall back to GTFS schedule if available
				app.mu.RLock()
				gd := app.gtfsData[city]
				app.mu.RUnlock()

				if gd != nil {
					deps := gd.ScheduledArrivals(station.ID, time.Now(), gtfsMaxArrivals)
					vehicles := make([]models.Vehicle, 0, len(deps))
					for _, d := range deps {
						vehicles = append(vehicles, models.Vehicle{
							LineNumber:      d.LineNumber,
							LineName:        d.LineName,
							SecondsLeft:     d.SecondsLeft,
							StationsBetween: 0,
							GarageNo:        "",
							Coords:          []string{},
							Scheduled:       true,
							RouteColor:      d.RouteColor,
							RouteTextColor:  d.RouteTextColor,
							FareAmount:      d.FareAmount,
							FirstDeparture:  d.FirstDeparture,
							LastDeparture:   d.LastDeparture,
						})
					}
					station.Vehicles = vehicles
					results[i] = station
					return
				}

				if err != nil {
					log.Printf("Failed to fetch real-time data for station %s: %v", station.ID, err)
				}
				results[i] = station
				results[i].Vehicles = []models.Vehicle{}
				return
			}

			station.Vehicles = realTimeData.Vehicles
			results[i] = station
		}(i, station)
	}

	wg.Wait()
	return results, nil
}

// HandleGTFSSchedule handles GET /api/gtfs/:city/schedule?stop_id=X
// Returns full day schedule via gd.FullDaySchedule(stopID, time.Now())
func (app *App) HandleGTFSSchedule(c *gin.Context) {
	city := c.Param("city")
	stopID := c.Query("stop_id")
	if stopID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "stop_id required"})
		return
	}
	app.mu.RLock()
	gd := app.gtfsData[city]
	app.mu.RUnlock()
	if gd == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "no GTFS data for city"})
		return
	}
	schedule := gd.FullDaySchedule(stopID, time.Now())
	c.JSON(http.StatusOK, schedule)
}

// HandleGTFSShape handles GET /api/gtfs/:city/shape?line=X
// Returns shape points for a line via gd.ShapesForLine(line)
func (app *App) HandleGTFSShape(c *gin.Context) {
	city := c.Param("city")
	line := c.Query("line")
	if line == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "line required"})
		return
	}
	app.mu.RLock()
	gd := app.gtfsData[city]
	app.mu.RUnlock()
	if gd == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "no GTFS data for city"})
		return
	}
	shapes := gd.ShapesForLine(line)
	// Convert to [[lat,lon],...] slices
	type direction struct {
		Points [][2]float64 `json:"points"`
	}
	dirs := make([]direction, 0, len(shapes))
	for _, pts := range shapes {
		d := direction{Points: make([][2]float64, len(pts))}
		for i, p := range pts {
			d.Points[i] = [2]float64{p.Lat, p.Lon}
		}
		dirs = append(dirs, d)
	}
	c.JSON(http.StatusOK, gin.H{"directions": dirs})
}

// HandleStopDirections handles GET /api/gtfs/:city/stop-directions?stop_id=X
// Returns only the route shapes/directions that actually serve this stop.
func (app *App) HandleStopDirections(c *gin.Context) {
	city := c.Param("city")
	stopID := c.Query("stop_id")
	if stopID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "stop_id required"})
		return
	}
	app.mu.RLock()
	gd := app.gtfsData[city]
	app.mu.RUnlock()
	if gd == nil {
		c.JSON(http.StatusOK, gin.H{"routes": []interface{}{}})
		return
	}

	dirs := gd.StopDirections(stopID)

	type routeDir struct {
		LineNumber string       `json:"line_number"`
		LineName   string       `json:"line_name"`
		Headsign   string       `json:"headsign"`
		RouteColor string       `json:"route_color,omitempty"`
		Points     [][2]float64 `json:"points"`
	}

	result := make([]routeDir, 0, len(dirs))
	for _, d := range dirs {
		pts := make([][2]float64, len(d.Points))
		for i, p := range d.Points {
			pts[i] = [2]float64{p.Lat, p.Lon}
		}
		result = append(result, routeDir{
			LineNumber: d.LineNumber,
			LineName:   d.LineName,
			Headsign:   d.Headsign,
			RouteColor: d.RouteColor,
			Points:     pts,
		})
	}

	c.JSON(http.StatusOK, gin.H{"routes": result})
}

// gtfsFallbackStation builds a Station response from GTFS schedule data
// when the live API is disabled by the circuit breaker.
func (app *App) gtfsFallbackStation(city, stationID, uid string) (*models.Station, error) {
	app.mu.RLock()
	gd := app.gtfsData[city]
	fallbackStation, fallbackExists := app.allStations[city][uid]
	app.mu.RUnlock()

	station := &models.Station{
		UID:      utils.InterfaceToInt(uid),
		ID:       stationID,
		StopID:   stationID,
		Vehicles: []models.Vehicle{},
	}

	if fallbackExists {
		station.Name = fallbackStation.Name
		station.Coords = fallbackStation.Coords
	}

	if gd != nil {
		deps := gd.ScheduledArrivals(stationID, time.Now(), gtfsMaxArrivals)
		vehicles := make([]models.Vehicle, 0, len(deps))
		for _, d := range deps {
			vehicles = append(vehicles, models.Vehicle{
				LineNumber:      d.LineNumber,
				LineName:        d.LineName,
				SecondsLeft:     d.SecondsLeft,
				StationsBetween: 0,
				GarageNo:        "",
				Coords:          []string{},
				Scheduled:       true,
				RouteColor:      d.RouteColor,
				RouteTextColor:  d.RouteTextColor,
				FareAmount:      d.FareAmount,
				FirstDeparture:  d.FirstDeparture,
				LastDeparture:   d.LastDeparture,
			})
		}
		station.Vehicles = vehicles
	}

	return station, nil
}
