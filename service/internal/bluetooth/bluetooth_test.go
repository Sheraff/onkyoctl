package bluetooth

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestParseDeviceConnected(t *testing.T) {
	events := ParsePropertyChange("/org/bluez/hci0/dev_AA_BB", DeviceInterface, map[string]any{"Connected": true})
	if len(events) != 1 || events[0].Kind != EventDeviceConnected {
		t.Fatalf("events = %#v, want connected", events)
	}
}

func TestParseDeviceDisconnected(t *testing.T) {
	events := ParsePropertyChange("/org/bluez/hci0/dev_AA_BB", DeviceInterface, map[string]any{"Connected": false})
	if len(events) != 1 || events[0].Kind != EventDeviceDisconnected {
		t.Fatalf("events = %#v, want disconnected", events)
	}
}

func TestParseMediaTransportState(t *testing.T) {
	for _, state := range []string{"pending", "active"} {
		events := ParsePropertyChange("/dynamic/path/fd42", MediaTransportInterface, map[string]any{"State": state})
		if len(events) != 1 || events[0].Kind != EventPlaybackStarted || events[0].Path != "/dynamic/path/fd42" {
			t.Fatalf("state %q events = %#v, want playback started with dynamic path", state, events)
		}
	}

	events := ParsePropertyChange("/another/dynamic/path", MediaTransportInterface, map[string]any{"State": "idle"})
	if len(events) != 1 || events[0].Kind != EventPlaybackInactive {
		t.Fatalf("idle events = %#v, want playback inactive", events)
	}
}

func TestParseIgnoresUnknownProperties(t *testing.T) {
	events := ParsePropertyChange("/path", DeviceInterface, map[string]any{"Name": "Pixel 6"})
	if len(events) != 0 {
		t.Fatalf("events = %#v, want none", events)
	}
}

func TestManagedObjectEventsSeedsConnectedDevice(t *testing.T) {
	watcher := &Watcher{}
	events := watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB"): {
			DeviceInterface: {
				"Connected": dbus.MakeVariant(true),
			},
		},
	})

	if len(events) != 1 || events[0].Kind != EventDeviceConnected || events[0].Path != "/org/bluez/hci0/dev_AA_BB" {
		t.Fatalf("events = %#v, want connected device", events)
	}
}

func TestManagedObjectEventsSeedsActiveTransport(t *testing.T) {
	watcher := &Watcher{UseTransportState: true}
	events := watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB"): {
			DeviceInterface: {
				"Connected": dbus.MakeVariant(true),
			},
		},
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB/fd42"): {
			MediaTransportInterface: {
				"State": dbus.MakeVariant("active"),
			},
		},
	})

	if len(events) != 1 || events[0].Kind != EventPlaybackStarted || events[0].Path != "/org/bluez/hci0/dev_AA_BB/fd42" || events[0].State != "active" {
		t.Fatalf("events = %#v, want active playback", events)
	}
}

func TestManagedObjectEventsIgnoresTransportWhenDisabled(t *testing.T) {
	watcher := &Watcher{}
	events := watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB/fd42"): {
			MediaTransportInterface: {
				"State": dbus.MakeVariant("active"),
			},
		},
	})

	if len(events) != 0 {
		t.Fatalf("events = %#v, want none", events)
	}
}

func TestManagedObjectEventsIgnoresInactiveStartupState(t *testing.T) {
	watcher := &Watcher{UseTransportState: true}
	events := watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB"): {
			DeviceInterface: {
				"Connected": dbus.MakeVariant(false),
			},
		},
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB/fd42"): {
			MediaTransportInterface: {
				"State": dbus.MakeVariant("idle"),
			},
		},
	})

	if len(events) != 0 {
		t.Fatalf("events = %#v, want none", events)
	}
}

type recordingHandler struct {
	connected int
}

func (h *recordingHandler) BluetoothConnected() error     { h.connected++; return nil }
func (h *recordingHandler) BluetoothDisconnected() error  { return nil }
func (h *recordingHandler) BluetoothPlaybackStart() error { return nil }
func (h *recordingHandler) BluetoothInactive() error      { return nil }

func TestWatchSignalsReturnsErrorOnClosedChannel(t *testing.T) {
	handler := &recordingHandler{}
	watcher := &Watcher{Handler: handler}

	signals := make(chan *dbus.Signal, 2)
	signals <- nil
	signals <- &dbus.Signal{
		Path: "/org/bluez/hci0/dev_AA_BB",
		Name: PropertiesChangedSignal,
		Body: []any{
			DeviceInterface,
			map[string]dbus.Variant{
				"Connected": dbus.MakeVariant(true),
			},
		},
	}
	close(signals)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- watcher.watchSignals(ctx, nil, signals)
	}()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("watchSignals returned nil error on closed channel, want non-nil error")
		}
		if !strings.Contains(err.Error(), "closed") {
			t.Fatalf("watchSignals error = %q, want mention of closed channel", err.Error())
		}
	case <-time.After(time.Second):
		cancel()
		t.Fatal("watchSignals did not exit after signal channel closed")
	}

	if handler.connected != 1 {
		t.Fatalf("handler.connected = %d, want 1", handler.connected)
	}
}

func TestWatchSignalsReturnsNilOnContextCancel(t *testing.T) {
	watcher := &Watcher{}
	signals := make(chan *dbus.Signal)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- watcher.watchSignals(ctx, nil, signals)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("watchSignals returned %v on canceled context, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("watchSignals did not exit on canceled context")
	}
}

