# Debian Service Implementation Plan

This document captures the planned Debian host service for `onkyoctl`. The repository will also contain Arduino firmware, so all Go service code and service packaging lives under `service/`.

## Goals

- Run a Debian systemd service that monitors AirPlay and Bluetooth activity.
- Send wake RI command sequences when Bluetooth connects and when playback starts.
- Send wake RI command sequences again on every playback start because the amplifier may have auto-powered-off or been turned off manually.
- Send power-off RI command sequences only after all playback sources have been inactive for a configurable delay.
- Keep RI waveform generation and short inter-command timing on the Arduino.
- Avoid tracking amplifier power state as truth because RI provides no state feedback.

## Non-Goals

- Do not rely on Debian service state to decide whether the amplifier is already on.
- Do not use the RI power-toggle command for automation.
- Do not hard-code Bluetooth transport object paths.
- Do not require PulseAudio or PipeWire.

## Source Layout

```text
service/
  go.mod
  cmd/onkyoctl/main.go
  internal/config/
  internal/controller/
  internal/serialri/
  internal/socketapi/
  internal/bluetooth/
  internal/mqttpub/
  configs/config.example.toml
  packaging/systemd/onkyo-controller.service
```

Use one Go binary, `onkyoctl`, with subcommands:

```bash
onkyoctl serve --config /etc/onkyoctl/config.toml
onkyoctl airplay playback-start
onkyoctl airplay inactive
onkyoctl bluetooth playback-start
onkyoctl bluetooth inactive
onkyoctl wake
onkyoctl off
onkyoctl volume up [steps]
onkyoctl volume down [steps]
onkyoctl volume +N|-N
onkyoctl status
```

Systemd runs the long-lived daemon mode:

```ini
ExecStart=/usr/local/bin/onkyoctl serve --config /etc/onkyoctl/config.toml
```

Shairport Sync hooks and manual commands use the same binary as a short-lived client that talks to the daemon over a Unix socket.

## Configuration

Example shape:

```toml
socket_path = "/run/onkyoctl/onkyoctl.sock"

serial_device = "/dev/serial/by-id/usb-1a86_USB_Serial-if00-port0"
serial_baud = 115200
serial_open_delay_ms = 7000

wake_codes = ["0x0D9", "0x020"]
wake_gap_ms = 200

power_off_codes = ["0x0DA"]
power_off_gap_ms = 250

volume_up_code = "0x002"
volume_down_code = "0x003"
volume_step_gap_ms = 50
max_volume_steps = 40

power_off_delay_seconds = 120

wake_on_bluetooth_connect = true
wake_on_playback_start = true

bluetooth_use_transport_state = true
```

Real A-9010 testing showed that `0x02F` turns the amplifier on but does not select Line 1, so the default wake policy uses an explicit sequence:

```toml
wake_codes = ["0x0D9", "0x020"]
wake_gap_ms = 200
```

