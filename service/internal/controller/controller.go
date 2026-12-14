package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"onkyoctl/service/internal/config"
	"onkyoctl/service/internal/serialri"
)

var ErrClosed = errors.New("controller is closed")

type SequenceSender interface {
	SendSequence(ctx context.Context, gapMS int, codes []string) error
}

// Event is a state transition or a completed command reported to an Observer.
type Event struct {
	Kind    string // "airplay", "bluetooth", "connection" or "command"
	Outcome string // started/stopped, connected/disconnected or succeeded/failed
	At      time.Time
}

// Observer receives the status after every change, in order, with the
// transitions since the previous call (often none, such as a timer update).
// It is called with the controller lock held, so it must not block or call
// back into the controller.
type Observer interface {
	Observe(Status, []Event)
}

type Options struct {
	Sender SequenceSender
	Logger *log.Logger

	// Observer, when set, is told the initial status and every change.
	Observer Observer

	WakeCodes []string
	WakeGapMS int

	PowerOffCodes []string
	PowerOffGapMS int
	PowerOffDelay time.Duration

	VolumeUpCode    string
	VolumeDownCode  string
	VolumeStepGapMS int
	MaxVolumeSteps  int

	WakeOnBluetoothConnect bool
	WakeOnPlaybackStart    bool

	AfterFunc func(time.Duration, func()) Timer
	Now       func() time.Time
}

type Timer interface {
	Stop() bool
}

type LastCommand struct {
	Action string    `json:"action"`
	Codes  []string  `json:"codes,omitempty"`
	Steps  int       `json:"steps,omitempty"`
	At     time.Time `json:"at"`
	OK     bool      `json:"ok"`
	Error  string    `json:"error,omitempty"`
}

type Status struct {
	AirPlayPlaying           bool         `json:"airplay_playing"`
	BluetoothConnected       bool         `json:"bluetooth_connected"`
	BluetoothPlaying         bool         `json:"bluetooth_playing"`
	PowerOffPending          bool         `json:"power_off_pending"`
	PowerOffAt               *time.Time   `json:"power_off_at,omitempty"`
	PowerOffRemainingSeconds *int         `json:"power_off_remaining_seconds,omitempty"`
	LastCommand              *LastCommand `json:"last_command,omitempty"`
}

type Controller struct {
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	sender   SequenceSender
	logger   *log.Logger
	observer Observer

	wakeCodes []string
	wakeGapMS int

	powerOffCodes []string
	powerOffGapMS int
	powerOffDelay time.Duration

	volumeUpCode    string
	volumeDownCode  string
	volumeStepGapMS int
	maxVolumeSteps  int

	wakeOnBluetoothConnect bool
	wakeOnPlaybackStart    bool

	afterFunc func(time.Duration, func()) Timer
	nowFunc   func() time.Time
	queue     chan sequenceRequest

	mu                 sync.Mutex
	airPlayPlaying     bool
	bluetoothConnected bool
	bluetoothPlaying   bool
	powerOffPending    bool
	powerOffTimer      Timer
	powerOffAt         time.Time
	powerOffGen        uint64
	lastCommand        *LastCommand
	closed             bool
	observed           Status // last status given to the observer
}

type sequenceRequest struct {
	name                 string
	gapMS                int
	codes                []string
	repeatCode           string
	repeatCount          int
	skipIfPlaybackActive bool
}

func OptionsFromConfig(cfg config.Config, sender SequenceSender, logger *log.Logger) Options {
	return Options{
		Sender: sender,
		Logger: logger,

		WakeCodes: cfg.WakeCodes,
		WakeGapMS: cfg.WakeGapMS,

		PowerOffCodes: cfg.PowerOffCodes,
		PowerOffGapMS: cfg.PowerOffGapMS,
		PowerOffDelay: cfg.PowerOffDelay(),

		VolumeUpCode:    cfg.VolumeUpCode,
		VolumeDownCode:  cfg.VolumeDownCode,
		VolumeStepGapMS: cfg.VolumeStepGapMS,
		MaxVolumeSteps:  cfg.MaxVolumeSteps,

		WakeOnBluetoothConnect: cfg.WakeOnBluetoothConnect,
		WakeOnPlaybackStart:    cfg.WakeOnPlaybackStart,
	}
}

