# Nature Cam

Go nature camera daemon for Raspberry Pi. Detects motion via MJPEG frame differencing and captures photos and video. Supports CSI cameras (via libcamera), USB webcams (via ffmpeg/V4L2), and remote MJPEG streams (e.g. go2rtc on a Pi Zero). Multiple cameras run in parallel with independent motion detection.

---

## Table of Contents

- [Quick Start](#quick-start)
- [Prerequisites](#prerequisites)
- [Configuration](#configuration)
  - [Global Settings](#global-settings)
  - [Camera Entries](#camera-entries)
  - [Camera Backends](#camera-backends)
  - [Image Controls](#image-controls)
  - [Trigger Modes](#trigger-modes)
  - [Capture Modes](#capture-modes)
  - [Operating Schedule](#operating-schedule)
  - [Enabled / Disabled](#enabled--disabled)
- [Multi-Camera Setup](#multi-camera-setup)
- [Motion Detection](#motion-detection)
- [Web Interface](#web-interface)
- [HTTP API](#http-api)
- [Hardware Notes](#hardware-notes)

---

## Quick Start

```bash
# Build
go build -o naturecam ./cmd/naturecam

# Cross-compile for Pi (arm64)
GOOS=linux GOARCH=arm64 go build -o naturecam ./cmd/naturecam

# Run
./naturecam --config config.yaml
```

Open `http://<pi-ip>:8080` in a browser.

---

## Prerequisites

```bash
sudo apt install rpicam-apps ffmpeg
```

| Dependency | Used for |
|---|---|
| `rpicam-vid` / `rpicam-still` | libcamera (CSI) preview and capture |
| `ffmpeg` | V4L2 (USB) preview and capture; MP4 muxing for all backends |

---

## Configuration

All configuration lives in a single YAML file (default: `config.yaml`). The config can be edited live via the browser at `/config` — changes are validated and the daemon reloads in-process without dropping the process.

### Global Settings

```yaml
output_dir: "./captures"         # where photos and videos are saved
max_storage_mb: 0                # delete oldest captures above this total size; 0 = no limit
capture_mode: "both"             # photo | video | both
trigger_mode: "motion"           # motion | timed
capture_interval_secs: 60        # timed mode: seconds between captures
sensitivity: 8.0                 # motion: mean luma diff threshold (0–255)
cooldown_secs: 10                # motion: min seconds from the end of one capture to the next
video_duration_secs: 10          # length of each video clip (seconds)
http_addr: ":8080"               # web UI / API listen address
log_level: "info"                # debug | info | warn | error
log_format: "text"               # text | json
```

All global settings can be overridden per camera (see [Camera Entries](#camera-entries)).

### Camera Entries

```yaml
cameras:
  - name: "feeder"               # used in filenames and the web UI; [a-z0-9_-] only
    model: "hq"                  # see supported models below
    backend: "libcamera"         # libcamera | v4l2 | mjpeg
    index: 0                     # libcamera: --camera index (0 or 1 for dual CSI)
    device: "/dev/video2"        # v4l2: V4L2 device node or /dev/v4l/by-id/... path
    url: "http://pi-zero:1984/api/stream.mjpeg?src=cam1"  # mjpeg: stream URL

    # Preview stream — used for motion detection; keep small for performance
    preview_width: 640
    preview_height: 480
    framerate: 5
    preview_quality: 75          # 1–100 (100 = best JPEG quality)

    # Capture resolution — still photos
    capture_width: 0             # 0 = use model maximum
    capture_height: 0

    # Capture resolution — video
    video_width: 1920
    video_height: 1080

    zoom: 1.0                    # digital zoom (1.0–model max); adjustable live
    detect_zone: [30, 20, 40, 50] # watch only this box: left, top, width, height in %; omit = whole picture

    schedule: "06:00-21:00"      # optional: HH:MM-HH:MM active window
    enabled: true                # false = start disabled (toggleable at runtime)

    # Per-camera overrides (zero/empty = use global default)
    sensitivity: 6.0
    cooldown_secs: 15
    capture_mode: "photo"
    trigger_mode: "timed"
    capture_interval_secs: 30
    video_duration_secs: 20

    controls:                    # image quality — see Image Controls section
      brightness: 0.0
      contrast: 1.0
```

**Backward compat:** A single `camera:` key (without the `s`) is automatically migrated to `cameras: [{name: "cam0", ...}]`.

### Camera Backends

#### `libcamera` — CSI cameras

CSI ribbon-cable cameras connected to the Pi's camera port. Uses `rpicam-vid` for preview and `rpicam-still` for photos.

| Model key | Sensor | Max resolution | Autofocus | Max zoom |
|---|---|---|---|---|
| `hq` | IMX477 | 4056 × 3040 | No | 8× |
| `module2` | IMX219 | 3280 × 2464 | No | 6× |
| `module3` | IMX708 | 4608 × 2592 | Yes | 8× |
| `module3wide` | IMX708 (wide) | 4608 × 2592 | Yes | 8× |
| `arducam64mp` | OV64A40 | 9152 × 6944 | No | 16× |
| `arducam16mp` | IMX519 | 4656 × 3496 | Yes | 10× |

Zoom is implemented as `--roi` (region-of-interest crop). Autofocus is triggered as `--autofocus-mode auto` for stills and `continuous` for video.

#### `v4l2` — USB webcams

USB cameras via ffmpeg's V4L2 backend. Set `device` to the V4L2 node for the camera (`/dev/videoN` or a stable `/dev/v4l/by-id/...` path).

```yaml
- name: "bench"
  model: "usb"
  backend: "v4l2"
  device: "/dev/v4l/by-id/usb-Sonix_Technology_Co.__Ltd._USB_2.0_Camera_SN0001-video-index0"
```

The `usb` model profile has a 1920 × 1080 maximum and 4× max zoom. If the camera doesn't support MJPEG at high resolution, lower `capture_width` / `capture_height` (e.g. 1280 × 720).

**Finding the right device node:**
```bash
for d in /dev/video*; do
  echo "=== $d ===" && v4l2-ctl -d $d --info 2>&1 | grep -E "Driver|Card"
done
```
Use the node with driver `uvcvideo`. Nodes with driver `unicam` are internal CSI driver nodes — do not use these with ffmpeg.

**USB stability tips:**
- Prefer USB 2.0 ports over USB 3.0 for webcams; some Sonix-based cameras exhibit `VIDIOC_STREAMON: Protocol error` on USB 3.0.
- If the device disappears (`No such file or directory`) check `dmesg | grep -E "usb|uvc" | tail -20` — `error -71` (EPROTO) means a hardware/cable fault.

#### `mjpeg` — Remote HTTP MJPEG stream

Consumes any HTTP MJPEG stream as a camera source. Useful for a Pi Zero running [go2rtc](https://github.com/AlexxIT/go2rtc) or any other MJPEG server.

```yaml
- name: "pizero"
  model: "usb"
  backend: "mjpeg"
  url: "http://pi-zero:1984/api/stream.mjpeg?src=camera1"
  framerate: 5
  preview_width: 640
  preview_height: 480
  zoom: 1.0
```

- **Preview:** the daemon opens a persistent HTTP connection and reads the multipart MJPEG stream directly — no subprocess needed.
- **Still capture:** `ffmpeg -i <url> -frames:v 1 output.jpg`
- **Video capture:** `ffmpeg -i <url> -t N -c:v libx264 -preset fast output.mp4`
- **Zoom and image controls** apply at capture time via ffmpeg filters; the live preview shows whatever the remote server streams.

### Image Controls

Applied to both preview and capture. Nil/omitted fields use the camera's own defaults.

```yaml
controls:
  # Shared — libcamera and V4L2/ffmpeg eq filter
  brightness: 0.0       # -1.0 to 1.0  (default 0.0)
  contrast: 1.0         #  0.0 to 2.0  (default 1.0)
  saturation: 1.0       #  0.0 to 2.0  (default 1.0)
  sharpness: 1.0        #  0.0 to 2.0  (default 1.0)

  # libcamera only — ignored for v4l2 and mjpeg backends
  shutter_us: 0         # exposure time in microseconds; 0 or omit = auto
  gain: 0.0             # analog gain; 0 or omit = auto
  ev: 0.0               # exposure compensation; -10.0 to 10.0 (default 0.0)
  awb: "auto"           # auto | incandescent | tungsten | fluorescent |
                        # indoor | daylight | cloudy
```

Controls can also be adjusted live from the Setup page or via `POST /api/controls` without restarting.

### Trigger Modes

#### `motion` (default)

Captures when the motion detector fires. The preview stream runs continuously; each frame is compared against the previous one. When the mean luma difference exceeds `sensitivity` and `cooldown_secs` have elapsed since the last capture finished, a capture is triggered.

Key settings:
- `sensitivity` — lower = more sensitive. Start at `8.0`, raise if wind or shadows cause false triggers.
- `cooldown_secs` — minimum gap between captures. Prevents burst-capturing a slow-moving animal.

#### `timed`

Captures on a fixed interval regardless of motion — useful for time-lapse. Motion detection is skipped entirely; the preview stream still runs (and is visible in the web UI).

Key settings:
- `capture_interval_secs` — seconds between captures.

The gallery status bar shows a countdown to the next capture for cameras in timed mode.

### Capture Modes

| Mode | Output |
|---|---|
| `photo` | One JPEG still per trigger |
| `video` | One MP4 clip per trigger (H.264, falls back to raw `.h264` if ffmpeg unavailable) |
| `both` | One JPEG + one MP4 per trigger |

Output filenames: `YYYYMMDD_HHMMSS_{camera-name}_{photo|video}.{jpg|mp4}`

### Operating Schedule

Limit a camera to specific hours of the day.

```yaml
schedule: "06:00-21:00"   # active 6 AM to 9 PM (daytime)
schedule: "21:00-06:00"   # active 9 PM to 6 AM (nighttime, spans midnight)
```

**Format:** `HH:MM-HH:MM` in 24-hour local time.

**Midnight-spanning:** when the end time is earlier than or equal to the start time the window spans midnight. `"21:00-06:00"` means active from 9 PM through midnight to 6 AM.

**Behaviour:**
- Outside the window the camera stops its preview stream and idles.
- The camera resumes within one minute of the window opening.
- The camera stops within one minute of the window closing.
- The web UI shows a `⏱ HH:MM-HH:MM` badge next to each camera — green when inside the window, grey when outside.

**No schedule** (field omitted): the camera runs continuously.

### Enabled / Disabled

```yaml
enabled: false    # start this camera disabled at boot
```

Omit `enabled` or set it to `true` to start enabled (the default).

The enabled state can be toggled at runtime from the web UI (● Live / ○ Off button) or via `POST /api/cameras/enable`. The config-file `enabled` field only sets the initial state — it is not updated when you toggle in the UI.

---

## Multi-Camera Setup

Each entry in the `cameras:` list gets its own independent goroutine with its own motion detector and camera lock. CSI and USB cameras run fully in parallel.

```yaml
cameras:
  - name: "feeder"
    model: "hq"
    backend: "libcamera"
    index: 0
    schedule: "05:30-22:00"

  - name: "bench"
    model: "usb"
    backend: "v4l2"
    device: "/dev/v4l/by-id/usb-Sonix_Technology_Co.__Ltd._USB_2.0_Camera_SN0001-video-index0"
    schedule: "22:00-05:30"   # nighttime only

  - name: "pizero"
    model: "usb"
    backend: "mjpeg"
    url: "http://192.168.1.50:1984/api/stream.mjpeg?src=garden"
```

Rules:
- Each `name` must be unique and match `[a-z0-9_-]+`.
- Global defaults (`sensitivity`, `cooldown_secs`, `capture_mode`, etc.) apply to all cameras unless the camera entry overrides them.
- API requests that target a specific camera pass `"camera": "<name>"` in the JSON body.

---

## Motion Detection

The motion detector works on the Y (luma) plane of the preview JPEG frames:

1. Decode the JPEG frame and extract the Y plane.
2. Compute the mean absolute difference between the current frame and the previous frame, pixel by pixel.
3. If the mean diff exceeds `sensitivity` **and** `cooldown_secs` have elapsed since the last capture finished, emit a motion event.
4. The preview stream is stopped, capture runs, then the preview restarts.

**Tuning sensitivity:**
- Start at `8.0`. If you get false triggers from wind or lighting changes, raise to `12`–`20`.
- For very subtle motion (e.g. a small bird far from the camera), lower to `4`–`6`.
- Log output shows `mean_diff` on each motion event — use this to calibrate.

**Cooldown** prevents the camera from re-triggering immediately after a capture. Set higher (e.g. `30`) for busy feeders where you only want one capture per visit.

---

### Detection zone

`detect_zone` limits motion detection to a box, so that moving bushes elsewhere do not trigger captures. Photos and videos still show the full view.

1. On the Setup page, click **Detection zone**, drag a box around the feeder, and click **Save zone**.
2. Watch the live motion score under the picture. It shows the current score, the peak of the last 10 seconds, and the score that triggers a capture.
3. Set `sensitivity` between the peak you see from wind and the peak you see from a bird.

The box is relative to the zoomed picture. Draw it again if you change the zoom.

---

## Web Interface

| Page | URL | Description |
|---|---|---|
| Gallery | `/` | Photo/video grid with zoom sliders, snapshot, and enable/disable controls. Auto-refreshes every 30 s. |
| Setup | `/setup` | Live preview per camera, zoom, focus trigger, image controls. Click preview to fullscreen. |
| Manage | `/manage` | Bulk file management — filter by camera/date, sort, select and delete. |
| Config | `/config` | Live YAML editor. Save validates the config then reloads the daemon in-process. Ctrl+S to save. |
| Viewer | `/view/<file>` | Full-screen photo viewer or video player for a single capture. |

### Config editor reload flow

1. Edit the YAML and click **Save & Restart** (or Ctrl+S).
2. The server validates the YAML (parse → defaults → constraints). If invalid, the error is shown inline and nothing is written.
3. If valid, `config.yaml` is written and an in-process reload is triggered: all camera goroutines and the HTTP server shut down gracefully, then restart with the new config.
4. The browser polls `/health` every 500 ms and redirects to the gallery once the server is back (typically under one second).

---

## Web Password

Set the `NATURECAM_PASSWORD` environment variable to require a login for the whole web UI and API (HTTP Basic auth, any username). `/health` stays open.

Without a password, the gallery and camera controls are open to your network, but config editing and deletion are disabled.

- Keep the password out of `config.yaml`. That file is in git.
- `output_dir` and `http_addr` can only be changed in the file on the device, not in the web editor.
- Traffic is plain HTTP. Do not forward the port to the internet; use a VPN.

For systemd, put `NATURECAM_PASSWORD=...` in a file that only root can read (mode 600), and add `EnvironmentFile=/etc/naturecam.env` to `[Service]`.

## HTTP API

All endpoints return JSON unless noted. POST bodies are JSON.

### Cameras

**`GET /api/cameras`** — list all cameras and their current state.

```json
[
  {
    "name": "feeder",
    "model": "hq",
    "backend": "libcamera",
    "zoom": 1.5,
    "autofocus": false,
    "trigger_mode": "motion",
    "capture_interval_secs": 60,
    "next_capture_secs": -1,
    "enabled": true,
    "schedule": "06:00-21:00",
    "schedule_active": true
  }
]
```

`next_capture_secs` is `-1` when not in timed mode or the timer hasn't started. `schedule_active` reflects whether the current time is inside the schedule window.

**`POST /api/zoom`** — set zoom for one camera.

```json
{ "camera": "feeder", "zoom": 2.0 }
```

`"camera"` can be omitted when only one camera is configured.

**`POST /api/cameras/enable`** — enable or disable a camera at runtime.

```json
{ "camera": "feeder", "enabled": false }
```

**`POST /api/snapshot`** — trigger an immediate capture.

```json
{ "camera": "feeder" }
```

**`POST /api/focus`** — re-trigger autofocus (libcamera autofocus cameras only).

```json
{ "camera": "feeder" }
```

### Image Controls

**`GET /api/controls`** — get current image controls for all cameras.

**`POST /api/controls`** — update controls for one camera (applied immediately to preview and subsequent captures).

```json
{
  "camera": "feeder",
  "brightness": 0.1,
  "contrast": 1.2,
  "saturation": 0.9,
  "sharpness": 1.0,
  "shutter_us": 5000,
  "gain": 2.0,
  "ev": -0.5,
  "awb": "daylight"
}
```

An omitted field returns to its default. Send every value you want to keep. The exception is `shutter_us`, `gain`, `ev` and `awb` on a camera that is not `libcamera`: it does not use them, so omitted ones stay as they are.

### Saved settings

Zoom, image controls and the detection zone are applied at once and written to `config.yaml`, so they survive a restart. This needs a web password; without one they last until the next restart. The response says which: `"saved": true`, or `"saved": false` with `save_error`. Only the changed setting's line is edited; comments stay.

**`POST /api/zone`** — set the detection zone, `[left, top, width, height]` in percent. An empty list watches the whole picture.

```json
{ "camera": "feeder", "zone": [30, 20, 40, 50] }
```

**`GET /api/motion`** — recent motion scores for each camera. `peak` covers the last 50 frames (10 s at 5 fps).

```json
{ "feeder": { "threshold": 10, "score": 1.2, "peak": 8.4, "live": true } }
```

### Captures

**`GET /api/captures`** — list all captures (newest first).

```json
[
  {
    "filename": "20260406_141712_feeder_photo.jpg",
    "size_bytes": 3145728,
    "created_at": "2026-04-06T14:17:12+01:00",
    "type": "photo",
    "camera": "feeder",
    "url": "/media/20260406_141712_feeder_photo.jpg",
    "view_url": "/view/20260406_141712_feeder_photo.jpg"
  }
]
```

**`POST /api/delete`** — delete one or more captures.

```json
{ "filenames": ["20260406_141712_feeder_photo.jpg"] }
```

Response:
```json
{ "deleted": ["20260406_141712_feeder_photo.jpg"], "errors": {} }
```

### Config

**`GET /api/config`** — returns the raw `config.yaml` content as `text/plain`, with an `ETag` header that identifies this version of the file.

**`POST /api/config`** — validate and apply a new config.

Body: raw YAML text (not JSON). On success triggers an in-process reload and returns:

```json
{ "status": "reloading" }
```

On validation failure returns HTTP 422 with the error message as plain text.

To avoid overwriting someone else's change, send the `ETag` value back in an `If-Match` header. If the file has changed since, nothing is saved and the response is HTTP 412. Without the header the file is always replaced.

### Health

**`GET /health`**

```json
{ "status": "ok" }
```

Used by the config editor browser client to detect when the daemon has finished reloading.

### Live Preview Stream

**`GET /preview/<camera-name>`** — MJPEG stream (`multipart/x-mixed-replace`).

Can be embedded directly in an `<img>` tag:

```html
<img src="/preview/feeder">
```

---

## Hardware Notes

### Identifying USB camera device nodes

On Raspberry Pi OS, `/dev/video0` and `/dev/video1` are often occupied by the internal `unicam` CSI driver. The USB camera may appear as `/dev/video2` or higher.

```bash
for d in /dev/video*; do
  echo "=== $d ===" && v2l2-ctl -d $d --info 2>&1 | grep -E "Driver|Card"
done
```

Use the stable by-id path in config to survive reboots:

```yaml
device: "/dev/v4l/by-id/usb-Sonix_Technology_Co.__Ltd._USB_2.0_Camera_SN0001-video-index0"
```

### USB camera instability

If the camera exhibits `VIDIOC_STREAMON: Protocol error` or repeatedly drops the preview stream:

1. Check `dmesg | grep -E "usb|uvc" | tail -20` — look for `error -71` (EPROTO).
2. Try a different USB port (USB 2.0 ports are often more stable than USB 3.0 for webcams).
3. Try a different USB cable.
4. If the by-id symlink disappears, the camera has physically disconnected from the OS.

### go2rtc on Pi Zero

[go2rtc](https://github.com/AlexxIT/go2rtc) is a lightweight RTSP/MJPEG relay that runs well on a Pi Zero. Configure it to expose the camera as an MJPEG HTTP stream, then point naturecam at it:

```yaml
# go2rtc config (on the Pi Zero)
streams:
  camera1: ffmpeg:device?video=/dev/video0#video=mjpeg

# naturecam config (on the Pi 4)
cameras:
  - name: "remote"
    backend: "mjpeg"
    url: "http://pi-zero.local:1984/api/stream.mjpeg?src=camera1"
```

### Running as a systemd service

```ini
[Unit]
Description=Nature Cam
After=network.target

[Service]
ExecStart=/home/pi/naturecam --config /home/pi/config.yaml
WorkingDirectory=/home/pi
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl enable naturecam
sudo systemctl start naturecam
sudo journalctl -fu naturecam
```

The daemon handles SIGTERM with a graceful shutdown — all camera subprocesses are stopped cleanly before exit.
