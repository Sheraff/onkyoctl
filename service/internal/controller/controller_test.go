package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"onkyoctl/service/internal/metrics"
)

var testWakeCodes = []string{"0x0D9", "0x020"}

const testWakeGapMS = 200

func TestBluetoothConnectSendsWakeAndStartsPowerOffTimerWithoutMarkingPlaybackActive(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.BluetoothConnected(); err != nil {
		t.Fatalf("BluetoothConnected returned error: %v", err)
	}
	seq := sender.wait(t)
	if seq.gapMS != testWakeGapMS || !reflect.DeepEqual(seq.codes, testWakeCodes) {
		t.Fatalf("sequence = %#v, want wake", seq)
	}

	status := ctl.Status()
	if !status.BluetoothConnected {
		t.Fatalf("BluetoothConnected = false, want true")
	}
	if status.BluetoothPlaying {
		t.Fatalf("BluetoothPlaying = true, want false")
	}
	if !status.PowerOffPending {
		t.Fatalf("PowerOffPending = false after Bluetooth connected without playback")
	}

	clock.last(t).Fire()
	seq = sender.wait(t)
	if seq.gapMS != 0 || !reflect.DeepEqual(seq.codes, []string{"0x0DA"}) {
		t.Fatalf("sequence = %#v, want off", seq)
	}
}

func TestRepeatedPlaybackStartsSendRepeatedWakeSequences(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}
	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("second AirPlayPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	sender.wait(t)
}

func TestPowerOffTimerOnlyStartsWhenAllPlaybackSourcesInactive(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.BluetoothPlaybackStart(); err != nil {
		t.Fatalf("BluetoothPlaybackStart returned error: %v", err)
	}
	sender.wait(t)

	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive returned error: %v", err)
	}
	if ctl.Status().PowerOffPending {
		t.Fatalf("PowerOffPending = true while Bluetooth is still playing")
	}

	if err := ctl.BluetoothInactive(); err != nil {
		t.Fatalf("BluetoothInactive returned error: %v", err)
	}
	if !ctl.Status().PowerOffPending {
		t.Fatalf("PowerOffPending = false after all playback inactive")
	}
}

func TestPowerOffTimerIsCancelledWhenPlaybackRestarts(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive returned error: %v", err)
	}
	firstTimer := clock.last(t)

	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("second AirPlayPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if ctl.Status().PowerOffPending {
		t.Fatalf("PowerOffPending = true after playback restart")
	}
	firstTimer.Fire()
	sender.assertNoSequence(t)
}

func TestPowerOffTimerIsCancelledWhenManualWakeRequested(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive returned error: %v", err)
	}
	firstTimer := clock.last(t)

	if err := ctl.Wake(); err != nil {
		t.Fatalf("Wake returned error: %v", err)
	}
	sender.wait(t)
	if ctl.Status().PowerOffPending {
		t.Fatalf("PowerOffPending = true after manual wake")
	}
	firstTimer.Fire()
	sender.assertNoSequence(t)
}

func TestPowerOffTimerIsReplacedWhenBluetoothConnectsWithoutPlayback(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive returned error: %v", err)
	}
	firstTimer := clock.last(t)

	if err := ctl.BluetoothConnected(); err != nil {
		t.Fatalf("BluetoothConnected returned error: %v", err)
	}
	sender.wait(t)
	if !ctl.Status().PowerOffPending {
		t.Fatalf("PowerOffPending = false after Bluetooth connected without playback")
	}
	firstTimer.Fire()
	sender.assertNoSequence(t)

	secondTimer := clock.last(t)
	if secondTimer == firstTimer {
		t.Fatalf("BluetoothConnected reused existing power-off timer")
	}
	secondTimer.Fire()
	seq := sender.wait(t)
	if seq.gapMS != 0 || !reflect.DeepEqual(seq.codes, []string{"0x0DA"}) {
		t.Fatalf("sequence = %#v, want off", seq)
	}
}

