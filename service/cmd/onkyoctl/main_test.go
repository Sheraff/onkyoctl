package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"onkyoctl/service/internal/config"
	"onkyoctl/service/internal/controller"
	"onkyoctl/service/internal/serialri"
	"onkyoctl/service/internal/socketapi"
)

func TestRequestFromArgsVolume(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want socketapi.Request
	}{
		{name: "up default", args: []string{"volume", "up"}, want: socketapi.Request{Command: "volume", Direction: "up", Steps: 1}},
		{name: "down default", args: []string{"volume", "down"}, want: socketapi.Request{Command: "volume", Direction: "down", Steps: 1}},
		{name: "up steps", args: []string{"volume", "up", "5"}, want: socketapi.Request{Command: "volume", Direction: "up", Steps: 5}},
		{name: "down steps", args: []string{"volume", "down", "20"}, want: socketapi.Request{Command: "volume", Direction: "down", Steps: 20}},
		{name: "positive delta", args: []string{"volume", "+5"}, want: socketapi.Request{Command: "volume", Direction: "up", Steps: 5}},
		{name: "negative delta", args: []string{"volume", "-5"}, want: socketapi.Request{Command: "volume", Direction: "down", Steps: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, wantsStatus, err := requestFromArgs(tc.args)
			if err != nil {
				t.Fatalf("requestFromArgs returned error: %v", err)
			}
			if wantsStatus {
				t.Fatalf("wantsStatus = true, want false")
			}
			if got != tc.want {
				t.Fatalf("request = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestRequestFromArgsRejectsBadVolume(t *testing.T) {
	for _, args := range [][]string{
		{"volume"},
		{"volume", "sideways"},
		{"volume", "up", "0"},
		{"volume", "down", "-1"},
		{"volume", "+0"},
		{"volume", "+bad"},
		{"volume", "+5", "extra"},
	} {
		if _, _, err := requestFromArgs(args); err == nil {
			t.Fatalf("requestFromArgs(%#v) succeeded, want error", args)
		}
	}
}

func TestHelpExitsZeroAndPrintsGroupedScreenToStdout(t *testing.T) {
	cases := [][]string{
		{"help"},
		{"-h"},
		{"--help"},
		{"status", "--help"},
		{"status", "-h"},
		{"volume", "--help"},
		{"serve", "--help"},
		{"airplay", "-h"},
		{"version", "--help"},
		{"--version", "--help"},
		{"help", "status"},
		{"help", "version"},
		{"help", "--json"},
		{"--json", "help"},
		{"--help", "--json"},
		{"--json", "-h"},
		{"status", "--json", "--help"},
		{"--config", "/nonexistent/does-not-exist.toml", "status", "--help"},
		{"--config=/nonexistent/does-not-exist.toml", "help"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("run(%v) = %d, want 0 (stderr=%q)", args, code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
			out := stdout.String()
			for _, want := range []string{
				"Controls:",
				"status [--json]",
				"wake",
				"off",
				"volume up|down [steps]",
				"volume +N|-N",
				"Daemon & hooks:",
				"serve [--config PATH]",
				"airplay playback-start|inactive",
				"bluetooth playback-start|inactive",
				"Options:",
				"--config PATH",
				"/etc/onkyoctl/config.toml",
				"/run/onkyoctl/onkyoctl.sock",
				"--version, version",
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("help output missing %q:\n%s", want, out)
				}
			}
			for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
				if len(line) > 85 {
					t.Fatalf("help line exceeds 85 columns (%d): %q", len(line), line)
				}
			}
		})
	}
}

func TestInvalidArgsPrintUsageToStderrAndExitTwo(t *testing.T) {
	cases := [][]string{
		nil,
		{"unknown"},
		{"--config"},
		{"--config="},
		{"serve", "extra"},
		{"help", "bogus"},
		{"help", "status", "extra"},
		{"version", "extra"},
		{"--version", "extra"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("run(%v) = %d, want 2 (stderr=%q)", args, code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if !strings.Contains(stderr.String(), "Usage:") {
				t.Fatalf("stderr = %q, want usage text", stderr.String())
			}
			if len(args) == 3 && args[0] == "help" && !strings.Contains(stderr.String(), `"extra"`) {
				t.Fatalf("stderr = %q, want unexpected extra argument quoted", stderr.String())
			}
		})
	}
}

func TestJSONFlagRejectedOutsideStatus(t *testing.T) {
	cases := [][]string{
		{"wake", "--json"},
		{"--json", "wake"},
		{"off", "--json"},
		{"volume", "up", "--json"},
		{"volume", "-5", "--json"},
		{"serve", "--json"},
		{"airplay", "playback-start", "--json"},
		{"bluetooth", "inactive", "--json"},
		{"version", "--json"},
		{"--json", "version"},
		{"--version", "--json"},
		{"--json", "--version"},
		{"--json"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code != 2 {
				t.Fatalf("run(%v) = %d, want 2 (stderr=%q)", args, code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout = %q, want empty", stdout.String())
			}
			if !strings.Contains(stderr.String(), "--json") {
				t.Fatalf("stderr = %q, want error mentioning --json", stderr.String())
			}
		})
	}
}

func TestStatusJSONAndHumanOutput(t *testing.T) {
	fixedNow := time.Date(2026, 12, 2, 16, 11, 8, 0, time.UTC)
	sender := &cliRecordingSender{ch: make(chan []string, 8)}
	ctl := controller.New(controller.Options{
		Sender:                 sender,
		WakeCodes:              []string{"0x0D9", "0x020"},
		WakeGapMS:              200,
		PowerOffCodes:          []string{"0x0DA"},
		PowerOffGapMS:          0,
		PowerOffDelay:          time.Minute,
		VolumeUpCode:           "0x002",
		VolumeDownCode:         "0x003",
		VolumeStepGapMS:        50,
		MaxVolumeSteps:         40,
		WakeOnPlaybackStart:    true,
		WakeOnBluetoothConnect: true,
		Now:                    func() time.Time { return fixedNow },
	})
	defer ctl.Close()

	cfgPath := startCLITestDaemon(t, ctl)

	// Trigger wake so LastCommand is populated.
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--config", cfgPath, "wake"}, &stdout, &stderr); code != 0 {
		t.Fatalf("wake failed: code=%d stderr=%q", code, stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("wake stdout = %q, want empty", stdout.String())
	}
	sender.wait(t)
	waitForLastCommand(t, ctl)

	for _, args := range [][]string{
		{"--config", cfgPath, "status", "--json"},
		{"--config", cfgPath, "--json", "status"},
	} {
		t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
			stdout.Reset()
			stderr.Reset()
			code := run(args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("run(%v) = %d, want 0 (stderr=%q)", args, code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
			raw := stdout.String()
			if !strings.HasSuffix(raw, "\n") {
				t.Fatalf("JSON output missing trailing newline: %q", raw)
			}

			var envelope map[string]any
			if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
				t.Fatalf("invalid JSON %q: %v", raw, err)
			}
			if _, hasOK := envelope["ok"]; hasOK {
				t.Fatalf("status --json output returned RPC envelope instead of Status: %s", raw)
			}
			if _, hasStatus := envelope["status"]; hasStatus {
				t.Fatalf("status --json output returned RPC envelope instead of Status: %s", raw)
			}
			for _, key := range []string{"airplay_playing", "bluetooth_connected", "bluetooth_playing", "power_off_pending", "last_command"} {
				if _, ok := envelope[key]; !ok {
					t.Fatalf("status --json output missing %q: %s", key, raw)
				}
			}

			var got controller.Status
			if err := json.Unmarshal([]byte(raw), &got); err != nil {
				t.Fatalf("unmarshal Status: %v", err)
			}
			want := controller.Status{
				LastCommand: &controller.LastCommand{
					Action: "wake",
					Codes:  []string{"0x0D9", "0x020"},
					At:     fixedNow,
					OK:     true,
				},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Status = %#v, want %#v", got, want)
			}
		})
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--config", cfgPath, "status"}, &stdout, &stderr); code != 0 {
		t.Fatalf("status failed: code=%d stderr=%q", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("status stderr = %q, want empty", stderr.String())
	}
	for _, want := range []string{
		"AirPlay:       idle",
		"Bluetooth:     disconnected",
		"Power-off:     not pending",
		"Last command:  wake (ok,",
	} {
		if !strings.Contains(stdout.String(), want) {
			t.Fatalf("human status output missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestSignedVolumeAndSilentCommands(t *testing.T) {
	sender := &cliRecordingSender{ch: make(chan []string, 16)}
	ctl := controller.New(controller.Options{
		Sender:                 sender,
		WakeCodes:              []string{"0x0D9", "0x020"},
		WakeGapMS:              200,
		PowerOffCodes:          []string{"0x0DA"},
		PowerOffGapMS:          0,
		PowerOffDelay:          time.Minute,
		VolumeUpCode:           "0x002",
		VolumeDownCode:         "0x003",
		VolumeStepGapMS:        50,
		MaxVolumeSteps:         40,
		WakeOnPlaybackStart:    true,
		WakeOnBluetoothConnect: true,
	})
	defer ctl.Close()

	cfgPath := startCLITestDaemon(t, ctl)

	for _, tc := range []struct {
		args      []string
		wantCodes []string
	}{
		{args: []string{"volume", "-5"}, wantCodes: []string{"0x003", "0x003", "0x003", "0x003", "0x003"}},
		{args: []string{"volume", "+5"}, wantCodes: []string{"0x002", "0x002", "0x002", "0x002", "0x002"}},
		{args: []string{"wake"}, wantCodes: []string{"0x0D9", "0x020"}},
		{args: []string{"off"}, wantCodes: []string{"0x0DA"}},
		{args: []string{"airplay", "playback-start"}, wantCodes: []string{"0x0D9", "0x020"}},
		{args: []string{"airplay", "inactive"}},
		{args: []string{"bluetooth", "playback-start"}, wantCodes: []string{"0x0D9", "0x020"}},
		{args: []string{"bluetooth", "inactive"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			fullArgs := append([]string{"--config", cfgPath}, tc.args...)
			code := run(fullArgs, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("run(%v) = %d, want 0 (stderr=%q)", tc.args, code, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("run(%v) stdout = %q, want empty", tc.args, stdout.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("run(%v) stderr = %q, want empty", tc.args, stderr.String())
			}
			if tc.wantCodes != nil {
				got := sender.wait(t)
				if !reflect.DeepEqual(got, tc.wantCodes) {
					t.Fatalf("sent codes = %#v, want %#v", got, tc.wantCodes)
				}
			}
		})
	}
}

func TestUnreachableDaemonPrintsFriendlyError(t *testing.T) {
	dir, err := os.MkdirTemp("", "ok-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	missingSock := filepath.Join(dir, "missing.sock")
	cfgPath := writeSocketConfig(t, dir, missingSock)

	var stdout, stderr bytes.Buffer
	code := run([]string{"--config", cfgPath, "status"}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("run = %d, want 1", code)
	}
	if stdout.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", stdout.String())
	}
	msg := stderr.String()
	if !strings.Contains(msg, missingSock) || !strings.Contains(msg, "is onkyo-controller.service running?") {
		t.Fatalf("stderr = %q, want friendly daemon-unreachable error", msg)
	}
}

func TestVersionCommandAndFlag(t *testing.T) {
	orig := readBuildInfo
	t.Cleanup(func() { readBuildInfo = orig })

	t.Run("full VCS info clean", func(t *testing.T) {
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				GoVersion: "go1.24.0",
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"},
					{Key: "vcs.modified", Value: "false"},
				},
			}, true
		}
		for _, args := range [][]string{
			{"version"},
			{"--version"},
			{"--config", "/nonexistent/does-not-exist.toml", "version"},
			{"--config=/nonexistent/does-not-exist.toml", "--version"},
		} {
			var stdout, stderr bytes.Buffer
			code := run(args, &stdout, &stderr)
			if code != 0 {
				t.Fatalf("run(%v) = %d, want 0 (stderr=%q)", args, code, stderr.String())
			}
			if stderr.Len() != 0 {
				t.Fatalf("run(%v) stderr = %q, want empty", args, stderr.String())
			}
			want := "onkyoctl 0123456789ab (go1.24.0)\n"
			if stdout.String() != want {
				t.Fatalf("run(%v) stdout = %q, want %q", args, stdout.String(), want)
			}
		}
	})

	t.Run("full VCS info dirty", func(t *testing.T) {
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{
				GoVersion: "go1.24.1",
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "abcdef1234567890"},
					{Key: "vcs.modified", Value: "true"},
				},
			}, true
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"--version"}, &stdout, &stderr); code != 0 {
			t.Fatalf("run(--version) = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		want := "onkyoctl abcdef123456-dirty (go1.24.1)\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("missing VCS info falls back to unknown", func(t *testing.T) {
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return &debug.BuildInfo{GoVersion: "go1.24.2"}, true
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
			t.Fatalf("run(version) = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		want := "onkyoctl unknown (go1.24.2)\n"
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})

	t.Run("unavailable BuildInfo falls back to unknown", func(t *testing.T) {
		readBuildInfo = func() (*debug.BuildInfo, bool) {
			return nil, false
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
			t.Fatalf("run(version) = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		want := fmt.Sprintf("onkyoctl unknown (%s)\n", runtime.Version())
		if stdout.String() != want {
			t.Fatalf("stdout = %q, want %q", stdout.String(), want)
		}
	})
}

type cliSerialStatusProvider struct {
	status serialri.Status
}

func (p cliSerialStatusProvider) Status() serialri.Status { return p.status }

type cliBluetoothStateProvider struct {
	state string
}

func (p cliBluetoothStateProvider) TransportState() string { return p.state }

func TestStatusWithEnrichedDaemonFields(t *testing.T) {
	ctl := controller.New(controller.Options{
		PowerOffCodes: []string{"0x0DA"},
		PowerOffDelay: 90 * time.Second,
	})
	defer ctl.Close()

	if err := ctl.BluetoothConnected(); err != nil {
		t.Fatalf("BluetoothConnected: %v", err)
	}

	safeOn := true
	cfgPath := startCLITestDaemon(
		t,
		ctl,
		socketapi.WithSerialStatus(cliSerialStatusProvider{status: serialri.Status{
			Device:      "/dev/serial/by-id/usb-Arduino-if00",
			ReadyBanner: "READY onkyo-ri seq-v1 safe=1",
			SafeMode:    &safeOn,
		}}),
		socketapi.WithBluetoothTransportState(cliBluetoothStateProvider{state: "idle"}),
	)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"--config", cfgPath, "status", "--json"}, &stdout, &stderr); code != 0 {
		t.Fatalf("status --json failed: code=%d stderr=%q", code, stderr.String())
	}
	var got socketapi.Status
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal Status: %v", err)
	}
	if !got.BluetoothConnected || !got.PowerOffPending || got.PowerOffAt == nil || got.PowerOffRemainingSeconds == nil {
		t.Fatalf("unexpected controller status fields: %#v", got)
	}
	if got.BluetoothTransportState != "idle" {
		t.Fatalf("BluetoothTransportState = %q, want idle", got.BluetoothTransportState)
	}
	if got.Serial == nil || got.Serial.Device != "/dev/serial/by-id/usb-Arduino-if00" || got.Serial.SafeMode == nil || !*got.Serial.SafeMode {
		t.Fatalf("Serial = %#v, want device and safe=1", got.Serial)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--config", cfgPath, "status"}, &stdout, &stderr); code != 0 {
		t.Fatalf("status failed: code=%d stderr=%q", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"Bluetooth:     connected (idle)",
		"Power-off:     firing in ",
		"Serial:        /dev/serial/by-id/usb-Arduino-if00 (safe=1)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("human status output missing %q:\n%s", want, out)
		}
	}
}

func startCLITestDaemon(t *testing.T, ctl *controller.Controller, opts ...socketapi.ServerOption) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ok-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	socketPath := filepath.Join(dir, "s.sock")
	cfgPath := writeSocketConfig(t, dir, socketPath)

	ctx, cancel := context.WithCancel(context.Background())
	server := socketapi.NewServer(socketPath, ctl, nil, opts...)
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
			return cfgPath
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

func writeSocketConfig(t *testing.T, dir string, socketPath string) string {
	t.Helper()
	cfgPath := filepath.Join(dir, "config.toml")
	content := fmt.Sprintf("socket_path = %q\n", socketPath)
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

func waitForLastCommand(t *testing.T, ctl *controller.Controller) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if ctl.Status().LastCommand != nil {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for LastCommand")
}

type cliRecordingSender struct {
	ch chan []string
}

func (s *cliRecordingSender) SendSequence(ctx context.Context, _ int, codes []string) error {
	cp := append([]string(nil), codes...)
	select {
	case s.ch <- cp:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *cliRecordingSender) wait(t *testing.T) []string {
	t.Helper()
	select {
	case codes := <-s.ch:
		return codes
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for sequence")
		return nil
	}
}

func TestNewPublisherIsOffByDefaultAndSurvivesBadSettings(t *testing.T) {
	var logs bytes.Buffer
	logger := log.New(&logs, "", 0)
	if p := newPublisher(config.Default(), logger); p != nil || logs.Len() != 0 {
		t.Fatalf("default config: publisher %v, logs %q, want none", p, logs.String())
	}

	cfg := config.Default()
	cfg.MQTTBroker = "invalid"
	if newPublisher(cfg, logger) != nil || !strings.Contains(logs.String(), "mqtt publishing disabled") {
		t.Fatal("invalid broker should disable only publishing")
	}
	logs.Reset()
	cfg.MQTTBroker = "127.0.0.1:1883"
	cfg.MQTTUsername = "onkyoctl"
	cfg.MQTTPasswordFile = filepath.Join(t.TempDir(), "missing")
	if p := newPublisher(cfg, logger); p != nil || !strings.Contains(logs.String(), "mqtt publishing disabled") {
		t.Fatalf("missing password file: publisher %v, logs %q, want disabled notice", p, logs.String())
	}

	cfg.MQTTPasswordFile = filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(cfg.MQTTPasswordFile, []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs.Reset()
	if p := newPublisher(cfg, logger); p == nil || strings.Contains(logs.String(), "s3cret") {
		t.Fatalf("valid config: publisher %v, logs %q", p, logs.String())
	}
}
