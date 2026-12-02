package serialri

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFormatSequenceCanonicalizes(t *testing.T) {
	line, err := FormatSequence(1000, []string{"0xd9", "0X020"})
	if err != nil {
		t.Fatalf("FormatSequence returned error: %v", err)
	}
	if line != "SEQ 1000 0x0D9 0x020\n" {
		t.Fatalf("line = %q", line)
	}
}

func TestFormatSequenceRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gapMS int
		codes []string
	}{
		{name: "no codes", gapMS: 0, codes: nil},
		{name: "bad code", gapMS: 0, codes: []string{"123"}},
		{name: "zero gap multi", gapMS: 0, codes: []string{"0x0D9", "0x020"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := FormatSequence(tc.gapMS, tc.codes); err == nil {
				t.Fatalf("FormatSequence succeeded, want error")
			}
		})
	}
}

func TestClientSendSequenceWaitsForOK(t *testing.T) {
	fake := newFakePort("READY onkyo-ri seq-v1 safe=0\n", "OK SEQ 0 0x02F\n")
	client := New(Options{
		Device:    "/dev/fake",
		Baud:      115200,
		OpenDelay: 50 * time.Millisecond,
		Opener: func(string, int) (Port, error) {
			return fake, nil
		},
		ResponseTimeout: func(int, int) time.Duration { return 50 * time.Millisecond },
	})

	if err := client.SendSequence(context.Background(), 0, []string{"0x02f"}); err != nil {
		t.Fatalf("SendSequence returned error: %v", err)
	}
	if got := fake.Written(); got != "SEQ 0 0x02F\n" {
		t.Fatalf("written = %q", got)
	}
}

func TestClientReturnsArduinoError(t *testing.T) {
	fake := newFakePort("READY onkyo-ri seq-v1 safe=0\n", "ERR BAD_CODE 0x1234\n")
	client := New(Options{
		Device:    "/dev/fake",
		Baud:      115200,
		OpenDelay: 50 * time.Millisecond,
		Opener: func(string, int) (Port, error) {
			return fake, nil
		},
		ResponseTimeout: func(int, int) time.Duration { return 50 * time.Millisecond },
	})

	err := client.SendSequence(context.Background(), 0, []string{"0x02F"})
	if err == nil || !strings.Contains(err.Error(), "ERR BAD_CODE") {
		t.Fatalf("err = %v, want Arduino error", err)
	}
}

func TestClientTimesOutWaitingForResponse(t *testing.T) {
	fake := newFakePort("READY onkyo-ri seq-v1 safe=0\n")
	client := New(Options{
		Device:    "/dev/fake",
		Baud:      115200,
		OpenDelay: 50 * time.Millisecond,
		Opener: func(string, int) (Port, error) {
			return fake, nil
		},
		ResponseTimeout: func(int, int) time.Duration { return 15 * time.Millisecond },
	})

	err := client.SendSequence(context.Background(), 0, []string{"0x02F"})
	if err == nil || !strings.Contains(err.Error(), ErrTimeout.Error()) {
		t.Fatalf("err = %v, want timeout", err)
	}
}

func TestClientRequiresReadyBeforeSending(t *testing.T) {
	fake := newFakePort()
	client := New(Options{
		Device:    "/dev/fake",
		Baud:      115200,
		OpenDelay: 15 * time.Millisecond,
		Opener: func(string, int) (Port, error) {
			return fake, nil
		},
		ResponseTimeout: func(int, int) time.Duration { return 15 * time.Millisecond },
	})

	err := client.SendSequence(context.Background(), 0, []string{"0x02F"})
	if err == nil || !strings.Contains(err.Error(), ErrReadyTimeout.Error()) {
		t.Fatalf("err = %v, want READY timeout", err)
	}
	if got := fake.Written(); got != "" {
		t.Fatalf("written = %q, want no command before READY", got)
	}
}

