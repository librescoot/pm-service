package service

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/librescoot/librefsm"
	"github.com/librescoot/pm-service/internal/clockcontrol"
	"github.com/librescoot/pm-service/internal/config"
	"github.com/librescoot/pm-service/internal/fsm"
	"github.com/librescoot/pm-service/internal/hibernation"
	"github.com/librescoot/pm-service/internal/inhibitor"
	"github.com/librescoot/pm-service/internal/systemd"
	redis_ipc "github.com/librescoot/redis-ipc"
)

// Last-ditch hibernate thresholds. The trigger fires when both main battery
// slots are unusable (present=false, or present but charge==0) AND the system
// has lost enough reserve to risk a brown-out — either the CBB is below
// threshold or the aux 12V rail (which feeds the iMX6) has dipped. Aux uses a Schmitt-trigger
// recovery margin to avoid event thrash near the threshold, mirroring
// battery-service's aux-low keep-active logic.
const (
	defaultLastDitchHibernateEnabled = true
	lastDitchHibernateCBBThreshold   = 50
	lastDitchHibernateAuxEnterMv     = 11500
	lastDitchHibernateAuxExitMv      = 11700

	// lastDitchHibernateBootGrace suppresses the last-ditch trigger for the
	// first minutes after pm-service starts. After waking from a last-ditch
	// hibernation, Redis still holds the pre-hibernate battery state (slots
	// absent, CBB low) until battery-service re-detects the pack, so firing
	// on the seeded values would power the scooter straight back off before
	// a freshly inserted battery is recognized. A timer re-evaluates the
	// condition once the grace expires, so a genuinely battery-less scooter
	// still hibernates — just not within the first 5 minutes of boot.
	lastDitchHibernateBootGrace = 5 * time.Minute

	// lastDitchSupplyGrace is how long a charged pack may sit in stand-by
	// without powering the scooter before it stops counting as a supply. It
	// covers a pack being swapped, authenticated or recovered.
	lastDitchSupplyGrace = 5 * time.Minute

	// lastDitchTelemetryWait bounds how long a wake that is about to re-suspend
	// (no usable main battery) waits for post-resume aux/CBB telemetry before
	// the last-ditch guard runs. The realtime stream is off during suspend, so
	// the values latched before suspend are stale; the nRF's 4h re-check wake
	// force-sends a fresh aux+CBB snapshot and we wait for it to land — detected
	// as a change from the pre-suspend reading — so the hibernate decision uses
	// post-resume data. Bounded so an unchanged reading (or a wake the nRF did
	// not source telemetry for) still proceeds promptly.
	lastDitchTelemetryWait = 3 * time.Second
	lastDitchTelemetryPoll = 200 * time.Millisecond

	// remoteAccessConnectGrace gives providers time to restore their transport
	// after boot and every resume. It matches uplink-service's maximum retry
	// backoff; after it expires, disconnected or absent providers no longer hold
	// a battery-less scooter awake.
	remoteAccessConnectGrace = 5 * time.Minute

	// suspendQuiesceTimeout bounds the wait for bluetooth-service's confirm
	// that the nRF52 was told we are suspending; on expiry the suspend is
	// aborted (staying awake beats the suspend/wake loop).
	suspendQuiesceTimeout = 3 * time.Second
	// suspendQuiesceMargin lets the nRF's reply to the suspending frame drain
	// onto ttymxc1 while we are still awake to absorb it.
	suspendQuiesceMargin = 200 * time.Millisecond
	// suspendEnterTimeout bounds the wait for logind's PrepareForSleep(true)
	// after requesting a suspend. logind emits it before honoring delay
	// inhibitors, so this only expires if the suspend job failed outright.
	suspendEnterTimeout = 15 * time.Second

	// rtcWakeupIRQ is the /sys/power/pm_wakeup_irq value for the RTC/nRF52
	// wake line. An RTC wake means a timer we armed fired, so we skip the
	// pre-suspend delay and re-descend via the short imminent path.
	rtcWakeupIRQ = "45"
)

type powerController interface {
	IssueCommand(command string) error
	SuspendAndWaitResume(ctx context.Context, enterTimeout time.Duration) error
	Close() error
}

type Service struct {
	config             *config.Config
	logger             *log.Logger
	redis              *redis_ipc.Client
	inhibitorManager   *inhibitor.Manager
	hibernationTimer   *hibernation.Timer
	systemdClient      powerController
	delayInhibitor     *inhibitor.Inhibitor
	delayInhibitorMu   sync.Mutex
	cancelDelayRemoval context.CancelFunc
	powerManagerPub    *redis_ipc.HashPublisher
	systemPub          *redis_ipc.HashPublisher
	busyServicesPub    *redis_ipc.HashPublisher
	ctx                context.Context
	ctxCancel          context.CancelFunc

	modemCmdFn func(string) error

	// Last-ditch hibernate inputs. Updated from Redis hash watchers under
	// lastDitchMu; read by lastDitchTriggeredLocked (callers hold the mutex).
	// The trigger itself is level-triggered and lives in the FSM: watchers
	// send EvLastDitchCheck and the IsLastDitchTriggered guard decides at
	// transition time, so no edge latch is needed.
	// cbBatteryCharge==-1 / auxVoltageMv==-1 mean "unknown" (no reading yet)
	// and suppress their respective sub-conditions.
	lastDitchMu      sync.Mutex
	lastDitchEnabled bool // pm.last-ditch-hibernate-enabled; production default is true
	cbBatteryPresent bool // defaults to true so we don't suppress before first sync
	cbBatteryCharge  int  // 0..100, -1 if unknown
	battery0Present  bool // defaults to true so we don't trigger before first sync
	battery1Present  bool
	battery0Charge   int // 0..100, -1 if unknown
	battery1Charge   int
	auxVoltageMv     int  // millivolts, -1 if unknown
	auxLowLatched    bool // Schmitt latch: true once below enter, until above exit
	battery0Active   bool
	battery1Active   bool
	mainPowerOn      bool // 48V rail detected, independent of the BMS state
	battery0Usable   bool // present and not known empty, as of the last update
	battery1Usable   bool
	// unsuppliedSince is when a usable pack last stopped powering the scooter
	// in stand-by; zero while supplied, without a usable pack or in use.
	unsuppliedSince time.Time
	// lastDitchVehicleStandby mirrors vehicle.state == "stand-by" for the
	// sendLastDitchCheck pre-filter only; CanEnterLowPowerState remains the
	// authoritative vehicle-state guard inside the FSM.
	lastDitchVehicleStandby bool

	// lastDitchGraceUntil is set once in Run() before any watcher starts;
	// the trigger condition reports false before this instant.
	lastDitchGraceUntil time.Time
	lastDitchGraceBoot  time.Duration // same deadline on the suspend-inclusive clock
	lastDitchGraceLog   bool          // one-shot: suppression has been logged this boot

	// Settings overrides for the wake timer; protected by settingsMu.
	settingsMu              sync.Mutex
	wakeTimerMaxSecondsOver uint32
	wakeTimerAckTimeoutOver time.Duration

	// clockFloor is the image build time; saved fake-hwclock values are provisional.
	clockFloor time.Time
	// clockGuard anchors the validated wall clock to CLOCK_BOOTTIME so a suspend
	// that froze the clock is detected even though the time-sync gate stays
	// latched and chrony keeps reporting its pre-suspend reference.
	clockGuard clockGuard
	// bootElapsedFn reads CLOCK_BOOTTIME (see bootElapsed); injectable for tests.
	bootElapsedFn func() (time.Duration, error)
	// scheduledMarkerPath records that the last shutdown was a scheduled
	// hibernation (see writeScheduledHibernateMarker). Injectable for tests.
	scheduledMarkerPath string

	// Setting A ("keep remotely reachable scooters awake"):
	// pm.suspend-when-online only matters when no main battery is present. The
	// default true allows suspend even while reachable; false reads all
	// remote-access provider fields live at the decision point and blocks while
	// any provider is connected. A bounded grace after boot/resume lets providers
	// reconnect before disconnected fields are acted on. Guarded by settingsMu.
	suspendWhenOnline      bool
	remoteAccessGraceUntil time.Time

	// Wake-timer ACKs echo the programmed duration. Consumers reject echoes for
	// another duration, including disarm echoes from a superseded request.
	wakeTimerAcks chan uint32

	// wakeTimerArmed latches the ACK for the current hibernate-for round.
	// EnterIssuingLowPower can be entered more than once per round (a late
	// blocking inhibitor sends the FSM back to waiting-inhibitors), and the ACK
	// is consumed from wakeTimerAcks on the first pass. Without the latch the
	// retry waits for an ACK that will never come again, times out and aborts
	// the hibernate-for. Only the FSM goroutine touches it.
	wakeTimerArmed            bool
	hibernatePreparationTimer *time.Timer

	// suspendQuiesceAcks receives bluetooth-service's confirmation (the
	// power-state-sent field) that it forwarded "suspending" to the nRF52.
	// Same buffered-size-1 discipline as wakeTimerAcks.
	suspendQuiesceAcks chan struct{}

	// scheduler drives cron-based "hibernate every N at HH:MM for D" plans.
	scheduler *hibernation.Scheduler
	parking   parkingWindow

	// librefsm
	machine *librefsm.Machine
	fsmData *fsm.FSMData
}

func New(cfg *config.Config, logger *log.Logger) (*Service, error) {
	redisClient, err := redis_ipc.New(
		redis_ipc.WithAddress(cfg.RedisHost),
		redis_ipc.WithPort(cfg.RedisPort),
		redis_ipc.WithRetryInterval(5*time.Second),
		redis_ipc.WithMaxRetries(3),
		redis_ipc.WithCodec(redis_ipc.StringCodec{}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Redis client: %v", err)
	}

	systemdClient, err := systemd.NewClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create systemd client: %v", err)
	}

	service := &Service{
		config:              cfg,
		logger:              logger,
		redis:               redisClient,
		systemdClient:       systemdClient,
		powerManagerPub:     redisClient.NewHashPublisher("power-manager"),
		systemPub:           redisClient.NewHashPublisher("system"),
		busyServicesPub:     redisClient.NewHashPublisher("power-manager:busy-services"),
		scheduledMarkerPath: scheduledHibernateMarkerPath,
		bootElapsedFn:       bootElapsed,
		wakeTimerAcks:       make(chan uint32, 1),
		suspendQuiesceAcks:  make(chan struct{}, 1),
		suspendWhenOnline:   true,
		lastDitchEnabled:    defaultLastDitchHibernateEnabled,
		cbBatteryPresent:    true,
		cbBatteryCharge:     -1,
		battery0Present:     true,
		battery1Present:     true,
		battery0Charge:      -1,
		battery1Charge:      -1,
		auxVoltageMv:        -1,
		fsmData: &fsm.FSMData{
			TargetPowerState: cfg.DefaultState,
			VehicleState:     "",
			BatteryState:     "",
		},
	}

	inhibitorManager, err := inhibitor.NewManager(
		logger,
		cfg.SocketPath,
		service.onInhibitorsChanged,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create inhibitor manager: %v", err)
	}
	service.inhibitorManager = inhibitorManager

	service.delayInhibitor = inhibitorManager.AddInhibitor(
		"pm-service",
		"default delay",
		"delay",
		inhibitor.TypeDelay,
	)

	return service, nil
}

