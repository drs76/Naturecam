# Nature Cam

Go nature camera daemon for Raspberry Pi 4 + HQ Camera (or USB webcam).
Detects motion via MJPEG frame differencing and captures photos/video.

## Build

```bash
go build ./cmd/naturecam
```

Cross-compile for Pi:
```bash
GOOS=linux GOARCH=arm64 go build -o naturecam ./cmd/naturecam
```

## Run

```bash
./naturecam --config config.yaml
```

## Pi Prerequisites

```bash
sudo apt install rpicam-apps ffmpeg
```

CSI cameras use `rpicam-still` / `rpicam-vid` (Pi OS Bookworm+).
USB cameras use `ffmpeg` with the V4L2 backend.

## Project Structure

```
cmd/naturecam/main.go       entry point, signal handling
internal/config/            YAML config, camera profiles
internal/camera/            libcamera + V4L2/ffmpeg backends, CameraLock
internal/mjpeg/             raw MJPEG stream parser (SOI/EOI scanning)
internal/motion/            Y-plane luma diff motion detector
internal/capture/           orchestrator: preview → detect → capture → restart
internal/server/            HTTP gallery + live zoom API, login and request checks
internal/storage/           capture filenames, thumbnails, storage limit
config.yaml                 default config (fully commented)
```

## Camera Backends

- `backend: libcamera` — CSI ribbon-cable cameras (HQ, Module 2/3, Arducam)
- `backend: v4l2` — USB webcams via ffmpeg (`device: /dev/video2` on this Pi — see notes below)

## Supported Camera Models

| model | sensor | max res | autofocus |
|---|---|---|---|
| `hq` | IMX477 | 4056×3040 | no |
| `module2` | IMX219 | 3280×2464 | no |
| `module3` | IMX708 | 4608×2592 | yes |
| `module3wide` | IMX708 | 4608×2592 | yes |
| `arducam64mp` | OV64A40 | 9152×6944 | no |
| `arducam16mp` | IMX519 | 4656×3496 | yes |
| `usb` | V4L2 | 1920×1080 | no |

## Multi-Camera Config

```yaml
cameras:
  - name: "garden"        # embedded in filenames: 20260330_143512_garden_photo.jpg
    model: "hq"
    backend: "libcamera"
    index: 0
    zoom: 1.0
  - name: "feeder"
    model: "usb"
    backend: "v4l2"
    device: "/dev/video0"
    zoom: 1.0
```

Single-camera backward compat: old `camera:` (singular) config still works — auto-migrated to `cameras:` list with `name: "cam0"`.

Each camera gets its own `CameraLock`. CSI and USB cameras run fully in parallel.

## Key Config Knobs

- `sensitivity` — mean Y-plane diff threshold (0–255); start at `8.0`, raise to reduce false triggers
- `detect_zone` — per camera, `[left, top, width, height]` in percent; only this box is checked for motion (relative to the zoomed picture)
- `cooldown_secs` — min seconds from the end of one capture to the next (per camera)
- `max_storage_mb` — total capture size limit, oldest deleted first; `0` = no limit
- `NATURECAM_PASSWORD` (env var, not config) — web login; without it, config editing and deletion are off
- `zoom` — digital zoom 1.0–model max; also adjustable live via `POST /api/zoom`
- `capture_mode` — `photo`, `video`, or `both`
- All global defaults can be overridden per-camera in the `cameras:` list

## HTTP API

- `GET /` — web gallery with per-camera zoom sliders (auto-refreshes every 30 s)
- `GET /api/captures` — JSON list of captures (includes `camera` field)
- `GET /api/cameras` — JSON list of cameras with current zoom levels
- `GET /api/zoom` — same as /api/cameras
- `POST /api/zoom {"camera":"garden","zoom":2.0}` — update zoom for one camera
- `POST /api/zone {"camera":"garden","zone":[30,20,40,50]}` — set the detection zone (`[]` = whole picture)
- `GET /api/motion` — live motion score, 10 s peak and threshold per camera
- Zoom, image controls and zone changes are saved to `config.yaml` (needs `NATURECAM_PASSWORD`)
- `GET /health` — `{"status":"ok"}`

## Hardware Notes (this Pi)

**Camera setup:** HQ cam (IMX477) on CSI port + USB webcam ("USB 2.0 Camera: USB Camera", uvcvideo).

**USB camera device node:** `/dev/video2` (not `/dev/video0`).
- `/dev/video0` and `/dev/video1` are unicam/CSI driver nodes used internally by libcamera — they are NOT usable directly by ffmpeg.
- To identify the correct USB device: `v4l2-ctl -d /dev/videoN --info | grep Driver` — look for `uvcvideo`.
- The USB cam appeared on port 3 of the USB hub (`usb-0000:01:00.0-1.3`).

**USB camera dropout issue (2026-03-30):** USB cam was crash-looping with `preview stream closed unexpectedly`. Root cause was a hardware fault — kernel reported `usb 1-1-port3: Cannot enable. Maybe the USB cable is bad?` and `unable to enumerate USB device`. Fix: reseat or replace USB cable. When working, `/dev/video2` reappears and the stream recovers automatically.

**Debugging tip:** when a preview stream dies, the log line `preview stream closed unexpectedly` includes the camera tool's error text in `output=`. To test a camera directly:
```bash
# USB cam preview test
ffmpeg -f v4l2 -framerate 5 -video_size 640x480 -i /dev/video2 -f mjpeg -q:v 17 -t 3 /dev/null

# HQ cam preview test
rpicam-vid --camera 0 --codec mjpeg --width 640 --height 480 --framerate 5 --quality 50 -t 3000 -o /dev/null --nopreview

# Check which /dev/videoN is the USB cam
for d in /dev/video*; do echo "=== $d ==="; v4l2-ctl -d $d --info 2>&1 | grep -E "Driver|Card"; done

# Check for USB errors
dmesg | grep -E "usb|uvc" | tail -20
```