func TestWatcherTransportStateLifecycle(t *testing.T) {
	watcher := &Watcher{UseTransportState: true}
	if got := watcher.TransportState(); got != "" {
		t.Fatalf("initial TransportState() = %q, want empty", got)
	}

	// Seed with pending transport.
	events := watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB"): {
			DeviceInterface: {"Connected": dbus.MakeVariant(true)},
		},
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB/fd1"): {
			MediaTransportInterface: {"State": dbus.MakeVariant("pending")},
		},
	})
	if len(events) != 1 || events[0].Kind != EventPlaybackStarted || events[0].State != "pending" {
		t.Fatalf("events = %#v, want pending playback start", events)
	}
	if got := watcher.TransportState(); got != "pending" {
		t.Fatalf("TransportState() after seed pending = %q, want pending", got)
	}

	// Live PropertiesChanged -> active.
	watcher.handleSignal(nil, &dbus.Signal{
		Path: "/org/bluez/hci0/dev_AA_BB/fd1",
		Name: PropertiesChangedSignal,
		Body: []any{
			MediaTransportInterface,
			map[string]dbus.Variant{"State": dbus.MakeVariant("active")},
		},
	})
	if got := watcher.TransportState(); got != "active" {
		t.Fatalf("TransportState() after active = %q, want active", got)
	}

	// Live PropertiesChanged -> idle.
	watcher.handleSignal(nil, &dbus.Signal{
		Path: "/org/bluez/hci0/dev_AA_BB/fd1",
		Name: PropertiesChangedSignal,
		Body: []any{
			MediaTransportInterface,
			map[string]dbus.Variant{"State": dbus.MakeVariant("idle")},
		},
	})
	if got := watcher.TransportState(); got != "idle" {
		t.Fatalf("TransportState() after idle = %q, want idle", got)
	}

	// Live PropertiesChanged -> device disconnected clears transport state.
	watcher.handleSignal(nil, &dbus.Signal{
		Path: "/org/bluez/hci0/dev_AA_BB",
		Name: PropertiesChangedSignal,
		Body: []any{
			DeviceInterface,
			map[string]dbus.Variant{"Connected": dbus.MakeVariant(false)},
		},
	})
	if got := watcher.TransportState(); got != "" {
		t.Fatalf("TransportState() after disconnect = %q, want empty", got)
	}
}

func TestWatcherTransportStateSeedsIdleForConnectedDevice(t *testing.T) {
	watcher := &Watcher{UseTransportState: true}
	events := watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB"): {
			DeviceInterface: {"Connected": dbus.MakeVariant(true)},
		},
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB/fd1"): {
			MediaTransportInterface: {"State": dbus.MakeVariant("idle")},
		},
	})
	if len(events) != 1 || events[0].Kind != EventDeviceConnected {
		t.Fatalf("events = %#v, want EventDeviceConnected", events)
	}
	if got := watcher.TransportState(); got != "idle" {
		t.Fatalf("TransportState() = %q, want idle", got)
	}
}

func TestWatcherTransportStateDisabledReturnsEmpty(t *testing.T) {
	watcher := &Watcher{UseTransportState: false}

	watcher.managedObjectEvents(managedObjects{
		dbus.ObjectPath("/org/bluez/hci0/dev_AA_BB/fd1"): {
			MediaTransportInterface: {"State": dbus.MakeVariant("active")},
		},
	})
	if got := watcher.TransportState(); got != "" {
		t.Fatalf("TransportState() after seed with UseTransportState=false = %q, want empty", got)
	}

	watcher.handleSignal(nil, &dbus.Signal{
		Path: "/org/bluez/hci0/dev_AA_BB/fd1",
		Name: PropertiesChangedSignal,
		Body: []any{
			MediaTransportInterface,
			map[string]dbus.Variant{"State": dbus.MakeVariant("active")},
		},
	})
	if got := watcher.TransportState(); got != "" {
		t.Fatalf("TransportState() after signal with UseTransportState=false = %q, want empty", got)
	}
}

func TestWatcherTransportStateConcurrentAccess(t *testing.T) {
	watcher := &Watcher{UseTransportState: true}
	states := []string{"pending", "active", "idle"}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			watcher.handleSignal(nil, &dbus.Signal{
				Path: "/org/bluez/hci0/dev_AA_BB/fd1",
				Name: PropertiesChangedSignal,
				Body: []any{
					MediaTransportInterface,
					map[string]dbus.Variant{"State": dbus.MakeVariant(states[i%len(states)])},
				},
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			_ = watcher.TransportState()
		}
	}()
	wg.Wait()
}

type startupHandler struct {
	recordingHandler
	found []bool
}

func (h *startupHandler) BluetoothFoundAtStartup(playing bool) error {
	h.found = append(h.found, playing)
	return nil
}

func TestDispatchInitialSeparatesStartupStateWhenSupported(t *testing.T) {
	plain := &recordingHandler{}
	if err := (&Watcher{Handler: plain}).dispatchInitial(Event{Kind: EventDeviceConnected}); err != nil || plain.connected != 1 {
		t.Fatalf("plain handler: err %v, connected %d, want the usual callback", err, plain.connected)
	}

	h := &startupHandler{}
	w := &Watcher{Handler: h}
	for _, e := range []Event{{Kind: EventDeviceConnected}, {Kind: EventPlaybackStarted, State: "active"}} {
		if err := w.dispatchInitial(e); err != nil {
			t.Fatal(err)
		}
	}
	if h.connected != 0 || !reflect.DeepEqual(h.found, []bool{false, true}) {
		t.Fatalf("startup handler: connected %d, found %v, want only startup calls [false true]", h.connected, h.found)
	}
}
