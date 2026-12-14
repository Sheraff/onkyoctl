// Package mqttpub publishes controller state and best-effort notifications
// to a local MQTT 5 broker. AutoPaho handles connections and keepalive.
package mqttpub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"onkyoctl/service/internal/controller"
)

const (
	StateTopic        = "onkyoctl/state"
	AvailabilityTopic = "onkyoctl/availability"
	EventTopic        = "onkyoctl/event"

	clientID  = "onkyoctl"
	heartbeat = 30 * time.Second
	timeout   = 5 * time.Second // dial, CONNACK and each write
)

type Options struct {
	Broker   string // IP:port, validated by config
	Username string
	Password []byte
	Logger   *log.Logger
}

type Publisher struct {
	opts Options
	up   chan struct{} // a connection came up

	// changed holds at most one pending change: the events of one Observe
	// call. When it is full, later events are dropped, but the state below
	// is still replaced, so the pending change publishes the latest state.
	changed chan []controller.Event

	mu    sync.Mutex
	state stateMessage
}

type stateMessage struct {
	Version            int            `json:"version"`
	ObservedAtMs       int64          `json:"observedAtMs"`
	AirPlayPlaying     bool           `json:"airPlayPlaying"`
	BluetoothConnected bool           `json:"bluetoothConnected"`
	BluetoothPlaying   bool           `json:"bluetoothPlaying"`
	PowerOffPending    bool           `json:"powerOffPending"`
	PowerOffAtMs       int64          `json:"powerOffAtMs,omitzero"`
	LastCommand        commandMessage `json:"lastCommand,omitzero"`
}

type commandMessage struct {
	AtMs int64 `json:"atMs"`
	OK   bool  `json:"ok"`
}

type eventMessage struct {
	Version      int    `json:"version"`
	OccurredAtMs int64  `json:"occurredAtMs"`
	Kind         string `json:"kind"`
	Outcome      string `json:"outcome"`
}

func New(opts Options) *Publisher {
	if opts.Logger == nil {
		opts.Logger = log.New(io.Discard, "", 0)
	}
	return &Publisher{
		opts:    opts,
		up:      make(chan struct{}, 1),
		changed: make(chan []controller.Event, 1),
		state:   stateMessage{Version: 1},
	}
}

// Observe implements controller.Observer. It runs under the controller lock,
// so it only records the latest state and hands the events off without
// waiting. The controller builds a fresh events slice for every call.
func (p *Publisher) Observe(status controller.Status, events []controller.Event) {
	p.mu.Lock()
	p.state = stateOf(status)
	p.mu.Unlock()
	select {
	case p.changed <- events:
	default: // a change is already pending and will carry this state
	}
}

func (p *Publisher) currentState() stateMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

func stateOf(s controller.Status) stateMessage {
	m := stateMessage{
		Version:            1,
		AirPlayPlaying:     s.AirPlayPlaying,
		BluetoothConnected: s.BluetoothConnected,
		BluetoothPlaying:   s.BluetoothPlaying,
		PowerOffPending:    s.PowerOffPending,
	}
	if s.PowerOffPending && s.PowerOffAt != nil {
		m.PowerOffAtMs = s.PowerOffAt.UnixMilli()
	}
	if s.LastCommand != nil {
		m.LastCommand = commandMessage{AtMs: s.LastCommand.At.UnixMilli(), OK: s.LastCommand.OK}
	}
	return m
}

func eventOf(e controller.Event) eventMessage {
	return eventMessage{Version: 1, OccurredAtMs: e.At.UnixMilli(), Kind: e.Kind, Outcome: e.Outcome}
}

func (p *Publisher) config() autopaho.ClientConfig {
	return autopaho.ClientConfig{
		ServerUrls:                    []*url.URL{{Scheme: "mqtt", Host: p.opts.Broker}},
		KeepAlive:                     30,
		CleanStartOnInitialConnection: true,
		ConnectTimeout:                timeout,
		ConnectUsername:               p.opts.Username,
		ConnectPassword:               p.opts.Password,
		WillMessage: &paho.WillMessage{
			Topic: AvailabilityTopic, Payload: []byte("offline"), QoS: 1, Retain: true,
		},
		// A normal stop still asks the broker to publish the offline will.
		DisconnectPacketBuilder: func() *paho.Disconnect {
			return &paho.Disconnect{ReasonCode: packets.DisconnectDisconnectWithWillMessage}
		},
		// Dial directly so the private connection never goes through a proxy.
		AttemptConnection: func(ctx context.Context, _ autopaho.ClientConfig, u *url.URL) (net.Conn, error) {
			d := net.Dialer{Timeout: timeout}
			conn, err := d.DialContext(ctx, "tcp", u.Host)
			if err != nil {
				return nil, err
			}
			return &boundedConn{Conn: conn}, nil
		},
		OnConnectionUp: func(*autopaho.ConnectionManager, *paho.Connack) {
			p.opts.Logger.Printf("mqtt: connected to %s", p.opts.Broker)
			select {
			case p.up <- struct{}{}:
			default:
			}
		},
		OnConnectionDown: func() bool {
			p.opts.Logger.Printf("mqtt: connection to %s lost", p.opts.Broker)
			return true // keep reconnecting
		},
		ClientConfig: paho.ClientConfig{ClientID: clientID},
	}
}

// Run publishes until ctx is done, then disconnects with the offline will.
func (p *Publisher) Run(ctx context.Context) {
	cm, err := autopaho.NewConnection(ctx, p.config())
	if err != nil {
		p.opts.Logger.Printf("mqtt: %v", err)
		return
	}
	// QoS 0, no retries. The next change, connection or tick refreshes state.
	publish := func(topic string, retain bool, payload []byte) {
		_, _ = cm.Publish(ctx, &paho.Publish{Topic: topic, Retain: retain, Payload: payload})
	}
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-cm.Done():
			return
		case <-p.up:
			publish(AvailabilityTopic, true, []byte("online"))
		case events := <-p.changed:
			for _, e := range events {
				payload, _ := json.Marshal(eventOf(e))
				publish(EventTopic, false, payload)
			}
		case <-tick.C:
		}
		state := p.currentState()
		state.ObservedAtMs = time.Now().UnixMilli()
		payload, _ := json.Marshal(state)
		publish(StateTopic, true, payload)
	}
}

// boundedConn bounds every write, so a stalled broker cannot hold the
// publisher or shutdown indefinitely. paho locks a connection that is a
// sync.Locker around each packet, which keeps concurrent packets whole.
type boundedConn struct {
	net.Conn
	sync.Mutex
}

func (c *boundedConn) Write(b []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(timeout))
	return c.Conn.Write(b)
}

// ReadPasswordFile reads a broker password from a private file: a regular
// file owned by the daemon's user with mode 0600 or 0400 and a single link,
// opened without following symlinks. One trailing newline is ignored.
func ReadPasswordFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || (info.Mode() != 0o600 && info.Mode() != 0o400) || int(st.Uid) != os.Geteuid() || st.Nlink != 1 {
		return nil, fmt.Errorf("%s must be a regular file owned by this user, mode 0600 or 0400, with one link", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 1025))
	if err != nil {
		return nil, err
	}
	password := bytes.TrimSuffix(data, []byte("\n"))
	if len(data) > 1024 || len(password) == 0 || bytes.ContainsAny(password, "\x00\r\n") {
		return nil, fmt.Errorf("%s must hold one non-empty line of at most 1024 bytes", path)
	}
	return password, nil
}