func TestClientRejectsUnsupportedReadyProtocol(t *testing.T) {
	fake := newFakePort("READY onkyo-ri seq-v2 safe=0\n")
	client := New(Options{
		Device:    "/dev/fake",
		Baud:      115200,
		OpenDelay: 50 * time.Millisecond,
		Opener: func(string, int) (Port, error) {
			return fake, nil
		},
		ResponseTimeout: func(int, int) time.Duration { return 15 * time.Millisecond },
	})

	err := client.SendSequence(context.Background(), 0, []string{"0x02F"})
	if err == nil || !strings.Contains(err.Error(), ErrProtocolMismatch.Error()) {
		t.Fatalf("err = %v, want protocol mismatch", err)
	}
	if got := fake.Written(); got != "" {
		t.Fatalf("written = %q, want no command before supported READY", got)
	}
	st := client.Status()
	if st.Device != "/dev/fake" || st.ReadyBanner != "" || st.SafeMode != nil {
		t.Fatalf("Status after unsupported READY = %#v, want device only", st)
	}
}

func TestClientStatusCapturesDeviceReadyBannerAndSafeMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ready    string
		wantSafe bool
	}{
		{name: "safe=0", ready: "READY onkyo-ri seq-v1 safe=0", wantSafe: false},
		{name: "safe=1", ready: "READY onkyo-ri seq-v1 safe=1", wantSafe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			openCalls := 0
			fake := newFakePort(tc.ready+"\n", "OK SEQ 0 0x02F\n")
			client := New(Options{
				Device:    "/dev/serial/by-id/usb-Arduino-if00",
				Baud:      115200,
				OpenDelay: 50 * time.Millisecond,
				Opener: func(string, int) (Port, error) {
					openCalls++
					return fake, nil
				},
				ResponseTimeout: func(int, int) time.Duration { return 50 * time.Millisecond },
			})

			// Status before open must not open or probe the port.
			before := client.Status()
			if openCalls != 0 {
				t.Fatalf("openCalls = %d after Status(), want 0", openCalls)
			}
			if before.Device != "/dev/serial/by-id/usb-Arduino-if00" || before.ReadyBanner != "" || before.SafeMode != nil {
				t.Fatalf("Status before open = %#v", before)
			}

			if err := client.SendSequence(context.Background(), 0, []string{"0x02F"}); err != nil {
				t.Fatalf("SendSequence returned error: %v", err)
			}

			after := client.Status()
			if after.Device != "/dev/serial/by-id/usb-Arduino-if00" {
				t.Fatalf("Device = %q, want /dev/serial/by-id/usb-Arduino-if00", after.Device)
			}
			if after.ReadyBanner != tc.ready {
				t.Fatalf("ReadyBanner = %q, want %q", after.ReadyBanner, tc.ready)
			}
			if after.SafeMode == nil || *after.SafeMode != tc.wantSafe {
				t.Fatalf("SafeMode = %v, want %t", after.SafeMode, tc.wantSafe)
			}

			// Mutating returned pointer must not affect internal state.
			*after.SafeMode = !tc.wantSafe
			again := client.Status()
			if again.SafeMode == nil || *again.SafeMode != tc.wantSafe {
				t.Fatalf("internal SafeMode mutated: got %v, want %t", again.SafeMode, tc.wantSafe)
			}

			// Closing the port (e.g. on Close or I/O error) clears the stale READY banner.
			if err := client.Close(); err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
			closed := client.Status()
			if closed.Device != "/dev/serial/by-id/usb-Arduino-if00" || closed.ReadyBanner != "" || closed.SafeMode != nil {
				t.Fatalf("Status after Close = %#v, want cleared banner and safe mode", closed)
			}
		})
	}
}

