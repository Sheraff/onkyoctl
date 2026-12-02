package socketapi

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"onkyoctl/service/internal/controller"
)

func TestValidateRequest(t *testing.T) {
	valid := []Request{
		{Source: "airplay", Event: "playback-start"},
		{Source: "airplay", Event: "inactive"},
		{Source: "bluetooth", Event: "playback-start"},
		{Source: "bluetooth", Event: "inactive"},
		{Command: "wake"},
		{Command: "off"},
		{Command: "status"},
		{Command: "volume", Direction: "up", Steps: 1},
		{Command: "volume", Direction: "down", Steps: 20},
	}
	for _, req := range valid {
		if err := ValidateRequest(req); err != nil {
			t.Fatalf("ValidateRequest(%#v) returned error: %v", req, err)
		}
	}

	invalid := []Request{
		{},
		{Command: "bad"},
		{Command: "volume", Direction: "sideways", Steps: 1},
		{Command: "volume", Direction: "up"},
		{Command: "wake", Steps: 1},
		{Source: "airplay", Event: "inactive", Steps: 1},
		{Source: "airplay", Event: "connected"},
		{Source: "airplay", Event: "inactive", Command: "status"},
	}
	for _, req := range invalid {
		if err := ValidateRequest(req); err == nil {
			t.Fatalf("ValidateRequest(%#v) succeeded, want error", req)
		}
	}
}

func TestDispatchVolume(t *testing.T) {
	sender := &recordingSender{ch: make(chan sentSequence, 1)}
	ctl := controller.New(controller.Options{
		Sender: sender,

		VolumeUpCode:    "0x002",
		VolumeDownCode:  "0x003",
		VolumeStepGapMS: 50,
		MaxVolumeSteps:  40,
	})
	defer ctl.Close()
	server := NewServer("/tmp/unused.sock", ctl, nil)

	resp := server.Dispatch(Request{Command: "volume", Direction: "down", Steps: 3})
	if !resp.OK {
		t.Fatalf("volume response = %#v", resp)
	}
	seq := sender.wait(t)
	if seq.gapMS != 50 || !reflect.DeepEqual(seq.codes, []string{"0x003", "0x003", "0x003"}) {
		t.Fatalf("sequence = %#v, want volume down", seq)
	}
}

func TestDispatchStatus(t *testing.T) {
	ctl := controller.New(controller.Options{PowerOffDelay: time.Minute})
	defer ctl.Close()
	server := NewServer("/tmp/unused.sock", ctl, nil)

	if resp := server.Dispatch(Request{Source: "airplay", Event: "playback-start"}); !resp.OK {
		t.Fatalf("playback-start response = %#v", resp)
	}
	resp := server.Dispatch(Request{Command: "status"})
	if !resp.OK || resp.Status == nil {
		t.Fatalf("status response = %#v", resp)
	}
	if !resp.Status.AirPlayPlaying {
		t.Fatalf("AirPlayPlaying = false, want true")
	}
}