func (s *Service) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.ctx = ctx
	s.ctxCancel = cancel
	if err := recoverClockPreparation(); err != nil {
		s.logger.Printf("Clock preparation recovery: %v", err)
	}
	// Preparation commands cannot outlive the PM session that admitted them.
	if err := s.powerManagerPub.SetMany(map[string]any{
		"hibernate-request-id": "", "hibernate-status": "idle", "hibernate-error": "",
	}, redis_ipc.Sync()); err != nil {
		return fmt.Errorf("failed to initialize hibernation request state: %w", err)
	}

	// Read initial states directly before starting any goroutines.
	// This populates fsmData for startup decisions (hibernation timer, initial trigger)
	// without racing against FSM action writers.
	buildTs := loadBuildTimestamp(buildTimestampPath)
	hwClock := loadHWClock(hwClockPersistPath, hwClockSeedPath)
	s.clockFloor = buildTs
	s.logger.Printf("Clock plausibility floor: build=%s hwclock=%s -> %s",
		formatOptionalTime(buildTs), formatOptionalTime(hwClock), formatOptionalTime(s.clockFloor))
	if vehicleState, err := s.redis.HGet("vehicle", "state"); err == nil && vehicleState != "" {
		s.fsmData.VehicleState = vehicleState
		s.parking.observe(vehicleState, time.Now())
		s.lastDitchVehicleStandby = (vehicleState == "stand-by")
		s.logger.Printf("Initial vehicle state: %s", vehicleState)
	}
	if batteryState, err := s.redis.HGet("battery:0", "state"); err == nil && batteryState != "" {
		s.fsmData.Battery0State = batteryState
		s.logger.Printf("Initial battery:0 state: %s", batteryState)
	}
	if batteryState, err := s.redis.HGet("battery:1", "state"); err == nil && batteryState != "" {
		s.fsmData.Battery1State = batteryState
		s.logger.Printf("Initial battery:1 state: %s", batteryState)
	}
	if s.fsmData.Battery0State == "active" || s.fsmData.Battery1State == "active" {
		s.fsmData.BatteryState = "active"
	}
	s.battery0Active = s.fsmData.Battery0State == "active"
	s.battery1Active = s.fsmData.Battery1State == "active"
	if v, err := s.redis.HGet("vehicle", "main-power"); err == nil {
		s.mainPowerOn = v == "on"
	}

	// Seed last-ditch hibernate inputs from current Redis state. The boot
	// grace deadline must be set before any watcher can call the evaluator.
	s.lastDitchGraceUntil = time.Now().Add(lastDitchHibernateBootGrace)
	if boot, err := s.bootElapsed(); err == nil {
		s.lastDitchGraceBoot = boot + lastDitchHibernateBootGrace
	}
	if v, err := s.redis.HGet("battery:0", "present"); err == nil && v != "" {
		s.battery0Present = parseBool(v)
	}
	if v, err := s.redis.HGet("battery:1", "present"); err == nil && v != "" {
		s.battery1Present = parseBool(v)
	}
	// Give remote-access providers a bounded opportunity to connect before the
	// first suspend decision. time.Time retains a monotonic component, so wall
	// clock corrections cannot shorten the grace.
	s.remoteAccessGraceUntil = time.Now().Add(remoteAccessConnectGrace)
	if v, err := s.redis.HGet("battery:0", "charge"); err == nil && v != "" {
		s.battery0Charge = parseChargeOrUnknown(v)
	}
	if v, err := s.redis.HGet("battery:1", "charge"); err == nil && v != "" {
		s.battery1Charge = parseChargeOrUnknown(v)
	}
	if v, err := s.redis.HGet("cb-battery", "present"); err == nil && v != "" {
		s.cbBatteryPresent = parseBool(v)
	}
	if v, err := s.redis.HGet("cb-battery", "charge"); err == nil && v != "" {
		s.cbBatteryCharge = parseChargeOrUnknown(v)
	}
	if v, err := s.redis.HGet("aux-battery", "voltage"); err == nil && v != "" {
		s.auxVoltageMv = parseNonNegativeInt(v)
	}

	// The setting is production-default enabled. Hydrate it before the FSM or
	// telemetry watchers can evaluate the automatic trigger; a missing value
	// deliberately leaves the constructor default in place.
	if value, err := s.redis.HGet("settings", "pm.last-ditch-hibernate-enabled"); err == nil && value != "" {
		s.setLastDitchHibernateEnabled(value)
	}

	// Read default power state from settings; CLI arg is the fallback
	if defaultState, err := s.redis.HGet("settings", "pm.default-state"); err == nil && defaultState != "" {
		if isValidDefaultState(defaultState) {
			s.logger.Printf("Default power state from settings: %s (CLI fallback: %s)", defaultState, s.config.DefaultState)
			s.config.DefaultState = defaultState
			s.fsmData.TargetPowerState = defaultState
		} else {
			s.logger.Printf("Ignoring invalid pm.default-state setting %q, using CLI default: %s", defaultState, s.config.DefaultState)
		}
	}

	// Create hibernation timer with the run context
	s.hibernationTimer = hibernation.NewTimer(
		ctx,
		s.logger,
		s.config.HibernationTimer,
		func() {
			if s.machine != nil {
				s.machine.Send(librefsm.Event{
					ID:      fsm.EvHibernationTimerExpired,
					Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetHibernateTimer},
				})
			}
		},
	)

	// Cron-based scheduled hibernation (e.g. "every evening at 22:00 for 8h").
	// Fires by sending EvPowerHibernateFor; behaviour matches the ad-hoc
	// hibernate-for command from there onwards.
	s.scheduler = hibernation.NewScheduler(
		s.logger,
		s.wakeTimerMaxSeconds,
		func(wakeSeconds uint32) {
			if s.machine == nil || wakeSeconds == 0 {
				return
			}
			if !s.scheduledLocationAllowed(time.Now()) {
				s.logger.Printf("Skipping scheduled hibernation: no matching parking location")
				return
			}
			// Record that this shutdown is a scheduled hibernation. The next
			// boot uses it to hold off scheduled fires for a while (see
			// SuppressScheduledFiresFor); a persisted wall time would be
			// useless because the clock is untrusted across the poweroff.
			if err := writeScheduledHibernateMarker(s.scheduledMarkerPath); err != nil {
				s.logger.Printf("Failed to record scheduled-hibernate marker: %v", err)
			}
			s.machine.Send(librefsm.Event{
				ID: fsm.EvPowerHibernateFor,
				Payload: fsm.PowerCommandPayload{
					TargetState: fsm.TargetHibernateFor,
					WakeSeconds: wakeSeconds,
				},
			})
		},
	)
	s.scheduler.SetClockValidator(s.clockValid)
	s.scheduler.Start(ctx)

	// If the previous shutdown was a scheduled hibernation, hold off scheduled
	// fires for the first bit of uptime. This is monotonic, so it works even
	// though the wall clock is wrong until the time-sync gate opens.
	if present, err := readAndClearScheduledHibernateMarker(s.scheduledMarkerPath); err != nil {
		s.logger.Printf("Failed to clear scheduled-hibernate marker: %v", err)
	} else if present {
		s.scheduler.SuppressScheduledFiresFor(hibernation.FireCooldown)
	}

	// Enable wakeup on configured serial ports
	s.enableWakeupSources()

	// Build FSM
	def := fsm.NewDefinition(s, s.config.PreSuspendDelay, s.config.SuspendImminentDelay)
	machine, err := def.Build(
		librefsm.WithData(s.fsmData),
		librefsm.WithLogger(slog.Default()),
		librefsm.WithEventQueueSize(100),
	)
	if err != nil {
		return fmt.Errorf("failed to build FSM: %v", err)
	}
	s.machine = machine

	// Set up state change callback for Redis publishing
	s.machine.OnStateChange(func(from, to librefsm.StateID) {
		s.logger.Printf("FSM state transition: %s -> %s", from, to)
		s.publishFSMState(to)
	})

	// Start FSM
	if err := s.machine.Start(ctx); err != nil {
		return fmt.Errorf("failed to start FSM: %v", err)
	}

	// Publish initial power state
	s.publishFSMState(s.machine.CurrentState())

	// Initialize hibernation timer based on initial vehicle state (read above, before any races)
	if s.fsmData.VehicleState != "ready-to-drive" {
		s.hibernationTimer.ResetTimer(true)
		s.logger.Printf("Initialized hibernation timer - vehicle in idle state: %s", s.fsmData.VehicleState)
	}

	// Trigger low-power sequence evaluation if default state is not "run".
	// Uses cfg.DefaultState to avoid reading fsmData from a potentially racing goroutine.
	if s.config.DefaultState != fsm.TargetRun {
		s.machine.Send(librefsm.Event{
			ID:      fsm.EvVehicleStateChanged,
			Payload: fsm.VehicleStatePayload{State: s.fsmData.VehicleState},
		})
	}

	// Set up Redis hash watchers with initial sync.
	// FSM is running; callbacks send events which are processed by FSM actions.
	if err := s.redis.NewHashWatcher("vehicle").
		OnField("state", s.onVehicleStateChanged).
		OnField("main-power", s.onMainPowerChanged).
		StartWithSync(); err != nil {
		return fmt.Errorf("failed to start vehicle state watcher: %v", err)
	}

	if err := s.redis.NewHashWatcher("battery:0").
		OnField("state", func(state string) error { return s.onBatteryStateChanged("0", state) }).
		OnField("present", func(v string) error { return s.onBatteryPresentChanged("0", v) }).
		OnField("charge", func(v string) error { return s.onBatteryChargeChanged("0", v) }).
		StartWithSync(); err != nil {
		return fmt.Errorf("failed to start battery:0 state watcher: %v", err)
	}

	if err := s.redis.NewHashWatcher("battery:1").
		OnField("state", func(state string) error { return s.onBatteryStateChanged("1", state) }).
		OnField("present", func(v string) error { return s.onBatteryPresentChanged("1", v) }).
		OnField("charge", func(v string) error { return s.onBatteryChargeChanged("1", v) }).
		StartWithSync(); err != nil {
		return fmt.Errorf("failed to start battery:1 state watcher: %v", err)
	}

	if err := s.redis.NewHashWatcher("cb-battery").
		OnField("present", s.onCBBatteryPresentChanged).
		OnField("charge", s.onCBBatteryChargeChanged).
		StartWithSync(); err != nil {
		return fmt.Errorf("failed to start cb-battery watcher: %v", err)
	}

	if err := s.redis.NewHashWatcher("aux-battery").
		OnField("voltage", s.onAuxVoltageChanged).
		StartWithSync(); err != nil {
		return fmt.Errorf("failed to start aux-battery watcher: %v", err)
	}

	redis_ipc.HandleRequests(s.redis, "scooter:power", s.onPowerCommand)
	redis_ipc.HandleRequests(s.redis, "scooter:governor", s.onGovernorCommand)

	// Start Redis inhibitor listener (syncs power:inhibits hash into inhibitor manager)
	go s.inhibitorManager.StartRedisListener(ctx, s.redis, s.logger)

	// Watch settings in Redis
	if err := s.redis.NewHashWatcher("settings").
		OnField("pm.hibernation-timer", s.onHibernationTimerSetting).
		OnField("pm.default-state", s.onDefaultStateSetting).
		OnField("pm.suspend-when-online", s.onSuspendWhenOnlineSetting).
		OnField("pm.last-ditch-hibernate-enabled", s.onLastDitchHibernateEnabledSetting).
		OnField("pm.wake-timer-max-seconds", s.onWakeTimerMaxSecondsSetting).
		OnField("pm.wake-timer-ack-timeout", s.onWakeTimerAckTimeoutSetting).
		OnField("pm.scheduled-hibernate-enabled", s.onScheduledHibernateEnabledSetting).
		OnField("pm.scheduled-hibernate-cron", s.onScheduledHibernateCronSetting).
		OnField("pm.scheduled-hibernate-duration", s.onScheduledHibernateDurationSetting).
		StartWithSync(); err != nil {
		return fmt.Errorf("failed to start settings watcher: %v", err)
	}

	// Keep calendar decisions tied to current coordinator quality.
	go s.pollForTimeSync(ctx)

	// Re-check the last-ditch condition once the boot grace expires, so a
	// trigger suppressed during the grace still fires even if no further
	// battery/CBB/aux updates arrive.
	bootGrace := time.Until(s.lastDitchGraceUntil) + time.Second
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(bootGrace):
			s.sendLastDitchCheck()
		}
	}()

	// Watch power-manager hash for the nRF52 wake-timer ACK so EnterIssuingLowPower
	// can confirm the wake source is armed before issuing systemctl poweroff.
	if err := s.redis.NewHashWatcher("power-manager").
		OnField("wake-timer-ack-seconds", s.onWakeTimerAckSeconds).
		OnField("power-state-sent", s.onPowerStateSent).
		Start(); err != nil {
		return fmt.Errorf("failed to start power-manager watcher: %v", err)
	}

	// Dependents may acquire inhibitors once the socket, FSM and watchers are ready.
	if err := systemd.NotifyReady(); err != nil {
		return err
	}

	// Wait for context cancellation
	<-ctx.Done()

	// Cleanup
	if err := s.machine.Stop(); err != nil {
		s.logger.Printf("Failed to stop state machine: %v", err)
	}
	s.stopHibernatePreparationTimer()
	s.hibernationTimer.Close()
	if s.scheduler != nil {
		s.scheduler.Close()
	}

	if err := s.inhibitorManager.Close(); err != nil {
		s.logger.Printf("Failed to close inhibitor manager: %v", err)
	}

	if err := s.systemdClient.Close(); err != nil {
		s.logger.Printf("Failed to close systemd client: %v", err)
	}

	if err := s.redis.Close(); err != nil {
		s.logger.Printf("Failed to close Redis client: %v", err)
	}

	return nil
}

// Redis handlers - send FSM events only, no fsmData writes

func (s *Service) onVehicleStateChanged(vehicleState string) error {
	s.parking.observe(vehicleState, time.Now())
	s.lastDitchMu.Lock()
	s.lastDitchVehicleStandby = (vehicleState == "stand-by")
	s.updateSupplyLocked()
	s.lastDitchMu.Unlock()
	if s.machine != nil {
		s.machine.Send(librefsm.Event{
			ID:      fsm.EvVehicleStateChanged,
			Payload: fsm.VehicleStatePayload{State: vehicleState},
		})
	}
	if s.scheduler != nil {
		s.scheduler.OnVehicleStateChanged(vehicleState)
	}
	// Vehicle state is a guard input for last-ditch hibernate
	// (CanEnterLowPowerState requires stand-by); re-check after the vehicle
	// event so the trigger fires when the vehicle settles into stand-by
	// while CBB is already low. The check event queues behind the vehicle
	// event, so the guard sees the updated fsmData.VehicleState.
	s.sendLastDitchCheck()
	return nil
}

func (s *Service) onMainPowerChanged(v string) error {
	s.lastDitchMu.Lock()
	s.mainPowerOn = v == "on"
	s.updateSupplyLocked()
	s.lastDitchMu.Unlock()
	s.sendLastDitchCheck()
	return nil
}

func (s *Service) onBatteryStateChanged(slot, newState string) error {
	s.lastDitchMu.Lock()
	switch slot {
	case "0":
		s.battery0Active = newState == "active"
	case "1":
		s.battery1Active = newState == "active"
	}
	s.updateSupplyLocked()
	s.lastDitchMu.Unlock()
	if s.machine != nil {
		payload := fsm.BatteryStatePayload{Slot: slot, State: newState}
		if newState == "active" {
			s.machine.Send(librefsm.Event{ID: fsm.EvBatteryBecameActive, Payload: payload})
		} else {
			s.machine.Send(librefsm.Event{ID: fsm.EvBatteryBecameInactive, Payload: payload})
		}
		s.machine.Send(librefsm.Event{ID: fsm.EvPowerEligibilityChanged})
	}
	return nil
}

