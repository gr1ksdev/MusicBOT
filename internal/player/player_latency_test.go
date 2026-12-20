package player

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
)

// ---------- latency fakes ----------

type latencyPreparer struct {
	mu            sync.Mutex
	resolveGate   chan struct{} // if set, Resolve blocks until closed
	prepareGates  map[string]chan struct{}
	prepareErrs   map[string][]error // consumed in order per title
	prepareCounts map[string]int
	prepareCtxErr map[string]error
	started       chan string
}

func newLatencyPreparer() *latencyPreparer {
	return &latencyPreparer{
		prepareGates:  map[string]chan struct{}{},
		prepareErrs:   map[string][]error{},
		prepareCounts: map[string]int{},
		prepareCtxErr: map[string]error{},
		started:       make(chan string, 32),
	}
}

func (f *latencyPreparer) Resolve(ctx context.Context, input, name string, id int64) ([]*QueueEntry, error) {
	if f.resolveGate != nil {
		select {
		case <-f.resolveGate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []*QueueEntry{{
		Input: input, Title: input, RequestedByName: name, RequestedByID: id,
		MimeType: "audio/webm", CacheKey: input,
	}}, nil
}

func (f *latencyPreparer) Prepare(ctx context.Context, e *QueueEntry) (*PreparedTrack, error) {
	f.mu.Lock()
	f.prepareCounts[e.Title]++
	gate := f.prepareGates[e.Title]
	var err error
	if errs := f.prepareErrs[e.Title]; len(errs) > 0 {
		err = errs[0]
		f.prepareErrs[e.Title] = errs[1:]
	}
	f.mu.Unlock()
	f.started <- e.Title
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			f.mu.Lock()
			f.prepareCtxErr[e.Title] = ctx.Err()
			f.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	return &PreparedTrack{
		Title: e.Title, FilePath: "/fake/" + e.Title,
		MimeType: e.MimeType, Duration: 10 * time.Minute, CacheKey: e.CacheKey,
	}, nil
}

func (f *latencyPreparer) count(title string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prepareCounts[title]
}

func (f *latencyPreparer) ctxErr(title string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prepareCtxErr[title]
}

type latencyVoice struct {
	mu          sync.Mutex
	joinErr     error
	joins       int
	joined      bool
	left        int
	packets     []*rtp.Packet
	joinStarted chan struct{}
}

func newLatencyVoice() *latencyVoice {
	return &latencyVoice{joinStarted: make(chan struct{}, 8)}
}

func (v *latencyVoice) Join(_ context.Context, _ ChatRef) error {
	v.mu.Lock()
	v.joins++
	err := v.joinErr
	if err == nil {
		v.joined = true
	}
	v.mu.Unlock()
	v.joinStarted <- struct{}{}
	return err
}

func (v *latencyVoice) WriteAudio(p *rtp.Packet) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	cp := &rtp.Packet{Header: p.Header, Payload: append([]byte(nil), p.Payload...)}
	v.packets = append(v.packets, cp)
	return nil
}

func (v *latencyVoice) Leave(_ context.Context, _ ChatRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.joined = false
	v.left++
	return nil
}

func (v *latencyVoice) stats() (joins, left int, joined bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.joins, v.left, v.joined
}

func (v *latencyVoice) musicCount(prefix string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	n := 0
	for _, p := range v.packets {
		if strings.HasPrefix(string(p.Payload), prefix) {
			n++
		}
	}
	return n
}

func newLatencyManager(prep *latencyPreparer, voice *latencyVoice, frames int) *Manager {
	return NewManager(Options{
		Preparer:    prep,
		Voice:       voice,
		Producer:    &fakeProducerFactory{frames: frames},
		Silence:     []byte{0},
		FrameDur:    2 * time.Millisecond,
		Startup:     2,
		SeekStart:   1,
		IdleTimeout: 30 * time.Millisecond,
	})
}

// Join starts while Resolve is still blocked (search), not after the
// download: the ICE warm-up hides behind search+download.
func TestJoinStartsDuringResolve(t *testing.T) {
	prep := newLatencyPreparer()
	prep.resolveGate = make(chan struct{})
	voice := newLatencyVoice()
	m := newLatencyManager(prep, voice, 50)
	defer m.Shutdown()

	done := make(chan error, 1)
	go func() {
		_, _, _, err := m.Enqueue(context.Background(), testRef, "songA", "@alice", 1)
		done <- err
	}()

	// Resolve is still gated, but the join must already have started.
	select {
	case <-voice.joinStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("join did not start during Resolve")
	}
	close(prep.resolveGate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })
	if joins, _, _ := voice.stats(); joins != 1 {
		t.Fatalf("joins = %d, want 1", joins)
	}
}

// Prepare failure with an empty queue must not leave the assistant
// sitting in a silent call, and the error stays visible in LastError.
func TestPrepareFailureLeavesCallAndShowsError(t *testing.T) {
	prep := newLatencyPreparer()
	prep.prepareErrs["badSong"] = []error{errors.New("download exploded")}
	voice := newLatencyVoice()
	m := newLatencyManager(prep, voice, 50)
	defer m.Shutdown()

	if _, _, _, err := m.Enqueue(context.Background(), testRef, "badSong", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "voice left after prepare failure", func() bool {
		_, left, joined := voice.stats()
		return left >= 1 && !joined
	})
	snap, _ := m.Snapshot(testRef)
	if !strings.Contains(snap.LastError, "download exploded") {
		t.Fatalf("LastError = %q, want prepare error visible", snap.LastError)
	}
}

