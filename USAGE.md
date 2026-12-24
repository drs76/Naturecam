# Nature Cam — Usage Guide

A Go motion-detection camera daemon for Raspberry Pi 4. Watches a bird feeder or garden, captures photos and video when motion is detected, and serves a web gallery on your local network.

---

## Table of Contents

1. [Prerequisites](#prerequisites)
2. [Installation](#installation)
3. [Configuration](#configuration)
4. [Running](#running)
5. [Web Gallery](#web-gallery)
6. [REST API](#rest-api)
7. [Camera Models](#camera-models)
8. [Multi-Camera Setup](#multi-camera-setup)
9. [Tuning Motion Detection](#tuning-motion-detection)
10. [Running as a Service](#running-as-a-service)
11. [Troubleshooting](#troubleshooting)

---

## Prerequisites

### On the Raspberry Pi

```bash
# Required for CSI cameras (HQ, Module 2/3, Arducam)
# Provides rpicam-still, rpicam-vid, rpicam-hello, etc.
sudo apt install rpicam-apps

# Required for USB webcams AND for wrapping video to .mp4
sudo apt install ffmpeg
```

### Go toolchain (build on Pi or cross-compile from another machine)

```bash
# Check if Go is installed
go version

# Install if needed (on Pi)
sudo apt install golang
```

---

## Installation

### Option A — Build directly on the Pi

```bash
git clone <your-repo>
cd nature-cam
go build -o naturecam ./cmd/naturecam
```

### Option B — Cross-compile from Linux/Mac, copy to Pi

```bash
GOOS=linux GOARCH=arm64 go build -o naturecam ./cmd/naturecam
scp naturecam config.yaml pi@<pi-ip-address>:~/nature-cam/
```

### Option C — Cross-compile for 32-bit Pi OS

```bash
GOOS=linux GOARCH=arm GOARM=7 go build -o naturecam ./cmd/naturecam
```

---

## Configuration

Copy and edit `config.yaml` before first run. The file is fully commented.

```bash
cp config.yaml my-config.yaml
nano my-config.yaml
```

### Minimal single-camera config

```yaml
cameras:
  - name: "garden"
    model: "hq"
    backend: "libcamera"
    index: 0
    zoom: 1.0

output_dir: "/home/pi/captures"
capture_mode: "both"
sensitivity: 8.0
cooldown_secs: 10
video_duration_secs: 10
http_addr: ":8080"
```

### Config reference

| Field | Default | Description |
|---|---|---|
| `output_dir` | `./captures` | Where photos and videos are saved |
| `capture_mode` | `both` | `photo`, `video`, or `both` |
| `sensitivity` | `8.0` | Motion threshold (0–255). Lower = more sensitive |
| `cooldown_secs` | `10` | Minimum seconds from the end of one capture to the next, per camera |
| `max_storage_mb` | `0` | Total size limit for captures; the oldest are deleted first. `0` = no limit |
| `video_duration_secs` | `10` | Length of each video clip in seconds |
| `http_addr` | `:8080` | Address for the web gallery |
| `log_level` | `info` | `debug`, `info`, `warn`, or `error` |
| `log_format` | `text` | `text` (readable) or `json` (log aggregators) |

### Camera entry fields

| Field | Default | Description |
|---|---|---|
| `name` | required | Lowercase label used in filenames and the web UI |
| `model` | `""` | Sensor hint — see [Camera Models](#camera-models) |
| `backend` | `libcamera` | `libcamera` (CSI) or `v4l2` (USB) |
| `device` | `/dev/video0` | V4L2 device path (v4l2 backend only) |
| `index` | `0` | libcamera camera index (libcamera backend only) |
| `preview_width/height` | `640×480` | Preview resolution for motion detection |
| `framerate` | `5` | Preview frames per second |
| `preview_quality` | `50` | JPEG preview quality 1–100 |
| `capture_width/height` | `0` (model max) | Still photo resolution |
| `video_width/height` | `1920×1080` | Video resolution |
| `zoom` | `1.0` | Digital zoom factor (1.0 = no zoom) |

Any field can be overridden per-camera — useful for setting a tighter cooldown or different capture mode on one camera:

```yaml
cameras:
  - name: "feeder"
    backend: "v4l2"
    device: "/dev/video0"
    sensitivity: 5.0       # more sensitive than the global 8.0
    cooldown_secs: 5        # faster re-trigger
    capture_mode: "photo"   # photos only on this camera
```

---

## Running

```bash
./naturecam --config config.yaml
```

On startup you will see logs like:

```
time=2026-03-30T14:35:12Z level=INFO msg="camera ready" name=garden sensor="RPi HQ Camera (IMX477)" backend=libcamera
time=2026-03-30T14:35:12Z level=INFO msg="camera ready" name=feeder backend=v4l2
time=2026-03-30T14:35:12Z level=INFO msg="http server listening" addr=:8080
time=2026-03-30T14:35:12Z level=INFO msg="starting preview stream" camera=garden zoom=1
time=2026-03-30T14:35:12Z level=INFO msg="starting preview stream" camera=feeder zoom=1
```

When motion is detected:

```
time=2026-03-30T14:37:04Z level=INFO msg="motion detected" camera=garden mean_diff=14.32
time=2026-03-30T14:37:04Z level=INFO msg="capturing photo" camera=garden path=/home/pi/captures/20260330_143704_garden_photo.jpg
time=2026-03-30T14:37:05Z level=INFO msg="photo saved" camera=garden path=...
time=2026-03-30T14:37:05Z level=INFO msg="capturing video" camera=garden duration_secs=10
time=2026-03-30T14:37:16Z level=INFO msg="video saved" camera=garden path=...
```

Stop with `Ctrl+C` — the daemon shuts down gracefully.

---

## Web Gallery

Open in any browser on your local network:

```
http://<pi-ip-address>:8080
```

Find your Pi's IP with:

```bash
hostname -I
```

The gallery:
- Shows all captures newest-first with photo/camera badges
- Provides a **zoom slider per camera** in the header — changes take effect immediately without restarting
- Auto-refreshes every 30 seconds
- Each card links to a full viewer with download button

---

## Web Password

Set the `NATURECAM_PASSWORD` environment variable to require a login for the whole web UI and API (HTTP Basic auth, any username). `/health` stays open.

Without a password, the gallery and camera controls are open to your network, but config editing and deletion are disabled.

- Keep the password out of `config.yaml`. That file is in git.
- `output_dir` and `http_addr` can only be changed in the file on the device, not in the web editor.
- Traffic is plain HTTP. Do not forward the port to the internet; use a VPN.

For systemd, put `NATURECAM_PASSWORD=...` in a file that only root can read (mode 600), and add `EnvironmentFile=/etc/naturecam.env` to `[Service]`.

## REST API

| Method | Endpoint | Description |
|---|---|---|
| `GET` | `/` | Web gallery |
| `GET` | `/api/captures` | JSON list of all captures |
| `GET` | `/api/cameras` | JSON list of cameras with current zoom |
| `POST` | `/api/zoom` | Set zoom for a camera |
| `GET` | `/health` | `{"status":"ok"}` |

### Set zoom via API

```bash
# Single camera (camera name optional)
curl -X POST http://pi:8080/api/zoom \
  -H 'Content-Type: application/json' \
  -d '{"zoom": 2.0}'

# Multi-camera (camera name required)
curl -X POST http://pi:8080/api/zoom \
  -H 'Content-Type: application/json' \
  -d '{"camera": "garden", "zoom": 2.0}'
```

### List cameras

```bash
curl http://pi:8080/api/cameras
# [{"name":"garden","model":"hq","backend":"libcamera","zoom":2.0},
#  {"name":"feeder","model":"usb","backend":"v4l2","zoom":1.0}]
```

### List captures

```bash
curl http://pi:8080/api/captures
# [{"filename":"20260330_143512_garden_photo.jpg","size_bytes":4182736,
#   "created_at":"...","type":"photo","camera":"garden","url":"/media/..."}]
```

---

## Camera Models

Set `model` in the camera entry to enable sensor-specific defaults, resolution validation, and autofocus flags.

| `model` | Sensor | Max resolution | Autofocus |
|---|---|---|---|
| `hq` | IMX477 | 4056×3040 (12 MP) | No |
| `module2` | IMX219 | 3280×2464 (8 MP) | No |
| `module3` | IMX708 | 4608×2592 (12 MP) | Yes |
| `module3wide` | IMX708 | 4608×2592 (12 MP) | Yes |
| `arducam64mp` | OV64A40 | 9152×6944 (64 MP) | No |
| `arducam16mp` | IMX519 | 4656×3496 (16 MP) | Yes |
| `usb` | V4L2 | 1920×1080 | No |

> **Arducam 64MP note:** Full resolution produces ~50 MB JPEGs. Consider capping capture resolution to `4624×3472` (~16 MP) for more manageable file sizes:
> ```yaml
> capture_width: 4624
> capture_height: 3472
> ```

The `model` field is optional — libcamera auto-detects your sensor regardless. Omit it or leave it blank if your camera is not in the list.

### Digital zoom

All cameras support digital zoom via the `zoom` field (or the web UI slider). Implemented as a sensor crop (`--roi` on libcamera, `-vf crop` on ffmpeg/V4L2).

| Camera | Practical max zoom |
|---|---|
| `hq` | ~8× |
| `module3` / `module3wide` | ~8× |
| `arducam64mp` | ~16× |
| `arducam16mp` | ~10× |
| `usb` | ~4× |

---

## Multi-Camera Setup

Any combination of CSI and USB cameras can run simultaneously. Each camera is fully independent — motion on one does not affect the other.

### Example: HQ camera (garden) + USB webcam (feeder)

```yaml
cameras:
  - name: "garden"
    model: "hq"
    backend: "libcamera"
    index: 0

  - name: "feeder"
    model: "usb"
    backend: "v4l2"
    device: "/dev/video0"

output_dir: "/home/pi/captures"
sensitivity: 8.0
cooldown_secs: 10
capture_mode: "both"
```

### Example: Two CSI cameras (Pi Compute Module)

```yaml
cameras:
  - name: "left"
    model: "module3"
    backend: "libcamera"
    index: 0

  - name: "right"
    model: "module3"
    backend: "libcamera"
    index: 1
```

### Finding your USB camera device

```bash
ls /dev/video*
# or
v4l2-ctl --list-devices
```

---

## Tuning Motion Detection

Motion is detected by computing the **mean absolute difference of the Y (luma) plane** between consecutive preview frames. The `sensitivity` threshold controls how large that difference must be to trigger a capture.

| `sensitivity` | Behaviour |
|---|---|
| `3–5` | Very sensitive — catches subtle movement; prone to wind/leaf triggers |
| `6–10` | Good starting range for a garden or bird feeder |
| `11–20` | Only triggers on clear, close movement |
| `>20` | Only triggers on large, fast movement |

**Tips:**

- Use `log_level: "debug"` to log the `mean_diff` value of every frame — watch it for a few minutes to find the natural noise floor of your scene, then set `sensitivity` just above it.
- Increase `cooldown_secs` if you are getting long bursts of captures from a single event (e.g. a bird that lingers).
- Lower `framerate` (e.g. `3`) to reduce CPU load; raise it (e.g. `10`) if you are missing fast-moving subjects.
- Keep `preview_width/height` small (640×480 is ideal) — the preview is only used for motion detection, not for saves.

---

## Running as a Service

To run Nature Cam automatically at boot:

```bash
sudo nano /etc/systemd/system/naturecam.service
```

```ini
[Unit]
Description=Nature Cam
After=network.target

[Service]
Type=simple
User=pi
WorkingDirectory=/home/pi/nature-cam
ExecStart=/home/pi/nature-cam/naturecam --config /home/pi/nature-cam/config.yaml
Restart=on-failure
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable naturecam
sudo systemctl start naturecam

# View logs
sudo journalctl -u naturecam -f
```

---

## Troubleshooting

### `rpicam-vid: command not found`

```bash
sudo apt install rpicam-apps
```

### `ffmpeg: command not found`

```bash
sudo apt install ffmpeg
```

Videos will be saved as `.h264` instead of `.mp4` without ffmpeg — they will still play in most browsers via the `<video>` tag.

### Camera not detected

```bash
# List CSI cameras
rpicam-hello --list-cameras

# List V4L2 devices
v4l2-ctl --list-devices
ls /dev/video*
```

### `ERROR RPI ... Device or resource busy`

Another process has the camera open. Check for zombie libcamera processes:

```bash
pkill -f rpicam-vid
pkill -f rpicam-still
```

### No motion detected / too many false triggers

Adjust `sensitivity` — see [Tuning Motion Detection](#tuning-motion-detection). Enable debug logging to see real-time diff values:

```yaml
log_level: "debug"
```

### Gallery shows no captures

Check that `output_dir` exists and is writable, and that the captures directory contains `.jpg` or `.mp4` files:

```bash
ls -lh /home/pi/captures/
```

### Video is `.h264` instead of `.mp4`

ffmpeg is not installed or is failing. Install it:

```bash
sudo apt install ffmpeg
ffmpeg -version
```
