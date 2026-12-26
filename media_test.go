package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Some cameras describe the colors with a reserved value.
func TestVideoWithReservedColors(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	for name, filter := range map[string]string{
		"reserved": "h264_metadata=colour_primaries=3", "zero": "h264_metadata=colour_primaries=0", "transfer": "h264_metadata=transfer_characteristics=3",
		"valid": "h264_metadata=colour_primaries=9:transfer_characteristics=14:matrix_coefficients=9",
	} {
		p := filepath.Join(dir, name+".mp4")
		if out, err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=red:size=320x240:rate=10:duration=3", "-pix_fmt", "yuv420p",
			"-c:v", "libx264", "-bsf:v", filter, p).CombinedOutput(); err != nil {
			t.Skipf("can't make a test video: %v %s", err, out)
		}
		var res result
		if err := processVideo(context.Background(), p, 100, &res); err != nil {
			t.Errorf("%s: %v", name, err)
		} else if res.W != 320 || res.Duration != 3 || len(res.thumb) == 0 {
			t.Errorf("%s: %dx%d, %d s, %d bytes", name, res.W, res.H, res.Duration, len(res.thumb))
		}
	}
}

func TestToolErrors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "broken.mp4")
	if err := os.WriteFile(p, bytes.Repeat([]byte("nonsense"), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := processVideo(context.Background(), p, 100, &result{}); err == nil || !strings.Contains(err.Error(), "ffprobe: ") {
		t.Error(err)
	}
	_, err := exec.Command("sh", "-c", "echo '[h264 @ 0x12ab] [enc @ 0x3] the cause' >&2; echo later >&2; exit 161").Output()
	if got := toolError("ffmpeg", err).Error(); got != "ffmpeg: the cause (exit status 161)" {
		t.Error(got)
	}
}

func TestValidColors(t *testing.T) {
	if got := validColors(map[string]string{"color_primaries": "reserved", "color_transfer": "smpte2084", "color_space": "bt2020nc"}); got != "setparams=color_primaries=bt709" {
		t.Error(got)
	}
}
