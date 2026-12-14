// Package mqttpub publishes the controller's state and transitions to a
// local MQTT broker. It keeps one connection in its own goroutine and never
// blocks the controller: Observe only records the latest status and queues
// a bounded number of events while a connection is up.
package mqttpub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"onkyoctl/service/internal/controller"
)

const (
	StateTopic        = "onkyoctl/state"
	AvailabilityTopic = "onkyoctl/availability"
	EventTopic        = "onkyoctl/event"

	clientID        = "onkyoctl"
	maxQueuedEvents = 32
)

type Options struct {
	Broker   string // IP:port, validated by config
	Username string
	Password []byte
	Logger   *log.Logger
}

type Publisher struct {
	opts   Options
	logger *log.Logger
	now    func() time.Time
	dial   func(ctx context.Context) (net.Conn, error)

	heartbeat  time.Duration // republish an unchanged state this often
	timeout    time.Duration // dial, CONNACK, PUBACK and each write
	minBackoff time.Duration
	maxBackoff time.Duration

	idPrefix string
	wake     chan struct{}

	// stateMs is the ObservedAtMs of the last state sent; only Run uses it.
	// Readers keep one snapshot per millisecond, so a changed state is
	// never sent in the same millisecond as the previous one.
	stateMs int64

	mu        sync.Mutex
	state     stateMessage // ObservedAtMs is set when sampled
	events    []eventMessage
	accepting bool // events are queued only while connected
	dropped   int
	seq       uint64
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
	ID           string `json:"id"`
	OccurredAtMs int64  `json:"occurredAtMs"`
	Kind         string `json:"kind"`
	Outcome      string `json:"outcome"`
}

func New(opts Options) *Publisher {
	logger := opts.Logger
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	p := &Publisher{
		opts:       opts,
		logger:     logger,
		now:        time.Now,
		heartbeat:  30 * time.Second,
		timeout:    5 * time.Second,
		minBackoff: time.Second,
		maxBackoff: time.Minute,
		idPrefix:   strconv.FormatUint(rand.Uint64(), 36),
		wake:       make(chan struct{}, 1),
		state:      stateMessage{Version: 1},
	}
	p.dial = func(ctx context.Context) (net.Conn, error) {
		d := net.Dialer{Timeout: p.timeout}
		return d.DialContext(ctx, "tcp", opts.Broker)
	}
	return p
}

// Observe implements controller.Observer. It keeps only the latest status;
// events are dropped while disconnected, so none are replayed late.
func (p *Publisher) Observe(status controller.Status, events []controller.Event) {
	p.mu.Lock()
	p.state = stateOf(status)
	if p.accepting {
		for _, e := range events {
			if len(p.events) == maxQueuedEvents {
				p.dropped++
				continue
			}
			p.seq++
			p.events = append(p.events, eventMessage{
				Version:      1,
				ID:           p.idPrefix + "-" + strconv.FormatUint(p.seq, 10),
				OccurredAtMs: e.At.UnixMilli(),
				Kind:         e.Kind,
				Outcome:      e.Outcome,
			})
		}
	}
	p.mu.Unlock()
	select {
	case p.wake <- struct{}{}:
	default:
	}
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

// Run connects, publishes and reconnects with backoff until ctx is done,
// then marks the daemon offline and disconnects.
func (p *Publisher) Run(ctx context.Context) {
	backoff := p.minBackoff
	lastErr := ""
	for {
		connected, err := p.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = p.minBackoff
			lastErr = ""
		}
		if msg := err.Error(); msg != lastErr {
			p.logger.Printf("mqtt: %s; retrying with backoff", msg)
			lastErr = msg
		}
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		backoff = min(2*backoff, p.maxBackoff)
	}
}