func (s *Service) onBatteryPresentChanged(slot, v string) error {
	present := parseBool(v)
	s.lastDitchMu.Lock()
	switch slot {
	case "0":
		s.battery0Present = present
	case "1":
		s.battery1Present = present
	}
	s.updateSupplyLocked()
	s.lastDitchMu.Unlock()
	s.sendLastDitchCheck()
	return nil
}

func (s *Service) onBatteryChargeChanged(slot, v string) error {
	charge := parseChargeOrUnknown(v)
	s.lastDitchMu.Lock()
	switch slot {
	case "0":
		s.battery0Charge = charge
	case "1":
		s.battery1Charge = charge
	}
	s.updateSupplyLocked()
	s.lastDitchMu.Unlock()
	s.sendLastDitchCheck()
	return nil
}

func (s *Service) onCBBatteryPresentChanged(v string) error {
	s.lastDitchMu.Lock()
	s.cbBatteryPresent = parseBool(v)
	s.lastDitchMu.Unlock()
	s.sendLastDitchCheck()
	return nil
}

func (s *Service) onCBBatteryChargeChanged(v string) error {
	charge := parseChargeOrUnknown(v)
	s.lastDitchMu.Lock()
	s.cbBatteryCharge = charge
	s.lastDitchMu.Unlock()
	s.sendLastDitchCheck()
	return nil
}

func (s *Service) onAuxVoltageChanged(v string) error {
	mv := parseNonNegativeInt(v)
	s.lastDitchMu.Lock()
	s.setAuxVoltageLocked(mv)
	s.lastDitchMu.Unlock()
	s.sendLastDitchCheck()
	return nil
}

// setAuxVoltageLocked records the aux voltage and updates the Schmitt latch:
// latch below the enter threshold, release above the exit threshold. Kept out
// of the guard so the guard stays read-only no matter how often the FSM
// evaluates it. Callers must hold lastDitchMu.
func (s *Service) setAuxVoltageLocked(mv int) {
	s.auxVoltageMv = mv
	if mv >= 0 {
		if s.auxLowLatched {
			if mv >= lastDitchHibernateAuxExitMv {
				s.auxLowLatched = false
			}
		} else if mv < lastDitchHibernateAuxEnterMv {
			s.auxLowLatched = true
		}
	}
}

// updateSupplyLocked tracks how long a usable pack has left the scooter without
// main power. An unknown BMS state is not evidence of supply. A newly usable
// pack restarts the clock so it can come online. Callers must hold lastDitchMu.
func (s *Service) updateSupplyLocked() {
	usable0 := s.battery0Present && s.battery0Charge != 0
	usable1 := s.battery1Present && s.battery1Charge != 0
	inserted := (usable0 && !s.battery0Usable) || (usable1 && !s.battery1Usable)
	s.battery0Usable, s.battery1Usable = usable0, usable1

	supplied := s.battery0Active || s.battery1Active || s.mainPowerOn
	if !s.lastDitchVehicleStandby || supplied || (!usable0 && !usable1) {
		s.unsuppliedSince = time.Time{}
		return
	}
	if s.unsuppliedSince.IsZero() || inserted {
		s.unsuppliedSince = time.Now()
		time.AfterFunc(lastDitchSupplyGrace+time.Second, func() {
			if s.ctx.Err() == nil {
				s.sendLastDitchCheck()
			}
		})
	}
}

// lastDitchTriggeredLocked reports whether the last-ditch hibernate condition
// currently holds:
//
//	(both main slots missing — present=false OR charge==0 — or a usable pack
//	 that has not powered the scooter for lastDitchSupplyGrace in stand-by)
//	AND
//	(CBB present and charge < lastDitchHibernateCBBThreshold OR aux below the
//	 Schmitt threshold).
//
// Within lastDitchHibernateBootGrace of startup it reports false (see the
// constant's comment for the wake-race rationale); the grace suppression is
// logged once per boot. Callers must hold lastDitchMu.
func (s *Service) lastDitchTriggeredLocked() bool {
	if !s.lastDitchEnabled {
		return false
	}

	cbb := s.cbBatteryCharge
	slot0Missing := !s.battery0Present || s.battery0Charge == 0
	slot1Missing := !s.battery1Present || s.battery1Charge == 0
	bothMissing := slot0Missing && slot1Missing
	unsupplied := !s.unsuppliedSince.IsZero() && time.Since(s.unsuppliedSince) >= lastDitchSupplyGrace
	cbbLow := s.cbBatteryPresent && cbb >= 0 && cbb < lastDitchHibernateCBBThreshold

	if !((bothMissing || unsupplied) && (cbbLow || s.auxLowLatched)) {
		return false
	}
	if remaining := time.Until(s.lastDitchGraceUntil); remaining > 0 {
		if !s.lastDitchGraceLog {
			s.lastDitchGraceLog = true
			s.logger.Printf("Last-ditch hibernate condition met within boot grace; deferring up to %v", remaining.Round(time.Second))
		}
		return false
	}
	return true
}

// sendLastDitchCheck rechecks pending power transitions on every input update
// and enqueues EvLastDitchCheck when the emergency condition holds in stand-by.
// The FSM guards re-evaluate at transition time; this pre-check keeps no-op events
// out of the queue (and CanEnterLowPowerState's rejection log quiet while
// e.g. a battery swap is in progress with the seatbox open). The payload
// carries the plain hibernate target so the priority guard and
// OnPowerCommand see a regular power command.
func (s *Service) sendLastDitchCheck() {
	if s.machine == nil {
		return
	}
	s.machine.Send(librefsm.Event{ID: fsm.EvPowerEligibilityChanged})
	s.lastDitchMu.Lock()
	triggered := s.lastDitchTriggeredLocked() && s.lastDitchVehicleStandby
	s.lastDitchMu.Unlock()
	if !triggered {
		return
	}
	s.machine.Send(librefsm.Event{
		ID:      fsm.EvLastDitchCheck,
		Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetHibernate},
	})
}

// IsLastDitchTriggered is the FSM guard for EvLastDitchCheck transitions and
// the last-ditch wake routing.
//
// Re-reads the inputs from Redis first. The in-memory copies are maintained by
// hash watchers, which are driven by an explicit publish from the service that
// owns each hash: a plain HSET notifies nobody, and a publisher that has died
// or restarted stops refreshing them entirely. Deciding to cut power on values
// no publisher has confirmed for an unknown length of time is not a decision
// worth making from cache.
func (s *Service) IsLastDitchTriggered(c *librefsm.Context) bool {
	s.refreshLastDitchInputs()

	s.lastDitchMu.Lock()
	defer s.lastDitchMu.Unlock()
	return s.lastDitchTriggeredLocked()
}

func (s *Service) IsLastDitchApplicableTarget(_ *librefsm.Context) bool {
	switch s.fsmData.TargetPowerState {
	case fsm.TargetRun, fsm.TargetSuspend:
		return true
	default:
		return false
	}
}

func (s *Service) IsAutomaticLastDitch(c *librefsm.Context) bool {
	return s.fsmData.AutomaticLastDitch
}

func (s *Service) automaticLastDitchDisabled() bool {
	if !s.fsmData.AutomaticLastDitch {
		return false
	}
	s.lastDitchMu.Lock()
	enabled := s.lastDitchEnabled
	s.lastDitchMu.Unlock()
	return !enabled
}

// refreshLastDitchInputs re-reads the battery and reserve values the last-ditch
// decision rests on, and applies them to the in-memory state.
//
// Reads happen before the lock is taken: the point is to avoid holding
// lastDitchMu across Redis round trips on a path the FSM calls synchronously.
// A field that is missing or unreadable keeps its current value rather than
// being treated as absent, so a Redis hiccup cannot manufacture the very
// condition that cuts power.
func (s *Service) refreshLastDitchInputs() {
	type reading struct {
		value string
		ok    bool
	}
	read := func(hash, field string) reading {
		v, err := s.redis.HGet(hash, field)
		return reading{value: v, ok: err == nil && v != ""}
	}

	b0Present := read("battery:0", "present")
	b1Present := read("battery:1", "present")
	b0Charge := read("battery:0", "charge")
	b1Charge := read("battery:1", "charge")
	b0State := read("battery:0", "state")
	b1State := read("battery:1", "state")
	mainPower := read("vehicle", "main-power")
	cbbPresent := read("cb-battery", "present")
	cbb := read("cb-battery", "charge")
	aux := read("aux-battery", "voltage")

	s.lastDitchMu.Lock()
	defer s.lastDitchMu.Unlock()

	if b0Present.ok {
		s.battery0Present = parseBool(b0Present.value)
	}
	if b1Present.ok {
		s.battery1Present = parseBool(b1Present.value)
	}
	if b0Charge.ok {
		s.battery0Charge = parseChargeOrUnknown(b0Charge.value)
	}
	if b1Charge.ok {
		s.battery1Charge = parseChargeOrUnknown(b1Charge.value)
	}
	if b0State.ok {
		s.battery0Active = b0State.value == "active"
	}
	if b1State.ok {
		s.battery1Active = b1State.value == "active"
	}
	if mainPower.ok {
		s.mainPowerOn = mainPower.value == "on"
	}
	s.updateSupplyLocked()
	if cbbPresent.ok {
		s.cbBatteryPresent = parseBool(cbbPresent.value)
	}
	if cbb.ok {
		s.cbBatteryCharge = parseChargeOrUnknown(cbb.value)
	}
	if aux.ok {
		s.setAuxVoltageLocked(parseNonNegativeInt(aux.value))
	}
}

// awaitFreshTelemetryForLastDitch waits, up to lastDitchTelemetryWait, for a
// post-resume CB-battery or aux-voltage sample to land in Redis, then applies
// the freshest readings to the last-ditch state. Called on a wake that is about
// to re-suspend with no usable main battery, so IsLastDitchTriggered decides on
// post-resume values rather than the ones latched before suspend (the realtime
// stream is off while suspended, so the in-memory values are stale).
//
// Freshness is detected as a change from the pre-suspend reading: a drain during
// suspend moves the value, which is exactly the case where deciding on stale
// data would be wrong. If nothing changed within the window, the prior reading
// was still representative and proceeding is safe. Re-reads Redis directly so it
// does not depend on the field watcher firing for an unchanged value.
func (s *Service) awaitFreshTelemetryForLastDitch() {
	s.lastDitchMu.Lock()
	preCBB := s.cbBatteryCharge
	preAux := s.auxVoltageMv
	s.lastDitchMu.Unlock()

	deadline := time.Now().Add(lastDitchTelemetryWait)
	for {
		cbb := preCBB
		if v, err := s.redis.HGet("cb-battery", "charge"); err == nil && v != "" {
			cbb = parseChargeOrUnknown(v)
		}
		aux := preAux
		if v, err := s.redis.HGet("aux-battery", "voltage"); err == nil && v != "" {
			aux = parseNonNegativeInt(v)
		}

		changed := cbb != preCBB || aux != preAux
		if changed || !time.Now().Before(deadline) {
			s.lastDitchMu.Lock()
			s.cbBatteryCharge = cbb
			s.setAuxVoltageLocked(aux)
			s.lastDitchMu.Unlock()
			if changed {
				s.logger.Printf("Fresh telemetry before last-ditch check: CBB %d%%->%d%%, aux %dmV->%dmV", preCBB, cbb, preAux, aux)
			} else {
				s.logger.Printf("No telemetry change within %v before last-ditch check; using CBB %d%%, aux %dmV", lastDitchTelemetryWait, cbb, aux)
			}
			return
		}

		select {
		case <-time.After(lastDitchTelemetryPoll):
		case <-s.ctx.Done():
			return
		}
	}
}

// logLastDitchTrigger reports which reserve ran low when the trigger fires.
func (s *Service) logLastDitchTrigger() {
	s.lastDitchMu.Lock()
	cbb := s.cbBatteryCharge
	cbbLow := s.cbBatteryPresent && cbb >= 0 && cbb < lastDitchHibernateCBBThreshold
	auxLow := s.auxLowLatched
	auxMv := s.auxVoltageMv
	s.lastDitchMu.Unlock()

	var reserve string
	switch {
	case cbbLow && auxLow:
		reserve = fmt.Sprintf("CBB=%d%%, aux=%d mV", cbb, auxMv)
	case cbbLow:
		reserve = fmt.Sprintf("CBB=%d%%", cbb)
	default:
		reserve = fmt.Sprintf("aux=%d mV", auxMv)
	}
	s.logger.Printf("Last-ditch hibernate: no main battery supply, %s — hibernating", reserve)
}

// OnLastDitchTriggered logs the trigger and records both the automatic
// provenance and the target it replaced. Keeping provenance separate from the
// plain hibernate target lets a runtime setting change cancel this transition
// without touching a concurrent explicit command.
func (s *Service) OnLastDitchTriggered(c *librefsm.Context) error {
	s.logLastDitchTrigger()
	s.beginAutomaticLastDitch()
	return nil
}

// OnLastDitchWakeup handles a wake from suspend that routes straight to
// hibernate because the trigger condition holds (e.g. the CBB drained during
// suspend). Performs the regular wakeup bookkeeping, then sets the target.
func (s *Service) OnLastDitchWakeup(c *librefsm.Context) error {
	if err := s.OnWakeup(c); err != nil {
		return err
	}
	s.logLastDitchTrigger()
	s.beginAutomaticLastDitch()
	return nil
}

