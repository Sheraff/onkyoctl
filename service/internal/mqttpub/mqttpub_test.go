package mqttpub

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"

	"onkyoctl/service/internal/controller"
)

const testNowMs = 1797076800000

func TestPublisherConnectsWithWillAndPublishesFreshSnapshot(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	offAt := time.UnixMilli(testNowMs + 120000)
	p.Observe(controller.Status{
		BluetoothConnected: true,
		PowerOffPending:    true,
		PowerOffAt:         &offAt,
		LastCommand: &controller.LastCommand{
			Action: "volume up", Codes: []string{"0x002"}, Steps: 3,
			At: time.UnixMilli(testNowMs - 10000), OK: false, Error: "serial timeout on /dev/ttyACM0",
		},
	}, nil)
	stop := runPublisher(t, p)

	s := broker.session(t)
	c := s.connect
	if c.ClientID != "onkyoctl" || !c.CleanStart || c.KeepAlive != 30 || c.Username != "onkyoctl" || string(c.Password) != "secret" ||
		!c.WillFlag || c.WillTopic != AvailabilityTopic || string(c.WillMessage) != "offline" || c.WillQOS != 1 || !c.WillRetain {
		t.Fatalf("CONNECT = %s, want clean start, credentials and retained offline will", c)
	}
	s.expect(t, AvailabilityTopic, true, "online")
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800000,"airPlayPlaying":false,"bluetoothConnected":true,"bluetoothPlaying":false,"powerOffPending":true,"powerOffAtMs":1797076920000,"lastCommand":{"atMs":1797076790000,"ok":false}}`)

	stop()
	s.expect(t, AvailabilityTopic, true, "offline")
	select {
	case <-s.disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("no DISCONNECT after stop")
	}
}

func TestPublisherSendsTransitionsAndSkipsUnchangedState(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	clk := useClock(p, testNowMs)
	ctl := controller.New(controller.Options{
		Observer:            p,
		WakeCodes:           []string{"0x0D9"},
		WakeOnPlaybackStart: true,
		PowerOffDelay:       time.Hour,
		Now:                 func() time.Time { return time.UnixMilli(testNowMs - 5000) },
	})
	defer ctl.Close()
	stop := runPublisher(t, p)
	defer stop()

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800000,"airPlayPlaying":false,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false}`)

	// The start and the command result may be one snapshot or two.
	// The initial controller notification may also wake the publisher.
	clk.set(testNowMs+1, testNowMs+2, testNowMs+3)
	if err := ctl.AirPlayPlaybackStart(); err != nil {
		t.Fatal(err)
	}
	wantEvents := []string{
		`{"version":1,"id":"t-1","occurredAtMs":1797076795000,"kind":"airplay","outcome":"started"}`,
		`{"version":1,"id":"t-2","occurredAtMs":1797076795000,"kind":"command","outcome":"succeeded"}`,
	}
	finalState := `{"version":1,"observedAtMs":*,"airPlayPlaying":true,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false,"lastCommand":{"atMs":1797076795000,"ok":true}}`
	var events []string
	lastMs := int64(testNowMs)
	for last := ""; len(events) < len(wantEvents) || last != finalState; {
		m := s.next(t)
		switch {
		case m.Topic == EventTopic && !m.Retain && m.QoS == 1:
			events = append(events, string(m.Payload))
		case m.Topic == StateTopic && m.Retain && m.QoS == 1:
			var ms int64
			ms, last = observedAt(t, m.Payload)
			if ms <= lastMs || ms > testNowMs+3 {
				t.Fatalf("state at %d after %d: %s", ms, lastMs, m.Payload)
			}
			lastMs = ms
		default:
			t.Fatalf("unexpected publish %s retain=%t qos=%d: %s", m.Topic, m.Retain, m.QoS, m.Payload)
		}
	}
	if strings.Join(events, "\n") != strings.Join(wantEvents, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(events, "\n"), strings.Join(wantEvents, "\n"))
	}

	// A duplicate callback with no change publishes nothing.
	p.Observe(ctl.Status(), nil)
	s.expectNothing(t)
}

func TestPublisherRepublishesStateWhileQuiet(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	var tick atomic.Int64
	p.now = func() time.Time { return time.UnixMilli(testNowMs + tick.Add(1000)) }
	p.heartbeat = 20 * time.Millisecond
	stop := runPublisher(t, p)
	defer stop()

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	for i := 1; i <= 3; i++ {
		want := `{"version":1,"observedAtMs":17970768` + []string{"01", "02", "03"}[i-1] + `000,"airPlayPlaying":false,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false}`
		s.expect(t, StateTopic, true, want)
	}
}

