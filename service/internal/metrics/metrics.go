// Package metrics exposes aggregate command execution counts and durations
// as Prometheus text 0.0.4 on an opt-in loopback listener.
//
// It holds only process-lifetime totals. It never keeps a history of
// commands, their names, codes, times, sources or error text; the daemon's
// status already reports the latest command and current playback state.
package metrics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// ContentType is the exact media type of the exposition.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

// durationBuckets are the fixed upper bounds, in seconds, of
// command_execution_duration_seconds. A send waits up to 3 seconds plus its
// gaps for the controller to reply, and the first one after a serial
// (re)open also waits for the Arduino to boot.
var durationBuckets = [...]float64{0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// Recorder accumulates completed command executions. It is safe for
// concurrent use.
type Recorder struct {
	startTime float64

	mu        sync.Mutex
	succeeded uint64
	failed    uint64
	buckets   [len(durationBuckets)]uint64 // non-cumulative counts per bound
	count     uint64
	sum       float64
}

// NewRecorder returns an empty Recorder for a process started at start.
func NewRecorder(start time.Time) *Recorder {
	return &Recorder{startTime: float64(start.UnixMilli()) / 1000}
}

// ObserveCommand records one completed command execution and its duration.
// Negative durations count as zero.
func (r *Recorder) ObserveCommand(ok bool, duration time.Duration) {
	seconds := duration.Seconds()
	if !(seconds > 0) {
		seconds = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ok {
		r.succeeded++
	} else {
		r.failed++
	}
	for i, bound := range durationBuckets {
		if seconds <= bound {
			r.buckets[i]++
			break
		}
	}
	r.count++
	r.sum += seconds
}

// Exposition returns the current metrics in Prometheus text format 0.0.4.
func (r *Recorder) Exposition() []byte {
	r.mu.Lock()
	succeeded, failed := r.succeeded, r.failed
	buckets, count, sum := r.buckets, r.count, r.sum
	r.mu.Unlock()

	var b bytes.Buffer
	b.WriteString("# HELP process_start_time_seconds Start time of the onkyoctl daemon since the Unix epoch in seconds.\n")
	b.WriteString("# TYPE process_start_time_seconds gauge\n")
	writeSample(&b, "process_start_time_seconds", "", r.startTime)

	b.WriteString("# HELP command_executions_total Completed RI command executions since the daemon started, by result.\n")
	b.WriteString("# TYPE command_executions_total counter\n")
	writeSample(&b, "command_executions_total", `result="success"`, float64(succeeded))
	writeSample(&b, "command_executions_total", `result="failure"`, float64(failed))

	b.WriteString("# HELP command_execution_duration_seconds Duration of completed RI command executions, including failures.\n")
	b.WriteString("# TYPE command_execution_duration_seconds histogram\n")
	var cumulative uint64
	for i, bound := range durationBuckets {
		cumulative += buckets[i]
		writeSample(&b, "command_execution_duration_seconds_bucket", `le="`+formatFloat(bound)+`"`, float64(cumulative))
	}
	writeSample(&b, "command_execution_duration_seconds_bucket", `le="+Inf"`, float64(count))
	writeSample(&b, "command_execution_duration_seconds_sum", "", sum)
	writeSample(&b, "command_execution_duration_seconds_count", "", float64(count))
	return b.Bytes()
}

func writeSample(b *bytes.Buffer, name, labels string, value float64) {
	b.WriteString(name)
	if labels != "" {
		b.WriteString("{" + labels + "}")
	}
	b.WriteByte(' ')
	b.WriteString(formatFloat(value))
	b.WriteByte('\n')
}

func formatFloat(v float64) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		v = 0
	}
	if v == 0 {
		return "0"
	}
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ServeHTTP answers GET /metrics with the exposition.
func (r *Recorder) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/metrics" {
		http.NotFound(w, req)
		return
	}
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body := r.Exposition()
	h := w.Header()
	h.Set("Content-Type", ContentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// Server is a running metrics listener.
type Server struct {
	srv  *http.Server
	ln   net.Listener
	done chan struct{}
}

// Listen binds 127.0.0.1:port and serves handler until Shutdown. The port
// must be between 1 and 65535.
func Listen(port int, handler http.Handler) (*Server, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("metrics port %d is outside 1-65535", port)
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	s := &Server{
		srv: &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: 2 * time.Second,
			ReadTimeout:       5 * time.Second,
			WriteTimeout:      5 * time.Second,
			IdleTimeout:       5 * time.Second,
			MaxHeaderBytes:    8 << 10,
		},
		ln:   ln,
		done: make(chan struct{}),
	}
	s.srv.SetKeepAlivesEnabled(false)
	go func() {
		defer close(s.done)
		_ = s.srv.Serve(ln)
	}()
	return s, nil
}

// Addr returns the bound address.
func (s *Server) Addr() net.Addr {
	return s.ln.Addr()
}

// Shutdown stops accepting scrapes, waits for in-flight ones until ctx ends,
// then closes any that remain.
func (s *Server) Shutdown(ctx context.Context) error {
	err := s.srv.Shutdown(ctx)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		_ = s.srv.Close()
	}
	<-s.done
	return err
}
