package service

import (
	"context"
	"testing"
	"time"

	"github.com/librescoot/librefsm"
	"github.com/librescoot/pm-service/internal/fsm"
)

type recordingPowerController struct{ commands []string }

func (r *recordingPowerController) IssueCommand(command string) error {
	r.commands = append(r.commands, command)
	return nil
}

func (r *recordingPowerController) SuspendAndWaitResume(context.Context, time.Duration) error {
	return nil
}

func (r *recordingPowerController) Close() error { return nil }

// The FSM goroutine is blocked while issuing low power, so a vehicle state
// change from that window exists only in Redis when the final gate runs.
func TestPoweroffRechecksLiveVehicleState(t *testing.T) {
	cases := []struct {
		command, liveState string
		want               []string
	}{
		{"hibernate-for:3600", "stand-by", []string{"poweroff"}},
		{"hibernate-for:3600", "parked", nil},
		{"hibernate-for:3600", "ready-to-drive", nil},
		{"hibernate-manual", "stand-by", []string{"poweroff"}},
		{"hibernate-manual", "parked", nil},
		{"reboot", "shutting-down", []string{"reboot"}},
		{"reboot", "parked", nil},
	}
	for _, tc := range cases {
		t.Run(tc.command+"/"+tc.liveState, func(t *testing.T) {
			s := hibernateRequestService(t, "stand-by")
			power := &recordingPowerController{}
			s.systemdClient = power
			s.config.DryRun = false
			requestHibernate(t, s, tc.command)
			if s.machine.CurrentState() != fsm.StateLowPowerImminent {
				t.Fatalf("not preparing low power: %s", s.machine.CurrentState())
			}
			if err := s.onWakeTimerAckSeconds("3600"); err != nil {
				t.Fatal(err)
			}
			setPowerInput(t, s, "vehicle", "state", tc.liveState)
			sendPowerEvent(t, s, librefsm.Event{ID: fsm.EvSuspendImminentTimeout})

			if len(power.commands) != len(tc.want) || (len(tc.want) > 0 && power.commands[0] != tc.want[0]) {
				t.Fatalf("issued %v, want %v", power.commands, tc.want)
			}
			if tc.want != nil {
				return
			}
			if s.machine.CurrentState() != fsm.StateRunning || s.fsmData.LowPowerStateIssued {
				t.Fatalf("abort left state=%s issued=%v", s.machine.CurrentState(), s.fsmData.LowPowerStateIssued)
			}
			if s.fsmData.HibernateRequestID != "" || s.fsmData.HibernateForWakeSeconds != 0 {
				t.Fatal("aborted request kept its power intent")
			}
			if seconds, _ := s.redis.HGet("power-manager", "wake-timer-seconds"); seconds != "" && seconds != "0" {
				t.Fatalf("wake timer still armed: %q", seconds)
			}
		})
	}
}