func TestBluetoothPlaybackStartDoesNotSendDuplicateWakeWhileAlreadyPlaying(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.BluetoothPlaybackStart(); err != nil {
		t.Fatalf("BluetoothPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.BluetoothPlaybackStart(); err != nil {
		t.Fatalf("second BluetoothPlaybackStart returned error: %v", err)
	}
	sender.assertNoSequence(t)
}

func TestPowerOffTimerQueuesOffWhenPlaybackRemainsInactive(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.BluetoothPlaybackStart(); err != nil {
		t.Fatalf("BluetoothPlaybackStart returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.BluetoothInactive(); err != nil {
		t.Fatalf("BluetoothInactive returned error: %v", err)
	}

	clock.last(t).Fire()
	seq := sender.wait(t)
	if seq.gapMS != 0 || !reflect.DeepEqual(seq.codes, []string{"0x0DA"}) {
		t.Fatalf("sequence = %#v, want off", seq)
	}
	if ctl.Status().PowerOffPending {
		t.Fatalf("PowerOffPending = true after timer fired")
	}
}

func TestQueuedAutoOffIsSkippedWhenPlaybackRestartsBeforeSend(t *testing.T) {
	sender := newBlockingFirstSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.BluetoothPlaybackStart(); err != nil {
		t.Fatalf("BluetoothPlaybackStart returned error: %v", err)
	}
	sender.waitFirstStarted(t)

	if err := ctl.BluetoothInactive(); err != nil {
		t.Fatalf("BluetoothInactive returned error: %v", err)
	}
	clock.last(t).Fire()
	if err := ctl.BluetoothPlaybackStart(); err != nil {
		t.Fatalf("second BluetoothPlaybackStart returned error: %v", err)
	}

	sender.releaseFirst()
	seq := sender.wait(t)
	if seq.gapMS != testWakeGapMS || !reflect.DeepEqual(seq.codes, testWakeCodes) {
		t.Fatalf("first sequence = %#v, want initial wake", seq)
	}
	seq = sender.wait(t)
	if seq.gapMS != testWakeGapMS || !reflect.DeepEqual(seq.codes, testWakeCodes) {
		t.Fatalf("second sequence = %#v, want restart wake", seq)
	}
	sender.assertNoSequence(t)
}

func TestVolumeSendsRepeatedCode(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.Volume("up", 3); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	seq := sender.wait(t)
	if seq.gapMS != 50 || !reflect.DeepEqual(seq.codes, []string{"0x002", "0x002", "0x002"}) {
		t.Fatalf("sequence = %#v, want three volume-up codes", seq)
	}
}

func TestVolumeChunksLargeRequests(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	if err := ctl.Volume("down", 20); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	for _, wantCount := range []int{8, 8, 4} {
		seq := sender.wait(t)
		if seq.gapMS != 50 || len(seq.codes) != wantCount {
			t.Fatalf("sequence = %#v, want %d volume-down codes", seq, wantCount)
		}
		for _, code := range seq.codes {
			if code != "0x003" {
				t.Fatalf("sequence = %#v, want only volume-down codes", seq)
			}
		}
	}
}

func TestVolumeWithZeroGapUsesSingleCodeChunks(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := New(Options{
		Sender: sender,

		VolumeUpCode:    "0x002",
		VolumeDownCode:  "0x003",
		VolumeStepGapMS: 0,
		MaxVolumeSteps:  40,

		AfterFunc: clock.AfterFunc,
	})
	defer ctl.Close()

	if err := ctl.Volume("down", 3); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	for i := 0; i < 3; i++ {
		seq := sender.wait(t)
		if seq.gapMS != 0 || !reflect.DeepEqual(seq.codes, []string{"0x003"}) {
			t.Fatalf("sequence = %#v, want single zero-gap volume-down code", seq)
		}
	}
}

func TestVolumeRejectsInvalidRequests(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	ctl := newTestController(sender, clock)
	defer ctl.Close()

	for _, tc := range []struct {
		direction string
		steps     int
	}{
		{direction: "up", steps: 0},
		{direction: "down", steps: 41},
		{direction: "sideways", steps: 1},
	} {
		if err := ctl.Volume(tc.direction, tc.steps); err == nil {
			t.Fatalf("Volume(%q, %d) succeeded, want error", tc.direction, tc.steps)
		}
	}
	sender.assertNoSequence(t)
}

func TestStatusJSONKeepsAllBooleansAndOmitsNilLastCommand(t *testing.T) {
	ctl := newTestController(newRecordingSender(), &fakeClock{})
	defer ctl.Close()

	status := ctl.Status()
	if status.LastCommand != nil {
		t.Fatalf("LastCommand = %#v, want nil", status.LastCommand)
	}
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	for _, key := range []string{"airplay_playing", "bluetooth_connected", "bluetooth_playing", "power_off_pending"} {
		val, ok := fields[key]
		if !ok {
			t.Fatalf("JSON %s missing key %q", string(data), key)
		}
		if b, ok := val.(bool); !ok || b {
			t.Fatalf("JSON %q = %#v, want false", key, val)
		}
	}
	for _, key := range []string{"last_command", "power_off_at", "power_off_remaining_seconds"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("JSON %s unexpectedly included %s", string(data), key)
		}
	}
}

func TestPowerOffCountdownLifecycle(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	var nowMu sync.Mutex
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	setNow := func(ts time.Time) {
		nowMu.Lock()
		now = ts
		nowMu.Unlock()
	}

	ctl := New(Options{
		Sender:                 sender,
		WakeCodes:              testWakeCodes,
		WakeGapMS:              testWakeGapMS,
		PowerOffCodes:          []string{"0x0DA"},
		PowerOffGapMS:          0,
		PowerOffDelay:          90 * time.Second,
		WakeOnBluetoothConnect: true,
		WakeOnPlaybackStart:    true,
		AfterFunc:              clock.AfterFunc,
		Now:                    getNow,
	})
	defer ctl.Close()

	// Initially not pending.
	st := ctl.Status()
	if st.PowerOffPending || st.PowerOffAt != nil || st.PowerOffRemainingSeconds != nil {
		t.Fatalf("initial status = %#v, want no power-off countdown", st)
	}

	// Start timer at t0 -> fires at t0+90s.
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive: %v", err)
	}
	wantAt := now.Add(90 * time.Second)
	st = ctl.Status()
	if !st.PowerOffPending || st.PowerOffAt == nil || !st.PowerOffAt.Equal(wantAt) {
		t.Fatalf("status after inactive = %#v, want PowerOffAt=%v", st, wantAt)
	}
	if st.PowerOffRemainingSeconds == nil || *st.PowerOffRemainingSeconds != 90 {
		t.Fatalf("PowerOffRemainingSeconds = %v, want 90", st.PowerOffRemainingSeconds)
	}

	// Mutating returned pointers must not mutate controller state.
	*st.PowerOffAt = time.Unix(0, 0)
	*st.PowerOffRemainingSeconds = 999
	st = ctl.Status()
	if !st.PowerOffAt.Equal(wantAt) || *st.PowerOffRemainingSeconds != 90 {
		t.Fatalf("internal countdown mutated: got %#v", st)
	}

	// Advance 5.6s -> 84.4s remaining -> rounds to 84.
	setNow(now.Add(5600 * time.Millisecond))
	st = ctl.Status()
	if st.PowerOffRemainingSeconds == nil || *st.PowerOffRemainingSeconds != 84 {
		t.Fatalf("PowerOffRemainingSeconds = %v, want 84", st.PowerOffRemainingSeconds)
	}

	// Advance past deadline -> clamped to 0 (and present in JSON).
	setNow(wantAt.Add(5 * time.Second))
	st = ctl.Status()
	if st.PowerOffRemainingSeconds == nil || *st.PowerOffRemainingSeconds != 0 {
		t.Fatalf("PowerOffRemainingSeconds past deadline = %v, want 0", st.PowerOffRemainingSeconds)
	}
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if _, ok := fields["power_off_at"]; !ok {
		t.Fatalf("JSON %s missing power_off_at", string(data))
	}
	if gotRem, ok := fields["power_off_remaining_seconds"].(float64); !ok || gotRem != 0 {
		t.Fatalf("JSON power_off_remaining_seconds = %#v, want 0", fields["power_off_remaining_seconds"])
	}

	// Restart timer via BluetoothConnected -> new deadline.
	t1 := wantAt.Add(10 * time.Second)
	setNow(t1)
	firstTimer := clock.last(t)
	if err := ctl.BluetoothConnected(); err != nil {
		t.Fatalf("BluetoothConnected: %v", err)
	}
	sender.wait(t)
	wantAt2 := t1.Add(90 * time.Second)
	st = ctl.Status()
	if !st.PowerOffPending || st.PowerOffAt == nil || !st.PowerOffAt.Equal(wantAt2) || st.PowerOffRemainingSeconds == nil || *st.PowerOffRemainingSeconds != 90 {
		t.Fatalf("status after restart = %#v, want PowerOffAt=%v rem=90", st, wantAt2)
	}
	// Simulate a superseded callback that had already fired before Stop() ran.
	firstTimer.f()
	sender.assertNoSequence(t)
	st = ctl.Status()
	if !st.PowerOffPending || st.PowerOffAt == nil || !st.PowerOffAt.Equal(wantAt2) {
		t.Fatalf("superseded timer callback clobbered active timer: %#v", st)
	}

	// Cancel timer via playback start -> clears PowerOffAt and remaining.
	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart: %v", err)
	}
	sender.wait(t)
	st = ctl.Status()
	if st.PowerOffPending || st.PowerOffAt != nil || st.PowerOffRemainingSeconds != nil {
		t.Fatalf("status after cancel = %#v, want cleared countdown", st)
	}

	// Start again and expire -> clears PowerOffAt and remaining.
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive: %v", err)
	}
	clock.last(t).Fire()
	sender.wait(t)
	st = ctl.Status()
	if st.PowerOffPending || st.PowerOffAt != nil || st.PowerOffRemainingSeconds != nil {
		t.Fatalf("status after expire = %#v, want cleared countdown", st)
	}

	// Start again and Close -> clears PowerOffAt and remaining.
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive: %v", err)
	}
	ctl.Close()
	st = ctl.Status()
	if st.PowerOffPending || st.PowerOffAt != nil || st.PowerOffRemainingSeconds != nil {
		t.Fatalf("status after Close = %#v, want cleared countdown", st)
	}
}

