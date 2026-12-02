package socketapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"onkyoctl/service/internal/controller"
)

type Request struct {
	Source    string `json:"source,omitempty"`
	Event     string `json:"event,omitempty"`
	Command   string `json:"command,omitempty"`
	Direction string `json:"direction,omitempty"`
	Steps     int    `json:"steps,omitempty"`
}

type Response struct {
	OK     bool               `json:"ok"`
	Error  string             `json:"error,omitempty"`
	Status *controller.Status `json:"status,omitempty"`
}

const socketMode os.FileMode = 0o666

type Server struct {
	path       string
	controller *controller.Controller
	logger     *log.Logger
}

func NewServer(path string, ctl *controller.Controller, logger *log.Logger) *Server {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &Server{path: path, controller: ctl, logger: logger}
}

func (s *Server) Serve(ctx context.Context) error {
	if err := prepareSocketPath(s.path); err != nil {
		return err
	}
	listener, err := net.Listen("unix", s.path)
	if err != nil {
		return err
	}
	defer listener.Close()
	defer os.Remove(s.path)
	if err := os.Chmod(s.path, socketMode); err != nil {
		return err
	}

	s.logger.Printf("socket listening: %s", s.path)
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()

	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go s.handleConn(conn)
	}
}

func (s *Server) handleConn(conn net.Conn) {
	defer conn.Close()
	var req Request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		s.writeResponse(conn, Response{OK: false, Error: fmt.Sprintf("decode request: %v", err)})
		return
	}
	resp := s.Dispatch(req)
	s.writeResponse(conn, resp)
}

func (s *Server) Dispatch(req Request) Response {
	if err := ValidateRequest(req); err != nil {
		return Response{OK: false, Error: err.Error()}
	}

	if req.Command != "" {
		s.logger.Printf("socket command: %s", req.Command)
		switch req.Command {
		case "wake":
			return fromError(s.controller.Wake())
		case "off":
			return fromError(s.controller.Off())
		case "volume":
			return fromError(s.controller.Volume(req.Direction, req.Steps))
		case "status":
			status := s.controller.Status()
			return Response{OK: true, Status: &status}
		default:
			return Response{OK: false, Error: "unknown command"}
		}
	}

	s.logger.Printf("socket event: source=%s event=%s", req.Source, req.Event)
	switch req.Source {
	case "airplay":
		switch req.Event {
		case "playback-start":
			return fromError(s.controller.AirPlayPlaybackStart())
		case "inactive":
			return fromError(s.controller.AirPlayInactive())
		}
	case "bluetooth":
		switch req.Event {
		case "playback-start":
			return fromError(s.controller.BluetoothPlaybackStart())
		case "inactive":
			return fromError(s.controller.BluetoothInactive())
		case "connected":
			return fromError(s.controller.BluetoothConnected())
		case "disconnected":
			return fromError(s.controller.BluetoothDisconnected())
		}
	}
	return Response{OK: false, Error: "unknown source event"}
}

func (s *Server) writeResponse(w io.Writer, resp Response) {
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.logger.Printf("socket response write failed: %v", err)
	}
}

func ValidateRequest(req Request) error {
	if req.Command != "" && (req.Source != "" || req.Event != "") {
		return errors.New("request must contain either command or source/event, not both")
	}
	if req.Command != "" {
		switch req.Command {
		case "wake", "off", "status":
			if req.Direction != "" || req.Steps != 0 {
				return fmt.Errorf("%s command does not accept volume fields", req.Command)
			}
			return nil
		case "volume":
			if req.Direction != "up" && req.Direction != "down" {
				return fmt.Errorf("volume direction must be up or down")
			}
			if req.Steps <= 0 {
				return fmt.Errorf("volume steps must be positive")
			}
			return nil
		default:
			return fmt.Errorf("unknown command %q", req.Command)
		}
	}
	if req.Direction != "" || req.Steps != 0 {
		return errors.New("volume fields require volume command")
	}
	if req.Source == "" || req.Event == "" {
		return errors.New("source and event are required for source requests")
	}
	switch req.Source {
	case "airplay":
		if req.Event == "playback-start" || req.Event == "inactive" {
			return nil
		}
	case "bluetooth":
		if req.Event == "playback-start" || req.Event == "inactive" || req.Event == "connected" || req.Event == "disconnected" {
			return nil
		}
	}
	return fmt.Errorf("unknown source event %q/%q", req.Source, req.Event)
}

