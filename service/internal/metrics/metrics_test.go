package metrics

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var testStart = time.Unix(1797076800, 123_000_000)

func TestExpositionGolden(t *testing.T) {
	r := NewRecorder(testStart)
	r.ObserveCommand(true, 100*time.Millisecond) // exactly on a bound
	r.ObserveCommand(true, 101*time.Millisecond) // next bucket
	r.ObserveCommand(false, 3*time.Second)       // failures are timed too
	r.ObserveCommand(false, 31*time.Second)      // only +Inf
	r.ObserveCommand(true, -5*time.Millisecond)  // clamped to zero

	want := `# HELP process_start_time_seconds Start time of the onkyoctl daemon since the Unix epoch in seconds.
# TYPE process_start_time_seconds gauge
process_start_time_seconds 1797076800.123
# HELP command_executions_total Completed RI command executions since the daemon started, by result.
# TYPE command_executions_total counter
command_executions_total{result="success"} 3
command_executions_total{result="failure"} 2
# HELP command_execution_duration_seconds Duration of completed RI command executions, including failures.
# TYPE command_execution_duration_seconds histogram
command_execution_duration_seconds_bucket{le="0.1"} 2
command_execution_duration_seconds_bucket{le="0.25"} 3
command_execution_duration_seconds_bucket{le="0.5"} 3
command_execution_duration_seconds_bucket{le="1"} 3
command_execution_duration_seconds_bucket{le="2.5"} 3
command_execution_duration_seconds_bucket{le="5"} 4
command_execution_duration_seconds_bucket{le="10"} 4
command_execution_duration_seconds_bucket{le="30"} 4
command_execution_duration_seconds_bucket{le="+Inf"} 5
command_execution_duration_seconds_sum 34.201
command_execution_duration_seconds_count 5
`
	if got := string(r.Exposition()); got != want {
		t.Fatalf("exposition mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestEmptyExpositionReportsZeros(t *testing.T) {
	got := string(NewRecorder(testStart).Exposition())
	for _, line := range []string{
		`command_executions_total{result="success"} 0`,
		`command_executions_total{result="failure"} 0`,
		`command_execution_duration_seconds_bucket{le="+Inf"} 0`,
		`command_execution_duration_seconds_sum 0`,
		`command_execution_duration_seconds_count 0`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Fatalf("empty exposition missing %q:\n%s", line, got)
		}
	}
	checkWireRules(t, []byte(got))
}

func TestExpositionFollowsWireRules(t *testing.T) {
	r := NewRecorder(testStart)
	for i := range 1000 {
		r.ObserveCommand(i%3 != 0, time.Duration(i)*37*time.Millisecond)
	}
	checkWireRules(t, r.Exposition())
}

var (
	metricName = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	sampleLine = regexp.MustCompile(`^([a-z][a-z0-9_]*)(\{([a-z_]+)="([^"]+)"\})? (\S+)$`)
	labelValue = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)
	finiteNum  = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)
)

// checkWireRules applies the dashboard reader's limits for Prometheus text
// 0.0.4: final LF, # TYPE before each family's grouped samples, snake_case
// names, bounded label values, le only on buckets, finite decimal values
// without timestamps, and size, family and sample budgets.
func checkWireRules(t *testing.T, body []byte) {
	t.Helper()
	if len(body) == 0 || len(body) > 64<<10 || body[len(body)-1] != '\n' {
		t.Fatalf("body size %d or missing final LF", len(body))
	}
	types := map[string]string{}
	var current string
	samples := 0
	sc := bufio.NewScanner(bytes.NewReader(body))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "# HELP ") {
			continue
		}
		if strings.HasPrefix(line, "# TYPE ") {
			f := strings.Fields(line)
			if len(f) != 4 || !metricName.MatchString(f[2]) || len(f[2]) > 96 {
				t.Fatalf("bad TYPE line %q", line)
			}
			if _, dup := types[f[2]]; dup {
				t.Fatalf("family %s repeated", f[2])
			}
			switch f[3] {
			case "gauge", "counter", "histogram":
			default:
				t.Fatalf("type %q not allowed", f[3])
			}
			types[f[2]], current = f[3], f[2]
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("bad sample line %q", line)
		}
		samples++
		name, label, value, num := m[1], m[3], m[4], m[5]
		if !finiteNum.MatchString(num) {
			t.Fatalf("value %q is not a finite decimal", num)
		}
		switch types[current] {
		case "histogram":
			switch name {
			case current + "_bucket":
				if label != "le" {
					t.Fatalf("bucket without le: %q", line)
				}
				if value != "+Inf" && !finiteNum.MatchString(value) {
					t.Fatalf("bad le %q", value)
				}
				continue
			case current + "_sum", current + "_count":
			default:
				t.Fatalf("sample %q outside family %s", name, current)
			}
		case "gauge", "counter":
			if name != current {
				t.Fatalf("sample %q outside family %s", name, current)
			}
		default:
			t.Fatalf("sample before # TYPE: %q", line)
		}
		if label == "le" {
			t.Fatalf("le outside a bucket: %q", line)
		}
		if label != "" && !labelValue.MatchString(value) {
			t.Fatalf("bad label value %q", value)
		}
	}
	if len(types) > 64 || samples > 128 {
		t.Fatalf("%d families, %d samples", len(types), samples)
	}
}

