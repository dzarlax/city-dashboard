package gtfs

import (
	"os"
	"path/filepath"
	"testing"
)

// A UTF-8 BOM at the start of a file must not hide the first column.
func TestLoadStripsUTF8BOM(t *testing.T) {
	dir := t.TempDir()
	bom := "\xef\xbb\xbf"
	files := map[string]string{
		"routes.txt":     bom + "route_id,route_short_name,route_long_name,route_type\r\n1,1,Line,3\r\n",
		"trips.txt":      bom + "route_id,service_id,trip_id,trip_headsign\r\n1,wd,T1,Center\r\n",
		"stops.txt":      bom + "stop_id,stop_name,stop_lat,stop_lon\r\nS1,Stop,43.3,21.9\r\n",
		"calendar.txt":   bom + "service_id,monday,tuesday,wednesday,thursday,friday,saturday,sunday,start_date,end_date\r\nwd,1,1,1,1,1,0,0,20260101,20261231\r\n",
		"stop_times.txt": bom + "trip_id,arrival_time,departure_time,stop_id,stop_sequence\r\nT1,08:00:00,08:00:00,S1,1\r\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := d.calendar["wd"]; !ok {
		t.Fatal("calendar service_id lost to BOM")
	}
	if tr := d.Trips["T1"]; tr == nil || tr.RouteID != "1" {
		t.Fatalf("trip route_id lost to BOM: %+v", tr)
	}
	if d.Stops["S1"] == nil {
		t.Fatal("stop_id lost to BOM")
	}
}
