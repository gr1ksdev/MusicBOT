package assistant

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"

	"musicbot/internal/player"
)

func TestExtractConnectionParams(t *testing.T) {
	updates := &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateGroupCallConnection{Presentation: true, Params: tg.DataJSON{Data: "presentation"}},
		&tg.UpdateGroupCallConnection{Params: tg.DataJSON{Data: `{"transport":{}}`}},
	}}
	params, found := extractConnectionParams(updates)
	if !found || params != `{"transport":{}}` {
		t.Fatalf("params=%q found=%v", params, found)
	}
	if _, found := extractConnectionParams(&tg.Updates{}); found {
		t.Fatal("expected not found on empty updates")
	}
	if _, found := extractConnectionParams(nil); found {
		t.Fatal("expected not found on nil")
	}
}

func TestParseJoinSSRC(t *testing.T) {
	if got := parseJoinSSRC(`{"ssrc":12345,"ufrag":"x"}`); got != 12345 {
		t.Fatalf("ssrc=%d", got)
	}
	if got := parseJoinSSRC(`not json`); got != 0 {
		t.Fatalf("ssrc=%d, want 0", got)
	}
	if got := parseJoinSSRC(`{}`); got != 0 {
		t.Fatalf("ssrc=%d, want 0", got)
	}
}

func TestBuildNTGPCMArgs(t *testing.T) {
	args := strings.Join(buildNTGPCMArgs("song.mp3", 0), " ")
	for _, want := range []string{"-i song.mp3", "-ac 2", "-ar 48000", "-f s16le", "pipe:1"} {
		if !strings.Contains(args, want) {
			t.Errorf("args %q missing %q", args, want)
		}
	}
	if strings.Contains(args, "-ss") {
		t.Errorf("offset 0 must not seek: %q", args)
	}
	args = strings.Join(buildNTGPCMArgs("song.mp3", 90*time.Second), " ")
	if !strings.Contains(args, "-ss 90.000") {
		t.Errorf("seek args missing -ss: %q", args)
	}
	// The lib sink consumes 10ms frames and ignores the byte count:
	// anything else chops the audio (see ntgcalls_engine.go).
	if ntgFrameBytes != 1920 || ntgFrameDur != 10*time.Millisecond {
		t.Errorf("frame=%d bytes/%s, want 1920/10ms (10ms s16le 48k stereo)", ntgFrameBytes, ntgFrameDur)
	}
}

func TestNewVoiceSessionGotdAndUnknown(t *testing.T) {
	base := &GotdSession{}
	voice, err := NewVoiceSession(base, EngineGotd, slog.Default())
	if err != nil || voice != player.VoiceSession(base) {
		t.Fatalf("gotd engine: voice=%v err=%v", voice, err)
	}
	if _, err := NewVoiceSession(base, "bogus", slog.Default()); err == nil {
		t.Fatal("unknown engine must error")
	}
}

// fakeNTGEngine records calls; no native lib, no call.
type fakeNTGEngine struct {
	mu       sync.Mutex
	frames   int
	frameLen int
	paused   int
	resumed  int
	stopped  int
	bitrate  uint32
	lastCap  int64
	cb       func(chatID int64, state ntgConnectionState)
}

func (f *fakeNTGEngine) CreateCall(int64) (string, error) { return `{"ssrc":1}`, nil }
func (f *fakeNTGEngine) SetExternalSource(_ int64, _ uint32, _ uint8, bitrate uint32) error {
	f.mu.Lock()
	f.bitrate = bitrate
	f.mu.Unlock()
	return nil
}
func (f *fakeNTGEngine) Connect(int64, string) error { return nil }
func (f *fakeNTGEngine) SendFrame(_ int64, pcm []byte, captureMs int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames++
	f.frameLen = len(pcm)
	f.lastCap = captureMs
	return nil
}
func (f *fakeNTGEngine) Pause(int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paused++
	return nil
}
func (f *fakeNTGEngine) Resume(int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resumed++
	return nil
}
func (f *fakeNTGEngine) Stop(int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped++
	return nil
}
func (f *fakeNTGEngine) OnConnectionChange(cb func(chatID int64, state ntgConnectionState)) {
	f.cb = cb
}
func (f *fakeNTGEngine) Version() string { return "fake" }
func (f *fakeNTGEngine) Close()          {}

