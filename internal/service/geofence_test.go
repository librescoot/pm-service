package service

import (
	"testing"
	"time"
)

func TestScheduledParkingLocation(t *testing.T) {
	s := hibernateRequestService(t, "stand-by")
	now := time.Now().UTC().Truncate(time.Second)
	arrival := now.Add(-6 * time.Hour)
	set := func(v string) { setPowerInput(t, s, "settings", "pm.scheduled-hibernate-geofences", v) }
	check := func(want bool) {
		t.Helper()
		if got := s.scheduledLocationAllowed(now); got != want {
			t.Fatalf("allowed=%v, want %v", got, want)
		}
	}
	check(true)
	set("[]")
	check(true)
	const circles = `[[0,0,100],[52.52,13.405,100]]`
	set(circles)
	check(false)
	setPowerInput(t, s, "vehicle", "state", "stand-by")
	setPowerInput(t, s, "vehicle", "state:timestamp", arrival.Add(time.Minute).Format(time.RFC3339))
	setPowerInput(t, s, "gps", "latitude", "52.5205")
	setPowerInput(t, s, "gps", "longitude", "13.405")
	setPowerInput(t, s, "gps", "active", "false")
	stamp := func(at time.Time) { setPowerInput(t, s, "gps", "timestamp", at.Format(time.RFC3339)) }
	stamp(arrival.Add(time.Minute))
	check(true)
	s.parking.observe("ready-to-drive", arrival.Add(-time.Hour))
	s.parking.observe("parked", arrival)
	s.parking.observe("stand-by", arrival.Add(time.Minute))
	stamp(arrival.Add(-10 * time.Second))
	check(true)
	for _, raw := range []string{`[[0,0,100]]`, `[[52.52,13.405,10]]`, `[[52.52,13.405,100],[null,0,1]]`, `[[52.52,13.405,100,0]]`, `[[91,0,1]]`, `[[0,0,0]]`, `null`, `bad`} {
		set(raw)
		check(false)
	}
	set(circles)
	stamp(now.Add(time.Minute))
	check(false)
	stamp(arrival.Add(-time.Minute))
	check(false)
	stamp(arrival.Add(time.Hour))
	check(true)
	s.parking.observe("ready-to-drive", now.Add(-10*time.Second))
	s.parking.observe("parked", now)
	check(false)
	stamp(now)
	check(true)
	setPowerInput(t, s, "gps", "latitude", "NaN")
	check(false)
}
