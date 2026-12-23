package service

import (
	"errors"
	"testing"
	"time"

	"github.com/librescoot/librefsm"
	"github.com/librescoot/pm-service/internal/fsm"
	"github.com/librescoot/pm-service/internal/inhibitor"
)

// reserveService holds a stand-by scooter with a depleted 12V rail and records
// power commands instead of issuing them.
func reserveService(t *testing.T, state librefsm.StateID, target string) (*Service, *recordingPowerController) {
	t.Helper()
	s, _ := cancellationService(t, state, target)
	power := &recordingPowerController{}
	s.systemdClient = power
	s.config.DryRun = false
	s.lastDitchEnabled = true
	s.lastDitchVehicleStandby = true
	s.lastDitchGraceUntil = time.Now().Add(-time.Minute)
	setPowerInput(t, s, "aux-battery", "voltage", "11000")
	setPowerInput(t, s, "cb-battery", "present", "true")
	setPowerInput(t, s, "cb-battery", "charge", "12")
	return s, power
}

func clearInhibitors(s *Service) {
	for _, inh := range s.inhibitorManager.GetInhibitors() {
		s.inhibitorManager.RemoveInhibitor(inh)
	}
}

func insertPack(t *testing.T, s *Service, slot, charge, state string) {
	t.Helper()
	setPowerInput(t, s, "battery:"+slot, "present", "true")
	setPowerInput(t, s, "battery:"+slot, "charge", charge)
	setPowerInput(t, s, "battery:"+slot, "state", state)
}

func expireSupplyGrace(s *Service) {
	s.refreshLastDitchInputs()
	s.lastDitchMu.Lock()
	defer s.lastDitchMu.Unlock()
	if !s.unsuppliedSince.IsZero() {
		s.unsuppliedSince = s.unsuppliedSince.Add(-lastDitchSupplyGrace)
	}
}

func lastDitchCheck() librefsm.Event {
	return librefsm.Event{ID: fsm.EvLastDitchCheck, Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetHibernate}}
}

func TestLastDitchJudgesSupplyNotPresence(t *testing.T) {
	cases := []struct {
		name, state, mainPower string
		elapsed, want          bool
	}{
		{"idle pack within grace", "idle", "off", false, false},
		{"idle pack after grace", "idle", "off", true, true},
		{"unknown state after grace", "unknown", "off", true, true},
		{"active pack", "active", "off", true, false},
		{"main rail live", "idle", "on", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := reserveService(t, fsm.StateRunning, fsm.TargetSuspend)
			insertPack(t, s, "0", "32", tc.state)
			setPowerInput(t, s, "vehicle", "main-power", tc.mainPower)
			s.refreshLastDitchInputs()
			if tc.elapsed {
				expireSupplyGrace(s)
			}
			sendPowerEvent(t, s, lastDitchCheck())
			if got := s.machine.IsInState(fsm.StateLowPowerImminent); got != tc.want {
				t.Fatalf("hibernating=%v, want %v (state %s)", got, tc.want, s.machine.CurrentState())
			}
		})
	}
}

// A pack inserted while the emergency hibernate is pending gets a fresh chance
// to come online, even when another unusable pack has been sitting there.
func TestInsertedPackRestartsSupplyGrace(t *testing.T) {
	s, power := reserveService(t, fsm.StateRunning, fsm.TargetRun)
	clearInhibitors(s)
	insertPack(t, s, "0", "32", "idle")
	expireSupplyGrace(s)
	sendPowerEvent(t, s, lastDitchCheck())
	if !s.machine.IsInState(fsm.StateLowPowerImminent) {
		t.Fatalf("state=%s", s.machine.CurrentState())
	}
	insertPack(t, s, "1", "90", "idle")
	sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvSuspendImminentTimeout})
	if !s.machine.IsInState(fsm.StateRunning) || len(power.commands) != 0 {
		t.Fatalf("state=%s commands=%v", s.machine.CurrentState(), power.commands)
	}
}

func TestModemHoldIsBoundedAtIssue(t *testing.T) {
	s, power := reserveService(t, fsm.StateWaitingInhibitors, fsm.TargetHibernateManual)
	sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvInhibitorWaitTimeout})
	if len(power.commands) != 1 || power.commands[0] != "poweroff" {
		t.Fatalf("commands=%v state=%s", power.commands, s.machine.CurrentState())
	}
}

func TestInhibitorWaitRestartsBehindRealBlocker(t *testing.T) {
	s, power := reserveService(t, fsm.StateWaitingInhibitors, fsm.TargetHibernateManual)
	install := s.inhibitorManager.AddInhibitor("update", "install", "busy", inhibitor.TypeBlock)
	entered := 0
	s.fsmData.ModemDisabled = false
	s.modemCmdFn = func(string) error { entered++; return nil }

	sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvInhibitorWaitTimeout})
	if len(power.commands) != 0 || !s.machine.IsInState(fsm.StateWaitingInhibitors) {
		t.Fatalf("install hold bypassed: commands=%v", power.commands)
	}
	s.inhibitorManager.RemoveInhibitor(install)
	sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvInhibitorsChanged})
	if entered != 1 {
		t.Fatalf("modem asked to power off %d times, want 1", entered)
	}
	sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvInhibitorWaitTimeout})
	if len(power.commands) != 1 {
		t.Fatalf("commands=%v state=%s", power.commands, s.machine.CurrentState())
	}
}