func New(opts Options) *Controller {
	logger := opts.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	sender := opts.Sender
	if sender == nil {
		sender = noopSender{}
	}
	afterFunc := opts.AfterFunc
	if afterFunc == nil {
		afterFunc = func(d time.Duration, f func()) Timer { return time.AfterFunc(d, f) }
	}
	nowFunc := opts.Now
	if nowFunc == nil {
		nowFunc = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Controller{
		ctx:    ctx,
		cancel: cancel,

		sender:   sender,
		logger:   logger,
		observer: opts.Observer,

		wakeCodes: append([]string(nil), opts.WakeCodes...),
		wakeGapMS: opts.WakeGapMS,

		powerOffCodes: append([]string(nil), opts.PowerOffCodes...),
		powerOffGapMS: opts.PowerOffGapMS,
		powerOffDelay: opts.PowerOffDelay,

		volumeUpCode:    opts.VolumeUpCode,
		volumeDownCode:  opts.VolumeDownCode,
		volumeStepGapMS: opts.VolumeStepGapMS,
		maxVolumeSteps:  opts.MaxVolumeSteps,

		wakeOnBluetoothConnect: opts.WakeOnBluetoothConnect,
		wakeOnPlaybackStart:    opts.WakeOnPlaybackStart,

		afterFunc: afterFunc,
		nowFunc:   nowFunc,
		queue:     make(chan sequenceRequest, 32),
	}
	c.mu.Lock()
	c.notifyLocked()
	c.mu.Unlock()
	c.wg.Add(1)
	go c.worker()
	return c
}

func (c *Controller) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.cancelPowerOffTimerLocked()
	c.mu.Unlock()

	c.cancel()
	c.wg.Wait()
}

func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

func (c *Controller) statusLocked() Status {
	status := Status{
		AirPlayPlaying:     c.airPlayPlaying,
		BluetoothConnected: c.bluetoothConnected,
		BluetoothPlaying:   c.bluetoothPlaying,
		PowerOffPending:    c.powerOffPending,
	}
	if c.powerOffPending && !c.powerOffAt.IsZero() {
		at := c.powerOffAt
		status.PowerOffAt = &at
		remaining := c.powerOffAt.Sub(c.nowFunc())
		secs := 0
		if remaining > 0 {
			secs = int(remaining.Round(time.Second) / time.Second)
		}
		status.PowerOffRemainingSeconds = &secs
	}
	if c.lastCommand != nil {
		cp := *c.lastCommand
		cp.Codes = append([]string(nil), c.lastCommand.Codes...)
		status.LastCommand = &cp
	}
	return status
}

func (c *Controller) AirPlayPlaybackStart() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.airPlayPlaying = true
	c.cancelPowerOffTimerLocked()
	c.logger.Printf("controller: AirPlay playback started")
	c.notifyLocked()
	if c.wakeOnPlaybackStart {
		return c.enqueueLocked("wake", c.wakeGapMS, c.wakeCodes)
	}
	return nil
}

func (c *Controller) AirPlayInactive() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.airPlayPlaying = false
	c.logger.Printf("controller: AirPlay inactive")
	c.startPowerOffTimerIfInactiveLocked()
	c.notifyLocked()
	return nil
}

func (c *Controller) BluetoothConnected() error {
	return c.connectBluetooth(false)
}

// BluetoothFoundAtStartup applies a device that was already connected,
// and possibly playing, when the Bluetooth watcher started. It acts like
// BluetoothConnected or BluetoothPlaybackStart, including the wake, but
// reports no transition: the change happened before the daemon knew.
func (c *Controller) BluetoothFoundAtStartup(playing bool) error {
	if playing {
		return c.startBluetoothPlayback(true)
	}
	return c.connectBluetooth(true)
}

func (c *Controller) connectBluetooth(atStartup bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.bluetoothConnected = true
	c.cancelPowerOffTimerLocked()
	c.logger.Printf("controller: Bluetooth connected")
	c.startPowerOffTimerIfInactiveLocked()
	if atStartup { // already seen: no transition to report
		c.observed.BluetoothConnected, c.observed.BluetoothPlaying = c.bluetoothConnected, c.bluetoothPlaying
	}
	c.notifyLocked()
	if c.wakeOnBluetoothConnect {
		return c.enqueueLocked("wake", c.wakeGapMS, c.wakeCodes)
	}
	return nil
}