func (s *Service) beginAutomaticLastDitch() {
	if !s.fsmData.AutomaticLastDitch {
		s.fsmData.LastDitchFallbackTarget = s.fsmData.TargetPowerState
	}
	s.fsmData.AutomaticLastDitch = true
	s.fsmData.TargetPowerState = fsm.TargetHibernate
	s.fsmData.HibernateForWakeSeconds = 0
	s.wakeTimerArmed = false
}

// parseBool accepts the "true"/"false" form battery-service publishes.
func parseBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "true", "1", "yes":
		return true
	}
	return false
}

// parseChargeOrUnknown returns -1 ("unknown") for unparseable input. Values
// outside 0..100 are clamped to the valid range.
func parseChargeOrUnknown(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return -1
	}
	if n < 0 {
		return 0
	}
	if n > 100 {
		return 100
	}
	return n
}

// parseNonNegativeInt returns -1 ("unknown") for unparseable or negative input.
func parseNonNegativeInt(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func (s *Service) onPowerCommand(command string) error {
	s.logger.Printf("Received power command: %s", command)
	if id, ok := strings.CutPrefix(command, "hibernate-preparation-failed:"); ok {
		return s.onHibernatePreparationResult(id + ":vehicle rejected hibernation preparation")
	}

	// hibernate-for:<seconds> arms a wake timer on the nRF52 and then enters
	// hibernation; the iMX6 is brought back up by the nRF52 after the duration.
	if strings.HasPrefix(command, "hibernate-for:") {
		raw := strings.TrimPrefix(command, "hibernate-for:")
		secs, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || secs == 0 {
			s.logger.Printf("Invalid hibernate-for duration: %q", raw)
			return nil
		}
		if max := uint64(s.wakeTimerMaxSeconds()); secs > max {
			s.logger.Printf("hibernate-for %d exceeds max %d; clamping", secs, max)
			secs = max
		}
		if s.machine != nil {
			s.machine.Send(librefsm.Event{
				ID: fsm.EvExplicitHibernate,
				Payload: fsm.PowerCommandPayload{
					TargetState: fsm.TargetHibernateFor,
					Explicit:    true,
					WakeSeconds: uint32(secs),
				},
			})
		}
		return nil
	}

	// hibernate-cancel returns to run AND disarms any wake timer programmed on
	// the nRF52, so a previously-issued hibernate-for doesn't fire later.
	if command == "hibernate-cancel" {
		if err := s.powerManagerPub.Set("wake-timer-seconds", "0", redis_ipc.Sync()); err != nil {
			s.logger.Printf("Failed to disarm wake timer on cancel: %v", err)
		}
		if s.machine != nil {
			s.machine.Send(librefsm.Event{
				ID:      fsm.EvPowerRun,
				Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
			})
		}
		return nil
	}

	var eventID librefsm.EventID
	switch command {
	case "run":
		eventID = fsm.EvPowerRun
	case "suspend":
		eventID = fsm.EvPowerSuspend
	case "hibernate", "hibernate-manual":
		eventID = fsm.EvExplicitHibernate
		command = fsm.TargetHibernateManual
	case "hibernate-auto":
		eventID = fsm.EvPowerHibernate
		command = fsm.TargetHibernate
	case "hibernate-timer":
		eventID = fsm.EvPowerHibernateTimer
	case "reboot":
		eventID = fsm.EvPowerReboot
	default:
		s.logger.Printf("Unknown power command: %s", command)
		return nil
	}

	if s.machine != nil {
		s.machine.Send(librefsm.Event{
			ID:      eventID,
			Payload: fsm.PowerCommandPayload{TargetState: command, Explicit: eventID == fsm.EvExplicitHibernate},
		})
	}

	return nil
}

func (s *Service) onInhibitorsChanged() {
	// Publish inhibitors to Redis
	s.publishInhibitors()

	// Send FSM event
	if s.machine != nil {
		s.machine.Send(librefsm.Event{ID: fsm.EvInhibitorsChanged})
	}
}

func (s *Service) onGovernorCommand(governor string) error {
	s.logger.Printf("Received governor command: %s", governor)

	switch governor {
	case "ondemand", "powersave", "performance":
		// setGovernor logs its own failure; there is no further action to
		// take here beyond what it already reports.
		_ = s.setGovernor(governor)
	default:
		s.logger.Printf("Invalid governor command: %s", governor)
	}

	return nil
}

// vehicleStateFromContext returns the vehicle state from the event payload if available,
// otherwise falls back to fsmData. This ensures guards see the correct state during
// EvVehicleStateChanged transitions before the action has updated fsmData.
func (s *Service) vehicleStateFromContext(c *librefsm.Context) string {
	if c.Event != nil {
		if p, ok := c.Event.Payload.(fsm.VehicleStatePayload); ok {
			return p.State
		}
	}
	return s.fsmData.VehicleState
}

// targetPowerStateFromContext returns the target power state from the event payload if available,
// otherwise falls back to fsmData. This ensures guards see the correct state during
// power command transitions before the action has updated fsmData.
func (s *Service) targetPowerStateFromContext(c *librefsm.Context) string {
	if c.Event != nil {
		if p, ok := c.Event.Payload.(fsm.PowerCommandPayload); ok {
			return p.TargetState
		}
	}
	return s.fsmData.TargetPowerState
}

// liveVehicleInStandby reads vehicle.state straight from Redis instead of
// fsmData. At the suspend commit point the single FSM goroutine has been
// blocked since entering issuing-low-power (waiting for the nRF quiesce ACK,
// then for SuspendAndWaitResume), so an EvVehicleStateChanged that fired in
// that window is still queued and fsmData.VehicleState is stale. Redis is the
// only source of ground truth there. On a read error we fall back to the last
// known state so a transient Redis hiccup can't wedge a legitimate suspend.
func (s *Service) liveVehicleInStandby() bool {
	state, err := s.redis.HGet("vehicle", "state")
	if err != nil {
		s.logger.Printf("Could not read live vehicle state at suspend commit: %v; using last known %q", err, s.fsmData.VehicleState)
		return s.fsmData.VehicleState == "stand-by"
	}
	return state == "stand-by"
}

// vehicleStateAllowsLowPower is the vehicle-state rule of CanEnterLowPowerState.
func vehicleStateAllowsLowPower(target, vehicleState string) bool {
	if target == fsm.TargetReboot {
		return vehicleState == "stand-by" || vehicleState == "shutting-down"
	}
	return vehicleState == "stand-by"
}

// liveVehicleAllowsLowPower gates irreversible poweroff and reboot on the live
// vehicle state. Unlike the suspend gate it fails closed on a read error: the
// cached state is stale in exactly the window this check exists for.
func (s *Service) liveVehicleAllowsLowPower(target string) bool {
	state, err := s.redis.HGet("vehicle", "state")
	if err != nil {
		s.logger.Printf("Could not read live vehicle state before %s: %v", target, err)
		return false
	}
	if !vehicleStateAllowsLowPower(target, state) {
		s.logger.Printf("Live vehicle state %q does not permit %s", state, target)
		return false
	}
	return true
}

// liveBatteryActive reads both main-battery slots' state straight from Redis
// rather than trusting fsmData.BatteryState. fsmData is maintained purely from
// battery:0/battery:1 pub/sub notifications, which are dropped while we are
// suspended (the process is frozen and the Redis link drops). Redis pub/sub
// does not replay missed messages and there is no re-sync on reconnect, so a
// battery that went active during suspend leaves fsmData stale indefinitely —
// and the stale value would let a still-active scooter suspend. Reading the
// slots live closes that gap at every decision point. On a per-slot read error
// we fall back to that slot's last-known fsmData value so a transient Redis
// hiccup can't wedge a legitimate suspend.
func (s *Service) liveBatteryActive() bool {
	slot0 := s.fsmData.Battery0State
	if v, err := s.redis.HGet("battery:0", "state"); err == nil {
		slot0 = v
	} else {
		s.logger.Printf("Could not read live battery:0 state: %v; using last known %q", err, s.fsmData.Battery0State)
	}
	slot1 := s.fsmData.Battery1State
	if v, err := s.redis.HGet("battery:1", "state"); err == nil {
		slot1 = v
	} else {
		s.logger.Printf("Could not read live battery:1 state: %v; using last known %q", err, s.fsmData.Battery1State)
	}
	return slot0 == "active" || slot1 == "active"
}

// liveBatteryPresent reads both main-battery slots' present flag straight from
// Redis, mirroring liveBatteryActive. The cached battery0Present/battery1Present
// flags are maintained purely from battery:0/battery:1 pub/sub, which is dropped
// while we are suspended, so a pack inserted or removed during a freeze would
// leave them stale. On a per-slot read error we fall back to that slot's
// last-known cached value (which defaults to true before first sync, so an
// unknown slot errs toward staying awake rather than suspending in-service).
func (s *Service) liveBatteryPresent() bool {
	s.lastDitchMu.Lock()
	slot0 := s.battery0Present
	slot1 := s.battery1Present
	s.lastDitchMu.Unlock()
	if v, err := s.redis.HGet("battery:0", "present"); err == nil && v != "" {
		slot0 = parseBool(v)
	} else if err != nil {
		s.logger.Printf("Could not read live battery:0 present: %v; using last known %v", err, slot0)
	}
	if v, err := s.redis.HGet("battery:1", "present"); err == nil && v != "" {
		slot1 = parseBool(v)
	} else if err != nil {
		s.logger.Printf("Could not read live battery:1 present: %v; using last known %v", err, slot1)
	}
	return slot0 || slot1
}

// refreshBatteryStateFromRedis re-seeds the in-memory battery view (per-slot
// state, presence, charge and the derived aggregate) from Redis, mirroring the
// startup sync. Called on wake from suspend because the pub/sub watchers can
// miss every battery update published while we were frozen, leaving fsmData
// stale until the battery next happens to change state. Runs on the FSM
// goroutine (from handleWakeupAfterSuspend), so writes to fsmData are safe;
// the last-ditch inputs are taken under lastDitchMu.
func (s *Service) refreshBatteryStateFromRedis() {
	if v, err := s.redis.HGet("battery:0", "state"); err == nil && v != "" {
		s.fsmData.Battery0State = v
	}
	if v, err := s.redis.HGet("battery:1", "state"); err == nil && v != "" {
		s.fsmData.Battery1State = v
	}
	if s.fsmData.Battery0State == "active" || s.fsmData.Battery1State == "active" {
		s.fsmData.BatteryState = "active"
	} else if s.fsmData.BatteryState == "active" {
		// Both slots now non-active; clear the stale aggregate.
		s.fsmData.BatteryState = s.fsmData.Battery0State
	}

	s.lastDitchMu.Lock()
	if v, err := s.redis.HGet("battery:0", "present"); err == nil && v != "" {
		s.battery0Present = parseBool(v)
	}
	if v, err := s.redis.HGet("battery:1", "present"); err == nil && v != "" {
		s.battery1Present = parseBool(v)
	}
	if v, err := s.redis.HGet("battery:0", "charge"); err == nil && v != "" {
		s.battery0Charge = parseChargeOrUnknown(v)
	}
	if v, err := s.redis.HGet("battery:1", "charge"); err == nil && v != "" {
		s.battery1Charge = parseChargeOrUnknown(v)
	}
	s.lastDitchMu.Unlock()

	s.logger.Printf("Battery state re-synced after wake: slot0=%s slot1=%s (any active: %v)",
		s.fsmData.Battery0State, s.fsmData.Battery1State, s.fsmData.BatteryState == "active")
}

// Actions interface implementation

func (s *Service) EnterPreSuspend(c *librefsm.Context) error {
	s.logger.Printf("Entering pre-suspend state, waiting %v", s.config.PreSuspendDelay)
	return nil
}

func (s *Service) EnterSuspendImminent(c *librefsm.Context) error {
	s.logger.Printf("Entering suspend-imminent state")
	return nil
}

func (s *Service) EnterLowPowerImminent(c *librefsm.Context) error {
	s.logger.Printf("Entering low-power-imminent state (target: %s)", s.fsmData.TargetPowerState)
	if s.fsmData.HibernateRequestID != "" {
		s.setHibernateStatus("preparing-power", "")
	}
	// Kick the wake-timer ARM as early as possible so the ACK has time to
	// arrive before we hit EnterIssuingLowPower. Drain stale ACKs first so the
	// wait there sees only this round's response.
	if s.fsmData.TargetPowerState == fsm.TargetHibernateFor && s.fsmData.HibernateForWakeSeconds > 0 {
		s.wakeTimerArmed = false
		select {
		case <-s.wakeTimerAcks:
		default:
		}
		val := strconv.FormatUint(uint64(s.fsmData.HibernateForWakeSeconds), 10)
		if err := s.powerManagerPub.Set("wake-timer-seconds", val, redis_ipc.Sync()); err != nil {
			s.logger.Printf("Failed to publish wake-timer-seconds: %v", err)
		} else {
			s.logger.Printf("Requested nRF wake timer: %s seconds", val)
		}
	}
	return nil
}

func (s *Service) EnterWaitingInhibitors(c *librefsm.Context) error {
	if s.cancelIneligibleLowPower(c) {
		return nil
	}
	if c.FromState != fsm.StateWaitingInhibitors {
		s.logger.Printf("Entering waiting-for-inhibitors state")
	}
	if s.fsmData.HibernateRequestID != "" {
		s.setHibernateStatus("waiting-inhibitors", "")
	}

	target := s.fsmData.TargetPowerState

	// Check if we can proceed immediately
	if !s.hasBlockingInhibitors(target) {
		c.Send(librefsm.Event{ID: fsm.EvInhibitorsChanged})
	} else if s.hasOnlyModemBlockingInhibitors(target) {
		s.disableModem()
	}

	return nil
}

func (s *Service) EnterIssuingLowPower(c *librefsm.Context) error {
	s.logger.Printf("Entering issuing-low-power state")
	s.fsmData.LowPowerStateIssued = false

	if s.cancelIneligibleLowPower(c) {
		return nil
	}

	// hibernate-for must not poweroff without a confirmed wake source on the
	// nRF52. We wait for the wake-timer-armed ACK that bluetooth-service writes
	// when the nRF52 echoes our SET. On timeout, bail out to running.
	if s.fsmData.TargetPowerState == fsm.TargetHibernateFor && s.fsmData.HibernateForWakeSeconds > 0 &&
		!s.wakeTimerArmed {
		timeout := s.wakeTimerAckTimeout()
		s.logger.Printf("Waiting up to %v for nRF wake-timer ACK", timeout)
		s.setHibernateStatus("waiting-wake-timer", "")
		if !s.waitForWakeTimer(timeout) {
			s.logger.Printf("Timed out waiting for nRF wake-timer ACK; aborting hibernate-for")
			s.clearHibernateRequest("failed", "wake timer acknowledgement timed out")
			c.Send(librefsm.Event{
				ID:      fsm.EvPowerRun,
				Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
			})
			return nil
		}
		s.wakeTimerArmed = true
		s.logger.Printf("nRF wake timer armed; proceeding to poweroff")
	}

	if s.config.DryRun {
		s.logger.Printf("[DRY RUN] Would issue power state %s", s.fsmData.TargetPowerState)
		// In dry-run mode, simulate immediate wakeup for suspend
		if s.fsmData.TargetPowerState == "suspend" {
			c.Send(librefsm.Event{
				ID:      fsm.EvWakeup,
				Payload: fsm.WakeupPayload{Reason: "dry-run"},
			})
		}
		return nil
	}

	var target string
	switch s.fsmData.TargetPowerState {
	case "suspend":
		target = "suspend"
	case "hibernate", "hibernate-manual", "hibernate-timer", "hibernate-for":
		target = "poweroff"
	case "reboot":
		target = "reboot"
	default:
		return fmt.Errorf("unsupported power state: %s", s.fsmData.TargetPowerState)
	}

	// Close the race between the initial inhibitor gate and the systemd call.
	// An expired wait has already allowed for a modem that keeps its hold.
	blocked := !s.HasNoBlockingInhibitors(c)
	if c.Event != nil && c.Event.ID == fsm.EvInhibitorWaitTimeout {
		blocked = !s.CanProceedPastModemWait(c)
	}
	if blocked {
		s.logger.Printf("Blocking inhibitor appeared before issuing %s; returning to inhibitor wait", target)
		c.Send(librefsm.Event{ID: fsm.EvLateBlockingInhibitor})
		return nil
	}

	s.fsmData.LowPowerStateIssued = true

	if s.fsmData.HibernateRequestID != "" {
		s.setHibernateStatus("powering-off", "")
	}

	// Before suspending, announce the suspending state and wait until
	// bluetooth-service confirms it forwarded it to the nRF52. Receiving
	// "suspending" makes the nRF stop all USOCK TX; without that, its routine
	// traffic reaches our armed ttymxc1 wakeup and pulls the iMX6 straight back
	// out of suspend-to-RAM. A fixed delay is not enough: the Redis hop is
	// jittery, and the nRF's reply to the suspending frame itself must land
	// while we are still awake. After the confirm, a short margin lets that
	// reply drain; on timeout, bail back to running rather than suspend into
	// the wake loop.
	if target == "suspend" {
		// Ground-truth gate before we announce and commit: only stand-by may
		// suspend. The event loop has been blocked since we entered this state,
		// so a vehicle that left stand-by (parked/drive/hop-on) still has its
		// EvVehicleStateChanged queued and fsmData is stale — read Redis.
		if !s.liveVehicleInStandby() {
			s.logger.Printf("Aborting suspend before announce: vehicle no longer in stand-by")
			s.fsmData.LowPowerStateIssued = false
			s.enableModem()
			c.Send(librefsm.Event{
				ID:      fsm.EvPowerRun,
				Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
			})
			return nil
		}
		select {
		case <-s.suspendQuiesceAcks:
		default:
		}
		if err := s.powerManagerPub.Set("state", s.mapPowerStateToRedis(s.fsmData.TargetPowerState)); err != nil {
			s.logger.Printf("Failed to announce suspending state before suspend: %v", err)
		}
		s.logger.Printf("Waiting up to %v for the suspending state to reach the nRF", suspendQuiesceTimeout)
		select {
		case <-s.suspendQuiesceAcks:
			s.logger.Printf("nRF told we are suspending; settling %v before suspend", suspendQuiesceMargin)
			time.Sleep(suspendQuiesceMargin)
		case <-time.After(suspendQuiesceTimeout):
			s.logger.Printf("No confirmation that the nRF was told; aborting suspend to avoid the wake loop")
			s.fsmData.LowPowerStateIssued = false
			s.enableModem()
			c.Send(librefsm.Event{
				ID:      fsm.EvPowerRun,
				Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
			})
			return nil
		}
	}

	s.logger.Printf("Issuing %s command", target)

	if target == "suspend" {
		// Re-check ground truth one last time: the quiesce-ACK wait above
		// blocked the event loop, so a parked/drive/hop-on transition that
		// raced the commit is still unprocessed. Abort rather than suspend out
		// of a non-stand-by state.
		if !s.liveVehicleInStandby() {
			s.logger.Printf("Aborting suspend after quiesce: vehicle left stand-by")
			s.fsmData.LowPowerStateIssued = false
			s.enableModem()
			c.Send(librefsm.Event{
				ID:      fsm.EvPowerRun,
				Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
			})
			return nil
		}
		// Battery presence and remote-access policy can change during the ACK
		// wait too; recheck all suspend eligibility before committing.
		if s.cancelIneligibleLowPower(c) {
			return nil
		}
		// Wait for logind's complete sleep cycle before handling wakeup.
		if err := s.suspendWithClockCoordination(func() error {
			return s.systemdClient.SuspendAndWaitResume(s.ctx, suspendEnterTimeout)
		}); err != nil {
			s.fsmData.LowPowerStateIssued = false
			if s.ctx.Err() != nil {
				return nil
			}
			s.logger.Printf("Suspend did not complete: %v; returning to running", err)
			s.enableModem()
			c.Send(librefsm.Event{ID: fsm.EvPowerRun, Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun}})
			return nil
		}
		s.handleWakeupAfterSuspend(c)
		return nil
	}

	// Re-read the emergency condition immediately before irreversible poweroff.
	// Explicit hibernation and reboot requests are independent of battery recovery.
	if target == "poweroff" && s.cancelIneligibleLowPower(c) {
		return nil
	}

	// The wake-timer ACK wait and the checks above ran on the FSM goroutine,
	// so a rider unlocking meanwhile is still a queued, unprocessed event.
	if !s.liveVehicleAllowsLowPower(s.fsmData.TargetPowerState) {
		s.logger.Printf("Aborting %s before it is issued", target)
		s.fsmData.LowPowerStateIssued = false
		s.clearHibernateRequest("cancelled", "vehicle left stand-by")
		c.Send(librefsm.Event{
			ID:      fsm.EvPowerRun,
			Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
		})
		return nil
	}

	if err := s.systemdClient.IssueCommand(target); err != nil {
		s.fsmData.LowPowerStateIssued = false
		s.logger.Printf("Failed to issue %s command: %v; returning to running", target, err)
		s.clearHibernateRequest("failed", "power command rejected")
		c.Send(librefsm.Event{ID: fsm.EvPowerRun, Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun}})
		return nil
	}
	// For poweroff/reboot, the system will have stopped - we won't reach here

	return nil
}

