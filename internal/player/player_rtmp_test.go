package player

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
)

// fakeRTMPPublisher implements FilePublisher: it records Publish calls and
// returns PlayEnded after ~30ms of unpaused time, or immediately when the
// controller reports skip/stop.
type fakeRTMPPublisher struct {
	voice   *fakeVoice
	enabled bool

	mu    sync.Mutex
	calls []string
}

func (f *fakeRTMPPublisher) Join(ctx context.Context, ref ChatRef) error {
	return f.voice.Join(ctx, ref)
}

func (f *fakeRTMPPublisher) WriteAudio(pkt *rtp.Packet) error {
	return f.voice.WriteAudio(pkt)
}

func (f *fakeRTMPPublisher) Leave(ctx context.Context, ref ChatRef) error {
	return f.voice.Leave(ctx, ref)
}

func (f *fakeRTMPPublisher) PublishEnabled() bool { return f.enabled }

func (f *fakeRTMPPublisher) Publish(ctx context.Context, _ ChatRef, prepared *PreparedTrack, ctl TrackController) (PlayOutcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, prepared.Title)
	f.mu.Unlock()

	elapsed := time.Duration(0)
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return PlayStopped, nil
		case <-ticker.C:
			if ctl.TakeStop() {
				return PlayStopped, nil
			}
			if ctl.TakeSkip() {
				return PlaySkipped, nil
			}
			if !ctl.Paused() {
				elapsed += 2 * time.Millisecond
				if elapsed >= 30*time.Millisecond {
					return PlayEnded, nil
				}
			}
		}
	}
}

func (f *fakeRTMPPublisher) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func newRTMPTestManager() (*Manager, *fakeVoice, *fakeRTMPPublisher) {
	voice := &fakeVoice{}
	pub := &fakeRTMPPublisher{voice: voice, enabled: true}
	prod := &fakeProducerFactory{frames: 10}
	prep := &fakePreparer{frames: 10, frameDur: 2 * time.Millisecond}
	m := NewManager(Options{
		Preparer:    prep,
		Voice:       pub,
		Producer:    prod,
		Silence:     []byte{0},
		FrameDur:    2 * time.Millisecond,
		Startup:     2,
		SeekStart:   1,
		IdleTimeout: 30 * time.Millisecond,
	})
	return m, voice, pub
}

func TestPlayerDelegatesToFilePublisher(t *testing.T) {
	m, voice, pub := newRTMPTestManager()
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "both tracks published via RTMP delegate", func() bool {
		return len(pub.Calls()) >= 2
	})
	waitFor(t, "voice left after queue drained", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})

	packets, _, _ := voice.snapshot()
	if len(packets) != 0 {
		t.Fatalf("RTP packets were written (%d); FilePublisher path must bypass WriteAudio", len(packets))
	}
	calls := pub.Calls()
	if len(calls) != 2 || calls[0] != "songA" || calls[1] != "songB" {
		t.Fatalf("publish calls = %v", calls)
	}
}

func TestPublishDisabledFallsBackToRTP(t *testing.T) {
	// Regression: a session that implements Publish but has it disabled
	// (e.g. GotdSession in WebRTC mode) must use the RTP path, not delegate.
	m, voice, pub := newRTMPTestManager()
	pub.enabled = false
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "worker left after RTP playback", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})
	if len(pub.Calls()) != 0 {
		t.Fatalf("Publish called despite PublishEnabled=false: %v", pub.Calls())
	}
	if got := voice.musicCount("songA#"); got == 0 {
		t.Fatal("expected RTP music frames, got none")
	}
}

func TestPlayerRTMPSkipViaController(t *testing.T) {
	m, _, pub := newRTMPTestManager()
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "first publish started", func() bool { return len(pub.Calls()) >= 1 })
	if _, ok := m.Skip(testRef); !ok {
		t.Fatal("Skip returned ok=false")
	}
	waitFor(t, "second track published after skip", func() bool { return len(pub.Calls()) >= 2 })
}
