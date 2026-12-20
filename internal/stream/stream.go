// Package stream turns a downloaded audio file into a realtime feed of Opus
// frames suitable for Telegram group calls.
//
// The downloaded file is read locally (never streamed straight from the
// internet) and ffmpeg either copies an already-compatible Opus stream or
// transcodes to Opus 48 kHz stereo, 20 ms frames, exactly as negotiated by
// the gotd group-call transport.
package stream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrProbeUnavailable means ffprobe is not installed/usable. Callers may
// fall back to transcoding instead of stream-copying.
var ErrProbeUnavailable = errors.New("ffprobe unavailable")

// ProbeResult is the subset of ffprobe data this bot cares about.
type ProbeResult struct {
	Codec      string
	SampleRate int
	Channels   int
	Duration   time.Duration
}

// ProbeFile runs ffprobe on path and returns codec/sample-rate/channels/duration.
func ProbeFile(ctx context.Context, ffprobePath, path string) (ProbeResult, error) {
	if _, err := os.Stat(path); err != nil {
		return ProbeResult{}, err
	}
	cmd := exec.CommandContext(ctx, ffprobePath,
		"-v", "error",
		"-select_streams", "a:0",
		"-show_entries", "stream=codec_name,sample_rate,channels:format=duration",
		"-of", "json", path,
	)
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return ProbeResult{}, fmt.Errorf("%w: %s", ErrProbeUnavailable, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return ProbeResult{}, fmt.Errorf("%w: %v", ErrProbeUnavailable, err)
	}
	var parsed struct {
		Streams []struct {
			CodecName  string `json:"codec_name"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
		} `json:"streams"`
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return ProbeResult{}, fmt.Errorf("%w: %v", ErrProbeUnavailable, err)
	}
	if len(parsed.Streams) == 0 {
		return ProbeResult{}, fmt.Errorf("%w: no audio stream found", ErrProbeUnavailable)
	}
	res := ProbeResult{
		Codec:    parsed.Streams[0].CodecName,
		Channels: parsed.Streams[0].Channels,
	}
	res.SampleRate, _ = strconv.Atoi(parsed.Streams[0].SampleRate)
	if secs, err := strconv.ParseFloat(parsed.Format.Duration, 64); err == nil && secs > 0 {
		res.Duration = time.Duration(secs * float64(time.Second))
	}
	return res, nil
}

// ProducerFactory creates frame sources from local files.
type FFmpegProducer struct {
	FFmpegPath  string
	FFprobePath string
	Bitrate     string // e.g. "192k"

	mu     sync.Mutex
	probes map[string]ProbeResult
}

func NewFFmpegProducer(ffmpegPath, ffprobePath, bitrate string) *FFmpegProducer {
	if bitrate == "" {
		bitrate = "192k"
	}
	return &FFmpegProducer{
		FFmpegPath:  ffmpegPath,
		FFprobePath: ffprobePath,
		Bitrate:     bitrate,
		probes:      make(map[string]ProbeResult),
	}
}

func (p *FFmpegProducer) probe(ctx context.Context, path string) (ProbeResult, bool) {
	p.mu.Lock()
	if cached, ok := p.probes[path]; ok {
		p.mu.Unlock()
		return cached, true
	}
	p.mu.Unlock()

	res, err := ProbeFile(ctx, p.FFprobePath, path)
	if err != nil {
		return ProbeResult{}, false
	}
	p.mu.Lock()
	p.probes[path] = res
	p.mu.Unlock()
	return res, true
}

// Start launches ffmpeg for path at offset and returns a stream of Opus frames.
func (p *FFmpegProducer) Start(ctx context.Context, path string, offset time.Duration) (*Producer, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}

	probe, probed := p.probe(ctx, path)
	streamCopy := probed && probe.Codec == "opus" && probe.SampleRate == 48000 && probe.Channels == 2

	childCtx, cancel := context.WithCancel(ctx)
	args := []string{"-hide_banner", "-loglevel", "error"}
	if offset > 0 {
		args = append(args, "-ss", strconv.FormatFloat(offset.Seconds(), 'f', 3, 64))
	}
	args = append(args, "-i", path, "-vn")
	if streamCopy {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args,
			"-ac", "2", "-ar", "48000",
			"-c:a", "libopus", "-b:a", p.Bitrate,
			"-application", "audio", "-frame_duration", "20",
			"-compression_level", "10", "-vbr", "on",
		)
	}
	args = append(args, "-f", "ogg", "pipe:1")

	cmd := exec.CommandContext(childCtx, p.FFmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("ffmpeg stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start ffmpeg (is it installed and built with libopus?): %w", err)
	}

	prod := &Producer{
		ctx:    childCtx,
		cancel: cancel,
		frames: make(chan []byte, 250), // ~5 seconds of frames of read-ahead
		done:   make(chan struct{}),
	}
	go prod.run(stdout, cmd, &stderr)
	return prod, nil
}

// Producer is one running ffmpeg frame source.
type Producer struct {
	ctx     context.Context
	cancel  context.CancelFunc
	frames  chan []byte
	done    chan struct{}
	closeMu sync.Once
	waitErr error
	stderr  *bytes.Buffer
}

func (p *Producer) Frames() <-chan []byte { return p.frames }

func (p *Producer) run(stdout io.ReadCloser, cmd *exec.Cmd, stderr *bytes.Buffer) {
	defer close(p.done)
	defer close(p.frames)
	p.stderr = stderr

	ogg := &OggDemuxer{r: bufio.NewReader(stdout)}
	// Skip OpusHead + OpusTags header packets.
	for i := 0; i < 2; i++ {
		if _, err := ogg.Next(); err != nil {
			p.waitErr = runErr(cmd, err)
			return
		}
	}
	for {
		frame, err := ogg.Next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				p.waitErr = runErr(cmd, err)
			} else {
				p.waitErr = cmd.Wait()
			}
			return
		}
		select {
		case p.frames <- append([]byte(nil), frame...):
		case <-p.ctx.Done():
			p.waitErr = cmd.Wait()
			return
		}
	}
}

func runErr(cmd *exec.Cmd, cause error) error {
	if werr := cmd.Wait(); werr != nil {
		return fmt.Errorf("%w (ffmpeg: %v)", cause, werr)
	}
	return cause
}

// Close stops ffmpeg and waits for the producer goroutine to finish.
func (p *Producer) Close() error {
	p.closeMu.Do(func() {
		p.cancel()
	})
	<-p.done
	if p.waitErr != nil {
		// Context cancellation during skip/stop/seek is expected; only
		//surface real failures to the caller as informational error text.
		msg := p.waitErr.Error()
		if strings.Contains(msg, "context canceled") || strings.Contains(msg, "signal: killed") {
			return nil
		}
		if p.stderr != nil && p.stderr.Len() > 0 {
			return fmt.Errorf("%w (ffmpeg stderr: %s)", p.waitErr, strings.TrimSpace(p.stderr.String()))
		}
		return p.waitErr
	}
	return nil
}

// SilenceFrame generates one valid 20 ms stereo Opus silence frame using
// ffmpeg, falling back to a tiny hand-made Opus silence frame if generation
// is not possible.
func SilenceFrame(ctx context.Context, ffmpegPath string) []byte {
	frame, err := generateSilenceFrame(ctx, ffmpegPath)
	if err == nil && len(frame) > 0 {
		return frame
	}
	// Minimal Opus silence/DTX-style frame (TOC 0xF8, padding/length 0xFF 0xFE).
	// Used only as a fallback when ffmpeg cannot be run at startup; the
	// normal path generates a real encoder-produced silence frame above.
	return []byte{0xF8, 0xFF, 0xFE}
}

func generateSilenceFrame(ctx context.Context, ffmpegPath string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000",
		"-t", "0.04",
		"-c:a", "libopus", "-b:a", "64k", "-frame_duration", "20",
		"-f", "ogg", "pipe:1",
	)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	ogg := &OggDemuxer{r: bufio.NewReader(stdout)}
	for i := 0; i < 2; i++ {
		if _, err := ogg.Next(); err != nil {
			_ = cmd.Wait()
			return nil, err
		}
	}
	frame, err := ogg.Next()
	_ = cmd.Wait()
	if err != nil {
		return nil, err
	}
	return append([]byte(nil), frame...), nil
}

// OggDemuxer extracts whole Ogg packets (Opus frames), reassembling packets
// that span multiple Ogg pages.
type OggDemuxer struct {
	r     io.Reader
	queue [][]byte
	cur   []byte
}

func (d *OggDemuxer) Next() ([]byte, error) {
	for len(d.queue) == 0 {
		if err := d.readPage(); err != nil {
			return nil, err
		}
	}
	pkt := d.queue[0]
	d.queue = d.queue[1:]
	return pkt, nil
}

func (d *OggDemuxer) readPage() error {
	var header [27]byte
	if _, err := io.ReadFull(d.r, header[:]); err != nil {
		return err
	}
	if string(header[0:4]) != "OggS" {
		return fmt.Errorf("invalid Ogg capture pattern %q", header[0:4])
	}
	segments := int(header[26])
	table := make([]byte, segments)
	if _, err := io.ReadFull(d.r, table); err != nil {
		return err
	}
	total := 0
	for _, n := range table {
		total += int(n)
	}
	data := make([]byte, total)
	if _, err := io.ReadFull(d.r, data); err != nil {
		return err
	}
	off := 0
	for _, n := range table {
		d.cur = append(d.cur, data[off:off+int(n)]...)
		off += int(n)
		if n < 255 {
			d.queue = append(d.queue, d.cur)
			d.cur = nil
		}
	}
	return nil
}
