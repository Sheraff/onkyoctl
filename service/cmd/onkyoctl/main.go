package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"onkyoctl/service/internal/bluetooth"
	"onkyoctl/service/internal/config"
	"onkyoctl/service/internal/controller"
	"onkyoctl/service/internal/metrics"
	"onkyoctl/service/internal/serialri"
	"onkyoctl/service/internal/socketapi"
)

var readBuildInfo = debug.ReadBuildInfo

// processStart is reported as process_start_time_seconds.
var processStart = time.Now()

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout io.Writer, stderr io.Writer) int {
	args, flags, err := parseFlags(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		printUsage(stderr)
		return 2
	}
	if flags.help {
		printUsage(stdout)
		return 0
	}
	if flags.version {
		if flags.jsonOutput {
			fmt.Fprintln(stderr, "--json is only supported with status")
			return 2
		}
		if len(args) != 0 {
			fmt.Fprintln(stderr, "--version does not accept positional arguments")
			printUsage(stderr)
			return 2
		}
		fmt.Fprintln(stdout, versionString())
		return 0
	}
	if len(args) == 0 {
		if flags.jsonOutput {
			fmt.Fprintln(stderr, "--json is only supported with status")
		}
		printUsage(stderr)
		return 2
	}

	switch args[0] {
	case "version":
		if flags.jsonOutput {
			fmt.Fprintln(stderr, "--json is only supported with status")
			return 2
		}
		if len(args) != 1 {
			fmt.Fprintln(stderr, "version does not accept positional arguments")
			printUsage(stderr)
			return 2
		}
		fmt.Fprintln(stdout, versionString())
		return 0
	case "help":
		if len(args) == 1 || (len(args) == 2 && isKnownCommand(args[1])) {
			printUsage(stdout)
			return 0
		}
		if len(args) > 2 {
			fmt.Fprintf(stderr, "help does not accept %q\n", args[2])
		} else {
			fmt.Fprintf(stderr, "help does not accept %q\n", args[1])
		}
		printUsage(stderr)
		return 2
	case "serve":
		if flags.jsonOutput {
			fmt.Fprintln(stderr, "--json is only supported with status")
			return 2
		}
		if len(args) != 1 {
			fmt.Fprintln(stderr, "serve does not accept positional arguments")
			printUsage(stderr)
			return 2
		}
		if err := serve(flags.configPath); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	case "airplay", "bluetooth", "wake", "off", "status", "volume":
		if flags.jsonOutput && args[0] != "status" {
			fmt.Fprintf(stderr, "--json is only supported with status, not %s\n", args[0])
			return 2
		}
		req, wantsStatus, err := requestFromArgs(args)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 2
		}
		cfg, err := loadClientConfig(flags.configPath, flags.configExplicit)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if err := sendClientRequest(req, wantsStatus, flags.jsonOutput, cfg.SocketPath, stdout); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", args[0])
		printUsage(stderr)
		return 2
	}
}

func serve(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config %s: %w", configPath, err)
	}

	logger := log.New(os.Stderr, "onkyoctl: ", log.LstdFlags|log.Lmicroseconds)
	logger.Printf("loaded config: socket=%s serial=%s baud=%d bluetooth_transport=%t", cfg.SocketPath, cfg.SerialDevice, cfg.SerialBaud, cfg.BluetoothUseTransportState)

	serialClient := serialri.New(serialri.Options{
		Device:    cfg.SerialDevice,
		Baud:      cfg.SerialBaud,
		OpenDelay: cfg.SerialOpenDelay(),
		Logger:    logger,
	})
	defer serialClient.Close()

	observer, stopMetrics := startMetrics(cfg.MetricsPort, logger)
	defer stopMetrics()

	ctlOpts := controller.OptionsFromConfig(cfg, serialClient, logger)
	ctlOpts.CommandObserver = observer
	ctl := controller.New(ctlOpts)
	defer ctl.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var watcher *bluetooth.Watcher
	var wg sync.WaitGroup
	if cfg.BluetoothUseTransportState || cfg.WakeOnBluetoothConnect {
		watcher = &bluetooth.Watcher{
			Handler:           ctl,
			UseTransportState: cfg.BluetoothUseTransportState,
			Logger:            logger,
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := watcher.Run(ctx); err != nil && ctx.Err() == nil {
				logger.Printf("bluetooth watcher stopped: %v", err)
			}
		}()
	} else {
		logger.Printf("bluetooth watcher disabled by config")
	}

	serverOpts := []socketapi.ServerOption{
		socketapi.WithSerialStatus(serialClient),
	}
	if watcher != nil {
		serverOpts = append(serverOpts, socketapi.WithBluetoothTransportState(watcher))
	}
	server := socketapi.NewServer(cfg.SocketPath, ctl, logger, serverOpts...)
	err = server.Serve(ctx)
	stop()
	wg.Wait()
	if err != nil {
		return fmt.Errorf("serve socket: %w", err)
	}
	return nil
}

