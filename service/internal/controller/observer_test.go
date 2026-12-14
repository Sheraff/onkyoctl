package controller

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestObserverReportsOnlyActualTransitions(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	obs := &recordingObserver{}
	ctl := newObservedController(sender, clock, obs, nil)
	defer ctl.Close()

	if got := obs.take(); len(got) != 0 || obs.count() != 1 {
		t.Fatalf("initial notification: events %v, notifications %d, want one with no events", got, obs.count())
	}

	steps := []struct {
		name string
		call func() error
		want []string
	}{
		{"airplay start", ctl.AirPlayPlaybackStart, []string{"airplay:started"}},
		{"airplay start again", ctl.AirPlayPlaybackStart, nil},
		{"airplay inactive", ctl.AirPlayInactive, []string{"airplay:stopped"}},
		{"airplay inactive again", ctl.AirPlayInactive, nil},
		{"bluetooth playback implies connection", ctl.BluetoothPlaybackStart, []string{"connection:connected", "bluetooth:started"}},
		{"bluetooth playback again", ctl.BluetoothPlaybackStart, nil},
		{"bluetooth connected again", ctl.BluetoothConnected, nil},
		{"disconnect stops playback", ctl.BluetoothDisconnected, []string{"bluetooth:stopped", "connection:disconnected"}},
		{"disconnect again", ctl.BluetoothDisconnected, nil},
		{"inactive while disconnected", ctl.BluetoothInactive, nil},
		{"connect", ctl.BluetoothConnected, []string{"connection:connected"}},
		{"playback", ctl.BluetoothPlaybackStart, []string{"bluetooth:started"}},
		{"inactive", ctl.BluetoothInactive, []string{"bluetooth:stopped"}},
	}
	for _, step := range steps {
		if err := step.call(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		// Wakes complete asynchronously; commands are covered separately.
		if got := transitions(withoutCommands(obs.take())); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("%s: transitions %v, want %v", step.name, got, step.want)
		}
	}
}

func TestObserverSeesTimerChangesAndStatus(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	now := time.UnixMilli(1797076800000)
	obs := &recordingObserver{}
	ctl := newObservedController(sender, clock, obs, func() time.Time { return now })
	defer ctl.Close()

	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatal(err)
	}
	last := obs.lastStatus()
	if !last.PowerOffPending || last.PowerOffAt == nil || !last.PowerOffAt.Equal(now.Add(time.Minute)) {
		t.Fatalf("status after timer start = %+v, want pending until %s", last, now.Add(time.Minute))
	}
	clock.last(t).Fire()
	sender.wait(t)
	waitLastCommand(t, ctl, func(cmd *LastCommand) bool { return cmd != nil && cmd.Action == "off" })
	statuses := obs.statuses()
	if expired := statuses[len(statuses)-2]; expired.PowerOffPending || expired.LastCommand != nil {
		t.Fatalf("status at expiry = %+v, want no pending timer and no command yet", expired)
	}
	if got := transitions(obs.take()); !reflect.DeepEqual(got, []string{"command:succeeded"}) {
		t.Fatalf("transitions = %v, want the completed auto-off only", got)
	}
}

func TestObserverReportsOneEventPerCompletedCommand(t *testing.T) {
	sender := &failingNthSender{failOnCall: 5, err: errors.New("serial timeout"), ch: make(chan sentSequence, 16)}
	clock := &fakeClock{}
	obs := &recordingObserver{}
	ctl := newObservedController(sender, clock, obs, nil)
	defer ctl.Close()

	if err := ctl.Wake(); err != nil {
		t.Fatal(err)
	}
	sender.wait(t)
	waitEvents(t, obs, []string{"command:succeeded"})

	// 20 steps at a non-zero gap are three chunks, one completed request.
	if err := ctl.Volume("up", 20); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		sender.wait(t)
	}
	waitEvents(t, obs, []string{"command:succeeded"})

	// Call 5 fails on the first chunk of this request.
	if err := ctl.Volume("down", 20); err != nil {
		t.Fatal(err)
	}
	sender.wait(t)
	waitEvents(t, obs, []string{"command:failed"})

	// Refused before queueing: no event.
	if err := ctl.Volume("up", 41); err == nil {
		t.Fatal("Volume(41) succeeded, want refusal")
	}
	sender.assertNoSequence(t)
	if got := obs.take(); len(got) != 0 {
		t.Fatalf("refused request reported %v", transitions(got))
	}
}