[MQTT publishing](#mqtt-publishing) is off by default.

The key rule is that configured wake codes must be discrete or idempotent. Do not use `0x004` for automation because it is a power toggle.

Volume control is relative only. The daemon exposes step commands using `0x002` for up and `0x003` for down, capped by `max_volume_steps`, and chunks large requests into firmware-safe `SEQ` requests.

## Arduino Serial Protocol

The Debian service sends generic RI code sequences. The Arduino owns RI waveform timing and short inter-command timing.

Use newline-terminated ASCII messages:

```text
SEQ <delay_ms> <code> [<code>...]\n
```

Examples:

```text
SEQ 200 0x0D9 0x020\n
SEQ 0 0x170\n
SEQ 250 0x0DA\n
```

Rules:

- `SEQ` sends one or more RI codes.
- `delay_ms` is the delay between RI codes, not before the first code and not after the last code.
- Codes are 12-bit RI command values, preferably formatted as `0xNNN`.
- The Arduino validates the entire sequence before emitting any RI waveform.
- For invalid input, the Arduino replies immediately with `ERR ...` and emits no RI waveform.
- For valid input, the Arduino replies only after the complete sequence has finished.
- Successful responses echo the accepted `SEQ` command, preferably in canonical spacing and hex casing.

Expected Arduino responses:

```text
OK SEQ 200 0x0D9 0x020
OK SEQ 0 0x170
ERR BAD_CODE 0x1234
ERR BAD_DELAY
ERR TOO_MANY_CODES
ERR BAD_COMMAND
```

The service must serialize access to the serial port. Only one `SEQ` request may be in flight at a time. It should wait for `OK` or `ERR` before sending another sequence. A successful `OK` means the Arduino accepted and emitted the RI sequence; it does not mean the amplifier received or acted on it.

The serial response timeout should account for RI waveform duration, configured inter-code gaps, and margin. For example, `SEQ 200 0x0D9 0x020` should comfortably complete within a 3-5 second timeout.

## Event Policy

The service tracks source activity, not amplifier state.

Tracked source state:

```text
airplay_playing: bool
bluetooth_connected: bool
bluetooth_playing: bool
```

Bluetooth connection behavior:

```text
Bluetooth connects:
  send wake sequence if wake_on_bluetooth_connect is true
  do not mark playback active

Bluetooth disconnects:
  bluetooth_connected = false
  bluetooth_playing = false
  if no sources are playing, start or keep power-off timer
```

Bluetooth playback behavior:

```text
Bluetooth playback starts:
  bluetooth_playing = true
  cancel pending power-off timer
  send wake sequence if wake_on_playback_start is true

Bluetooth playback stops:
  bluetooth_playing = false
  if no sources are playing, start power-off timer
```

AirPlay playback behavior:

```text
AirPlay playback starts:
  airplay_playing = true
  cancel pending power-off timer
  send wake sequence if wake_on_playback_start is true

AirPlay active state exits:
  airplay_playing = false
  if no sources are playing, start power-off timer
```

Power-off behavior:

```text
When all playback sources are inactive:
  start or reset power-off timer

When power-off timer expires:
  if all playback sources are still inactive, send power-off sequence
```

Connection wake and playback wake are intentionally both enabled by default. Connection wake makes the amplifier ready earlier. Playback wake recovers when the amplifier has turned itself off after idle time or was turned off physically.

## AirPlay Detection

Use Shairport Sync `sessioncontrol` hooks.

Recommended shape:

```conf
sessioncontrol =
{
  active_state_timeout = 60.0;
  run_this_before_play_begins = "/usr/local/bin/onkyoctl airplay playback-start";
  run_this_after_exiting_active_state = "/usr/local/bin/onkyoctl airplay inactive";
  wait_for_completion = "no";
};
```

`run_this_before_play_begins` provides the immediate playback-start wake signal. `run_this_after_exiting_active_state` avoids treating short pauses, track changes, or buffering gaps as final inactivity.

## Bluetooth Detection

Use the BlueZ system D-Bus API.

Subscribe to `org.freedesktop.DBus.Properties.PropertiesChanged` and filter by interface.

Primary playback signal:

```text
Interface: org.bluez.MediaTransport1
Property: State
Values:
  idle    -> not streaming
  pending -> streaming but not acquired
  active  -> streaming and acquired
```

Treat `pending` and `active` as playback start. Treat `idle` as playback inactive.

Connection signal:

```text
Interface: org.bluez.Device1
Property: Connected
Values:
  true  -> send connection wake if enabled
  false -> mark bluetooth inactive
```

Do not hard-code transport paths such as `/fd2`; object paths can change between sessions.

Add verbose first-run logging for observed Bluetooth paths and state transitions so real Pixel 6 behavior can be validated.

## Daemon Components

### Controller

- Owns source state.
- Owns power-off timer.
- Queues wake and off sequences.
- Does not track amplifier power as authoritative state.

### Serial RI Client

- Opens the configured Arduino serial device.
- Keeps the serial port open to avoid repeated Arduino resets.
- Waits up to `serial_open_delay_ms` after opening for the Arduino `READY` line before sending any command.
- Sends `SEQ` messages.
- Waits for `OK` or `ERR` response before sending the next sequence.
- Logs the echoed `OK SEQ ...` response and can optionally verify it against the requested sequence.
- Reconnects on serial failure.

### Socket API

- Listens on `socket_path`.
- Accepts short-lived CLI client requests from `onkyoctl`.
- Supports source events, manual wake/off, and status.

Suggested client-to-daemon messages can be newline-delimited JSON:

```json
{"source":"airplay","event":"playback-start"}
{"source":"airplay","event":"inactive"}
{"command":"wake"}
{"command":"off"}
{"command":"status"}
```

JSON is acceptable on the Debian side; keep the Arduino protocol simple ASCII.

### Bluetooth Watcher

- Connects to the system bus.
- Subscribes to BlueZ property changes.
- Emits controller events for Bluetooth connection and playback transitions.

### MQTT Publishing

Set `mqtt_broker` to a loopback or private IP address with a port, as in the
[example configuration](configs/config.example.toml). The daemon publishes
over plain TCP using MQTT 5 and the fixed client ID `onkyoctl`. Use a trusted
network and one instance per broker. Grant the publisher write access to
the three topics below. The daemon subscribes to nothing.

For password authentication, set `mqtt_username` and `mqtt_password_file`.
Use an absolute path to a regular file owned by the daemon user with mode
`0600` or `0400`, a single link and one line. An unreadable password file
disables publishing and logs a warning.

| Topic | Retained | Payload |
| --- | --- | --- |
| `onkyoctl/availability` | Yes | `online` on connection, `offline` on shutdown or via the broker's last will |
| `onkyoctl/state` | Yes | Complete snapshot on connection, on change and every 30 seconds while quiet |
| `onkyoctl/event` | No | One playback or connection transition or completed command |

Use `observedAtMs` to judge the age of the snapshot. Rapid changes can
share one snapshot of the latest state. `powerOffAtMs` appears only while
the timer is pending. `lastCommand` appears after the first command finishes.

```json
{"version":1,"observedAtMs":1797076800000,"airPlayPlaying":false,"bluetoothConnected":true,"bluetoothPlaying":false,"powerOffPending":true,"powerOffAtMs":1797076920000,"lastCommand":{"atMs":1797076790000,"ok":true}}
```

| Event kind | Possible outcomes |
| --- | --- |
| `airplay` | `started`, `stopped` |
| `bluetooth` | `started`, `stopped` (including a disconnect during playback) |
| `connection` | `connected`, `disconnected` |
| `command` | `succeeded`, `failed` |

```json
{"version":1,"id":"k3j9x0q2m1a-7","occurredAtMs":1797076795000,"kind":"command","outcome":"succeeded"}
```

Messages use QoS 1. Deduplicate events by `id`. Distinct events can share a
millisecond. Startup discovery, repeated state callbacks and heartbeats
generate no transition events. Each completed request produces one command
event, even if it takes multiple serial chunks. Refused or skipped commands
produce none. Success means the Arduino acknowledged the sequence. RI
cannot confirm the amplifier's state.

The controller never waits for the broker. The publisher keeps the latest
state and a bounded queue of 32 events in memory. An outage or a full queue
can lose events. Reconnects use backoff from one second to a minute and
publish a fresh snapshot without replaying past events.

These messages reveal when playback and commands occur. Restrict subscriber
access accordingly. Payloads omit command names and arguments, device and
media identifiers, error text and credentials.

## Systemd Unit

Use systemd `RuntimeDirectory` so the daemon has a clean socket directory under `/run`.

```ini
[Unit]
Description=Onkyo RI controller
After=bluetooth.service bluealsa.service shairport-sync.service
Wants=bluetooth.service bluealsa.service

[Service]
Type=simple
ExecStart=/usr/local/bin/onkyoctl serve --config /etc/onkyoctl/config.toml
Restart=on-failure
RestartSec=2
RuntimeDirectory=onkyoctl
RuntimeDirectoryMode=0755

[Install]
WantedBy=multi-user.target
```

## Implementation Milestones

1. Create Go module under `service/`.
2. Implement config loading and defaults.
3. Implement serial `SEQ` sender with a fake serial interface for tests.
4. Implement controller state machine and power-off timer tests.
5. Implement Unix socket server and short-lived CLI commands.
6. Implement systemd unit and example config.
7. Implement BlueZ D-Bus watcher.
8. Add diagnostic logging for first hardware validation.
9. Build Arduino firmware to parse and execute `SEQ` messages.
10. Validate RI codes on the actual A-9010 and update config defaults if needed.

## Tests

Unit tests should cover:

- TOML defaults and parsing.
- Serial message formatting.
- Controller sends wake on Bluetooth connection.
- Controller sends wake again on playback start.
- Bluetooth connection alone does not mark playback active.
- Power-off timer only starts when playback sources are inactive.
- Power-off timer is cancelled when playback restarts.
- Repeated playback starts send repeated wake sequences.
- Socket request parsing.
- BlueZ property parsing for `MediaTransport1.State` and `Device1.Connected`.
- MQTT snapshots, transition identity, queue limits, loss of contact, reconnect and clean shutdown.

Manual validation steps:

```bash
cd service
go test ./...
go build ./cmd/onkyoctl
./onkyoctl serve --config configs/config.example.toml
./onkyoctl status
./onkyoctl wake
./onkyoctl off
```

Hardware validation has confirmed the default RI wake and off codes. Remaining hardware validation should confirm:

- Bluetooth `MediaTransport1.State` transitions from the Pixel 6.
- AirPlay Shairport hooks fire at the expected times.
