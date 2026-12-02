package tests

import (
	"bytes"
	"context"
	"image/jpeg"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/avutil"
)

// SPEC §8.11.3 (spec 0.105.0): the daemon decodes the frame at each keyframe
// time and scales it to media.captions.image_height pixels with the aspect
// ratio kept. It never scales a frame up. Each image is a JPEG.

func makeTestVideo(t *testing.T, size string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	path := filepath.Join(t.TempDir(), "clip.mp4")
	cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=size="+size+":rate=25:duration=2",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot make a test video: %v: %s", err, out)
	}
	return path
}

func frameSize(t *testing.T, data []byte) (int, int) {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("the frame is not a JPEG: %v", err)
	}
	b := img.Bounds()
	return b.Dx(), b.Dy()
}

func TestExtractFrameJPEG0105_ScalesDownKeepingAspect(t *testing.T) {
	path := makeTestVideo(t, "640x360")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	data, err := avutil.ExtractFrameJPEG(ctx, path, 1000, 180)
	if err != nil {
		t.Fatalf("ExtractFrameJPEG: %v", err)
	}
	if w, h := frameSize(t, data); w != 320 || h != 180 {
		t.Fatalf("frame = %dx%d, want 320x180", w, h)
	}
}

func TestExtractFrameJPEG0105_NeverScalesUp(t *testing.T) {
	path := makeTestVideo(t, "320x240")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	data, err := avutil.ExtractFrameJPEG(ctx, path, 500, 720)
	if err != nil {
		t.Fatalf("ExtractFrameJPEG: %v", err)
	}
	if w, h := frameSize(t, data); w != 320 || h != 240 {
		t.Fatalf("frame = %dx%d, want the video's own 320x240", w, h)
	}
}

func TestExtractFrameJPEG0105_PastTheEndIsAnError(t *testing.T) {
	path := makeTestVideo(t, "320x240")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := avutil.ExtractFrameJPEG(ctx, path, 60000, 720); err == nil {
		t.Fatal("a time past the end of the video must be an error")
	}
	if _, err := avutil.ExtractFrameJPEG(ctx, path, -1, 720); err == nil {
		t.Fatal("a negative time must be an error")
	}
}