func TestObserverSkipsSkippedAutoOff(t *testing.T) {
	sender := newBlockingFirstSender()
	clock := &fakeClock{}
	obs := &recordingObserver{}
	ctl := newObservedController(sender, clock, obs, nil)
	defer ctl.Close()

	if err := ctl.Wake(); err != nil {
		t.Fatal(err)
	}
	sender.waitFirstStarted(t)
	if err := ctl.AirPlayInactive(); err != nil {
		t.Fatal(err)
	}
	clock.last(t).Fire() // queues the auto-off behind the blocked wake
	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatal(err)
	}
	sender.releaseFirst()
	sender.wait(t) // first wake
	sender.wait(t) // wake from playback start; auto-off is skipped between them
	waitEvents(t, obs, []string{"airplay:started", "command:succeeded", "command:succeeded"})
	sender.assertNoSequence(t)
	if got := obs.take(); len(got) != 0 {
		t.Fatalf("skipped auto-off reported %v", transitions(got))
	}
}

func TestBluetoothFoundAtStartupReportsNoTransition(t *testing.T) {
	sender := newRecordingSender()
	clock := &fakeClock{}
	obs := &recordingObserver{}
	ctl := newObservedController(sender, clock, obs, nil)
	defer ctl.Close()

	if err := ctl.BluetoothFoundAtStartup(true); err != nil {
		t.Fatal(err)
	}
	sender.wait(t) // startup playback still wakes the receiver
	waitEvents(t, obs, []string{"command:succeeded"})
	if s := obs.lastStatus(); !s.BluetoothConnected || !s.BluetoothPlaying {
		t.Fatalf("status = %+v, want connected and playing", s)
	}
	if err := ctl.BluetoothDisconnected(); err != nil {
		t.Fatal(err)
	}
	if got := transitions(obs.take()); !reflect.DeepEqual(got, []string{"bluetooth:stopped", "connection:disconnected"}) {
		t.Fatalf("transitions = %v, want stop and disconnect", got)
	}

	if err := ctl.BluetoothFoundAtStartup(false); err != nil {
		t.Fatal(err)
	}
	sender.wait(t)
	waitEvents(t, obs, []string{"command:succeeded"})
	if s := obs.lastStatus(); !s.BluetoothConnected || s.BluetoothPlaying {
		t.Fatalf("status = %+v, want connected and not playing", s)
	}
}

func newObservedController(sender SequenceSender, clock *fakeClock, obs Observer, now func() time.Time) *Controller {
	return New(Options{
		Sender:        sender,
		Observer:      obs,
		WakeCodes:     testWakeCodes,
		WakeGapMS:     testWakeGapMS,
		PowerOffCodes: []string{"0x0DA"},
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

type recordingObserver struct {
	mu     sync.Mutex
	all    []Status
	events []Event
}

func (o *recordingObserver) Observe(s Status, events []Event) {
	o.mu.Lock()
	o.all = append(o.all, s)
	o.events = append(o.events, events...)
	o.mu.Unlock()
}

func (o *recordingObserver) take() []Event {
	o.mu.Lock()
	defer o.mu.Unlock()
	events := o.events
	o.events = nil
	return events
}

func (o *recordingObserver) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.all)
}

func (o *recordingObserver) statuses() []Status {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]Status(nil), o.all...)
}

func (o *recordingObserver) lastStatus() Status {
	all := o.statuses()
	return all[len(all)-1]
}

func withoutCommands(events []Event) []Event {
	var out []Event
	for _, e := range events {
		if e.Kind != "command" {
			out = append(out, e)
		}
	}
	return out
}

func transitions(events []Event) []string {
	var out []string
	for _, e := range events {
		if e.At.IsZero() {
			out = append(out, e.Kind+":"+e.Outcome+"(no time)")
			continue
		}
		out = append(out, e.Kind+":"+e.Outcome)
	}
	return out
}

// waitEvents waits for the worker to report want, in order, and consumes it.
func waitEvents(t *testing.T, obs *recordingObserver, want []string) {
	t.Helper()
	var got []string
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		got = append(got, transitions(obs.take())...)
		if len(got) >= len(want) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("transitions = %v, want %v", got, want)
	}
}