func (p *Publisher) session(ctx context.Context) (bool, error) {
	conn, err := p.dial(ctx)
	if err != nil {
		return false, fmt.Errorf("connect %s: %w", p.opts.Broker, err)
	}
	client := paho.NewClient(paho.ClientConfig{
		Conn:          &lockedConn{Conn: conn, timeout: p.timeout},
		PacketTimeout: p.timeout,
	})
	receiveMax := uint16(1) // nothing is subscribed; keep paho's inbound buffer minimal
	connect := &paho.Connect{
		ClientID:   clientID,
		CleanStart: true,
		KeepAlive:  30,
		Properties: &paho.ConnectProperties{ReceiveMaximum: &receiveMax},
		WillMessage: &paho.WillMessage{
			Topic: AvailabilityTopic, Payload: []byte("offline"), QoS: 1, Retain: true,
		},
	}
	if p.opts.Username != "" {
		connect.Username, connect.UsernameFlag = p.opts.Username, true
	}
	if len(p.opts.Password) > 0 {
		connect.Password, connect.PasswordFlag = p.opts.Password, true
	}
	connectCtx, cancel := context.WithTimeout(ctx, p.timeout)
	_, err = client.Connect(connectCtx, connect)
	cancel()
	if err != nil {
		conn.Close()
		return false, fmt.Errorf("connect %s: %w", p.opts.Broker, err)
	}

	p.setAccepting(true)
	defer p.setAccepting(false)
	p.logger.Printf("mqtt: connected to %s", p.opts.Broker)

	err = p.publishLoop(ctx, client)
	if ctx.Err() != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = p.publish(stopCtx, client, AvailabilityTopic, true, []byte("offline"))
		cancel()
		if err == nil {
			client.Disconnect(&paho.Disconnect{ReasonCode: 0})
			return true, nil
		}
	}
	// Drop the connection without DISCONNECT so the broker sends the will.
	conn.Close()
	<-client.Done()
	return true, err
}

func (p *Publisher) publishLoop(ctx context.Context, client *paho.Client) error {
	if err := p.publish(ctx, client, AvailabilityTopic, true, []byte("online")); err != nil {
		return err
	}
	heartbeat := time.NewTimer(p.heartbeat)
	defer heartbeat.Stop()
	var sent stateMessage
	force := true // a fresh snapshot on every connection
	// settle fires once the clock may have left the last state's
	// millisecond; the newest state is then sampled again. It is armed at
	// most once per clock reading, so a frozen clock waits for the next
	// wake instead of spinning.
	var settle <-chan time.Time
	var settleFrom time.Time
	for {
		events, dropped := p.takeEvents()
		if dropped > 0 {
			p.logger.Printf("mqtt: dropped %d events while the queue was full", dropped)
		}
		for _, e := range events {
			payload, _ := json.Marshal(e)
			if err := p.publish(ctx, client, EventTopic, false, payload); err != nil {
				return err
			}
		}
		state, at := p.sample()
		if force || state != sent {
			switch ms := at.UnixMilli(); {
			case ms != p.stateMs:
				msg := state
				msg.ObservedAtMs = ms
				p.stateMs = ms // spent even if the publish fails: the broker may have it
				payload, _ := json.Marshal(msg)
				if err := p.publish(ctx, client, StateTopic, true, payload); err != nil {
					return err
				}
				sent, force, settle = state, false, nil
				heartbeat.Reset(p.heartbeat)
			case settle == nil && !at.Equal(settleFrom):
				settleFrom = at
				settle = time.After(time.UnixMilli(ms + 1).Sub(at))
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-client.Done():
			return errors.New("connection lost")
		case <-p.wake:
		case <-settle:
			settle = nil
		case <-heartbeat.C:
			force = true
		}
	}
}

func (p *Publisher) publish(ctx context.Context, client *paho.Client, topic string, retain bool, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err // paho may still send on a done context
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	_, err := client.Publish(ctx, &paho.Publish{Topic: topic, QoS: 1, Retain: retain, Payload: payload})
	if err != nil {
		return fmt.Errorf("publish %s: %w", topic, err)
	}
	return nil
}

func (p *Publisher) setAccepting(on bool) {
	p.mu.Lock()
	p.accepting = on
	p.events = nil
	p.dropped = 0
	p.mu.Unlock()
}

func (p *Publisher) takeEvents() ([]eventMessage, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	events, dropped := p.events, p.dropped
	p.events, p.dropped = nil, 0
	return events, dropped
}

// sample returns the latest state with the time it was read: nothing can
// change it between the two.
func (p *Publisher) sample() (stateMessage, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state, p.now()
}

// lockedConn bounds every write, so a stalled broker cannot hold the
// publisher (or shutdown) indefinitely. paho writes each packet in several
// writes and its pinger writes concurrently; it holds the Locker around a
// whole packet so packets never interleave.
type lockedConn struct {
	net.Conn
	sync.Mutex
	timeout time.Duration
}

func (c *lockedConn) Write(b []byte) (int, error) {
	c.Conn.SetWriteDeadline(time.Now().Add(c.timeout))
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