func (s *Service) ExitIssuingLowPower(c *librefsm.Context) error {
	s.delayInhibitorMu.Lock()
	// Cancel any previous pending removal
	if s.cancelDelayRemoval != nil {
		s.cancelDelayRemoval()
	}
	removalCtx, cancel := context.WithCancel(s.ctx)
	s.cancelDelayRemoval = cancel
	s.delayInhibitorMu.Unlock()

	go func() {
		select {
		case <-time.After(s.config.InhibitorDuration):
			s.delayInhibitorMu.Lock()
			defer s.delayInhibitorMu.Unlock()
			if s.delayInhibitor != nil {
				s.inhibitorManager.RemoveInhibitor(s.delayInhibitor)
				s.delayInhibitor = nil
			}
			s.cancelDelayRemoval = nil
		case <-removalCtx.Done():
			return
		}
	}()
	return nil
}

func (s *Service) handleWakeupAfterSuspend(c *librefsm.Context) {
	// The modem and reachability providers reconnect after every resume. Start a
	// fresh bounded grace before any wake routing can request suspend again.
	s.settingsMu.Lock()
	s.remoteAccessGraceUntil = time.Now().Add(remoteAccessConnectGrace)
	s.settingsMu.Unlock()

	// Read wakeup reason
	wakeupReason := "unknown"
	if data, err := os.ReadFile("/sys/power/pm_wakeup_irq"); err == nil {
		wakeupReason = strings.TrimSpace(string(data))
	}

	s.fsmData.WakeupReason = wakeupReason
	s.fsmData.LowPowerStateIssued = false
	// A completed suspend leaves the modem off until the vehicle leaves stand-by.
	s.fsmData.ModemDisabled = false

	s.logger.Printf("Wakeup detected with reason: %s", wakeupReason)

	// Re-seed battery state from Redis: any battery:0/battery:1 notification
	// published while we were frozen was dropped by the pub/sub watchers and
	// will never be replayed, so fsmData is stale on wake. Without this a
	// battery that went active during suspend would still read as inactive and
	// the next stand-by would suspend an active scooter.
	s.refreshBatteryStateFromRedis()
	s.expireBootGraceAfterSuspend()

	// If this wake is headed back into suspend with no usable main battery,
	// the last-ditch hibernate guard must see post-resume aux/CBB rather than
	// the values latched before suspend. The nRF's 4h re-check wake force-sends
	// a fresh aux+CBB snapshot; wait briefly for it before routing the wake.
	// Wakes with a battery present (or not targeting suspend) can't trip the
	// last-ditch guard and skip the wait to stay responsive.
	if s.fsmData.TargetPowerState == fsm.TargetSuspend {
		s.lastDitchMu.Lock()
		bothSlotsMissing := (!s.battery0Present || s.battery0Charge == 0) &&
			(!s.battery1Present || s.battery1Charge == 0)
		s.lastDitchMu.Unlock()
		if bothSlotsMissing {
			s.awaitFreshTelemetryForLastDitch()
		}
	}

	// Cancel any pending delay inhibitor removal and re-add if needed
	s.delayInhibitorMu.Lock()
	if s.cancelDelayRemoval != nil {
		s.cancelDelayRemoval()
		s.cancelDelayRemoval = nil
	}
	if s.delayInhibitor == nil {
		s.delayInhibitor = s.inhibitorManager.AddInhibitor(
			"pm-service",
			"default delay",
			"delay",
			inhibitor.TypeDelay,
		)
	}
	s.delayInhibitorMu.Unlock()

	// Use EvWakeupRTC for an RTC wakeup to skip the pre-suspend delay.
	// wakeupReason is already TrimSpace'd above.
	eventID := fsm.EvWakeup
	if wakeupReason == rtcWakeupIRQ {
		eventID = fsm.EvWakeupRTC
		s.logger.Printf("RTC wakeup detected (IRQ %s), using fast path", rtcWakeupIRQ)
	}

	c.Send(librefsm.Event{
		ID:      eventID,
		Payload: fsm.WakeupPayload{Reason: wakeupReason},
	})
}

// expireBootGraceAfterSuspend counts time asleep towards the boot grace. The
// deadline itself runs on CLOCK_MONOTONIC, which stops in suspend, so a scooter
// that only wakes briefly every few hours would otherwise stay in it for days.
func (s *Service) expireBootGraceAfterSuspend() {
	boot, err := s.bootElapsed()
	if err != nil {
		s.logger.Printf("Cannot read boot time for last-ditch grace: %v", err)
		return
	}
	if s.lastDitchGraceBoot > 0 && boot >= s.lastDitchGraceBoot {
		s.lastDitchMu.Lock()
		s.lastDitchGraceUntil = time.Time{}
		s.lastDitchMu.Unlock()
	}
}

// Guards

func (s *Service) ShouldCancelLowPower(c *librefsm.Context) bool {
	if s.fsmData.AutomaticLastDitch {
		return s.automaticLastDitchDisabled() || !s.IsLastDitchTriggered(c)
	}
	return s.fsmData.TargetPowerState == fsm.TargetSuspend &&
		(!s.liveVehicleInStandby() || !s.CanEnterLowPowerState(c))
}

func (s *Service) cancelIneligibleLowPower(c *librefsm.Context) bool {
	if !s.ShouldCancelLowPower(c) {
		return false
	}
	s.fsmData.LowPowerStateIssued = false
	// Once entry aborts, leave the state even if eligibility changes again
	// before this queued event runs. Explicit replacement commands retain priority.
	if s.fsmData.AutomaticLastDitch {
		c.Send(librefsm.Event{ID: fsm.EvLastDitchDisabled})
	} else {
		c.Send(librefsm.Event{ID: fsm.EvSuspendCancelled})
	}
	return true
}

