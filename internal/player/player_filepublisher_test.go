package player

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
)

// fakeFilePublisher implements FilePublisher: it records Publish calls and
// returns PlayEnded after ~30ms of unpaused time, or immediately when the
// controller reports skip/stop.
type fakeFilePublisher struct {
	voice   *fakeVoice
	enabled bool
	playFor time.Duration // unpaused time per track; default 30ms

	mu    sync.Mutex
	calls []string
}

func (f *fakeFilePublisher) Join(ctx context.Context, ref ChatRef) error {
	return f.voice.Join(ctx, ref)
}

func (f *fakeFilePublisher) WriteAudio(pkt *rtp.Packet) error {
	return f.voice.WriteAudio(pkt)
}

func (f *fakeFilePublisher) Leave(ctx context.Context, ref ChatRef) error {
	return f.voice.Leave(ctx, ref)
}

func (f *fakeFilePublisher) PublishEnabled() bool { return f.enabled }

func (f *fakeFilePublisher) Publish(ctx context.Context, _ ChatRef, prepared *PreparedTrack, ctl TrackController) (PlayOutcome, error) {
	f.mu.Lock()
	f.calls = append(f.calls, prepared.Title)
	f.mu.Unlock()

	playFor := f.playFor
	if playFor <= 0 {
		playFor = 30 * time.Millisecond
	}
	elapsed := time.Duration(0)
	ctl.ReportPosition(0)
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
				ctl.ReportPosition(elapsed)
				if elapsed >= playFor {
					return PlayEnded, nil
				}
			}
		}
	}
}

func (f *fakeFilePublisher) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func newFilePublisherTestManager() (*Manager, *fakeVoice, *fakeFilePublisher) {
	voice := &fakeVoice{}
	pub := &fakeFilePublisher{voice: voice, enabled: true}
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
	m, voice, pub := newFilePublisherTestManager()
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "both tracks published via FilePublisher delegate", func() bool {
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
	m, voice, pub := newFilePublisherTestManager()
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

func TestPlayerFilePublisherSkipViaController(t *testing.T) {
	m, _, pub := newFilePublisherTestManager()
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

// Regression (rich player frozen at 0:00 on NTgCalls): positions
// reported by a FilePublisher must land in Snapshot.Position, and
// pause must freeze them.
func TestFilePublisherPositionReachesSnapshot(t *testing.T) {
	m, _, pub := newFilePublisherTestManager()
	pub.playFor = 2 * time.Second
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "snapshot position advancing", func() bool {
		snap, ok := m.Snapshot(testRef)
		return ok && snap.Position >= 20*time.Millisecond
	})
	if _, ok := m.TogglePause(testRef); !ok {
		t.Fatal("Pause returned ok=false")
	}
	// Let any in-flight report land, then the position must freeze.
	time.Sleep(50 * time.Millisecond)
	snap1, _ := m.Snapshot(testRef)
	time.Sleep(120 * time.Millisecond)
	snap2, _ := m.Snapshot(testRef)
	if snap2.Position != snap1.Position {
		t.Fatalf("position moved while paused: %v -> %v", snap1.Position, snap2.Position)
	}
}