// startMetrics serves GET /metrics on 127.0.0.1:port when port is non-zero.
// A bind failure is logged and leaves the daemon running without metrics.
func startMetrics(port int, logger *log.Logger) (controller.CommandObserver, func()) {
	if port == 0 {
		return nil, func() {}
	}
	rec := metrics.NewRecorder(processStart)
	srv, err := metrics.Listen(port, rec)
	if err != nil {
		logger.Printf("metrics endpoint disabled: %v", err)
		return nil, func() {}
	}
	logger.Printf("metrics endpoint listening on http://%s/metrics", srv.Addr())
	return rec, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			logger.Printf("metrics endpoint shutdown: %v", err)
		}
	}
}

func sendClientRequest(req socketapi.Request, wantsStatus bool, jsonOutput bool, socketPath string, stdout io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := socketapi.Send(ctx, socketPath, req)
	if err != nil {
		return err
	}
	if wantsStatus {
		if resp.Status == nil {
			return errors.New("daemon returned no status")
		}
		if jsonOutput {
			enc := json.NewEncoder(stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(resp.Status)
		}
		fmt.Fprint(stdout, socketapi.FormatStatusHuman(*resp.Status))
	}
	return nil
}

func requestFromArgs(args []string) (socketapi.Request, bool, error) {
	switch args[0] {
	case "airplay":
		if len(args) != 2 {
			return socketapi.Request{}, false, errors.New("usage: onkyoctl airplay playback-start|inactive")
		}
		switch args[1] {
		case "playback-start", "inactive":
			return socketapi.Request{Source: "airplay", Event: args[1]}, false, nil
		default:
			return socketapi.Request{}, false, fmt.Errorf("unknown AirPlay event %q", args[1])
		}
	case "bluetooth":
		if len(args) != 2 {
			return socketapi.Request{}, false, errors.New("usage: onkyoctl bluetooth playback-start|inactive")
		}
		switch args[1] {
		case "playback-start", "inactive":
			return socketapi.Request{Source: "bluetooth", Event: args[1]}, false, nil
		default:
			return socketapi.Request{}, false, fmt.Errorf("unknown Bluetooth event %q", args[1])
		}
	case "wake", "off":
		if len(args) != 1 {
			return socketapi.Request{}, false, fmt.Errorf("%s does not accept positional arguments", args[0])
		}
		return socketapi.Request{Command: args[0]}, false, nil
	case "volume":
		return volumeRequestFromArgs(args)
	case "status":
		if len(args) != 1 {
			return socketapi.Request{}, false, errors.New("status does not accept positional arguments")
		}
		return socketapi.Request{Command: "status"}, true, nil
	default:
		return socketapi.Request{}, false, fmt.Errorf("unknown command %q", args[0])
	}
}

func volumeRequestFromArgs(args []string) (socketapi.Request, bool, error) {
	if len(args) < 2 || len(args) > 3 {
		return socketapi.Request{}, false, errors.New("usage: onkyoctl volume up|down [steps] or onkyoctl volume +N|-N")
	}

	if strings.HasPrefix(args[1], "+") || strings.HasPrefix(args[1], "-") {
		if len(args) != 2 {
			return socketapi.Request{}, false, errors.New("usage: onkyoctl volume +N|-N")
		}
		steps, err := strconv.Atoi(args[1])
		if err != nil || steps == 0 {
			return socketapi.Request{}, false, fmt.Errorf("volume delta must be a non-zero signed integer: %s", args[1])
		}
		direction := "up"
		if steps < 0 {
			direction = "down"
			steps = -steps
		}
		return socketapi.Request{Command: "volume", Direction: direction, Steps: steps}, false, nil
	}

	direction := args[1]
	if direction != "up" && direction != "down" {
		return socketapi.Request{}, false, fmt.Errorf("volume direction must be up or down: %s", direction)
	}
	steps := 1
	if len(args) == 3 {
		parsed, err := strconv.Atoi(args[2])
		if err != nil || parsed <= 0 {
			return socketapi.Request{}, false, fmt.Errorf("volume steps must be a positive integer: %s", args[2])
		}
		steps = parsed
	}
	return socketapi.Request{Command: "volume", Direction: direction, Steps: steps}, false, nil
}

func loadClientConfig(path string, explicit bool) (config.Config, error) {
	if explicit || fileExists(path) {
		return config.Load(path)
	}
	cfg := config.Default()
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type cliFlags struct {
	configPath     string
	configExplicit bool
	jsonOutput     bool
	help           bool
	version        bool
}

func parseFlags(args []string) ([]string, cliFlags, error) {
	flags := cliFlags{
		configPath: config.DefaultConfigPath,
	}
	clean := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help":
			return nil, cliFlags{help: true}, nil
		case arg == "--version":
			flags.version = true
		case arg == "--json":
			flags.jsonOutput = true
		case arg == "--config":
			if i+1 >= len(args) {
				return nil, cliFlags{}, errors.New("--config requires a path")
			}
			flags.configPath = args[i+1]
			flags.configExplicit = true
			i++
		case strings.HasPrefix(arg, "--config="):
			flags.configPath = strings.TrimPrefix(arg, "--config=")
			if flags.configPath == "" {
				return nil, cliFlags{}, errors.New("--config requires a path")
			}
			flags.configExplicit = true
		default:
			clean = append(clean, arg)
		}
	}
	if flags.configExplicit && !filepath.IsAbs(flags.configPath) {
		abs, err := filepath.Abs(flags.configPath)
		if err != nil {
			return nil, cliFlags{}, err
		}
		flags.configPath = abs
	}
	return clean, flags, nil
}

