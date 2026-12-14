package mqttpub

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"onkyoctl/service/internal/controller"
)

func TestPayloadsCarryOnlyTheLimitedFields(t *testing.T) {
	at := time.UnixMilli(1797076800000)
	off := at.Add(time.Minute)
	state := stateOf(controller.Status{
		AirPlayPlaying: true, PowerOffPending: true, PowerOffAt: &off,
		LastCommand: &controller.LastCommand{Action: "wake", Codes: []string{"PWR01"}, At: at, OK: false, Error: "secret detail"},
	})
	state.ObservedAtMs = at.UnixMilli()
	got, _ := json.Marshal(state)
	want := `{"version":1,"observedAtMs":1797076800000,"airPlayPlaying":true,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":true,"powerOffAtMs":1797076860000,"lastCommand":{"atMs":1797076800000,"ok":false}}`
	if string(got) != want {
		t.Fatalf("state = %s\nwant    %s", got, want)
	}

	got, _ = json.Marshal(eventOf(controller.Event{Kind: "command", Outcome: "failed", At: at}))
	if want := `{"version":1,"occurredAtMs":1797076800000,"kind":"command","outcome":"failed"}`; string(got) != want {
		t.Fatalf("event = %s, want %s", got, want)
	}
}

// With nothing draining, Observe must still return at once, keep the first
// call's events pending together, and record the latest state.
func TestObserveHandsOffWithoutWaiting(t *testing.T) {
	p := New(Options{})
	at := time.UnixMilli(1797076800000)
	first := []controller.Event{
		{Kind: "airplay", Outcome: "started", At: at},
		{Kind: "command", Outcome: "succeeded", At: at},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Observe(controller.Status{AirPlayPlaying: true}, first)
		p.Observe(controller.Status{AirPlayPlaying: true, BluetoothConnected: true}, []controller.Event{{Kind: "connection", Outcome: "connected", At: at}})
		p.Observe(controller.Status{BluetoothConnected: true}, nil)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Observe blocked on a full handoff")
	}
	if got := p.currentState(); got != stateOf(controller.Status{BluetoothConnected: true}) {
		t.Fatalf("state = %+v, want the latest", got)
	}
	select {
	case got := <-p.changed:
		if len(got) != 2 || got[0] != first[0] || got[1] != first[1] {
			t.Fatalf("pending events = %+v, want the first call's two", got)
		}
	default:
		t.Fatal("no change pending")
	}
	if len(p.changed) != 0 {
		t.Fatal("more than one change pending")
	}
}

func TestConfig(t *testing.T) {
	p := New(Options{Broker: "127.0.0.1:1883", Username: "u", Password: []byte("pw")})
	cfg := p.config()
	if len(cfg.ServerUrls) != 1 || cfg.ServerUrls[0].String() != "mqtt://127.0.0.1:1883" {
		t.Fatalf("ServerUrls = %v", cfg.ServerUrls)
	}
	if cfg.ClientID != "onkyoctl" || cfg.ConnectUsername != "u" || string(cfg.ConnectPassword) != "pw" || cfg.KeepAlive != 30 {
		t.Fatalf("connect settings = %q %q %q %d", cfg.ClientID, cfg.ConnectUsername, cfg.ConnectPassword, cfg.KeepAlive)
	}
	if w := cfg.WillMessage; w == nil || w.Topic != AvailabilityTopic || string(w.Payload) != "offline" || !w.Retain {
		t.Fatalf("will = %+v", w)
	}
	if d := cfg.DisconnectPacketBuilder(); d.ReasonCode != packets.DisconnectDisconnectWithWillMessage {
		t.Fatalf("disconnect reason = %#x, want 0x04", d.ReasonCode)
	}
}

func TestRunStopsWithoutABroker(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		New(Options{Broker: "127.0.0.1:1"}).Run(ctx)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestReadPasswordFile(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ok := write("ok", "s3cret\n", 0o600)
	if pw, err := ReadPasswordFile(ok); err != nil || string(pw) != "s3cret" {
		t.Fatalf("ReadPasswordFile(0600) = %q, %v", pw, err)
	}
	if pw, err := ReadPasswordFile(write("ro", "s3cret", 0o400)); err != nil || string(pw) != "s3cret" {
		t.Fatalf("ReadPasswordFile(0400) = %q, %v", pw, err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(dir, "hard")
	if err := os.Link(write("twice", "s3cret", 0o600), hard); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"group readable": write("group", "s3cret", 0o640),
		"empty":          write("empty", "\n", 0o600),
		"two lines":      write("lines", "a\nb\n", 0o600),
		"too long":       write("long", strings.Repeat("x", 1025), 0o600),
		"symlink":        link,
		"hard link":      hard,
		"directory":      dir,
		"missing":        filepath.Join(dir, "missing"),
	} {
		if pw, err := ReadPasswordFile(path); err == nil {
			t.Fatalf("%s: ReadPasswordFile = %q, want error", name, pw)
		} else if strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("%s: error reveals the password: %v", name, err)
		}
	}
}