func TestPowerOffCountdownZeroDelay(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	now := time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC)
	ctl := New(Options{
		Sender:        sender,
		PowerOffCodes: []string{"0x0DA"},
		PowerOffDelay: 0,
		AfterFunc:     clock.AfterFunc,
		Now:           func() time.Time { return now },
	})
	defer ctl.Close()

	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive: %v", err)
	}
	st := ctl.Status()
	if !st.PowerOffPending {
		t.Fatalf("PowerOffPending = false, want true")
	}
	if st.PowerOffAt == nil || !st.PowerOffAt.Equal(now) {
		t.Fatalf("PowerOffAt = %v, want %v", st.PowerOffAt, now)
	}
	if st.PowerOffRemainingSeconds == nil || *st.PowerOffRemainingSeconds != 0 {
		t.Fatalf("PowerOffRemainingSeconds = %v, want 0", st.PowerOffRemainingSeconds)
	}
}

func TestLastCommandRecordsWakeOffAndCopiesCodes(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	now := time.Date(2026, 12, 2, 16, 11, 8, 0, time.UTC)
	ctl := newTestControllerWithNow(sender, clock, func() time.Time { return now })
	defer ctl.Close()

	if err := ctl.Wake(); err != nil {
		t.Fatalf("Wake returned error: %v", err)
	}
	sender.wait(t)
	got := waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil && cmd.Action == "wake"
	})
	wantWake := &LastCommand{
		Action: "wake",
		Codes:  []string{"0x0D9", "0x020"},
		At:     now,
		OK:     true,
	}
	if !reflect.DeepEqual(got, wantWake) {
		t.Fatalf("LastCommand = %#v, want %#v", got, wantWake)
	}

	// Mutating the returned Status must not affect internal state.
	got.Action = "mutated"
	got.Codes[0] = "0xFFF"
	again := ctl.Status().LastCommand
	if !reflect.DeepEqual(again, wantWake) {
		t.Fatalf("internal LastCommand mutated: got %#v, want %#v", again, wantWake)
	}

	now = now.Add(30 * time.Second)
	if err := ctl.Off(); err != nil {
		t.Fatalf("Off returned error: %v", err)
	}
	sender.wait(t)
	got = waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil && cmd.Action == "off"
	})
	wantOff := &LastCommand{
		Action: "off",
		Codes:  []string{"0x0DA"},
		At:     now,
		OK:     true,
	}
	if !reflect.DeepEqual(got, wantOff) {
		t.Fatalf("LastCommand = %#v, want %#v", got, wantOff)
	}
}