func TestClientStatusClearsReadyBannerOnSendError(t *testing.T) {
	fake := newFakePort("READY onkyo-ri seq-v1 safe=1\n", "OK SEQ 0 0x02F\n")
	client := New(Options{
		Device:          "/dev/serial/by-id/usb-Arduino-if00",
		Baud:            115200,
		OpenDelay:       50 * time.Millisecond,
		Opener:          func(string, int) (Port, error) { return fake, nil },
		ResponseTimeout: func(int, int) time.Duration { return 20 * time.Millisecond },
	})

	if err := client.SendSequence(context.Background(), 0, []string{"0x02F"}); err != nil {
		t.Fatalf("first SendSequence returned error: %v", err)
	}
	if st := client.Status(); st.SafeMode == nil || !*st.SafeMode {
		t.Fatalf("Status after first send = %#v, want safe=1", st)
	}

	// Second send times out (no response fed), closing the port and clearing READY state.
	if err := client.SendSequence(context.Background(), 0, []string{"0x02F"}); err == nil {
		t.Fatal("second SendSequence succeeded, want timeout error")
	}
	st := client.Status()
	if st.Device != "/dev/serial/by-id/usb-Arduino-if00" || st.ReadyBanner != "" || st.SafeMode != nil {
		t.Fatalf("Status after send error = %#v, want cleared READY state", st)
	}
}

func TestClientStatusDoesNotBlockWhileSendSequenceIsInFlight(t *testing.T) {
	openEntered := make(chan struct{})
	releaseOpen := make(chan struct{})
	fake := newFakePort()

	client := New(Options{
		Device:    "/dev/fake-blocking",
		Baud:      115200,
		OpenDelay: 2 * time.Second,
		Opener: func(string, int) (Port, error) {
			close(openEntered)
			<-releaseOpen
			return fake, nil
		},
		ResponseTimeout: func(int, int) time.Duration { return 2 * time.Second },
	})

	errCh := make(chan error, 1)
	go func() {
		errCh <- client.SendSequence(context.Background(), 0, []string{"0x02F"})
	}()

	select {
	case <-openEntered:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SendSequence to enter Opener")
	}

	// SendSequence now holds c.mu while blocked in Opener. Status() must return immediately.
	statusDone := make(chan Status, 1)
	go func() {
		statusDone <- client.Status()
	}()
	select {
	case st := <-statusDone:
		if st.Device != "/dev/fake-blocking" || st.ReadyBanner != "" || st.SafeMode != nil {
			t.Fatalf("Status while opening = %#v", st)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Status() blocked while SendSequence held port mutex in Opener")
	}

	// Unblock Opener; SendSequence now blocks waiting for READY and then OK.
	close(releaseOpen)
	fake.Feed("READY onkyo-ri seq-v1 safe=1\n")

	// Wait until READY banner is recorded while SendSequence is still blocked waiting for OK.
	deadline := time.Now().Add(time.Second)
	var midStatus Status
	for time.Now().Before(deadline) {
		midStatus = client.Status()
		if midStatus.ReadyBanner != "" {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if midStatus.ReadyBanner != readyLineSafeOn || midStatus.SafeMode == nil || !*midStatus.SafeMode {
		t.Fatalf("Status while waiting for OK = %#v, want safe=1 READY banner", midStatus)
	}

	// Finish the in-flight SendSequence.
	fake.Feed("OK SEQ 0 0x02F\n")
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("SendSequence returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SendSequence to finish")
	}
}

type fakePort struct {
	readCh  chan byte
	timeout time.Duration

	mu     sync.Mutex
	writes bytes.Buffer
	closed bool
}

func newFakePort(lines ...string) *fakePort {
	total := 128
	for _, line := range lines {
		total += len(line)
	}
	p := &fakePort{readCh: make(chan byte, total), timeout: time.Millisecond}
	for _, line := range lines {
		p.Feed(line)
	}
	return p
}

func (p *fakePort) Feed(line string) {
	for i := 0; i < len(line); i++ {
		p.readCh <- line[i]
	}
}

func (p *fakePort) Read(b []byte) (int, error) {
	p.mu.Lock()
	timeout := p.timeout
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return 0, context.Canceled
	}
	if timeout <= 0 {
		timeout = time.Millisecond
	}
	select {
	case value := <-p.readCh:
		b[0] = value
		return 1, nil
	case <-time.After(timeout):
		return 0, nil
	}
}

func (p *fakePort) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes.Write(b)
}

func (p *fakePort) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

func (p *fakePort) SetReadTimeout(timeout time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.timeout = timeout
	return nil
}

func (p *fakePort) Written() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.writes.String()
}
