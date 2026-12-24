// Package storage manages capture files on disk: naming, thumbnails and the
// size limit.
package storage

import (
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

const (
	thumbDir   = ".thumbs"
	thumbWidth = 480
	// inUseWindow protects files that another camera may still be writing.
	inUseWindow = time.Minute
)

// <date>_<time>[_<camera>]_<photo|video>.<ext>; the camera may contain "_".
var captureName = regexp.MustCompile(`^\d{8}_\d{6}(?:_([a-z0-9_-]+))?_(?:photo\.jpe?g|video\.mp4|video(?:\.mp4)?\.h264)$`)

// IsCapture reports whether name is a file this app would have written.
func IsCapture(name string) bool { return captureName.MatchString(name) }

// CameraName returns the camera embedded in a capture filename, or "".
func CameraName(name string) string {
	if m := captureName.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
}

func thumbPath(dir, name string) string { return filepath.Join(dir, thumbDir, name) }

// Remove deletes a capture and its thumbnail.
func Remove(dir, name string) error {
	if err := os.Remove(filepath.Join(dir, name)); err != nil {
		return err
	}
	os.Remove(thumbPath(dir, name))
	return nil
}

var pruneMu sync.Mutex

// Prune deletes the oldest captures until the total is at most maxBytes, and
// returns the deleted names. Files that are not captures are never touched.
// maxBytes <= 0 means no limit.
func Prune(dir string, maxBytes int64) ([]string, error) {
	if maxBytes <= 0 {
		return nil, nil
	}
	pruneMu.Lock()
	defer pruneMu.Unlock()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []os.FileInfo
	var total int64
	for _, e := range entries {
		if !e.Type().IsRegular() || !IsCapture(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, info)
		total += info.Size()
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })

	var deleted []string
	for _, f := range files {
		if total <= maxBytes || time.Since(f.ModTime()) < inUseWindow {
			break
		}
		if err := Remove(dir, f.Name()); err != nil && !os.IsNotExist(err) {
			return deleted, err
		}
		total -= f.Size()
		deleted = append(deleted, f.Name())
	}
	return deleted, nil
}

// thumbMu allows one decode at a time: a 12 MP photo needs tens of MB.
var thumbMu sync.Mutex

// Thumbnail returns the path of a small cached copy of a photo, creating it on
// first use.
func Thumbnail(dir, name string) (string, error) {
	path := thumbPath(dir, name)
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	thumbMu.Lock()
	defer thumbMu.Unlock()
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}

	in, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	defer in.Close()
	src, err := jpeg.Decode(in)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "tmp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	err = jpeg.Encode(tmp, shrink(src, thumbWidth), &jpeg.Options{Quality: 75})
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return path, os.Rename(tmp.Name(), path)
}

// shrink scales src down to width w, averaging a 3x3 sample grid per pixel.
func shrink(src image.Image, w int) image.Image {
	b := src.Bounds()
	if b.Dx() <= w {
		return src
	}
	h := max(1, b.Dy()*w/b.Dx())
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	const n = 3
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var r, g, bl uint32
			for j := 0; j < n; j++ {
				for i := 0; i < n; i++ {
					sr, sg, sb, _ := src.At(
						b.Min.X+(x*n+i)*b.Dx()/(w*n),
						b.Min.Y+(y*n+j)*b.Dy()/(h*n),
					).RGBA()
					r, g, bl = r+sr>>8, g+sg>>8, bl+sb>>8
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / (n * n)), uint8(g / (n * n)), uint8(bl / (n * n)), 255})
		}
	}
	return dst
}