func (s *Service) OnLowPowerCancelled(c *librefsm.Context) error {
	s.fsmData.LowPowerStateIssued = false
	if s.fsmData.AutomaticLastDitch {
		return s.OnLastDitchDisabled(c)
	}
	s.enableModem()
	return nil
}

func (s *Service) CanEnterLowPowerState(c *librefsm.Context) bool {
	targetState := s.targetPowerStateFromContext(c)
	vehicleState := s.vehicleStateFromContext(c)

	if targetState == fsm.TargetRun {
		return false
	}

	// Only stand-by is a valid LPM entry state. Reboot is also allowed during an
	// in-progress shutdown so it can supersede an ongoing poweroff sequence.
	if !vehicleStateAllowsLowPower(targetState, vehicleState) {
		s.logger.Printf("Cannot enter %s state: vehicle state is %s", targetState, vehicleState)
		return false
	}
	if targetState == fsm.TargetReboot {
		return true
	}

	if targetState == fsm.TargetSuspend {
		// A main battery in either slot keeps us out of suspend by default:
		// with a pack present (or actively delivering power) there is power to
		// spare, so we stay reachable in stand-by and let the hibernation timer
		// handle long-term power-down rather than suspending. Read both present
		// and active live from Redis rather than the fsmData aggregate: it is
		// fed only by pub/sub, which is lost across a suspend freeze, so a
		// battery that appeared or went active while we were frozen would
		// otherwise read stale and let an in-service scooter suspend. The live
		// read also covers the per-event case — an EvBatteryBecameInactive on
		// one slot must not unblock suspend while the other is still in use.
		if s.liveBatteryPresent() || s.liveBatteryActive() {
			s.logger.Printf("Cannot enter suspend state: a main battery is present or active")
			return false
		}

		// No main battery present. Suspend to conserve (the default) even while
		// reachable. Only when pm.suspend-when-online is explicitly off and a
		// remote-access provider is connected (or still within reconnect grace)
		// do we stay awake so remote commands can reach us.
		if s.suspendBlockedWhileOnline() {
			s.logger.Printf("Suspend blocked: remote access connected or reconnecting and pm.suspend-when-online disabled")
			return false
		}
	}

	return true
}

func (s *Service) HasNoBlockingInhibitors(c *librefsm.Context) bool {
	target := s.fsmData.TargetPowerState
	return !s.hasBlockingInhibitors(target)
}

func (s *Service) HasOnlyModemInhibitors(c *librefsm.Context) bool {
	target := s.fsmData.TargetPowerState
	return s.hasOnlyModemBlockingInhibitors(target) && !s.fsmData.ModemDisabled
}

// CanProceedPastModemWait reports whether the bounded WaitingInhibitors timeout
// may proceed with the transition. We already asked the modem to power off, so
// on expiry we go ahead if nothing - or only the modem - still blocks. A genuine
// block inhibitor (e.g. an OTA install) is NOT bypassed and keeps waiting.
func (s *Service) CanProceedPastModemWait(c *librefsm.Context) bool {
	target := s.fsmData.TargetPowerState
	return !s.hasBlockingInhibitors(target) || s.hasOnlyModemBlockingInhibitors(target)
}

func (s *Service) IsVehicleInStandby(c *librefsm.Context) bool {
	return s.vehicleStateFromContext(c) == "stand-by"
}

func (s *Service) IsVehicleNotInStandby(c *librefsm.Context) bool {
	return s.vehicleStateFromContext(c) != "stand-by"
}

func (s *Service) IsTargetNotRun(c *librefsm.Context) bool {
	return s.targetPowerStateFromContext(c) != fsm.TargetRun
}

func (s *Service) IsBatteryNotActive(c *librefsm.Context) bool {
	return s.fsmData.BatteryState != "active"
}

func (s *Service) IsTargetSuspend(c *librefsm.Context) bool {
	return s.targetPowerStateFromContext(c) == fsm.TargetSuspend
}

func (s *Service) IsTargetHibernate(c *librefsm.Context) bool {
	switch s.targetPowerStateFromContext(c) {
	case fsm.TargetHibernate, fsm.TargetHibernateManual, fsm.TargetHibernateTimer, fsm.TargetHibernateFor, fsm.TargetReboot:
		return true
	}
	return false
}

// IsPowerCommandHigherPriority checks if the command in the event payload can override
// the current target power state. Guards against priority downgrades.
// Priority order: run > hibernate-manual/hibernate-for > hibernate > hibernate-timer > suspend/reboot
// hibernate-for is treated at the same tier as hibernate-manual because both
// are explicit user-initiated commands.
func (s *Service) IsPowerCommandHigherPriority(c *librefsm.Context) bool {
	newState := s.targetPowerStateFromContext(c)
	current := s.fsmData.TargetPowerState

	if newState == "run" {
		return true
	}

	switch current {
	case "hibernate-manual", "hibernate-for":
		if newState == "hibernate" || newState == "hibernate-timer" || newState == "suspend" || newState == "reboot" {
			s.logger.Printf("Power command %s ignored due to priority (current target: %s)", newState, current)
			return false
		}
	case "hibernate":
		if newState == "hibernate-timer" || newState == "suspend" || newState == "reboot" {
			s.logger.Printf("Power command %s ignored due to priority (current target: %s)", newState, current)
			return false
		}
	case "hibernate-timer":
		if newState == "suspend" || newState == "reboot" {
			s.logger.Printf("Power command %s ignored due to priority (current target: %s)", newState, current)
			return false
		}
	}

	return true
}

// Transition actions

func (s *Service) OnPreSuspendTimeout(c *librefsm.Context) error {
	s.logger.Printf("Pre-suspend timeout elapsed")
	return nil
}

func (s *Service) OnSuspendImminentTimeout(c *librefsm.Context) error {
	s.logger.Printf("Suspend imminent timeout elapsed")
	return nil
}

func (s *Service) OnInhibitorsChanged(c *librefsm.Context) error {
	return nil
}

func (s *Service) OnWakeup(c *librefsm.Context) error {
	s.fsmData.LowPowerStateIssued = false
	if payload, ok := c.Event.Payload.(fsm.WakeupPayload); ok {
		s.publishWakeupSource(payload.Reason)
	}
	// publishState logs its own failure. Returning it here would only reach
	// the FSM's async event loop, which drops action errors silently, so
	// the log line above is the only place this failure is ever visible.
	_ = s.publishState("running")
	return nil
}

func (s *Service) OnDisableModem(c *librefsm.Context) error {
	s.disableModem()
	return nil
}

// OnVehicleStateChanged updates fsmData from the event payload, manages the hibernation
// timer, and resets target power state if the vehicle left standby/parked.
func (s *Service) OnVehicleStateChanged(c *librefsm.Context) error {
	p, ok := c.Event.Payload.(fsm.VehicleStatePayload)
	if !ok {
		return nil
	}

	oldState := s.fsmData.VehicleState
	newState := p.State

	if oldState != newState {
		s.logger.Printf("Vehicle state: %s -> %s", oldState, newState)
	}

	s.fsmData.VehicleState = newState
	if newState == "stand-by" {
		s.stopHibernatePreparationTimer()
		if s.fsmData.HibernateRequestID != "" {
			s.setHibernateStatus("preparing-power", "")
		}
	} else if s.fsmData.HibernateRequestID != "" &&
		(newState == "ready-to-drive" || oldState == "stand-by" ||
			(oldState == "shutting-down" && newState != "shutting-down")) {
		s.clearHibernateRequest("cancelled", "vehicle shutdown interrupted")
		s.fsmData.TargetPowerState = fsm.TargetRun
	}

	// Manage hibernation timer: runs in all idle states (everything except ready-to-drive)
	isActive := newState == "ready-to-drive"
	wasActive := oldState == "ready-to-drive"
	if wasActive && !isActive {
		s.hibernationTimer.ResetTimer(true)
	} else if isActive && !wasActive {
		s.hibernationTimer.ResetTimer(false)
	}

	// Reset target to configured default on either signal:
	//   - leaving stand-by: cancels pending low-power intent but keeps the
	//     target seeded at default so re-entering stand-by re-triggers the
	//     natural low-power path.
	//   - entering ready-to-drive: explicit "user is using the scooter"
	//     signal that cancels any stored intent from an aborted lock-
	//     hibernate (e.g., user tapped lock-hibernate, then unlocked
	//     during the 5s shutting-down window, then drove off).
	if (oldState == "stand-by" && newState != "stand-by") || newState == "ready-to-drive" {
		s.fsmData.TargetPowerState = s.config.DefaultState
		s.clearAutomaticLastDitch()
		s.enableModem()
	}

	return nil
}

func (s *Service) OnVehicleLeftLowPowerState(c *librefsm.Context) error {
	s.logger.Printf("Vehicle left low power state, aborting")
	s.clearHibernateRequest("cancelled", "vehicle left stand-by")

	// Update vehicle state and manage timer (same as OnVehicleStateChanged)
	if p, ok := c.Event.Payload.(fsm.VehicleStatePayload); ok {
		oldState := s.fsmData.VehicleState
		s.fsmData.VehicleState = p.State

		isActive := p.State == "ready-to-drive"
		wasActive := oldState == "ready-to-drive"
		if wasActive && !isActive {
			s.hibernationTimer.ResetTimer(true)
		} else if isActive && !wasActive {
			s.hibernationTimer.ResetTimer(false)
		}
	}

	s.fsmData.TargetPowerState = s.config.DefaultState
	s.clearAutomaticLastDitch()
	s.enableModem()
	return nil
}

// OnBatteryStateChanged updates per-slot battery state and derives the aggregate.
func (s *Service) OnBatteryStateChanged(c *librefsm.Context) error {
	if p, ok := c.Event.Payload.(fsm.BatteryStatePayload); ok {
		switch p.Slot {
		case "0":
			s.fsmData.Battery0State = p.State
		case "1":
			s.fsmData.Battery1State = p.State
		}
		if s.fsmData.Battery0State == "active" || s.fsmData.Battery1State == "active" {
			s.fsmData.BatteryState = "active"
		} else {
			s.fsmData.BatteryState = p.State
		}
		if s.fsmData.TargetPowerState == fsm.TargetSuspend && s.fsmData.BatteryState == "active" {
			s.enableModem()
		}
		s.logger.Printf("Battery %s state -> %s (any active: %v)", p.Slot, p.State, s.fsmData.BatteryState == "active")
	}
	return nil
}

// OnPowerCommand updates fsmData.TargetPowerState from the event payload.
func (s *Service) OnPowerCommand(c *librefsm.Context) error {
	if p, ok := c.Event.Payload.(fsm.PowerCommandPayload); ok {
		state := ""
		if p.Explicit {
			var err error
			state, err = s.explicitHibernateState(p.TargetState)
			if err != nil {
				s.clearHibernateRequest("cancelled", "request superseded")
				s.fsmData.TargetPowerState = fsm.TargetRun
				s.setHibernateStatus("rejected", err.Error())
				return nil
			}
		}
		s.clearHibernateRequest("cancelled", "request superseded")
		if s.fsmData.TargetPowerState != p.TargetState {
			s.logger.Printf("Target power state: %s -> %s", s.fsmData.TargetPowerState, p.TargetState)
		}
		s.fsmData.TargetPowerState = p.TargetState
		s.clearAutomaticLastDitch()
		if p.TargetState == fsm.TargetRun {
			s.enableModem()
		}
		// hibernate-for carries a wake duration; every other command clears it
		// so a cancelled hibernate-for doesn't leak its timer into the next
		// power request.
		if p.TargetState == fsm.TargetHibernateFor {
			s.fsmData.HibernateForWakeSeconds = p.WakeSeconds
		} else {
			s.fsmData.HibernateForWakeSeconds = 0
		}
		// A new target invalidates any latched ACK from the previous round.
		s.wakeTimerArmed = false
		if p.Explicit {
			s.fsmData.VehicleState = state
			if err := s.prepareExplicitHibernate(state); err != nil {
				s.clearHibernateRequest("failed", err.Error())
				s.fsmData.TargetPowerState = fsm.TargetRun
				return nil
			}
			if state == "stand-by" {
				c.Send(librefsm.Event{ID: fsm.EvVehicleStateChanged, Payload: fsm.VehicleStatePayload{State: state}})
			}
		}
	}
	return nil
}

// OnLastDitchDisabled restores the target after an automatic last-ditch
// transition is cancelled by recovery or a setting change, then queues normal
// target evaluation. The FSM transition first returns to Running, so a suspend
// fallback must pass CanEnterLowPowerState's live eligibility checks again.
func (s *Service) OnLastDitchDisabled(c *librefsm.Context) error {
	fallback := s.fsmData.LastDitchFallbackTarget
	if fallback == "" {
		fallback = s.config.DefaultState
	}
	s.logger.Printf("Automatic last-ditch hibernate cancelled; restoring target %s", fallback)
	s.fsmData.TargetPowerState = fallback
	s.fsmData.HibernateForWakeSeconds = 0
	s.wakeTimerArmed = false
	s.clearAutomaticLastDitch()
	s.fsmData.LowPowerStateIssued = false
	s.enableModem()

	vehicleState := s.fsmData.VehicleState
	if liveState, err := s.redis.HGet("vehicle", "state"); err == nil && liveState != "" {
		vehicleState = liveState
	}
	c.Send(librefsm.Event{
		ID:      fsm.EvVehicleStateChanged,
		Payload: fsm.VehicleStatePayload{State: vehicleState},
	})
	return nil
}