func (c *Controller) BluetoothDisconnected() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.bluetoothConnected = false
	c.bluetoothPlaying = false
	c.logger.Printf("controller: Bluetooth disconnected")
	c.startPowerOffTimerIfInactiveLocked()
	c.notifyLocked()
	return nil
}

func (c *Controller) BluetoothPlaybackStart() error {
	return c.startBluetoothPlayback(false)
}

func (c *Controller) startBluetoothPlayback(atStartup bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	wasPlaying := c.bluetoothPlaying
	c.bluetoothConnected = true
	c.bluetoothPlaying = true
	c.cancelPowerOffTimerLocked()
	c.logger.Printf("controller: Bluetooth playback started")
	if atStartup { // already seen: no transition to report
		c.observed.BluetoothConnected, c.observed.BluetoothPlaying = c.bluetoothConnected, c.bluetoothPlaying
	}
	c.notifyLocked()
	if c.wakeOnPlaybackStart && !wasPlaying {
		return c.enqueueLocked("wake", c.wakeGapMS, c.wakeCodes)
	}
	return nil
}

func (c *Controller) BluetoothInactive() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.bluetoothPlaying = false
	c.logger.Printf("controller: Bluetooth playback inactive")
	c.startPowerOffTimerIfInactiveLocked()
	c.notifyLocked()
	return nil
}

func (c *Controller) Wake() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.cancelPowerOffTimerLocked()
	c.logger.Printf("controller: manual wake requested")
	c.notifyLocked()
	return c.enqueueLocked("wake", c.wakeGapMS, c.wakeCodes)
}

func (c *Controller) Off() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	c.logger.Printf("controller: manual off requested")
	return c.enqueueLocked("off", c.powerOffGapMS, c.powerOffCodes)
}

func (c *Controller) Volume(direction string, steps int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if steps <= 0 {
		return fmt.Errorf("volume steps must be positive")
	}
	if c.maxVolumeSteps <= 0 {
		return fmt.Errorf("max volume steps is not configured")
	}
	if steps > c.maxVolumeSteps {
		return fmt.Errorf("volume steps %d exceeds max_volume_steps %d", steps, c.maxVolumeSteps)
	}

	code := ""
	switch direction {
	case "up":
		code = c.volumeUpCode
	case "down":
		code = c.volumeDownCode
	default:
		return fmt.Errorf("unknown volume direction %q", direction)
	}
	if code == "" {
		return fmt.Errorf("volume %s code is not configured", direction)
	}

	c.logger.Printf("controller: volume %s requested: steps=%d", direction, steps)
	req := sequenceRequest{
		name:        "volume " + direction,
		gapMS:       c.volumeStepGapMS,
		repeatCode:  code,
		repeatCount: steps,
	}
	return c.enqueueRequestLocked(req)
}

func (c *Controller) startPowerOffTimerIfInactiveLocked() {
	if c.airPlayPlaying || c.bluetoothPlaying {
		return
	}
	if c.powerOffTimer != nil {
		c.powerOffTimer.Stop()
		c.powerOffTimer = nil
	}
	c.powerOffGen++
	gen := c.powerOffGen
	delay := c.powerOffDelay
	c.powerOffPending = true
	c.powerOffAt = c.nowFunc().Add(delay)
	c.logger.Printf("controller: power-off timer started for %s", delay)
	c.powerOffTimer = c.afterFunc(delay, func() {
		c.powerOffTimerExpired(gen)
	})
}

func (c *Controller) cancelPowerOffTimerLocked() {
	c.powerOffGen++
	if c.powerOffTimer != nil {
		c.powerOffTimer.Stop()
		c.powerOffTimer = nil
	}
	if c.powerOffPending {
		c.logger.Printf("controller: power-off timer cancelled")
	}
	c.powerOffPending = false
	c.powerOffAt = time.Time{}
}

func (c *Controller) powerOffTimerExpired(gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || gen != c.powerOffGen {
		return
	}
	c.powerOffTimer = nil
	c.powerOffAt = time.Time{}
	c.powerOffPending = false
	c.notifyLocked()
	if c.airPlayPlaying || c.bluetoothPlaying {
		c.logger.Printf("controller: power-off timer expired but playback is active")
		return
	}
	c.logger.Printf("controller: power-off timer expired; queuing off")
	if err := c.enqueueAutoOffLocked(); err != nil {
		c.logger.Printf("controller: queue off failed: %v", err)
	}
}