func Send(ctx context.Context, socketPath string, req Request) (Response, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return Response{}, wrapDialError(socketPath, err)
	}
	defer conn.Close()

	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(5 * time.Second)
	}
	_ = conn.SetDeadline(deadline)

	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Response{}, err
	}

	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return Response{}, err
	}
	if !resp.OK {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

func wrapDialError(socketPath string, err error) error {
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOENT), errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("cannot reach onkyoctl daemon at %s (is onkyo-controller.service running?): %w", socketPath, err)
	case errors.Is(err, os.ErrPermission), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		return fmt.Errorf("cannot access onkyoctl daemon socket at %s (check permissions): %w", socketPath, err)
	default:
		return fmt.Errorf("cannot reach onkyoctl daemon at %s: %w", socketPath, err)
	}
}

func FormatStatusHuman(status controller.Status) string {
	return formatStatusHuman(status, time.Now())
}

func formatStatusHuman(status controller.Status, now time.Time) string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "AirPlay:\t%s\n", formatAirPlay(status.AirPlayPlaying))
	fmt.Fprintf(tw, "Bluetooth:\t%s\n", formatBluetooth(status.BluetoothConnected, status.BluetoothPlaying))
	fmt.Fprintf(tw, "Power-off:\t%s\n", formatPowerOff(status.PowerOffPending))
	fmt.Fprintf(tw, "Last command:\t%s\n", formatLastCommand(status.LastCommand, now))
	_ = tw.Flush()
	return b.String()
}

func formatAirPlay(playing bool) string {
	if playing {
		return "playing"
	}
	return "idle"
}

func formatBluetooth(connected bool, playing bool) string {
	switch {
	case connected && playing:
		return "connected, playing"
	case connected:
		return "connected, idle"
	case playing:
		return "playing"
	default:
		return "disconnected"
	}
}

func formatPowerOff(pending bool) string {
	if pending {
		return "pending"
	}
	return "not pending"
}

func formatLastCommand(cmd *controller.LastCommand, now time.Time) string {
	if cmd == nil {
		return "none"
	}
	var parts []string
	if cmd.Steps > 0 {
		if cmd.Steps == 1 {
			parts = append(parts, "1 step")
		} else {
			parts = append(parts, fmt.Sprintf("%d steps", cmd.Steps))
		}
	}
	if cmd.OK {
		parts = append(parts, "ok")
	} else {
		parts = append(parts, "failed")
	}
	if age := formatRelativeAge(cmd.At, now); age != "" {
		parts = append(parts, age)
	}
	detail := strings.Join(parts, ", ")
	if !cmd.OK && cmd.Error != "" {
		detail += ": " + cmd.Error
	}
	return fmt.Sprintf("%s (%s)", cmd.Action, detail)
}

func formatRelativeAge(at time.Time, now time.Time) string {
	if at.IsZero() {
		return ""
	}
	d := now.Sub(at)
	if d < 0 {
		if -d < time.Second {
			return "just now"
		}
		return at.UTC().Format(time.RFC3339)
	}
	switch {
	case d < time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d/time.Second))
	case d < time.Hour:
		mins := int(d / time.Minute)
		secs := int((d % time.Minute) / time.Second)
		if secs == 0 {
			return fmt.Sprintf("%dm ago", mins)
		}
		return fmt.Sprintf("%dm%ds ago", mins, secs)
	case d < 24*time.Hour:
		hours := int(d / time.Hour)
		mins := int((d % time.Hour) / time.Minute)
		if mins == 0 {
			return fmt.Sprintf("%dh ago", hours)
		}
		return fmt.Sprintf("%dh%dm ago", hours, mins)
	default:
		days := int(d / (24 * time.Hour))
		return fmt.Sprintf("%dd ago", days)
	}
}

func fromError(err error) Response {
	if err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	return Response{OK: true}
}

func prepareSocketPath(path string) error {
	if path == "" {
		return errors.New("socket path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to remove non-socket path %s", path)
	}
	return os.Remove(path)
}