func TestLastCommandRecordsChunkedVolumeOnceOnSuccess(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	var nowMu sync.Mutex
	calls := 0
	base := time.Date(2026, 12, 2, 16, 11, 8, 0, time.UTC)
	ctl := newTestControllerWithNow(sender, clock, func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		calls++
		return base.Add(time.Duration(calls) * time.Second)
	})
	defer ctl.Close()

	if err := ctl.Volume("down", 20); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	for range []int{8, 8, 4} {
		sender.wait(t)
	}
	got := waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil && cmd.Action == "volume down"
	})
	want := &LastCommand{
		Action: "volume down",
		Codes:  []string{"0x003"},
		Steps:  20,
		At:     base.Add(time.Second),
		OK:     true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LastCommand = %#v, want %#v", got, want)
	}
	nowMu.Lock()
	gotCalls := calls
	nowMu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("Now() called %d times for chunked volume, want 1", gotCalls)
	}
}

func TestLastCommandRecordsChunkedVolumeOnceOnMidChunkFailure(t *testing.T) {
	sender := &failingNthSender{
		failOnCall: 2,
		err:        errors.New("serial timeout"),
		ch:         make(chan sentSequence, 16),
	}
	clock := &fakeClock{}
	var nowMu sync.Mutex
	calls := 0
	base := time.Date(2026, 12, 2, 16, 11, 8, 0, time.UTC)
	ctl := newTestControllerWithNow(sender, clock, func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		calls++
		return base.Add(time.Duration(calls) * time.Second)
	})
	defer ctl.Close()

	if err := ctl.Volume("down", 20); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	// Chunk 1 succeeds, chunk 2 fails, chunk 3 is never attempted.
	sender.wait(t)
	sender.wait(t)
	got := waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil && cmd.Action == "volume down"
	})
	want := &LastCommand{
		Action: "volume down",
		Codes:  []string{"0x003"},
		Steps:  20,
		At:     base.Add(time.Second),
		OK:     false,
		Error:  "serial timeout",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LastCommand = %#v, want %#v", got, want)
	}
	sender.assertNoSequence(t)
	nowMu.Lock()
	gotCalls := calls
	nowMu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("Now() called %d times on failed chunked volume, want 1", gotCalls)
	}
}