func versionString() string {
	info, ok := readBuildInfo()
	return formatVersion(info, ok)
}

func formatVersion(info *debug.BuildInfo, ok bool) string {
	revision := "unknown"
	goVersion := runtime.Version()
	if ok && info != nil {
		if info.GoVersion != "" {
			goVersion = info.GoVersion
		}
		var vcsRev string
		var vcsModified bool
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				vcsRev = strings.TrimSpace(setting.Value)
			case "vcs.modified":
				vcsModified = setting.Value == "true"
			}
		}
		if vcsRev != "" {
			if len(vcsRev) > 12 {
				vcsRev = vcsRev[:12]
			}
			if vcsModified {
				vcsRev += "-dirty"
			}
			revision = vcsRev
		} else if info.Main.Version != "" && info.Main.Version != "(devel)" {
			revision = info.Main.Version
		}
	}
	return fmt.Sprintf("onkyoctl %s (%s)", revision, goVersion)
}

func isKnownCommand(name string) bool {
	switch name {
	case "status", "wake", "off", "volume", "serve", "airplay", "bluetooth", "version", "help":
		return true
	default:
		return false
	}
}

func printUsage(w io.Writer) {
	defaultSocket := config.Default().SocketPath
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  onkyoctl <command> [options]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Controls:")
	fmt.Fprintln(w, "  status [--json]                    Show playback, timer, and last command status")
	fmt.Fprintln(w, "  wake                               Send configured wake RI sequence")
	fmt.Fprintln(w, "  off                                Send configured power-off RI sequence")
	fmt.Fprintln(w, "  volume up|down [steps]             Step volume up or down (default: 1)")
	fmt.Fprintln(w, "  volume +N|-N                       Step volume by a signed delta")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Daemon & hooks:")
	fmt.Fprintln(w, "  serve [--config PATH]              Run the onkyoctl daemon")
	fmt.Fprintln(w, "  airplay playback-start|inactive    Notify daemon of AirPlay playback state")
	fmt.Fprintln(w, "  bluetooth playback-start|inactive  Notify daemon of Bluetooth playback state")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Options:")
	fmt.Fprintln(w, "  --config PATH                      Config file (works across commands;")
	fmt.Fprintf(w, "                                     default: %s).\n", config.DefaultConfigPath)
	fmt.Fprintf(w, "                                     If missing, uses %s\n", defaultSocket)
	fmt.Fprintln(w, "  --json                             Print JSON output (status only)")
	fmt.Fprintln(w, "  --version, version                 Show version information")
	fmt.Fprintln(w, "  -h, --help, help                   Show this help message")
}