func TestServeSetsSocketMode(t *testing.T) {
	ctl := controller.New(controller.Options{PowerOffDelay: time.Minute})
	defer ctl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	socketPath := tempSocketPath(t)
	server := NewServer(socketPath, ctl, nil)
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Serve returned error: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("Serve did not stop")
		}
	})

	var lastMode os.FileMode
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		info, err := os.Stat(socketPath)
		if err == nil {
			lastMode = info.Mode().Perm()
			if lastMode == socketMode {
				return
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stat socket: %v", err)
		}

		select {
		case err := <-errCh:
			if err != nil {
				t.Fatalf("Serve returned before socket was ready: %v", err)
			}
			t.Fatal("Serve returned before socket was ready")
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("socket mode = %#o, want %#o", lastMode, socketMode)
}

func TestFormatStatusHuman(t *testing.T) {
	now := time.Date(2026, 12, 2, 16, 12, 0, 0, time.UTC)

	t.Run("no last command", func(t *testing.T) {
		got := formatStatusHuman(controller.Status{
			AirPlayPlaying:     true,
			BluetoothConnected: true,
		}, now)
		want := strings.Join([]string{
			"AirPlay:       playing",
			"Bluetooth:     connected, idle",
			"Power-off:     not pending",
			"Last command:  none",
		}, "\n") + "\n"
		if got != want {
			t.Fatalf("formatStatusHuman =\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("successful wake command", func(t *testing.T) {
		got := formatStatusHuman(controller.Status{
			BluetoothConnected: true,
			BluetoothPlaying:   true,
			LastCommand: &controller.LastCommand{
				Action: "wake",
				Codes:  []string{"0x0D9", "0x020"},
				At:     now.Add(-12 * time.Second),
				OK:     true,
			},
		}, now)
		want := strings.Join([]string{
			"AirPlay:       idle",
			"Bluetooth:     connected, playing",
			"Power-off:     not pending",
			"Last command:  wake (ok, 12s ago)",
		}, "\n") + "\n"
		if got != want {
			t.Fatalf("formatStatusHuman =\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("successful volume command with steps", func(t *testing.T) {
		got := formatStatusHuman(controller.Status{
			PowerOffPending: true,
			LastCommand: &controller.LastCommand{
				Action: "volume up",
				Codes:  []string{"0x002"},
				Steps:  3,
				At:     now.Add(-2*time.Minute - 5*time.Second),
				OK:     true,
			},
		}, now)
		want := strings.Join([]string{
			"AirPlay:       idle",
			"Bluetooth:     disconnected",
			"Power-off:     pending",
			"Last command:  volume up (3 steps, ok, 2m5s ago)",
		}, "\n") + "\n"
		if got != want {
			t.Fatalf("formatStatusHuman =\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("failed command with error", func(t *testing.T) {
		got := formatStatusHuman(controller.Status{
			LastCommand: &controller.LastCommand{
				Action: "volume down",
				Codes:  []string{"0x003"},
				Steps:  1,
				At:     now,
				OK:     false,
				Error:  "serial timeout",
			},
		}, now)
		want := strings.Join([]string{
			"AirPlay:       idle",
			"Bluetooth:     disconnected",
			"Power-off:     not pending",
			"Last command:  volume down (1 step, failed, just now: serial timeout)",
		}, "\n") + "\n"
		if got != want {
			t.Fatalf("formatStatusHuman =\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("public FormatStatusHuman wrapper", func(t *testing.T) {
		got := FormatStatusHuman(controller.Status{AirPlayPlaying: true})
		if !strings.Contains(got, "AirPlay:       playing\n") {
			t.Fatalf("FormatStatusHuman = %q, missing aligned AirPlay line", got)
		}
		if !strings.Contains(got, "Last command:  none\n") {
			t.Fatalf("FormatStatusHuman = %q, missing Last command line", got)
		}
	})
}

func TestSendFriendlyDialErrors(t *testing.T) {
	t.Run("missing socket", func(t *testing.T) {
		socketPath := tempSocketPath(t)
		_, err := Send(context.Background(), socketPath, Request{Command: "status"})
		if err == nil {
			t.Fatalf("Send succeeded on missing socket, want error")
		}
		if !errors.Is(err, os.ErrNotExist) || !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("error %v does not wrap ENOENT/ErrNotExist", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, socketPath) || !strings.Contains(msg, "is onkyo-controller.service running?") {
			t.Fatalf("error %q missing socket path or service hint", msg)
		}
	})

	t.Run("connection refused on stale socket", func(t *testing.T) {
		socketPath := tempSocketPath(t)
		ln, err := net.Listen("unix", socketPath)
		if err != nil {
			t.Fatalf("listen unix: %v", err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		if err := ln.Close(); err != nil {
			t.Fatalf("close unix listener: %v", err)
		}

		_, err = Send(context.Background(), socketPath, Request{Command: "status"})
		if err == nil {
			t.Fatalf("Send succeeded on stale socket, want error")
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("error %v does not wrap ECONNREFUSED", err)
		}
		msg := err.Error()
		if !strings.Contains(msg, socketPath) || !strings.Contains(msg, "is onkyo-controller.service running?") {
			t.Fatalf("error %q missing socket path or service hint", msg)
		}
	})

	t.Run("permission denied and generic dial errors", func(t *testing.T) {
		permErr := wrapDialError("/run/onkyoctl/onkyoctl.sock", syscall.EACCES)
		if !errors.Is(permErr, syscall.EACCES) || !errors.Is(permErr, os.ErrPermission) {
			t.Fatalf("permErr %v does not wrap EACCES/ErrPermission", permErr)
		}
		if !strings.Contains(permErr.Error(), "check permissions") {
			t.Fatalf("permErr %q missing permissions hint", permErr.Error())
		}

		other := errors.New("network down")
		otherErr := wrapDialError("/run/onkyoctl/onkyoctl.sock", other)
		if !errors.Is(otherErr, other) {
			t.Fatalf("otherErr %v does not wrap original error", otherErr)
		}
		if !strings.Contains(otherErr.Error(), "cannot reach onkyoctl daemon at /run/onkyoctl/onkyoctl.sock") {
			t.Fatalf("otherErr %q missing daemon prefix", otherErr.Error())
		}
		if strings.Contains(otherErr.Error(), "is onkyo-controller.service running?") {
			t.Fatalf("otherErr %q unexpectedly included service hint", otherErr.Error())
		}
	})
}

func TestSendDoesNotWrapDaemonResponseError(t *testing.T) {
	ctl := controller.New(controller.Options{
		PowerOffDelay:  time.Minute,
		VolumeUpCode:   "0x002",
		MaxVolumeSteps: 5,
	})
	defer ctl.Close()

	socketPath := startTestServer(t, ctl)
	_, err := Send(context.Background(), socketPath, Request{Command: "volume", Direction: "up", Steps: 10})
	if err == nil {
		t.Fatalf("Send succeeded for steps > max_volume_steps, want error")
	}
	want := "volume steps 10 exceeds max_volume_steps 5"
	if err.Error() != want {
		t.Fatalf("error = %q, want exact daemon error %q", err.Error(), want)
	}
}

func tempSocketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ok-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func startTestServer(t *testing.T, ctl *controller.Controller) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	socketPath := tempSocketPath(t)
	server := NewServer(socketPath, ctl, nil)
	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Serve(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Serve returned error: %v", err)
			}
		case <-time.After(time.Second):
			t.Error("Serve did not stop")
		}
	})

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(socketPath); err == nil {
			return socketPath
		}
		select {
		case err := <-errCh:
			t.Fatalf("Serve stopped early: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatalf("socket %s was not created in time", socketPath)
	return ""
}

type sentSequence struct {
	gapMS int
	codes []string
}

type recordingSender struct {
	ch chan sentSequence
}

func (s *recordingSender) SendSequence(ctx context.Context, gapMS int, codes []string) error {
	seq := sentSequence{gapMS: gapMS, codes: append([]string(nil), codes...)}
	select {
	case s.ch <- seq:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *recordingSender) wait(t *testing.T) sentSequence {
	t.Helper()
	select {
	case seq := <-s.ch:
		return seq
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for sequence")
		return sentSequence{}
	}
}