// OnLastDitchDefaultStateChanged updates only the cancellation fallback. The
// automatic emergency transition remains in progress until explicitly disabled;
// handling this event on the FSM goroutine prevents a stale captured fallback.
func (s *Service) OnLastDitchDefaultStateChanged(c *librefsm.Context) error {
	p, ok := c.Event.Payload.(fsm.PowerCommandPayload)
	if !ok {
		return nil
	}
	if s.fsmData.LastDitchFallbackTarget != p.TargetState {
		s.logger.Printf("Automatic last-ditch fallback changed: %s -> %s", s.fsmData.LastDitchFallbackTarget, p.TargetState)
	}
	s.fsmData.LastDitchFallbackTarget = p.TargetState
	return nil
}

func (s *Service) clearAutomaticLastDitch() {
	s.fsmData.AutomaticLastDitch = false
	s.fsmData.LastDitchFallbackTarget = ""
}

// OnDefaultStateChanged applies a runtime pm.default-state change to the FSM
// target. The settings handler follows up with EvVehicleStateChanged so the
// natural low-power path re-evaluates with the new target immediately instead
// of waiting for the next stand-by entry.
func (s *Service) OnDefaultStateChanged(c *librefsm.Context) error {
	p, ok := c.Event.Payload.(fsm.PowerCommandPayload)
	if !ok {
		return nil
	}
	if s.fsmData.TargetPowerState != p.TargetState {
		s.logger.Printf("Target power state: %s -> %s (default-state change)", s.fsmData.TargetPowerState, p.TargetState)
	}
	s.fsmData.TargetPowerState = p.TargetState
	s.clearAutomaticLastDitch()
	s.fsmData.HibernateForWakeSeconds = 0
	s.wakeTimerArmed = false
	return nil
}

// Publishing methods

func (s *Service) PublishState(state string) error {
	return s.publishState(state)
}

func (s *Service) PublishWakeupSource(reason string) error {
	s.publishWakeupSource(reason)
	return nil
}

func (s *Service) publishState(state string) error {
	redisState := s.mapPowerStateToRedis(state)
	s.logger.Printf("Publishing power state: %s (Redis: %s)", state, redisState)

	if err := s.powerManagerPub.Set("state", redisState); err != nil {
		s.logger.Printf("Failed to publish power state: %v", err)
		return err
	}
	return nil
}

func (s *Service) publishFSMState(state librefsm.StateID) {
	var redisState string

	switch state {
	case fsm.StateRunning:
		redisState = "running"
	case fsm.StatePreSuspend:
		redisState = s.mapPowerStateToRedis(s.fsmData.TargetPowerState) + "-pending"
	case fsm.StateSuspendImminent, fsm.StateLowPowerImminent:
		redisState = s.mapPowerStateToRedis(s.fsmData.TargetPowerState + "-imminent")
	case fsm.StateWaitingInhibitors:
		redisState = s.mapPowerStateToRedis(s.fsmData.TargetPowerState + "-imminent")
	case fsm.StateIssuingLowPower:
		// bluetooth-service turns the final hibernate state into the nRF's
		// power-cut request, so an aborted attempt must not announce it.
		if !s.fsmData.LowPowerStateIssued {
			return
		}
		redisState = s.mapPowerStateToRedis(s.fsmData.TargetPowerState)
	case fsm.StateSuspended:
		redisState = s.mapPowerStateToRedis(s.fsmData.TargetPowerState)
	default:
		// For hibernation states, don't change power-manager state
		return
	}

	if _, err := s.powerManagerPub.SetIfChanged("state", redisState); err != nil {
		s.logger.Printf("Failed to publish FSM state: %v", err)
	}
}

func (s *Service) publishWakeupSource(reason string) {
	s.logger.Printf("Publishing wakeup source: %s", reason)

	if err := s.powerManagerPub.Set("wakeup-source", reason); err != nil {
		s.logger.Printf("Failed to publish wakeup source: %v", err)
	}
}

func (s *Service) publishInhibitors() {
	inhibitors := s.inhibitorManager.GetInhibitors()

	// Build fields map for HashPublisher.ReplaceAll
	fields := make(map[string]any)
	for _, inh := range inhibitors {
		key := fmt.Sprintf("%s %s %s", inh.Who, inh.Why, inh.What)
		fields[key] = string(inh.Type)
	}

	// ReplaceAll does: DEL + HMSET + PUBLISH atomically
	if err := s.busyServicesPub.ReplaceAll(fields); err != nil {
		s.logger.Printf("Failed to publish inhibitors: %v", err)
	}
}

func (s *Service) mapPowerStateToRedis(state string) string {
	switch state {
	case "run":
		return "running"
	case "suspend":
		return "suspending"
	case "hibernate":
		return "hibernating"
	case "hibernate-manual":
		return "hibernating-manual"
	case "hibernate-timer":
		return "hibernating-timer"
	case "hibernate-for":
		return "hibernating-for"
	case "reboot":
		return "reboot"
	case "suspend-imminent":
		return "suspending-imminent"
	case "hibernate-imminent":
		return "hibernating-imminent"
	case "hibernate-manual-imminent":
		return "hibernating-manual-imminent"
	case "hibernate-timer-imminent":
		return "hibernating-timer-imminent"
	case "hibernate-for-imminent":
		return "hibernating-for-imminent"
	case "reboot-imminent":
		return "reboot-imminent"
	default:
		return state
	}
}

// Helper methods

// hasBlockingInhibitors evaluates inhibitors for the current FSM transition,
// whose last-ditch provenance decides whether yielding holds still apply.
func (s *Service) hasBlockingInhibitors(targetPowerState string) bool {
	return s.inhibitorManager.HasBlockingInhibitors(targetPowerState, s.fsmData.AutomaticLastDitch)
}

func (s *Service) hasOnlyModemBlockingInhibitors(targetPowerState string) bool {
	hasModemInhibitor := false
	hasOtherInhibitors := false

	for _, inh := range s.inhibitorManager.GetInhibitors() {
		if !inh.Blocks(targetPowerState, s.fsmData.AutomaticLastDitch) {
			continue
		}
		if inh.Who == "librescoot-modem" {
			hasModemInhibitor = true
		} else {
			hasOtherInhibitors = true
		}
	}

	return hasModemInhibitor && !hasOtherInhibitors
}

func (s *Service) disableModem() {
	if s.fsmData.ModemDisabled {
		return
	}

	s.logger.Printf("Issuing modem to turn off")
	if err := s.pushModemCommand("disable"); err != nil {
		s.logger.Printf("Failed to disable modem: %v", err)
		return
	}

	s.fsmData.ModemDisabled = true
}

// enableModem restores the modem after an aborted low-power transition.
func (s *Service) enableModem() {
	if !s.fsmData.ModemDisabled {
		return
	}

	s.logger.Printf("Issuing modem to turn back on")
	if err := s.pushModemCommand("enable"); err != nil {
		s.logger.Printf("Failed to enable modem: %v", err)
		return
	}

	s.fsmData.ModemDisabled = false
}

func (s *Service) pushModemCommand(cmd string) error {
	if s.modemCmdFn != nil {
		return s.modemCmdFn(cmd)
	}
	_, err := s.redis.LPush("scooter:modem", cmd)
	return err
}

func (s *Service) setGovernor(governor string) error {
	s.logger.Printf("Setting CPU governor to: %s", governor)

	governorPath := "/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor"
	cmd := exec.Command("sh", "-c", fmt.Sprintf("echo %s > %s", governor, governorPath))
	if err := cmd.Run(); err != nil {
		s.logger.Printf("Failed to set CPU governor to %s: %v", governor, err)
		return fmt.Errorf("failed to set CPU governor to %s: %w", governor, err)
	}

	s.logger.Printf("Successfully set CPU governor to %s", governor)

	if err := s.systemPub.Set("cpu:governor", governor); err != nil {
		s.logger.Printf("Warning: Failed to publish governor change: %v", err)
	}

	return nil
}

func (s *Service) enableWakeupSources() {
	for _, port := range s.config.WakeupSources {
		wakeupPath := fmt.Sprintf("/sys/class/tty/%s/power/wakeup", port)
		if err := os.WriteFile(wakeupPath, []byte("enabled"), 0644); err != nil {
			s.logger.Printf("Warning: cannot enable wakeup for %s: %v", port, err)
		} else {
			s.logger.Printf("Enabled wakeup on %s", port)
		}
	}
}

func (s *Service) onHibernationTimerSetting(value string) error {
	timerValue, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		s.logger.Printf("Failed to parse hibernation timer setting: %v", err)
		return nil
	}
	s.hibernationTimer.SetTimerValue(int32(timerValue))
	s.logger.Printf("Updated hibernation timer setting: %d seconds", timerValue)
	return nil
}

func (s *Service) onDefaultStateSetting(value string) error {
	if !isValidDefaultState(value) {
		s.logger.Printf("Ignoring invalid pm.default-state setting: %q", value)
		return nil
	}
	if s.config.DefaultState == value {
		return nil
	}
	s.logger.Printf("Default power state changed: %s -> %s", s.config.DefaultState, value)
	s.config.DefaultState = value

	// Apply immediately instead of waiting for the next stand-by entry. A
	// change to run cancels a countdown already in flight; any other target
	// is stored in the FSM and the natural low-power path re-evaluated. At
	// startup the dedupe above swallows the hydration callback, so this only
	// fires for genuine runtime changes.
	if s.machine == nil {
		return nil
	}
	if value == fsm.TargetRun {
		s.machine.Send(librefsm.Event{
			ID:      fsm.EvPowerRun,
			Payload: fsm.PowerCommandPayload{TargetState: fsm.TargetRun},
		})
		return nil
	}
	s.machine.Send(librefsm.Event{
		ID:      fsm.EvDefaultStateChanged,
		Payload: fsm.PowerCommandPayload{TargetState: value},
	})
	if vehicleState, err := s.redis.HGet("vehicle", "state"); err == nil && vehicleState != "" {
		s.machine.Send(librefsm.Event{
			ID:      fsm.EvVehicleStateChanged,
			Payload: fsm.VehicleStatePayload{State: vehicleState},
		})
	}
	return nil
}

func isValidDefaultState(state string) bool {
	switch state {
	case fsm.TargetRun, fsm.TargetSuspend, fsm.TargetHibernate,
		fsm.TargetHibernateManual, fsm.TargetHibernateTimer, fsm.TargetReboot:
		return true
	}
	return false
}

// onWakeTimerMaxSecondsSetting absorbs pm.wake-timer-max-seconds. Out-of-range
// or unparseable values are ignored; the previous value (or compile-time
// default) keeps applying.
func (s *Service) onWakeTimerMaxSecondsSetting(value string) error {
	v, err := strconv.ParseUint(value, 10, 32)
	if err != nil || v < 60 {
		s.logger.Printf("Ignoring invalid pm.wake-timer-max-seconds=%q", value)
		return nil
	}
	s.settingsMu.Lock()
	s.wakeTimerMaxSecondsOver = uint32(v)
	s.settingsMu.Unlock()
	s.logger.Printf("pm.wake-timer-max-seconds set to %d", v)
	return nil
}

// onWakeTimerAckTimeoutSetting absorbs pm.wake-timer-ack-timeout.
func (s *Service) onWakeTimerAckTimeoutSetting(value string) error {
	d, err := time.ParseDuration(value)
	if err != nil || d < time.Second {
		s.logger.Printf("Ignoring invalid pm.wake-timer-ack-timeout=%q", value)
		return nil
	}
	s.settingsMu.Lock()
	s.wakeTimerAckTimeoutOver = d
	s.settingsMu.Unlock()
	s.logger.Printf("pm.wake-timer-ack-timeout set to %v", d)
	return nil
}

// wakeTimerMaxSeconds returns the active cap on a single hibernate-for request,
// honouring the runtime setting override before falling back to the compile-time
// default.
func (s *Service) wakeTimerMaxSeconds() uint32 {
	s.settingsMu.Lock()
	v := s.wakeTimerMaxSecondsOver
	s.settingsMu.Unlock()
	if v == 0 {
		return s.config.WakeTimerMaxSeconds
	}
	return v
}

// wakeTimerAckTimeout returns the active ACK timeout, honouring the runtime
// setting override before falling back to the compile-time default.
func (s *Service) wakeTimerAckTimeout() time.Duration {
	s.settingsMu.Lock()
	v := s.wakeTimerAckTimeoutOver
	s.settingsMu.Unlock()
	if v == 0 {
		return s.config.WakeTimerAckTimeout
	}
	return v
}

// onScheduledHibernateEnabledSetting flips the scheduler on or off.
func (s *Service) onScheduledHibernateEnabledSetting(value string) error {
	if s.scheduler == nil {
		return nil
	}
	s.scheduler.SetEnabled(value == "true")
	return nil
}

// onLastDitchHibernateEnabledSetting controls only telemetry-triggered
// last-ditch hibernation. Explicit power commands and other automatic policies
// have separate FSM events and are not gated here.
func (s *Service) onLastDitchHibernateEnabledSetting(value string) error {
	changed, enabled := s.setLastDitchHibernateEnabled(value)
	if !changed || s.machine == nil {
		return nil
	}
	if enabled {
		// Re-evaluate immediately so enabling while the reserve condition already
		// holds does not wait for another telemetry update.
		s.sendLastDitchCheck()
	} else {
		// FSM provenance guards make this a no-op for explicit/manual requests.
		s.machine.Send(librefsm.Event{ID: fsm.EvLastDitchDisabled})
	}
	return nil
}