func TestPublisherDropsEventsWhileDisconnectedAndResendsSnapshotOnReconnect(t *testing.T) {
	broker := newFakeBroker()
	broker.refuse.Store(true)
	p := newTestPublisher(broker)
	clk := useClock(p, testNowMs)
	stop := runPublisher(t, p)
	defer stop()

	for broker.attempts.Load() < 3 {
		time.Sleep(time.Millisecond)
	}
	at := time.UnixMilli(testNowMs - 1000)
	p.Observe(controller.Status{AirPlayPlaying: true}, []controller.Event{{Kind: "airplay", Outcome: "started", At: at}})
	broker.refuse.Store(false)

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	playing := `{"version":1,"observedAtMs":1797076800000,"airPlayPlaying":true,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false}`
	s.expect(t, StateTopic, true, playing)
	s.expectNothing(t)

	// The broker drops the connection: no replay, a fresh snapshot instead.
	clk.set(testNowMs + 1)
	s.conn.Close()
	s = broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800001,"airPlayPlaying":true,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false}`)
	s.expectNothing(t)
}

func TestObserveNeverBlocksOnStalledBroker(t *testing.T) {
	broker := newFakeBroker()
	broker.stall.Store(true) // no PUBACK ever
	p := newTestPublisher(broker)
	stop := runPublisher(t, p)
	defer stop()

	first := broker.session(t)
	first.expectTopic(t, AvailabilityTopic)
	start := time.Now()
	for i := range 1000 {
		p.Observe(controller.Status{AirPlayPlaying: i%2 == 0}, []controller.Event{{Kind: "airplay", Outcome: "started", At: start}})
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("1000 Observe calls took %s with a stalled broker", d)
	}
	p.mu.Lock()
	queued := len(p.events)
	p.mu.Unlock()
	if queued > maxQueuedEvents {
		t.Fatalf("queued %d events, want at most %d", queued, maxQueuedEvents)
	}

	// The unacknowledged publish times out; the connection is dropped
	// without DISCONNECT, so a broker would send the will, and a new one starts.
	broker.session(t)
	first.expectDroppedWithoutDisconnect(t)
}

// Regression: a timer cancellation and a fast command result in one
// millisecond, with changes landing while publishes await their PUBACK.
// Each state carries the time it was sampled, the newest status wins, and
// no two changed states share a millisecond. Every event is kept.
func TestPublisherNeverSendsTwoStatesInOneMillisecond(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	clk := useClock(p, testNowMs)
	offAt := time.UnixMilli(testNowMs + 180000)
	p.state = stateOf(controller.Status{PowerOffPending: true, PowerOffAt: &offAt})
	stop := runPublisher(t, p)
	defer stop()

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800000,"airPlayPlaying":false,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":true,"powerOffAtMs":1797076980000}`)

	at := time.UnixMilli(testNowMs + 1)
	done := &controller.LastCommand{At: at, OK: true}
	broker.held.Store(true)
	clk.set(testNowMs + 1)
	p.Observe(controller.Status{AirPlayPlaying: true}, []controller.Event{{Kind: "airplay", Outcome: "started", At: at}})
	s.expect(t, EventTopic, false, `{"version":1,"id":"t-1","occurredAtMs":1797076800001,"kind":"airplay","outcome":"started"}`)
	// The command completes while that event awaits its PUBACK: the state
	// is sampled after the event, so it already holds the result.
	p.Observe(controller.Status{AirPlayPlaying: true, LastCommand: done}, []controller.Event{{Kind: "command", Outcome: "succeeded", At: at}})
	broker.release <- struct{}{}
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800001,"airPlayPlaying":true,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false,"lastCommand":{"atMs":1797076800001,"ok":true}}`)

	// Playback stops in the same millisecond, while that state awaits its
	// PUBACK. It waits for the clock to move, then goes out as sampled.
	off2 := time.UnixMilli(testNowMs + 180001)
	p.Observe(controller.Status{PowerOffPending: true, PowerOffAt: &off2, LastCommand: done}, []controller.Event{{Kind: "airplay", Outcome: "stopped", At: at}})
	clk.set(testNowMs+1, testNowMs+2)
	broker.held.Store(false)
	broker.release <- struct{}{}
	s.expect(t, EventTopic, false, `{"version":1,"id":"t-2","occurredAtMs":1797076800001,"kind":"command","outcome":"succeeded"}`)
	s.expect(t, EventTopic, false, `{"version":1,"id":"t-3","occurredAtMs":1797076800001,"kind":"airplay","outcome":"stopped"}`)
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800002,"airPlayPlaying":false,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":true,"powerOffAtMs":1797076980001,"lastCommand":{"atMs":1797076800001,"ok":true}}`)
	s.expectNothing(t)
}