// Keep-alive: a second /play while already joined must not re-join.
func TestAlreadyJoinedDoesNotRejoin(t *testing.T) {
	prep := newLatencyPreparer()
	voice := newLatencyVoice()
	m := newLatencyManager(prep, voice, 6)
	m.idleTimeout = 5 * time.Second
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle keep-alive", func() bool {
		snap, _ := m.Snapshot(testRef)
		return snap.State == StateIdle && snap.Running && voice.musicCount("songA#") >= 6
	})
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songB playing", func() bool { return voice.musicCount("songB#") >= 2 })
	if joins, _, _ := voice.stats(); joins != 1 {
		t.Fatalf("joins = %d, want 1 (no re-join during keep-alive)", joins)
	}
	m.Stop(testRef)
}

// Final join failure is not masked: track requeued, error in LastError.
func TestJoinFailureVisibleAndRequeued(t *testing.T) {
	prep := newLatencyPreparer()
	voice := newLatencyVoice()
	voice.joinErr = errors.New("no active voice chat")
	m := newLatencyManager(prep, voice, 50)
	defer m.Shutdown()

	if _, _, _, err := m.Enqueue(context.Background(), testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "join failure surfaced", func() bool {
		snap, _ := m.Snapshot(testRef)
		// Track is preserved at the front (surfaced as current);
		// snap.Queue excludes the surfaced front track.
		return strings.Contains(snap.LastError, "no active voice chat") && snap.CurrentTitle == "songA"
	})
	if got := voice.musicCount("songA#"); got != 0 {
		t.Fatalf("songA played %d frames despite join failure", got)
	}
}

// While A plays, B (next) is prefetched; C is not. Skip then plays B
// without preparing it a second time.
func TestPrefetchNextOnlyAndSkipUsesIt(t *testing.T) {
	prep := newLatencyPreparer()
	gateB := make(chan struct{})
	prep.prepareGates["songB"] = gateB
	voice := newLatencyVoice()
	m := newLatencyManager(prep, voice, 400)
	defer m.Shutdown()
	ctx := context.Background()

	for _, title := range []string{"songA", "songB", "songC"} {
		if _, _, _, err := m.Enqueue(ctx, testRef, title, "@alice", 1); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })
	waitFor(t, "songB prefetch started", func() bool { return prep.count("songB") == 1 })
	if got := prep.count("songC"); got != 0 {
		t.Fatalf("songC prepared %d times; only the next track may prefetch", got)
	}

	close(gateB) // prefetch completes while A still plays
	// Give the prefetch goroutine a moment to deliver its result.
	waitFor(t, "prefetch result stored", func() bool {
		p := m.getOrCreate(testRef)
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.pfEntry != nil && len(p.pfDone) == 1
	})

	if _, ok := m.Skip(testRef); !ok {
		t.Fatal("Skip returned ok=false")
	}
	waitFor(t, "songB playing after skip", func() bool { return voice.musicCount("songB#") >= 2 })
	if got := prep.count("songB"); got != 1 {
		t.Fatalf("songB prepared %d times, want 1 (prefetch consumed, no duplicate)", got)
	}
	m.Stop(testRef)
}

// A failed prefetch does not break playback and retries on the track's turn.
func TestPrefetchErrorRetriesAtTurn(t *testing.T) {
	prep := newLatencyPreparer()
	prep.prepareErrs["songB"] = []error{errors.New("quota blip")}
	voice := newLatencyVoice()
	m := newLatencyManager(prep, voice, 400)
	defer m.Shutdown()
	ctx := context.Background()

	for _, title := range []string{"songA", "songB"} {
		if _, _, _, err := m.Enqueue(ctx, testRef, title, "@alice", 1); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })
	waitFor(t, "songB prefetch attempted", func() bool { return prep.count("songB") == 1 })
	// Current playback unaffected by the prefetch failure.
	before := voice.musicCount("songA#")
	waitFor(t, "songA keeps playing", func() bool { return voice.musicCount("songA#") > before+2 })

	if _, ok := m.Skip(testRef); !ok {
		t.Fatal("Skip returned ok=false")
	}
	waitFor(t, "songB playing after retry", func() bool { return voice.musicCount("songB#") >= 2 })
	if got := prep.count("songB"); got != 2 {
		t.Fatalf("songB prepared %d times, want 2 (prefetch + retry at turn)", got)
	}
	m.Stop(testRef)
}

// Stop cancels an in-flight prefetch instead of letting it download on.
func TestStopCancelsPrefetch(t *testing.T) {
	prep := newLatencyPreparer()
	prep.prepareGates["songB"] = make(chan struct{}) // never released
	voice := newLatencyVoice()
	m := newLatencyManager(prep, voice, 400)
	defer m.Shutdown()
	ctx := context.Background()

	for _, title := range []string{"songA", "songB"} {
		if _, _, _, err := m.Enqueue(ctx, testRef, title, "@alice", 1); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })
	waitFor(t, "songB prefetch started", func() bool { return prep.count("songB") == 1 })

	if _, ok := m.Stop(testRef); !ok {
		t.Fatal("Stop returned ok=false")
	}
	waitFor(t, "prefetch context cancelled", func() bool {
		return errors.Is(prep.ctxErr("songB"), context.Canceled)
	})
	waitFor(t, "voice left after stop", func() bool {
		_, left, _ := voice.stats()
		return left >= 1
	})
}
