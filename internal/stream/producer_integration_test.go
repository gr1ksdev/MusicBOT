package stream

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestFFmpegProducerReal exercises the real ffmpeg pipeline. It is skipped
// when ffmpeg/ffprobe are not available (e.g. in a plain `go test` on a
// machine without ffmpeg); run it inside the Docker image for full coverage.
func TestFFmpegProducerReal(t *testing.T) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available; skipping integration test")
	}
	ffprobePath, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available; skipping integration test")
	}

	dir := t.TempDir()
	gen := func(name string, args ...string) string {
		path := filepath.Join(dir, name)
		full := append([]string{"-y", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=2"}, args...)
		full = append(full, path)
		cmd := exec.Command(ffmpegPath, full...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate %s: %v (%s)", name, err, out)
		}
		return path
	}

	// Transcode path: PCM WAV (44.1 kHz) must be converted to Opus 48k stereo.
	wavPath := gen("tone.wav", "-ac", "2", "-ar", "44100")
	// Stream-copy path: Opus 48k stereo WebM should be copied, not re-encoded.
	webmPath := gen("tone.webm", "-ac", "2", "-ar", "48000", "-c:a", "libopus", "-b:a", "160k")

	for _, tc := range []struct{ name, path string }{
		{"transcode wav->opus", wavPath},
		{"copy opus webm", webmPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := os.Stat(tc.path); err != nil {
				t.Fatal(err)
			}
			producer := NewFFmpegProducer(ffmpegPath, ffprobePath, "128k")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			stream, err := producer.Start(ctx, tc.path, 0)
			if err != nil {
				t.Fatalf("start producer: %v", err)
			}

			count := 0
			for frame := range stream.Frames() {
				if len(frame) == 0 {
					t.Fatal("empty frame")
				}
				count++
			}
			if err := stream.Close(); err != nil {
				t.Fatalf("close producer: %v", err)
			}
			// 2 seconds at 20ms/frame ≈ 100 frames; allow encoder priming slack.
			if count < 80 {
				t.Fatalf("frames = %d, want >= 80 for 2s tone", count)
			}
			t.Logf("frames=%d", count)
		})
	}
}