func TestSkippedAutoOffDoesNotOverwriteLastCommand(t *testing.T) {
	sender := newBlockingFirstSender()
	clock := &fakeClock{}
	currentTime := time.Date(2026, 12, 2, 16, 11, 8, 0, time.UTC)
	ctl := New(Options{
		Sender: sender,

		WakeCodes: testWakeCodes,
		WakeGapMS: testWakeGapMS,

		PowerOffCodes: []string{"0x0DA"},
		PowerOffGapMS: 0,
		PowerOffDelay: time.Minute,

		VolumeUpCode:    "0x002",
		VolumeDownCode:  "0x003",
		VolumeStepGapMS: 50,
		MaxVolumeSteps:  40,

		WakeOnBluetoothConnect: false,
		WakeOnPlaybackStart:    false,

		AfterFunc: clock.AfterFunc,
		Now:       func() time.Time { return currentTime },
	})
	defer ctl.Close()

	// Block the worker on an initial command so we can queue an auto-off and
	// resume playback before the worker reaches the queued auto-off.
	if err := ctl.Volume("up", 2); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	sender.waitFirstStarted(t)

	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive returned error: %v", err)
	}
	clock.last(t).Fire()
	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}

	sender.releaseFirst()
	sender.wait(t)
	sender.assertNoSequence(t)

	got := waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil
	})
	want := &LastCommand{
		Action: "volume up",
		Codes:  []string{"0x002"},
		Steps:  2,
		At:     currentTime,
		OK:     true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("LastCommand = %#v, want %#v (skipped auto-off should not overwrite)", got, want)
	}
}