func TestHandler(t *testing.T) {
	r := NewRecorder(testStart)
	r.ObserveCommand(true, time.Second)

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); ct != ContentType {
		t.Fatalf("Content-Type = %q", ct)
	}
	if ce := w.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("Content-Encoding = %q, want none", ce)
	}
	if !bytes.Equal(w.Body.Bytes(), r.Exposition()) {
		t.Fatalf("body differs from exposition")
	}

	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed},
		{http.MethodHead, "/metrics", http.StatusMethodNotAllowed},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/metrics/", http.StatusNotFound},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
	}
}

func TestListenRejectsPortsOutsideRange(t *testing.T) {
	for _, port := range []int{-1, 0, 65536} {
		if s, err := Listen(port, NewRecorder(testStart)); err == nil {
			s.Shutdown(context.Background())
			t.Fatalf("Listen(%d) succeeded", port)
		}
	}
}

func TestListenBindsLoopbackServesAndShutsDown(t *testing.T) {
	port := freePort(t)
	r := NewRecorder(testStart)
	s, err := Listen(port, r)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	addr, ok := s.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.Equal(net.IPv4(127, 0, 0, 1)) || addr.Port != port {
		t.Fatalf("Addr = %v, want 127.0.0.1:%d", s.Addr(), port)
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", port))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Uncompressed || !bytes.Equal(body, r.Exposition()) {
		t.Fatalf("status %d uncompressed %t body %q", resp.StatusCode, resp.Uncompressed, body)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if conn, err := net.DialTimeout("tcp", s.Addr().String(), time.Second); err == nil {
		conn.Close()
		t.Fatalf("still accepting after Shutdown")
	}
}

func TestListenBindFailureLeavesExistingListener(t *testing.T) {
	busy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer busy.Close()
	if s, err := Listen(busy.Addr().(*net.TCPAddr).Port, NewRecorder(testStart)); err == nil {
		s.Shutdown(context.Background())
		t.Fatalf("Listen on a busy port succeeded")
	}
}

func TestShutdownClosesStalledScrape(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
	})
	defer close(release)
	s, err := Listen(freePort(t), h)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	conn, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "GET /metrics HTTP/1.1\r\nHost: x\r\n\r\n")
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Shutdown(ctx) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Shutdown hung on a stalled scrape")
	}
}

func TestConcurrentObserveAndScrape(t *testing.T) {
	r := NewRecorder(testStart)
	const workers, each = 4, 250
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				r.ObserveCommand((w+i)%2 == 0, time.Duration(i)*time.Millisecond)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 200 {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
			checkWireRules(t, w.Body.Bytes())
		}
	}()
	wg.Wait()
	got := string(r.Exposition())
	for _, line := range []string{
		`command_executions_total{result="success"} 500`,
		`command_executions_total{result="failure"} 500`,
		`command_execution_duration_seconds_bucket{le="+Inf"} 1000`,
		`command_execution_duration_seconds_count 1000`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Fatalf("missing %q:\n%s", line, got)
		}
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}