type fakeCtl struct {
	mu        sync.Mutex
	paused    bool
	skip      bool
	stop      bool
	seeks     chan time.Duration
	positions []time.Duration
}

func newFakeCtl() *fakeCtl { return &fakeCtl{seeks: make(chan time.Duration, 4)} }
func (c *fakeCtl) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paused
}
func (c *fakeCtl) setPaused(v bool) {
	c.mu.Lock()
	c.paused = v
	c.mu.Unlock()
}
func (c *fakeCtl) TakeSkip() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.skip
	c.skip = false
	return v
}
func (c *fakeCtl) TakeStop() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := c.stop
	c.stop = false
	return v
}
func (c *fakeCtl) Seeks() <-chan time.Duration { return c.seeks }
func (c *fakeCtl) ReportPosition(pos time.Duration) {
	c.mu.Lock()
	c.positions = append(c.positions, pos)
	c.mu.Unlock()
}
func (c *fakeCtl) reported() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.positions...)
}

// Publish with a fake engine and a script standing in for ffmpeg that
// emits a fixed amount of PCM: frames must be whole 10ms chunks with
// capture timestamps, and the track must end cleanly.
func TestNTGPublishFeedsWholeFramesAndEnds(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-ffmpeg.sh")
	// 10 frames worth of PCM, ignoring args.
	body := "#!/bin/sh\nhead -c 19200 /dev/zero\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	base := &GotdSession{ffmpegPath: script, ffprobePath: "ffprobe"}
	eng := &fakeNTGEngine{}
	s := newNTGSession(base, eng, slog.Default())
	ref := player.ChatRef{ID: -1001}
	s.joined = &ref

	oc, err := s.Publish(context.Background(), ref,
		&player.PreparedTrack{Title: "t", FilePath: "x.mp3", Duration: 100 * time.Millisecond},
		newFakeCtl())
	if err != nil {
		t.Fatal(err)
	}
	if oc != player.PlayEnded {
		t.Fatalf("outcome=%v, want PlayEnded", oc)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.frames != 10 || eng.frameLen != ntgFrameBytes {
		t.Fatalf("frames=%d len=%d, want 10x%d", eng.frames, eng.frameLen, ntgFrameBytes)
	}
	if eng.lastCap <= 0 {
		t.Fatal("frames must carry a capture timestamp (unix ms), got 0")
	}
}

func TestNTGPublishPauseResumeSkip(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-ffmpeg.sh")
	// Endless PCM (until killed by context cancel in stopSrc).
	body := "#!/bin/sh\nwhile :; do head -c 1920 /dev/zero; done\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	base := &GotdSession{ffmpegPath: script, ffprobePath: "ffprobe"}
	eng := &fakeNTGEngine{}
	s := newNTGSession(base, eng, slog.Default())
	ref := player.ChatRef{ID: -1001}
	s.joined = &ref
	ctl := newFakeCtl()

	done := make(chan player.PlayOutcome, 1)
	go func() {
		oc, _ := s.Publish(context.Background(), ref,
			&player.PreparedTrack{Title: "t", FilePath: "x.mp3", Duration: time.Hour}, ctl)
		done <- oc
	}()
	time.Sleep(150 * time.Millisecond)
	ctl.setPaused(true)
	time.Sleep(150 * time.Millisecond)
	ctl.setPaused(false)
	time.Sleep(150 * time.Millisecond)
	ctl.mu.Lock()
	ctl.skip = true
	ctl.mu.Unlock()

	select {
	case oc := <-done:
		if oc != player.PlaySkipped {
			t.Fatalf("outcome=%v, want PlaySkipped", oc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Publish did not return after skip")
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if eng.paused != 1 || eng.resumed != 1 {
		t.Fatalf("paused=%d resumed=%d, want 1/1", eng.paused, eng.resumed)
	}
	if eng.frames == 0 {
		t.Fatal("expected some frames before skip")
	}
}

func TestNTGPublishRequiresJoined(t *testing.T) {
	s := newNTGSession(&GotdSession{}, &fakeNTGEngine{}, slog.Default())
	_, err := s.Publish(context.Background(), player.ChatRef{ID: 1},
		&player.PreparedTrack{}, newFakeCtl())
	if err == nil {
		t.Fatal("Publish without join must error")
	}
}

func TestNTGLibLogLevel(t *testing.T) {
	cases := []struct {
		level int
		msg   string
		debug bool
		emit  bool
	}{
		{ntgLogInfo, "Count of networks: 5", false, false},
		{ntgLogInfo, "Count of networks: 5", true, true},
		{ntgLogDebug, "whatever", false, false},
		{ntgLogWarning, "AllocationSequence: No STUN server configured, skipping.", false, false},
		{ntgLogWarning, "AllocationSequence: No STUN server configured, skipping.", true, true},
		{ntgLogError, "Unable to set playout device.", false, false},
		{ntgLogWarning, "Failed to initialize recording", false, false},
		{ntgLogWarning, "Factory produced duplicate codecs, ignoring [98:video/VP8/90000/0]", false, false},
		{ntgLogWarning, "real warning", false, true},
		{ntgLogError, "real error", false, true},
	}
	for _, c := range cases {
		if _, emit := ntgLibLogLevel(c.level, c.msg, c.debug); emit != c.emit {
			t.Errorf("level=%d msg=%q debug=%v: emit=%v, want %v", c.level, c.msg, c.debug, emit, c.emit)
		}
	}
}

func TestNTGBitrateFromEnv(t *testing.T) {
	t.Setenv("NTGCALLS_BITRATE_BPS", "")
	if got := ntgBitrateFromEnv(slog.Default()); got != ntgAudioBitrate {
		t.Fatalf("default=%d, want %d", got, ntgAudioBitrate)
	}
	t.Setenv("NTGCALLS_BITRATE_BPS", "96000")
	if got := ntgBitrateFromEnv(slog.Default()); got != 96000 {
		t.Fatalf("env=%d, want 96000", got)
	}
	for _, bad := range []string{"abc", "100", "999999999"} {
		t.Setenv("NTGCALLS_BITRATE_BPS", bad)
		if got := ntgBitrateFromEnv(slog.Default()); got != ntgAudioBitrate {
			t.Fatalf("bad %q -> %d, want default %d", bad, got, ntgAudioBitrate)
		}
	}
}

// Regression (rich player frozen at 0:00): Publish must report the
// playback position back through the controller — advancing while
// playing, frozen while paused, jumping immediately on seek.
func TestNTGPublishReportsPosition(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-ffmpeg.sh")
	body := "#!/bin/sh\nwhile :; do head -c 1920 /dev/zero; done\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	base := &GotdSession{ffmpegPath: script, ffprobePath: "ffprobe"}
	s := newNTGSession(base, &fakeNTGEngine{}, slog.Default())
	ref := player.ChatRef{ID: -1001}
	s.joined = &ref
	ctl := newFakeCtl()

	done := make(chan player.PlayOutcome, 1)
	go func() {
		oc, _ := s.Publish(context.Background(), ref,
			&player.PreparedTrack{Title: "t", FilePath: "x.mp3", Duration: time.Hour}, ctl)
		done <- oc
	}()

	// Advancing: reports arrive and the last one grows past 0.
	deadline := time.Now().Add(3 * time.Second)
	for {
		pos := ctl.reported()
		if len(pos) >= 2 && pos[len(pos)-1] > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("position never advanced, reports=%v", pos)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Pause freezes: no new advancing reports while paused.
	ctl.setPaused(true)
	time.Sleep(150 * time.Millisecond) // let the pause take effect
	frozen := ctl.reported()
	time.Sleep(300 * time.Millisecond)
	after := ctl.reported()
	if len(after) != len(frozen) {
		t.Fatalf("position kept reporting while paused: %v -> %v", frozen, after)
	}
	ctl.setPaused(false)

	// Seek reflects immediately in a report near the target.
	ctl.seeks <- 30 * time.Second
	deadline = time.Now().Add(3 * time.Second)
	for {
		pos := ctl.reported()
		if len(pos) > 0 && pos[len(pos)-1] >= 29*time.Second {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seek not reflected in position reports: %v", pos)
		}
		time.Sleep(20 * time.Millisecond)
	}

	ctl.mu.Lock()
	ctl.skip = true
	ctl.mu.Unlock()
	select {
	case oc := <-done:
		if oc != player.PlaySkipped {
			t.Fatalf("outcome=%v, want PlaySkipped", oc)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Publish did not return after skip")
	}
}