func TestPublisherWaitsOnAFrozenClockWithoutSpinning(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	clk := useClock(p, testNowMs)
	stop := runPublisher(t, p)
	defer stop()

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	s.expectTopic(t, StateTopic)
	playing := controller.Status{AirPlayPlaying: true}
	p.Observe(playing, nil)
	s.expectNothing(t)
	if n := clk.readCount(); n != 3 { // first state, the change, one retry
		t.Fatalf("clock read %d times while frozen, want 3", n)
	}

	clk.set(testNowMs + 1)
	p.Observe(playing, nil)
	s.expect(t, StateTopic, true, `{"version":1,"observedAtMs":1797076800001,"airPlayPlaying":true,"bluetoothConnected":false,"bluetoothPlaying":false,"powerOffPending":false}`)
}

func TestStopDoesNotWaitForQueuedEvents(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	stop := runPublisher(t, p)

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	s.expectTopic(t, StateTopic)
	broker.ackDelay.Store(int64(100 * time.Millisecond)) // slow, within the timeout
	var events []controller.Event
	for range maxQueuedEvents {
		events = append(events, controller.Event{Kind: "airplay", Outcome: "started", At: time.UnixMilli(testNowMs)})
	}
	p.Observe(controller.Status{}, events)
	s.expectTopic(t, EventTopic)
	start := time.Now()
	stop()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("stop took %s behind %d slow PUBACKs", d, maxQueuedEvents)
	}
	for m := s.next(t); m.Topic != AvailabilityTopic; m = s.next(t) {
	}
	select {
	case <-s.disconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("no DISCONNECT after an acknowledged offline")
	}
}

func TestStopKeepsTheWillWhenOfflineIsNotAcknowledged(t *testing.T) {
	broker := newFakeBroker()
	p := newTestPublisher(broker)
	stop := runPublisher(t, p)

	s := broker.session(t)
	s.expect(t, AvailabilityTopic, true, "online")
	s.expectTopic(t, StateTopic)
	broker.stall.Store(true)
	stop()
	s.expect(t, AvailabilityTopic, true, "offline")
	s.expectDroppedWithoutDisconnect(t)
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

func newTestPublisher(b *fakeBroker) *Publisher {
	p := New(Options{Broker: "127.0.0.1:1883", Username: "onkyoctl", Password: []byte("secret")})
	p.dial = b.dial
	useClock(p, testNowMs)
	p.idPrefix = "t"
	p.timeout = 300 * time.Millisecond
	p.minBackoff, p.maxBackoff = time.Millisecond, 5*time.Millisecond
	return p
}

func runPublisher(t *testing.T, p *Publisher) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		p.Run(ctx)
		close(done)
	}()
	var stopped bool
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
	}
	t.Cleanup(stop)
	return stop
}

// testClock returns its readings in order, then repeats the last one.
type testClock struct {
	mu    sync.Mutex
	ms    []int64
	reads int
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	ms := c.ms[0]
	if len(c.ms) > 1 {
		c.ms = c.ms[1:]
	}
	return time.UnixMilli(ms)
}

func (c *testClock) set(ms ...int64) {
	c.mu.Lock()
	c.ms = ms
	c.mu.Unlock()
}

func (c *testClock) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// useClock gives p a test clock starting at the given readings.
func useClock(p *Publisher, ms ...int64) *testClock {
	c := &testClock{ms: ms}
	p.mu.Lock() // p.now is read under p.mu
	p.now = c.now
	p.mu.Unlock()
	return c
}

var observedAtRE = regexp.MustCompile(`"observedAtMs":(\d+)`)

// observedAt splits a state payload into its time and the rest, with the
// time replaced by *.
func observedAt(t *testing.T, payload []byte) (int64, string) {
	t.Helper()
	m := observedAtRE.FindSubmatch(payload)
	if m == nil {
		t.Fatalf("no observedAtMs in %s", payload)
	}
	ms, _ := strconv.ParseInt(string(m[1]), 10, 64)
	return ms, observedAtRE.ReplaceAllString(string(payload), `"observedAtMs":*`)
}

