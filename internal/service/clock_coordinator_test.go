package service

import (
	"encoding/json"
	"github.com/librescoot/pm-service/internal/clockcontrol"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTrustedClockQuality(t *testing.T) {
	q := clockcontrol.Quality{BootID: "boot", Generation: 1, Source: "gps", External: true, Outcome: "completed"}
	if !trustedClockQuality(q, "boot") {
		t.Fatal("valid GPS rejected")
	}
	for _, change := range []func(*clockcontrol.Quality){func(q *clockcontrol.Quality) { q.Source = "nrf" }, func(q *clockcontrol.Quality) { q.External = false }, func(q *clockcontrol.Quality) { q.Preparing = true }, func(q *clockcontrol.Quality) { q.Generation = 0 }, func(q *clockcontrol.Quality) { q.AgeNS = int64(31 * time.Second) }, func(q *clockcontrol.Quality) { q.ResidualSeconds = 6 }, func(q *clockcontrol.Quality) { q.Outcome = "unknown" }} {
		x := q
		change(&x)
		if trustedClockQuality(x, "boot") {
			t.Fatalf("accepted %+v", x)
		}
	}
	if trustedClockQuality(q, "other") {
		t.Fatal("accepted different boot")
	}
}
func TestClockGuardReanchorsAfterExternalBackwardCorrection(t *testing.T) {
	var g clockGuard
	first := time.Unix(1900000000, 0)
	g.mark(first, time.Minute)
	corrected := first.Add(-time.Hour)
	if g.valid(corrected, 2*time.Minute) {
		t.Fatal("accepted backward correction before revalidation")
	}
	g.mark(corrected, 2*time.Minute)
	if !g.valid(corrected.Add(time.Minute), 3*time.Minute) {
		t.Fatal("reanchored correction rejected")
	}
}

func TestRecoverClockPreparationUsesPersistedGeneration(t *testing.T) {
	dir := t.TempDir()
	oldSocket, oldBoot := clockSocket, clockBootID
	clockSocket = filepath.Join(dir, "socket")
	clockBootID = filepath.Join(dir, "boot")
	defer func() { clockSocket = oldSocket; clockBootID = oldBoot }()
	if err := os.WriteFile(clockBootID, []byte("boot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", clockSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	got := make(chan clockcontrol.Request, 2)
	go func() {
		for i := 0; i < 2; i++ {
			c, err := l.Accept()
			if err != nil {
				return
			}
			var req clockcontrol.Request
			_ = json.NewDecoder(c).Decode(&req)
			got <- req
			if req.Op == "status" {
				_ = json.NewEncoder(c).Encode(clockcontrol.Response{OK: true, Quality: clockcontrol.Quality{BootID: "boot", Generation: 7, Preparing: true, Source: "unknown", Outcome: "available"}})
			} else {
				_ = json.NewEncoder(c).Encode(clockcontrol.Response{OK: true})
			}
			_ = c.Close()
		}
	}()
	if err := recoverClockPreparation(); err != nil {
		t.Fatal(err)
	}
	first, second := <-got, <-got
	if first.Op != "status" || second.Op != "resume" || second.BootID != "boot" || second.Generation != 7 {
		t.Fatalf("requests: %+v %+v", first, second)
	}
}
func TestCoordinatorUnknownOutcomeFailsClosed(t *testing.T) {
	dir := t.TempDir()
	old := clockSocket
	clockSocket = filepath.Join(dir, "socket")
	defer func() { clockSocket = old }()
	l, err := net.Listen("unix", clockSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err == nil {
			defer c.Close()
			var r clockcontrol.Request
			_ = json.NewDecoder(c).Decode(&r)
		}
	}()
	if _, err := coordinatorRequest(clockcontrol.Request{Op: "prepare"}); err == nil || !strings.Contains(err.Error(), "unknown") {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestFutureSavedFallbackDoesNotOverrideExternalClock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fake-hwclock.data")
	if err := os.WriteFile(path, []byte("2099-01-01 00:00:00\n"), 0600); err != nil {
		t.Fatal(err)
	}
	saved := loadHWClock(path)
	build := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	corrected := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if !saved.After(corrected) {
		t.Fatal("test requires future saved fallback")
	}
	q := clockcontrol.Quality{Source: "ntp", External: true}
	if !calendarClockPlausible(corrected, build, q) {
		t.Fatal("future saved fallback blocked trusted correction")
	}
	q.Source = "nrf"
	if calendarClockPlausible(corrected, build, q) {
		t.Fatal("holdover accepted as external")
	}
}

func TestTrustedClockQualitySourcesAndAge(t *testing.T) {
	for _, tc := range []struct {
		source                string
		external              bool
		age                   time.Duration
		residual, uncertainty float64
		outcome               string
		want                  bool
	}{
		{"ntp", true, 31 * time.Second, .01, .01, "completed", true},
		{"ntp", true, 2048 * time.Second, .01, .01, "completed", true},
		{"ntp", true, 2048*time.Second + time.Nanosecond, .01, .01, "completed", false},
		{"ntp", true, time.Second, 4, 1.1, "completed", false},
		{"gps", true, 31 * time.Second, 0, 1, "completed", false},
		{"user", false, time.Second, .1, 1, "completed", true},
		{"user", false, 30 * time.Second, 0, 1, "available", true},
		{"user", false, 31 * time.Second, 0, 1, "completed", false},
		{"user", false, time.Second, 5, 1, "completed", false},
		{"user", false, time.Second, 0, 1, "unknown", false},
		{"user", true, time.Second, 0, 1, "completed", false},
	} {
		q := clockcontrol.Quality{BootID: "boot", Generation: 1, Source: tc.source, External: tc.external, AgeNS: int64(tc.age), ResidualSeconds: tc.residual, UncertaintySeconds: tc.uncertainty, Outcome: tc.outcome}
		if got := trustedClockQuality(q, "boot"); got != tc.want {
			t.Errorf("%+v: got %v", tc, got)
		}
	}
}

func TestSuspendContinuesWhenClockCoordinatorUnavailable(t *testing.T) {
	old := clockSocket
	clockSocket = filepath.Join(t.TempDir(), "missing")
	defer func() { clockSocket = old }()
	s := &Service{logger: log.New(io.Discard, "", 0)}
	called := false
	if err := s.suspendWithClockCoordination(func() error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("missing coordinator blocked suspend")
	}
}

func TestCalendarGuardRetainsOfflineTrustAndDetectsLoss(t *testing.T) {
	var g clockGuard
	wall := time.Unix(1800000000, 0)
	if g.valid(wall, time.Minute) {
		t.Fatal("uninitialized clock trusted")
	}
	g.mark(wall, time.Minute)
	if !g.valid(wall.Add(24*time.Hour), 24*time.Hour+time.Minute) {
		t.Fatal("offline clock lost trust")
	}
	if g.valid(wall, 24*time.Hour+time.Minute) {
		t.Fatal("lost clock still trusted")
	}
}

func TestCalendarGuardRejectsNTPFromBeforeDetectedClockLoss(t *testing.T) {
	var g clockGuard
	wall := time.Unix(1800000000, 0)
	g.mark(wall, time.Minute)
	lostBoot := time.Minute + 10*time.Minute
	old := clockcontrol.Quality{Source: "ntp", External: true, AgeNS: int64(time.Second)}
	if g.observe(wall, lostBoot, old) {
		t.Fatal("pre-loss NTP revalidated clock")
	}
	if g.valid(wall, lostBoot) {
		t.Fatal("lost clock remains valid")
	}
	old.AgeNS = int64(6 * time.Second)
	if g.observe(wall.Add(5*time.Second), lostBoot+5*time.Second, old) {
		t.Fatal("old NTP revalidated clock")
	}
	old.AgeNS = int64(time.Second)
	if !g.observe(wall.Add(10*time.Second), lostBoot+10*time.Second, old) {
		t.Fatal("post-loss NTP rejected")
	}
}
func TestCalendarGuardAcceptsFreshUserAfterDetectedClockLoss(t *testing.T) {
	var g clockGuard
	wall := time.Unix(1800000000, 0)
	g.mark(wall, time.Minute)
	user := clockcontrol.Quality{Source: "user", AgeNS: int64(time.Second)}
	if !g.observe(wall, 11*time.Minute, user) {
		t.Fatal("fresh user time rejected")
	}
}

func TestCalendarPlausibleAcceptsUserWithoutExternalFlag(t *testing.T) {
	now := time.Unix(1800000000, 0)
	if !calendarClockPlausible(now, now.Add(-time.Hour), clockcontrol.Quality{Source: "user"}) {
		t.Fatal("user time rejected")
	}
	if calendarClockPlausible(now, now.Add(time.Hour), clockcontrol.Quality{Source: "user"}) {
		t.Fatal("clock before build floor accepted")
	}
	if calendarClockPlausible(now, now.Add(-time.Hour), clockcontrol.Quality{Source: "user", External: true}) {
		t.Fatal("mislabelled user time accepted")
	}
}

func TestSuspendRecoversLostPrepareReply(t *testing.T) {
	dir := t.TempDir()
	oldSocket, oldBoot := clockSocket, clockBootID
	clockSocket, clockBootID = filepath.Join(dir, "socket"), filepath.Join(dir, "boot")
	defer func() { clockSocket, clockBootID = oldSocket, oldBoot }()
	if err := os.WriteFile(clockBootID, []byte("boot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", clockSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan clockcontrol.Request, 4)
	go func() {
		for i := 0; i < 4; i++ {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req clockcontrol.Request
			_ = json.NewDecoder(conn).Decode(&req)
			got <- req
			if i != 1 {
				_ = json.NewEncoder(conn).Encode(clockcontrol.Response{OK: true, Quality: clockcontrol.Quality{BootID: "boot", Generation: 1, Preparing: i == 2, Source: "unknown", Outcome: "available"}})
			}
			_ = conn.Close()
		}
	}()
	s := &Service{logger: log.New(io.Discard, "", 0)}
	called := false
	if err := s.suspendWithClockCoordination(func() error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("suspend blocked by lost reply")
	}
	for _, want := range []string{"status", "prepare", "status", "resume"} {
		if req := <-got; req.Op != want {
			t.Fatalf("got %s, want %s", req.Op, want)
		}
	}
}