func (c *Controller) enqueueAutoOffLocked() error {
	req := sequenceRequest{
		name:                 "off",
		gapMS:                c.powerOffGapMS,
		codes:                append([]string(nil), c.powerOffCodes...),
		skipIfPlaybackActive: true,
	}
	return c.enqueueRequestLocked(req)
}

func (c *Controller) enqueueLocked(name string, gapMS int, codes []string) error {
	req := sequenceRequest{name: name, gapMS: gapMS, codes: append([]string(nil), codes...)}
	return c.enqueueRequestLocked(req)
}

func (c *Controller) enqueueRequestLocked(req sequenceRequest) error {
	if len(req.codes) == 0 && req.repeatCount == 0 {
		return fmt.Errorf("%s sequence has no RI codes", req.name)
	}
	select {
	case c.queue <- req:
		c.logger.Printf("controller: queued %s sequence", req.name)
		return nil
	case <-c.ctx.Done():
		return ErrClosed
	default:
		return fmt.Errorf("sequence queue is full")
	}
}

func (c *Controller) worker() {
	defer c.wg.Done()
	for {
		select {
		case <-c.ctx.Done():
			return
		case req := <-c.queue:
			if req.skipIfPlaybackActive && c.playbackActive() {
				c.logger.Printf("controller: skipping queued %s sequence because playback is active", req.name)
				continue
			}
			if req.repeatCount > 0 {
				err := c.sendRepeated(req)
				c.recordLastCommand(req.name, []string{req.repeatCode}, req.repeatCount, err)
				continue
			}
			c.logger.Printf("controller: sending %s sequence", req.name)
			err := c.sender.SendSequence(c.ctx, req.gapMS, req.codes)
			if err != nil {
				c.logger.Printf("controller: %s sequence failed: %v", req.name, err)
			}
			c.recordLastCommand(req.name, req.codes, 0, err)
		}
	}
}

func (c *Controller) sendRepeated(req sequenceRequest) error {
	chunkSize := serialri.MaxSequenceCodes
	if req.gapMS == 0 {
		chunkSize = 1
	}
	remaining := req.repeatCount
	for remaining > 0 {
		count := chunkSize
		if remaining < count {
			count = remaining
		}
		codes := make([]string, count)
		for i := range codes {
			codes[i] = req.repeatCode
		}
		c.logger.Printf("controller: sending %s sequence chunk: steps=%d remaining=%d", req.name, count, remaining-count)
		if err := c.sender.SendSequence(c.ctx, req.gapMS, codes); err != nil {
			c.logger.Printf("controller: %s sequence failed: %v", req.name, err)
			return err
		}
		remaining -= count
	}
	return nil
}

func (c *Controller) recordLastCommand(action string, codes []string, steps int, err error) {
	cmd := &LastCommand{
		Action: action,
		Codes:  append([]string(nil), codes...),
		Steps:  steps,
		At:     c.nowFunc(),
		OK:     err == nil,
	}
	outcome := "succeeded"
	if err != nil {
		cmd.Error = err.Error()
		outcome = "failed"
	}
	c.mu.Lock()
	c.lastCommand = cmd
	c.notifyLocked(Event{Kind: "command", Outcome: outcome, At: cmd.At})
	c.mu.Unlock()
}

// notifyLocked gives the observer the status, the playback and connection
// transitions since the status it last saw, then any extra events.
func (c *Controller) notifyLocked(extra ...Event) {
	if c.observer == nil {
		return
	}
	status := c.statusLocked()
	prev := c.observed
	c.observed = status
	at := c.nowFunc()
	var events []Event
	changed := func(was, is bool, kind, on, off string) {
		if was == is {
			return
		}
		outcome := off
		if is {
			outcome = on
		}
		events = append(events, Event{Kind: kind, Outcome: outcome, At: at})
	}
	changed(prev.AirPlayPlaying, status.AirPlayPlaying, "airplay", "started", "stopped")
	changed(prev.BluetoothConnected, status.BluetoothConnected, "connection", "connected", "disconnected")
	changed(prev.BluetoothPlaying, status.BluetoothPlaying, "bluetooth", "started", "stopped")
	c.observer.Observe(status, append(events, extra...))
}

func (c *Controller) playbackActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.airPlayPlaying || c.bluetoothPlaying
}

type noopSender struct{}

func (noopSender) SendSequence(context.Context, int, []string) error { return nil }