func TestCommandMetricsCountEveryCompletionBetweenScrapes(t *testing.T) {
	sender := &failingNthSender{
		failOnCall: 2,
		err:        errors.New("serial timeout"),
		ch:         make(chan sentSequence, 16),
	}
	clock := &fakeClock{}
	rec := metrics.NewRecorder(time.Unix(0, 0))
	ctl := newObservedTestController(sender, clock, rec)
	defer ctl.Close()

	before := scrapeCommandMetrics(t, rec)
	if before != (commandMetrics{}) {
		t.Fatalf("initial scrape = %+v, want zeros", before)
	}

	// Two completions between scrapes: a successful wake, then a failed off.
	if err := ctl.Wake(); err != nil {
		t.Fatalf("Wake returned error: %v", err)
	}
	sender.wait(t)
	if err := ctl.Off(); err != nil {
		t.Fatalf("Off returned error: %v", err)
	}
	sender.wait(t)
	last := waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil && cmd.Action == "off"
	})

	after := scrapeCommandMetrics(t, rec)
	want := commandMetrics{success: 1, failure: 1, count: 2, inf: 2}
	if after.withoutSum() != want {
		t.Fatalf("scrape after two completions = %+v, want %+v", after, want)
	}
	// Status keeps only the latest outcome; the earlier wake is visible
	// only as an aggregate increment.
	if last.OK || last.Error != "serial timeout" {
		t.Fatalf("LastCommand = %#v, want only the failed off", last)
	}

	// A volume repeat split into three serial chunks is one execution.
	if err := ctl.Volume("up", 20); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	for range 3 {
		sender.wait(t)
	}
	waitLastCommand(t, ctl, func(cmd *LastCommand) bool {
		return cmd != nil && cmd.Action == "volume up"
	})
	sender.assertNoSequence(t)

	got := scrapeCommandMetrics(t, rec)
	want = commandMetrics{success: 2, failure: 1, count: 3, inf: 3}
	if got.withoutSum() != want {
		t.Fatalf("scrape after chunked volume = %+v, want %+v", got, want)
	}
	if got.sum < after.sum {
		t.Fatalf("duration sum decreased: %v -> %v", after.sum, got.sum)
	}
}

func TestSkippedAutoOffIsNotAnExecution(t *testing.T) {
	sender := newBlockingFirstSender()
	clock := &fakeClock{}
	rec := metrics.NewRecorder(time.Unix(0, 0))
	ctl := New(Options{
		Sender:          sender,
		CommandObserver: rec,

		WakeCodes:     testWakeCodes,
		WakeGapMS:     testWakeGapMS,
		PowerOffCodes: []string{"0x0DA"},
		PowerOffDelay: time.Minute,

		VolumeUpCode:    "0x002",
		VolumeDownCode:  "0x003",
		VolumeStepGapMS: 50,
		MaxVolumeSteps:  40,

		AfterFunc: clock.AfterFunc,
	})
	defer ctl.Close()

	if err := ctl.Volume("up", 2); err != nil {
		t.Fatalf("Volume returned error: %v", err)
	}
	sender.waitFirstStarted(t)
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatalf("AirPlayInactive returned error: %v", err)
	}
	clock.last(t).Fire()
	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatalf("AirPlayPlaybackStart returned error: %v", err)
	}
	sender.releaseFirst()
	sender.wait(t)

	// A wake queued behind the skipped auto-off proves the worker passed it.
	if err := ctl.Wake(); err != nil {
		t.Fatalf("Wake returned error: %v", err)
	}
	if seq := sender.wait(t); !reflect.DeepEqual(seq.codes, testWakeCodes) {
		t.Fatalf("sequence = %#v, want wake (auto-off must be skipped)", seq)
	}
	waitLastCommand(t, ctl, func(cmd *LastCommand) bool { return cmd != nil && cmd.Action == "wake" })

	got := scrapeCommandMetrics(t, rec).withoutSum()
	if want := (commandMetrics{success: 2, count: 2, inf: 2}); got != want {
		t.Fatalf("scrape = %+v, want only the volume and wake executions %+v", got, want)
	}
}

func TestCommandMetricsRejectedRequestsAreNotExecutions(t *testing.T) {
	rec := metrics.NewRecorder(time.Unix(0, 0))
	ctl := newObservedTestController(newRecordingSender(), &fakeClock{}, rec)
	if err := ctl.Volume("up", 41); err == nil {
		t.Fatalf("Volume above max_volume_steps returned nil error")
	}
	if err := ctl.Volume("sideways", 1); err == nil {
		t.Fatalf("unknown volume direction returned nil error")
	}
	ctl.Close()
	if err := ctl.Wake(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Wake after Close = %v, want ErrClosed", err)
	}
	if got := scrapeCommandMetrics(t, rec); got != (commandMetrics{}) {
		t.Fatalf("scrape = %+v, want zeros", got)
	}
}