// fakeBroker accepts in-memory connections and acknowledges QoS 1
// publishes, using paho's packet codec. It is enough to observe the
// publisher, not a broker.
type fakeBroker struct {
	sessions chan *fakeSession
	attempts atomic.Int64
	refuse   atomic.Bool
	stall    atomic.Bool // never PUBACK
	held     atomic.Bool // PUBACK only on release
	release  chan struct{}
	ackDelay atomic.Int64 // nanoseconds before each PUBACK
}

type fakeSession struct {
	conn         net.Conn
	connect      *packets.Connect
	msgs         chan *packets.Publish
	disconnected chan struct{}
	closed       chan struct{}
}

func newFakeBroker() *fakeBroker {
	return &fakeBroker{sessions: make(chan *fakeSession, 8), release: make(chan struct{}, 1)}
}

func (b *fakeBroker) dial(ctx context.Context) (net.Conn, error) {
	b.attempts.Add(1)
	if b.refuse.Load() {
		return nil, errors.New("connection refused")
	}
	client, server := net.Pipe()
	go b.serve(server)
	return client, nil
}

func (b *fakeBroker) serve(conn net.Conn) {
	s := &fakeSession{conn: conn, msgs: make(chan *packets.Publish, 2048), disconnected: make(chan struct{}), closed: make(chan struct{})}
	defer close(s.closed)
	defer conn.Close()
	cp, err := packets.ReadPacket(conn)
	if err != nil {
		return
	}
	s.connect = cp.Content.(*packets.Connect)
	if _, err := packets.NewControlPacket(packets.CONNACK).WriteTo(conn); err != nil {
		return
	}
	b.sessions <- s
	for {
		cp, err := packets.ReadPacket(conn)
		if err != nil {
			return
		}
		switch pkt := cp.Content.(type) {
		case *packets.Publish:
			// Decide how to acknowledge this packet before the test sees it
			// and sets the behavior for the next one.
			acknowledge := pkt.QoS == 1 && !b.stall.Load()
			held, delay := b.held.Load(), time.Duration(b.ackDelay.Load())
			s.msgs <- pkt
			if acknowledge {
				time.Sleep(delay)
				if held {
					select {
					case <-b.release:
					case <-time.After(2 * time.Second):
						return
					}
				}
				ack := packets.NewControlPacket(packets.PUBACK)
				ack.Content.(*packets.Puback).PacketID = pkt.PacketID
				ack.WriteTo(conn)
			}
		case *packets.Pingreq:
			packets.NewControlPacket(packets.PINGRESP).WriteTo(conn)
		case *packets.Disconnect:
			close(s.disconnected)
			return
		}
	}
}

func (b *fakeBroker) session(t *testing.T) *fakeSession {
	t.Helper()
	select {
	case s := <-b.sessions:
		return s
	case <-time.After(2 * time.Second):
		t.Fatal("no connection")
		return nil
	}
}

func (s *fakeSession) next(t *testing.T) *packets.Publish {
	t.Helper()
	select {
	case m := <-s.msgs:
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("no publish")
		return nil
	}
}

func (s *fakeSession) expectTopic(t *testing.T, topic string) *packets.Publish {
	t.Helper()
	m := s.next(t)
	if m.Topic != topic {
		t.Fatalf("publish to %s (%s), want %s", m.Topic, m.Payload, topic)
	}
	return m
}

func (s *fakeSession) expect(t *testing.T, topic string, retain bool, payload string) {
	t.Helper()
	m := s.expectTopic(t, topic)
	if m.Retain != retain || m.QoS != 1 || string(m.Payload) != payload {
		t.Fatalf("publish %s retain=%t qos=%d:\n%s\nwant retain=%t qos=1:\n%s", m.Topic, m.Retain, m.QoS, m.Payload, retain, payload)
	}
}

// expectDroppedWithoutDisconnect checks the client closed the connection
// without DISCONNECT, so a broker would send the will.
func (s *fakeSession) expectDroppedWithoutDisconnect(t *testing.T) {
	t.Helper()
	select {
	case <-s.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("connection still open")
	}
	select {
	case <-s.disconnected:
		t.Fatal("session ended with DISCONNECT, which suppresses the will")
	default:
	}
}

func (s *fakeSession) expectNothing(t *testing.T) {
	t.Helper()
	select {
	case m := <-s.msgs:
		t.Fatalf("unexpected publish %s: %s", m.Topic, m.Payload)
	case <-time.After(50 * time.Millisecond):
	}
}
