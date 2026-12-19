package service

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPS can stop publishing before the scooter is locked. Keep the end of
// the ride as the reference, not the age of the fix when cron fires.
type parkingWindow struct {
	mu           sync.Mutex
	drivingSince time.Time
	minFix       time.Time
}

const arrivalWindow = 30 * time.Second

func (p *parkingWindow) observe(state string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if state == "ready-to-drive" {
		if p.drivingSince.IsZero() {
			p.drivingSince = now
		}
	} else if !p.drivingSince.IsZero() {
		p.minFix = now.Add(-arrivalWindow)
		if p.minFix.Before(p.drivingSince) {
			p.minFix = p.drivingSince
		}
		p.drivingSince = time.Time{}
	}
}

func (s *Service) scheduledLocationAllowed(now time.Time) bool {
	settings, err := s.redis.HGetAll("settings")
	if err != nil {
		return false
	}
	raw := strings.TrimSpace(settings["pm.scheduled-hibernate-geofences"])
	if raw == "" {
		return true
	}
	var circles [][]*float64
	if json.Unmarshal([]byte(raw), &circles) != nil || circles == nil {
		return false
	}
	if len(circles) == 0 {
		return true
	}
	s.parking.mu.Lock()
	minFix := s.parking.minFix
	s.parking.mu.Unlock()
	vehicle, err := s.redis.HGetAll("vehicle")
	if err != nil || vehicle["state"] != "stand-by" {
		return false
	}
	if minFix.IsZero() {
		// PM may have restarted while already locked.
		locked, err := time.Parse(time.RFC3339, vehicle["state:timestamp"])
		if err != nil {
			return false
		}
		minFix = locked.Add(-arrivalWindow)
	}
	gps, err := s.redis.HGetAll("gps")
	if err != nil {
		return false
	}
	fix, err := time.Parse(time.RFC3339, gps["timestamp"])
	if err != nil || fix.Before(minFix.Truncate(time.Second)) || fix.After(now) {
		return false
	}
	lat, errLat := strconv.ParseFloat(gps["latitude"], 64)
	lon, errLon := strconv.ParseFloat(gps["longitude"], 64)
	if errLat != nil || errLon != nil || !validCoordinates(lat, lon) {
		return false
	}
	inside := false
	for _, c := range circles {
		if len(c) != 3 || c[0] == nil || c[1] == nil || c[2] == nil || !validCoordinates(*c[0], *c[1]) || *c[2] <= 0 {
			return false
		}
		if distanceMeters(lat, lon, *c[0], *c[1]) <= *c[2] {
			inside = true
		}
	}
	return inside
}

func validCoordinates(lat, lon float64) bool {
	return math.Abs(lat) <= 90 && math.Abs(lon) <= 180
}

func distanceMeters(lat, lon, a, b float64) float64 {
	const rad = math.Pi / 180
	x, y := math.Sin((a-lat)*rad/2), math.Sin((b-lon)*rad/2)
	h := x*x + math.Cos(lat*rad)*math.Cos(a*rad)*y*y
	return 2 * 6371000 * math.Asin(math.Sqrt(min(1, h)))
}
