package service

import (
	"testing"
	"time"

	"github.com/librescoot/librefsm"
	"github.com/librescoot/pm-service/internal/fsm"
	"github.com/librescoot/pm-service/internal/inhibitor"
)

func TestAlarmMotionHoldYieldsOnlyToLastDitch(t *testing.T) {
	cases := []struct {
		name      string
		kind      inhibitor.InhibitorType
		automatic bool
		proceeds  bool
	}{
		{"motion-hold/last-ditch", inhibitor.TypeBlockExceptLastDitch, true, true},
		{"motion-hold/explicit", inhibitor.TypeBlockExceptLastDitch, false, false},
		{"block/last-ditch", inhibitor.TypeBlock, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := cancellationService(t, fsm.StateRunning, fsm.TargetSuspend)
			for _, inh := range s.inhibitorManager.GetInhibitors() {
				s.inhibitorManager.RemoveInhibitor(inh)
			}
			s.inhibitorManager.AddInhibitor("librescoot-alarm", "power-state-change", "held", tc.kind)
			s.lastDitchEnabled = true
			s.lastDitchGraceUntil = time.Now().Add(-time.Minute)
			setPowerInput(t, s, "aux-battery", "voltage", "11000")
			event := fsm.EvPowerHibernate
			if tc.automatic {
				event = fsm.EvLastDitchCheck
			}
			sendPowerEvent(t, s, librefsm.Event{ID: event, Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetHibernate}})
			sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvSuspendImminentTimeout})

			want := fsm.StateWaitingInhibitors
			if tc.proceeds {
				want = fsm.StateIssuingLowPower
			}
			if s.machine.CurrentState() != want {
				t.Fatalf("state=%s, want %s", s.machine.CurrentState(), want)
			}
		})
	}
}
