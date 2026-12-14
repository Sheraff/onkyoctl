package controller

import (
	"errors"
	"reflect"
	"sync"
	"testing"
)

func TestObserverReportsOnlyActualTransitions(t *testing.T) {
	ctl, obs := newObserved(newRecordingSender())
	defer ctl.Close()

	steps := []struct {
		name string
		call func() error
		want []string
	}{
		{"airplay start", ctl.AirPlayPlaybackStart, []string{"airplay:started"}},
		{"airplay start again", ctl.AirPlayPlaybackStart, nil},
		{"airplay inactive", ctl.AirPlayInactive, []string{"airplay:stopped"}},
		{"bluetooth playback implies connection", ctl.BluetoothPlaybackStart, []string{"connection:connected", "bluetooth:started"}},
		{"bluetooth connected again", ctl.BluetoothConnected, nil},
		{"disconnect stops playback", ctl.BluetoothDisconnected, []string{"connection:disconnected", "bluetooth:stopped"}},
		{"inactive while disconnected", ctl.BluetoothInactive, nil},
		{"connect without playback", ctl.BluetoothConnected, []string{"connection:connected"}},
	}
	for _, step := range steps {
		if err := step.call(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		// Wakes complete asynchronously; commands are covered separately.
		if got := obs.take("command"); !reflect.DeepEqual(got, step.want) {
			t.Fatalf("%s: transitions %v, want %v", step.name, got, step.want)
		}
	}
	if s := obs.last(); !s.PowerOffPending {
		t.Fatalf("last observed status %+v, want the pending power-off timer", s)
	}
}

func TestObserverReportsOneEventPerCompletedCommand(t *testing.T) {
	// Call 4 is the first chunk of the second volume request.
	sender := &failingNthSender{failOnCall: 4, err: errors.New("serial timeout"), ch: make(chan sentSequence, 16)}
	ctl, obs := newObserved(sender)
	defer ctl.Close()

	// 20 steps at a non-zero gap are three chunks but one completed request.
	if err := ctl.Volume("up", 20); err != nil {
		t.Fatal(err)
	}
	waitLastCommand(t, ctl, func(cmd *LastCommand) bool { return cmd != nil })
	if got := obs.take(""); !reflect.DeepEqual(got, []string{"command:succeeded"}) {
		t.Fatalf("events %v, want one success", got)
	}

	if err := ctl.Volume("down", 20); err != nil {
		t.Fatal(err)
	}
	waitLastCommand(t, ctl, func(cmd *LastCommand) bool { return cmd != nil && !cmd.OK })
	if got := obs.take(""); !reflect.DeepEqual(got, []string{"command:failed"}) {
		t.Fatalf("events %v, want one failure", got)
	}
}

func TestBluetoothFoundAtStartupReportsNoTransition(t *testing.T) {
	ctl, obs := newObserved(newRecordingSender())
	defer ctl.Close()

	if err := ctl.BluetoothFoundAtStartup(true); err != nil {
		t.Fatal(err)
	}
	if got := obs.take("command"); len(got) != 0 {
		t.Fatalf("startup reported %v, want nothing", got)
	}
	if s := obs.last(); !s.BluetoothConnected || !s.BluetoothPlaying {
		t.Fatalf("status = %+v, want connected and playing", s)
	}
	if err := ctl.BluetoothDisconnected(); err != nil {
		t.Fatal(err)
	}
	if got := obs.take("command"); !reflect.DeepEqual(got, []string{"connection:disconnected", "bluetooth:stopped"}) {
		t.Fatalf("transitions = %v, want disconnect and stop", got)
	}
}

// newObserved is a test controller with a recording observer, attached
// after construction so it misses only the initial status.
func newObserved(sender SequenceSender) (*Controller, *recordingObserver) {
	ctl := newTestController(sender, &fakeClock{})
	obs := &recordingObserver{}
	ctl.mu.Lock()
	ctl.observer = obs
	ctl.mu.Unlock()
	return ctl, obs
}

type recordingObserver struct {
	mu     sync.Mutex
	status Status
	events []Event
}

func (o *recordingObserver) Observe(s Status, events []Event) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.status = s
	o.events = append(o.events, events...)
}

func (o *recordingObserver) last() Status {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.status
}

// take returns and clears the recorded events as kind:outcome, leaving out
// those of kind skip.
func (o *recordingObserver) take(skip string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []string
	for _, e := range o.events {
		switch {
		case e.Kind == skip:
		case e.At.IsZero():
			out = append(out, e.Kind+":"+e.Outcome+"(no time)")
		default:
			out = append(out, e.Kind+":"+e.Outcome)
		}
	}
	o.events = nil
	return out
}