func (s *Service) setLastDitchHibernateEnabled(value string) (changed, enabled bool) {
	enabled, valid := parseSettingBool(value)
	if !valid {
		enabled = true
		s.logger.Printf("Invalid pm.last-ditch-hibernate-enabled setting %q; failing safe to enabled", value)
	}

	s.lastDitchMu.Lock()
	changed = s.lastDitchEnabled != enabled
	s.lastDitchEnabled = enabled
	s.lastDitchMu.Unlock()
	if valid && changed {
		s.logger.Printf("pm.last-ditch-hibernate-enabled set to %t", enabled)
	}
	return changed, enabled
}

// parseSettingBool follows the lowercase true/false form used by the existing
// settings callbacks while distinguishing invalid input from false.
func parseSettingBool(value string) (bool, bool) {
	switch strings.TrimSpace(value) {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

// onSuspendWhenOnlineSetting absorbs pm.suspend-when-online. It only matters
// when no main battery is present (a present/active pack always blocks suspend).
// When true (the default), a locked scooter with no main battery is allowed to
// suspend even while remotely reachable. When false it stays awake while any
// remote-access provider is connected (plus bounded reconnect grace).
func (s *Service) onSuspendWhenOnlineSetting(value string) error {
	s.settingsMu.Lock()
	s.suspendWhenOnline = (value == "true")
	s.settingsMu.Unlock()
	if s.machine != nil {
		s.machine.Send(librefsm.Event{ID: fsm.EvPowerEligibilityChanged})
	}
	return nil
}

func hasConnectedRemoteAccessProvider(providers map[string]string) bool {
	for provider, status := range providers {
		// Ignore the aggregate field written by pre-1.4 providers during upgrades.
		if provider != "status" && status == "connected" {
			return true
		}
	}
	return false
}

func shouldBlockSuspendForRemoteAccess(suspendWhenOnline bool, providers map[string]string, readOK, withinGrace bool) bool {
	if suspendWhenOnline {
		return false
	}
	return withinGrace || !readOK || hasConnectedRemoteAccessProvider(providers)
}

// suspendBlockedWhileOnline reads every provider live at the suspend decision
// point. Pub/sub notifications are lost while the process is frozen, so a
// watcher-fed cache would be stale after resume. A missing hash means no
// provider and does not block after grace; a Redis read failure errs toward
// staying awake.
func (s *Service) suspendBlockedWhileOnline() bool {
	s.settingsMu.Lock()
	suspendWhenOnline := s.suspendWhenOnline
	withinGrace := time.Now().Before(s.remoteAccessGraceUntil)
	s.settingsMu.Unlock()
	if suspendWhenOnline {
		return false
	}

	providers, err := s.redis.HGetAll("remote-access")
	readOK := err == nil
	if err != nil {
		s.logger.Printf("Could not read remote-access providers: %v; keeping scooter awake", err)
	}
	return shouldBlockSuspendForRemoteAccess(suspendWhenOnline, providers, readOK, withinGrace)
}

// onScheduledHibernateCronSetting passes a new cron expression to the scheduler.
// An empty string disables the schedule; invalid expressions are rejected by
// the scheduler itself.
func (s *Service) onScheduledHibernateCronSetting(value string) error {
	if s.scheduler == nil {
		return nil
	}
	s.scheduler.SetCron(value)
	return nil
}

// onScheduledHibernateDurationSetting updates the wake-by duration applied at
// each fire. Values that fail to parse are ignored.
func (s *Service) onScheduledHibernateDurationSetting(value string) error {
	if s.scheduler == nil {
		return nil
	}
	if value == "" {
		s.scheduler.SetDuration(0)
		return nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		s.logger.Printf("Ignoring invalid pm.scheduled-hibernate-duration=%q: %v", value, err)
		return nil
	}
	if d > 0 && d < time.Second {
		// A sub-second duration truncates to a 0-second wake request, which the
		// scheduler drops silently. Reject it instead of doing nothing at fire
		// time. (0 still disables the schedule.)
		s.logger.Printf("Ignoring pm.scheduled-hibernate-duration=%q: below 1s", value)
		return nil
	}
	s.scheduler.SetDuration(d)
	return nil
}

// pollForTimeSync refreshes the guard from current validated clock quality.
func (s *Service) pollForTimeSync(ctx context.Context) {
	check := func() {
		if s.scheduler == nil {
			return
		}
		quality, err := currentClockQuality()
		if err != nil {
			return
		}
		now := time.Now()
		if !calendarClockPlausible(now, s.clockFloor, quality) {
			return
		}
		boot, err := s.bootElapsed()
		if err != nil {
			return
		}
		if s.clockGuard.observe(now, boot, quality) {
			s.scheduler.SetTimeSynced(true)
		}
	}
	check()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}

const (
	// buildTimestampPath is written by librescoot-hwclock-seed.inc so userspace
	// can tell a merely plausible clock from a synced one.
	buildTimestampPath = "/etc/build-timestamp"
	// fake-hwclock keeps a persistent copy under /data and a build-time seed
	// under /etc; both are provisional boot fallbacks.
	hwClockPersistPath = "/data/fake-hwclock.data"
	hwClockSeedPath    = "/etc/fake-hwclock.data"
	// scheduledHibernateMarkerPath records that the last shutdown was a
	// scheduled hibernation. It is a flag, not a timestamp: the clock cannot be
	// trusted across the poweroff, so the guard it feeds is uptime based.
	scheduledHibernateMarkerPath = "/data/pm-scheduled-hibernate"
)

func calendarClockPlausible(now, build time.Time, quality clockcontrol.Quality) bool {
	return clockPlausible(now, build) && ((quality.External && (quality.Source == "ntp" || quality.Source == "gps")) || (!quality.External && quality.Source == "user"))
}

// clockPlausible reports whether the wall clock is at least as new as floor.
// A zero floor disables the check.
func clockPlausible(now, floor time.Time) bool {
	if floor.IsZero() {
		return true
	}
	return !now.Before(floor)
}

// loadBuildTimestamp reads the image build time (epoch seconds). A missing or
// malformed file yields the zero time, which disables that contribution to the
// floor.
func loadBuildTimestamp(path string) time.Time {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || secs <= 0 {
		return time.Time{}
	}
	return time.Unix(secs, 0)
}

// loadHWClock returns the newest timestamp across the fake-hwclock files. The
// files hold UTC "YYYY-MM-DD HH:MM:SS" strings (see the fake-hwclock script);
// missing or malformed entries are skipped. The newest entry is provisional.
func loadHWClock(paths ...string) time.Time {
	var newest time.Time
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		ts, err := time.ParseInLocation("2006-01-02 15:04:05", strings.TrimSpace(string(data)), time.UTC)
		if err != nil {
			continue
		}
		newest = laterOf(newest, ts)
	}
	return newest
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func formatOptionalTime(t time.Time) string {
	if t.IsZero() {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

// clockGuardSlack absorbs NTP slew and the offset applied when the guard is
// anchored, so a correctly-disciplined clock is never rejected. It also sets
// the shortest suspend the guard can detect.
const clockGuardSlack = 2 * time.Minute

// clockGuard anchors a wall-clock reading that has been validated against an
// usable source together with the CLOCK_BOOTTIME reading at that moment.
//
// CLOCK_BOOTTIME advances through suspend while CLOCK_REALTIME may not, so the
// comparison detects a resume on which the clock went stale even though chrony
// still reports a valid reference. The wall-clock jump monitor cannot see this
// because it compares against CLOCK_MONOTONIC, which freezes alongside the wall
// clock.
type clockGuard struct {
	mu           sync.Mutex
	trusted      bool
	wall         time.Time
	boot         time.Duration
	invalidAfter time.Duration
}

func (g *clockGuard) mark(wall time.Time, bootElapsed time.Duration) {
	g.mu.Lock()
	g.trusted = true
	g.wall = wall.Round(0) // strip monotonic: the comparison must be wall-only
	g.boot = bootElapsed
	g.invalidAfter = 0
	g.mu.Unlock()
}

// observe rejects NTP tracking predating detected clock loss. Producer
// samples use BOOTTIME age, so a fresh GPS/user sample also works offline.
func (g *clockGuard) observe(wall time.Time, boot time.Duration, q clockcontrol.Quality) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.trusted && (boot < g.boot || wall.Round(0).Add(clockGuardSlack).Before(g.wall.Add(boot-g.boot))) {
		g.trusted = false
		g.invalidAfter = boot
	}
	if !g.trusted && g.invalidAfter != 0 {
		if q.Source == "ntp" && (boot <= g.invalidAfter || q.AgeNS >= int64(boot-g.invalidAfter)) {
			return false
		}
	}
	g.trusted, g.wall, g.boot, g.invalidAfter = true, wall.Round(0), boot, 0
	return true
}

// valid reports whether the wall clock has kept pace with CLOCK_BOOTTIME since
// the last mark. It is false until the guard has been marked.
func (g *clockGuard) valid(wall time.Time, bootElapsed time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.trusted {
		return false
	}
	expected := g.wall.Add(bootElapsed - g.boot)
	if bootElapsed < g.boot || wall.Round(0).Add(clockGuardSlack).Before(expected) {
		g.trusted = false
		g.invalidAfter = bootElapsed
		return false
	}
	return true
}

// bootElapsed returns time since boot including suspend (CLOCK_BOOTTIME), as
// reported by /proc/uptime. time.Since uses CLOCK_MONOTONIC, which excludes
// suspend, so the clock guard needs this instead.
func bootElapsed() (time.Duration, error) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, fmt.Errorf("/proc/uptime: empty")
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("/proc/uptime: %w", err)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

// bootElapsed reads CLOCK_BOOTTIME through the injectable reader.
func (s *Service) bootElapsed() (time.Duration, error) {
	if s.bootElapsedFn == nil {
		return bootElapsed()
	}
	return s.bootElapsedFn()
}

// clockValid retains calendar trust after validation while the wall
// clock keeps pace with boot time. NTP poll intervals and loss of GPS or network
// access must not expire that trust; actual time loss still requires revalidation.
func (s *Service) clockValid() bool {
	boot, err := s.bootElapsed()
	if err != nil {
		s.logger.Printf("Cannot read boot time for clock guard: %v; suppressing scheduled hibernation", err)
		return false
	}
	return s.clockGuard.valid(time.Now(), boot)
}

// chronycBinary is overridable for tests.
var chronycBinary = "chronyc"

// ntpSynced reports whether chronyd has converged on a real external source.
//
// Leap status alone is not sufficient: with the `local stratum N` directive and
// no reachable source, chronyd serves its own clock to clients and tracking
// reports "Leap status: Normal" with Reference ID 7F7F0101 (127.127.1.1). Any
// 127.0.0.0/8 reference is therefore rejected.
func ntpSynced() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, chronycBinary, "tracking").Output()
	if err != nil {
		return false
	}
	refid, leap := parseChronyTracking(string(out))
	return leap == "Normal" && !isPseudoRefID(refid)
}

// parseChronyTracking extracts the Reference ID and Leap status fields from
// `chronyc tracking` output.
func parseChronyTracking(out string) (refid, leap string) {
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "Reference ID":
			if fields := strings.Fields(strings.TrimSpace(value)); len(fields) > 0 {
				refid = fields[0]
			}
		case "Leap status":
			leap = strings.TrimSpace(value)
		}
	}
	return refid, leap
}

// isPseudoRefID reports whether a chrony reference ID denotes a local
// pseudo-reference (local or manual mode) rather than a real source. chrony
// prints IPv4 reference IDs as hex; the dotted form is accepted for older
// versions. A bare hostname is treated as real.
func isPseudoRefID(refid string) bool {
	refid = strings.TrimSpace(refid)
	if refid == "" {
		return true
	}
	var ip net.IP
	if strings.Contains(refid, ".") {
		ip = net.ParseIP(refid)
	} else if v, err := strconv.ParseUint(refid, 16, 32); err == nil {
		ip = net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	}
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsUnspecified()
}

// writeScheduledHibernateMarker records that the last shutdown was a scheduled
// hibernation. A persisted timestamp would be useless because the clock is
// untrusted across the poweroff; this is only a flag.
func writeScheduledHibernateMarker(path string) error {
	return os.WriteFile(path, []byte("1\n"), 0o644)
}

// readAndClearScheduledHibernateMarker reports whether the marker was present
// and removes it, so the uptime cooldown applies to exactly one boot.
func readAndClearScheduledHibernateMarker(path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if err := os.Remove(path); err != nil {
		return true, err
	}
	return true, nil
}

// onPowerStateSent is invoked when bluetooth-service confirms it forwarded a
// power state to the nRF52. Only "suspending" matters: it gates the actual
// suspend in EnterIssuingLowPower. Non-blocking; size-1 buffer, latest wins.
func (s *Service) onPowerStateSent(value string) error {
	if value != "suspending" {
		return nil
	}
	select {
	case s.suspendQuiesceAcks <- struct{}{}:
	default:
	}
	return nil
}

func (s *Service) onWakeTimerAckSeconds(value string) error {
	seconds, err := strconv.ParseUint(value, 10, 32)
	if err != nil {
		return fmt.Errorf("invalid wake timer acknowledgement %q: %w", value, err)
	}
	select {
	case s.wakeTimerAcks <- uint32(seconds):
	default:
		// Drop oldest, push newest so the waiter always sees the latest signal.
		select {
		case <-s.wakeTimerAcks:
		default:
		}
		select {
		case s.wakeTimerAcks <- uint32(seconds):
		default:
		}
	}
	return nil
}
