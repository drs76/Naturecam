package camera

import (
	"io"
	"slices"
	"strings"
	"testing"

	"naturecam/internal/config"
)

func TestPreviewErrorOutputIsKept(t *testing.T) {
	ps, err := startStreamCmd("sh", "-c", "echo frame; echo 'camera is busy' >&2; exit 3")
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(ps.Pipe())
	ps.Stop()
	if string(out) != "frame\n" {
		t.Errorf("stdout = %q", out)
	}
	if got := ps.ErrorOutput(); got != "camera is busy" {
		t.Errorf("ErrorOutput = %q", got)
	}
}

func TestTailBufferKeepsOnlyTheEnd(t *testing.T) {
	b := &tailBuffer{max: 10}
	for i := 0; i < 1000; i++ {
		b.Write([]byte("noise noise "))
	}
	b.Write([]byte("0123456789"))
	if b.String() != "0123456789" || len(b.buf) != 10 {
		t.Errorf("got %q (%d bytes)", b.String(), len(b.buf))
	}
}

func TestStillWarmup(t *testing.T) {
	args := func(model string) string {
		cfg := &config.Config{Camera: config.CameraConfig{Model: model}}
		return strings.Join(stillLibcameraArgs(cfg, StillOptions{Width: 1, Height: 1, OutputPath: "x"}), " ")
	}
	if a := args("hq"); !strings.Contains(a, "-t 1000") {
		t.Errorf("hq: %s", a)
	}
	// Autofocus needs the longer default warm-up to finish focusing.
	if a := strings.Fields(args("module3")); slices.Contains(a, "-t") {
		t.Errorf("module3: %v", a)
	}
}