func TestCommandMetricsConcurrentCommandsAndScrapes(t *testing.T) {
	rec := metrics.NewRecorder(time.Unix(0, 0))
	ctl := newObservedTestController(nil, &fakeClock{}, rec)
	defer ctl.Close()

	const workers, perWorker = 4, 6
	stop := make(chan struct{})
	var scrapes sync.WaitGroup
	scrapes.Add(1)
	go func() {
		defer scrapes.Done()
		for {
			select {
			case <-stop:
				return
			default:
				scrapeCommandMetrics(t, rec)
				ctl.Status()
			}
		}
	}()

	var senders sync.WaitGroup
	for range workers {
		senders.Add(1)
		go func() {
			defer senders.Done()
			for range perWorker {
				if err := ctl.Wake(); err != nil {
					t.Errorf("Wake returned error: %v", err)
				}
			}
		}()
	}
	senders.Wait()

	want := commandMetrics{success: workers * perWorker, count: workers * perWorker, inf: workers * perWorker}
	deadline := time.Now().Add(time.Second)
	var got commandMetrics
	for time.Now().Before(deadline) {
		if got = scrapeCommandMetrics(t, rec); got.withoutSum() == want {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	scrapes.Wait()
	if got.withoutSum() != want {
		t.Fatalf("scrape = %+v, want %+v", got, want)
	}
}

type commandMetrics struct {
	success, failure, count, inf float64
	sum                          float64
}

func (m commandMetrics) withoutSum() commandMetrics {
	m.sum = 0
	return m
}

// scrapeCommandMetrics reads the recorder through its HTTP handler, as a
// scraper would, and returns the command families.
func scrapeCommandMetrics(t *testing.T, h http.Handler) commandMetrics {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Errorf("scrape status = %d", w.Code)
		return commandMetrics{}
	}
	values := map[string]float64{}
	sc := bufio.NewScanner(bytes.NewReader(w.Body.Bytes()))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		v, err := strconv.ParseFloat(line[i+1:], 64)
		if err != nil {
			t.Errorf("bad sample %q", line)
			return commandMetrics{}
		}
		values[line[:i]] = v
	}
	return commandMetrics{
		success: values[`command_executions_total{result="success"}`],
		failure: values[`command_executions_total{result="failure"}`],
		count:   values["command_execution_duration_seconds_count"],
		inf:     values[`command_execution_duration_seconds_bucket{le="+Inf"}`],
		sum:     values["command_execution_duration_seconds_sum"],
	}
}

func newObservedTestController(sender SequenceSender, clock *fakeClock, observer CommandObserver) *Controller {
	return New(Options{
		Sender:          sender,
		CommandObserver: observer,

		WakeCodes: testWakeCodes,
		WakeGapMS: testWakeGapMS,

		PowerOffCodes: []string{"0x0DA"},
		PowerOffGapMS: 0,
		PowerOffDelay: time.Minute,

		VolumeUpCode:    "0x002",
		VolumeDownCode:  "0x003",
		VolumeStepGapMS: 50,
		MaxVolumeSteps:  40,

		AfterFunc: clock.AfterFunc,
	})
}

func newTestController(sender SequenceSender, clock *fakeClock) *Controller {
	return newTestControllerWithNow(sender, clock, nil)
}

func newTestControllerWithNow(sender SequenceSender, clock *fakeClock, now func() time.Time) *Controller {
	return New(Options{
		Sender: sender,

		WakeCodes: testWakeCodes,
		WakeGapMS: testWakeGapMS,

		PowerOffCodes: []string{"0x0DA"},
		PowerOffGapMS: 0,
		PowerOffDelay: time.Minute,

		VolumeUpCode:    "0x002",
		VolumeDownCode:  "0x003",
		VolumeStepGapMS: 50,
		MaxVolumeSteps:  40,

		WakeOnBluetoothConnect: true,
		WakeOnPlaybackStart:    true,

		AfterFunc: clock.AfterFunc,
		Now:       now,
	})
}