func TestLastDitchEscalatesFromInhibitorWait(t *testing.T) {
	for _, tc := range []struct {
		kind inhibitor.InhibitorType
		want int
	}{
		{inhibitor.TypeSuspendOnly, 1},
		{inhibitor.TypeBlockExceptLastDitch, 1},
		{inhibitor.TypeBlock, 0},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			s, power := reserveService(t, fsm.StateWaitingInhibitors, fsm.TargetSuspend)
			clearInhibitors(s)
			s.inhibitorManager.AddInhibitor("holder", "hold", "held", tc.kind)
			sendPowerEvent(t, s, lastDitchCheck())
			if !s.machine.IsInState(fsm.StateLowPowerImminent) {
				t.Fatalf("no escalation: %s", s.machine.CurrentState())
			}
			// Further samples must not restart the countdown.
			sendPowerEvent(t, s, lastDitchCheck())
			sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvSuspendImminentTimeout})
			sendPowerEvent(t, s, lastDitchCheck())
			if len(power.commands) != tc.want {
				t.Fatalf("commands=%v state=%s", power.commands, s.machine.CurrentState())
			}
		})
	}
}

func TestEmptyPackDoesNotBlockLastDitchOnWake(t *testing.T) {
	for _, event := range []librefsm.EventID{fsm.EvWakeup, fsm.EvWakeupRTC} {
		for _, state := range []librefsm.StateID{fsm.StateIssuingLowPower, fsm.StateSuspended} {
			t.Run(string(event)+"/"+string(state), func(t *testing.T) {
				s, _ := reserveService(t, fsm.StateSuspended, fsm.TargetSuspend)
				if state == fsm.StateIssuingLowPower {
					_ = s.machine.Stop()
					s.config.DryRun = true
					var err error
					s.fsmData.TargetPowerState = fsm.TargetHibernateManual
					s.machine, err = fsm.NewDefinition(s, time.Hour, time.Hour).Initial(state).Build()
					if err != nil {
						t.Fatal(err)
					}
					if err := s.machine.Start(s.ctx); err != nil {
						t.Fatal(err)
					}
					s.fsmData.TargetPowerState = fsm.TargetSuspend
				}
				insertPack(t, s, "0", "0", "idle")
				sendPowerEvent(t, s, librefsm.Event{ID: event, Payload: fsm.WakeupPayload{Reason: "test"}})
				if !s.machine.IsInState(fsm.StateLowPowerImminent) || !s.fsmData.AutomaticLastDitch {
					t.Fatalf("state=%s automatic=%v", s.machine.CurrentState(), s.fsmData.AutomaticLastDitch)
				}
			})
		}
	}
}

func TestSuspendTimeCountsTowardsBootGrace(t *testing.T) {
	for _, slept := range []time.Duration{time.Minute, 4 * time.Hour} {
		s, _ := reserveService(t, fsm.StateRunning, fsm.TargetSuspend)
		s.lastDitchGraceUntil = time.Now().Add(lastDitchHibernateBootGrace)
		s.lastDitchGraceBoot = lastDitchHibernateBootGrace
		s.bootElapsedFn = func() (time.Duration, error) { return slept, nil }
		s.expireBootGraceAfterSuspend()
		s.refreshLastDitchInputs()
		s.lastDitchMu.Lock()
		got := s.lastDitchTriggeredLocked()
		s.lastDitchMu.Unlock()
		if want := slept > lastDitchHibernateBootGrace; got != want {
			t.Errorf("after %v: triggered=%v, want %v", slept, got, want)
		}
	}
}

type failingPowerController struct{ recordingPowerController }

func (*failingPowerController) IssueCommand(string) error { return errors.New("rejected") }

// The published final state makes the nRF cut power, so an attempt that stops
// short of the shutdown request must never announce it.
func TestFinalStatePublishedOnlyWhenIssued(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*testing.T, *Service)
		event librefsm.EventID
		want  bool
	}{
		{"issued", func(_ *testing.T, s *Service) { clearInhibitors(s) }, fsm.EvInhibitorsChanged, true},
		{"vehicle left stand-by", func(t *testing.T, s *Service) {
			clearInhibitors(s)
			setPowerInput(t, s, "vehicle", "state", "parked")
		}, fsm.EvInhibitorsChanged, false},
		{"request rejected", func(_ *testing.T, s *Service) {
			clearInhibitors(s)
			s.systemdClient = &failingPowerController{}
		}, fsm.EvInhibitorsChanged, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := reserveService(t, fsm.StateWaitingInhibitors, fsm.TargetHibernateManual)
			var published []string
			s.machine.OnStateChange(func(_, to librefsm.StateID) {
				s.publishFSMState(to)
				if v, err := s.redis.HGet("power-manager", "state"); err == nil {
					published = append(published, v)
				}
			})
			tc.setup(t, s)
			sendPowerEvent(t, s, librefsm.Event{ID: tc.event})
			got := false
			for _, state := range published {
				got = got || state == "hibernating-manual"
			}
			if got != tc.want {
				t.Fatalf("published %v, want final state: %v", published, tc.want)
			}
			if !tc.want && !s.machine.IsInState(fsm.StateRunning) {
				t.Fatalf("aborted attempt left state %s", s.machine.CurrentState())
			}
		})
	}
}