func waitLastCommand(t *testing.T, ctl *Controller, match func(*LastCommand) bool) *LastCommand {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if cmd := ctl.Status().LastCommand; match(cmd) {
			return cmd
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for LastCommand; got %#v", ctl.Status().LastCommand)
	return nil
}

type failingNthSender struct {
	mu         sync.Mutex
	calls      int
	failOnCall int
	err        error
	ch         chan sentSequence
}

func (s *failingNthSender) SendSequence(ctx context.Context, gapMS int, codes []string) error {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.mu.Unlock()

	seq := sentSequence{gapMS: gapMS, codes: append([]string(nil), codes...)}
	select {
	case s.ch <- seq:
	case <-ctx.Done():
		return ctx.Err()
	}
	if call == s.failOnCall {
		return s.err
	}
	return nil
}

func (s *failingNthSender) wait(t *testing.T) sentSequence {
	t.Helper()
	select {
	case seq := <-s.ch:
		return seq
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for sequence")
		return sentSequence{}
	}
}

func (s *failingNthSender) assertNoSequence(t *testing.T) {
	t.Helper()
	select {
	case seq := <-s.ch:
		t.Fatalf("unexpected sequence: %#v", seq)
	case <-time.After(20 * time.Millisecond):
	}
}

type sentSequence struct {
	gapMS int
	codes []string
}

type recordingSender struct {
	ch chan sentSequence
}

func newRecordingSender() *recordingSender {
	return &recordingSender{ch: make(chan sentSequence, 16)}
}

func (s *recordingSender) SendSequence(ctx context.Context, gapMS int, codes []string) error {
	seq := sentSequence{gapMS: gapMS, codes: append([]string(nil), codes...)}
	select {
	case s.ch <- seq:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *recordingSender) wait(t *testing.T) sentSequence {
	t.Helper()
	select {
	case seq := <-s.ch:
		return seq
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for sequence")
		return sentSequence{}
	}
}

func (s *recordingSender) assertNoSequence(t *testing.T) {
	t.Helper()
	select {
	case seq := <-s.ch:
		t.Fatalf("unexpected sequence: %#v", seq)
	case <-time.After(20 * time.Millisecond):
	}
}

type blockingFirstSender struct {
	ch           chan sentSequence
	firstStarted chan struct{}
	release      chan struct{}
	blockFirst   bool
}

func newBlockingFirstSender() *blockingFirstSender {
	return &blockingFirstSender{
		ch:           make(chan sentSequence, 16),
		firstStarted: make(chan struct{}),
		release:      make(chan struct{}),
		blockFirst:   true,
	}
}

func (s *blockingFirstSender) SendSequence(ctx context.Context, gapMS int, codes []string) error {
	if s.blockFirst {
		s.blockFirst = false
		close(s.firstStarted)
		select {
		case <-s.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	seq := sentSequence{gapMS: gapMS, codes: append([]string(nil), codes...)}
	select {
	case s.ch <- seq:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *blockingFirstSender) waitFirstStarted(t *testing.T) {
	t.Helper()
	select {
	case <-s.firstStarted:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for first sequence to start")
	}
}

func (s *blockingFirstSender) releaseFirst() {
	close(s.release)
}

func (s *blockingFirstSender) wait(t *testing.T) sentSequence {
	t.Helper()
	select {
	case seq := <-s.ch:
		return seq
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for sequence")
		return sentSequence{}
	}
}

func (s *blockingFirstSender) assertNoSequence(t *testing.T) {
	t.Helper()
	select {
	case seq := <-s.ch:
		t.Fatalf("unexpected sequence: %#v", seq)
	case <-time.After(20 * time.Millisecond):
	}
}

type fakeClock struct {
	timers []*fakeTimer
}

func (c *fakeClock) AfterFunc(_ time.Duration, f func()) Timer {
	timer := &fakeTimer{f: f}
	c.timers = append(c.timers, timer)
	return timer
}

func (c *fakeClock) last(t *testing.T) *fakeTimer {
	t.Helper()
	if len(c.timers) == 0 {
		t.Fatalf("no timers created")
	}
	return c.timers[len(c.timers)-1]
}

type fakeTimer struct {
	stopped bool
	f       func()
}

func (t *fakeTimer) Stop() bool {
	if t.stopped {
		return false
	}
	t.stopped = true
	return true
}

func (t *fakeTimer) Fire() {
	if t.stopped {
		return
	}
	t.stopped = true
	t.f()
}
