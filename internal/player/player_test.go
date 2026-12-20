package player

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
)

// ---------- fakes ----------

type fakePreparer struct {
	frames   int
	frameDur time.Duration
}

func (f *fakePreparer) Resolve(_ context.Context, input, name string, id int64) ([]*QueueEntry, error) {
	return []*QueueEntry{{
		Input:           input,
		Title:           input,
		RequestedByName: name,
		RequestedByID:   id,
		StreamURL:       "fake://" + input,
		MimeType:        "audio/webm",
		CacheKey:        input,
	}}, nil
}

func (f *fakePreparer) Prepare(_ context.Context, e *QueueEntry) (*PreparedTrack, error) {
	return &PreparedTrack{
		Title:    e.Title,
		FilePath: "/fake/" + e.Title,
		MimeType: e.MimeType,
		// Nominal long duration: faixas de teste terminam pelo EOF do
		// produtor fake, não pelo relógio de duração (que roda em 2 ms).
		Duration: 10 * time.Minute,
	}, nil
}

type startRecord struct {
	path   string
	offset time.Duration
}

type fakeProducerFactory struct {
	mu     sync.Mutex
	frames int
	starts []startRecord
}

func (f *fakeProducerFactory) Start(_ context.Context, path string, offset time.Duration) (FrameStream, error) {
	f.mu.Lock()
	f.starts = append(f.starts, startRecord{path: path, offset: offset})
	f.mu.Unlock()

	ch := make(chan []byte, f.frames)
	base := filepath.Base(path)
	for i := 0; i < f.frames; i++ {
		ch <- []byte(fmt.Sprintf("%s#%d", base, i))
	}
	close(ch)
	return &fakeStream{frames: ch}, nil
}

func (f *fakeProducerFactory) Starts() []startRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]startRecord(nil), f.starts...)
}

type fakeStream struct{ frames chan []byte }

func (s *fakeStream) Frames() <-chan []byte { return s.frames }
func (s *fakeStream) Close() error          { return nil }

type fakeVoice struct {
	mu      sync.Mutex
	joined  bool
	left    int
	packets []*rtp.Packet
}

func (v *fakeVoice) Join(_ context.Context, _ ChatRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.joined = true
	return nil
}

func (v *fakeVoice) WriteAudio(p *rtp.Packet) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	cp := &rtp.Packet{Header: p.Header, Payload: append([]byte(nil), p.Payload...)}
	v.packets = append(v.packets, cp)
	return nil
}

func (v *fakeVoice) Leave(_ context.Context, _ ChatRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.joined = false
	v.left++
	return nil
}

func (v *fakeVoice) snapshot() (packets []*rtp.Packet, left int, joined bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]*rtp.Packet(nil), v.packets...), v.left, v.joined
}

func (v *fakeVoice) musicCount(prefix string) int {
	packets, _, _ := v.snapshot()
	n := 0
	for _, p := range packets {
		if strings.HasPrefix(string(p.Payload), prefix) {
			n++
		}
	}
	return n
}

// ---------- helpers ----------

var testRef = ChatRef{ID: -1001234567890, Username: "testgroup"}

func newTestManager(frames int) (*Manager, *fakeVoice, *fakeProducerFactory) {
	voice := &fakeVoice{}
	prod := &fakeProducerFactory{frames: frames}
	prep := &fakePreparer{frames: frames, frameDur: 2 * time.Millisecond}
	m := NewManager(Options{
		Preparer:    prep,
		Voice:       voice,
		Producer:    prod,
		Silence:     []byte{0},
		FrameDur:    2 * time.Millisecond,
		Startup:     2,
		SeekStart:   1,
		IdleTimeout: 30 * time.Millisecond,
	})
	return m, voice, prod
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func isSilence(p *rtp.Packet) bool {
	return len(p.Payload) == 1 && p.Payload[0] == 0
}

// ---------- tests ----------

func TestQueueAdvancesAndRTPIsContinuous(t *testing.T) {
	m, voice, _ := newTestManager(6)
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "worker to leave after both tracks", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})

	packets, _, _ := voice.snapshot()
	music := 0
	for i, p := range packets {
		if !isSilence(p) {
			music++
		}
		if i == 0 {
			continue
		}
		prev := packets[i-1]
		if p.Header.SequenceNumber != prev.Header.SequenceNumber+1 {
			t.Fatalf("packet %d: seq jump %d -> %d", i, prev.Header.SequenceNumber, p.Header.SequenceNumber)
		}
		if diff := p.Header.Timestamp - prev.Header.Timestamp; diff != 960 {
			t.Fatalf("packet %d: timestamp diff = %d, want 960", i, diff)
		}
	}
	if music != 12 {
		t.Fatalf("music frames = %d, want 12 (6 per track); packets=%d", music, len(packets))
	}
	if got := voice.musicCount("songA#"); got != 6 {
		t.Fatalf("songA frames = %d, want 6", got)
	}
	if got := voice.musicCount("songB#"); got != 6 {
		t.Fatalf("songB frames = %d, want 6", got)
	}
}

func TestPauseSendsSilenceAndResumeContinues(t *testing.T) {
	m, voice, _ := newTestManager(400)
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "longSong", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "music playing", func() bool { return voice.musicCount("longSong#") >= 3 })

	if _, ok := m.TogglePause(testRef); !ok {
		t.Fatal("TogglePause returned ok=false")
	}
	waitFor(t, "silence while paused", func() bool {
		packets, _, _ := voice.snapshot()
		if len(packets) < 5 {
			return false
		}
		for _, p := range packets[len(packets)-5:] {
			if !isSilence(p) {
				return false
			}
		}
		return true
	})

	before := voice.musicCount("longSong#")
	if _, ok := m.TogglePause(testRef); !ok {
		t.Fatal("TogglePause(resume) returned ok=false")
	}
	waitFor(t, "music after resume", func() bool { return voice.musicCount("longSong#") > before+2 })
}

func TestSkipThenStop(t *testing.T) {
	m, voice, _ := newTestManager(400)
	defer m.Shutdown()
	ctx := context.Background()

	for _, title := range []string{"songA", "songB", "songC"} {
		if _, _, _, err := m.Enqueue(ctx, testRef, title, "@alice", 1); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })

	if _, ok := m.Skip(testRef); !ok {
		t.Fatal("Skip returned ok=false")
	}
	waitFor(t, "songB playing after skip", func() bool { return voice.musicCount("songB#") >= 2 })

	if _, ok := m.Stop(testRef); !ok {
		t.Fatal("Stop returned ok=false")
	}
	waitFor(t, "worker left after stop", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})
	snap, _ := m.Snapshot(testRef)
	if len(snap.Queue) != 0 || snap.Current != nil || snap.State != StateIdle {
		t.Fatalf("after stop: state=%s queue=%d current=%v", snap.State, len(snap.Queue), snap.Current)
	}
	if got := voice.musicCount("songC#"); got != 0 {
		t.Fatalf("songC should never play after stop, got %d frames", got)
	}
}

func TestPlayNowAndRemoveQueued(t *testing.T) {
	m, voice, _ := newTestManager(400)
	defer m.Shutdown()
	ctx := context.Background()

	for _, title := range []string{"songA", "songB", "songC"} {
		if _, _, _, err := m.Enqueue(ctx, testRef, title, "@alice", 1); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })

	snap, _ := m.Snapshot(testRef)
	if len(snap.Queue) != 2 {
		t.Fatalf("queue len = %d, want 2 (songB, songC)", len(snap.Queue))
	}
	byTitle := map[string]int64{}
	for _, e := range snap.Queue {
		if e.ID == 0 {
			t.Fatalf("queued entry %q has ID 0; Enqueue must assign IDs", e.Title)
		}
		byTitle[e.Title] = e.ID
	}

	// Play now: songC jumps ahead of songB and starts immediately.
	if _, ok := m.PlayNowQueued(testRef, byTitle["songC"]); !ok {
		t.Fatal("PlayNowQueued returned ok=false")
	}
	waitFor(t, "songC playing after play-now", func() bool { return voice.musicCount("songC#") >= 2 })
	snap, _ = m.Snapshot(testRef)
	if len(snap.Queue) != 1 || snap.Queue[0].Title != "songB" {
		t.Fatalf("queue after play-now = %v, want [songB]", snap.Queue)
	}

	// Remove: songB leaves the queue without ever playing.
	if _, ok := m.RemoveQueued(testRef, byTitle["songB"]); !ok {
		t.Fatal("RemoveQueued returned ok=false")
	}
	snap, _ = m.Snapshot(testRef)
	if len(snap.Queue) != 0 {
		t.Fatalf("queue after remove = %d, want 0", len(snap.Queue))
	}
	if _, ok := m.RemoveQueued(testRef, byTitle["songB"]); ok {
		t.Fatal("RemoveQueued on removed entry should report ok=false")
	}
	if _, ok := m.PlayNowQueued(testRef, 999999); ok {
		t.Fatal("PlayNowQueued on unknown ID should report ok=false")
	}
}

func TestSnapshotUsesQueueFrontMetadataBeforePop(t *testing.T) {
	m, _, _ := newTestManager(10)
	defer m.Shutdown()
	p := &ChatPlayer{
		manager: m,
		ref:     testRef,
		state:   StateIdle,
		queue: []*QueueEntry{{
			Title:        "Queued Song",
			ThumbnailURL: "https://img/q.jpg",
			Artist:       "The Artist",
			WebpageURL:   "https://example.com/song",
		}},
	}
	snap := p.Snapshot()
	if snap.CurrentTitle != "Queued Song" || snap.CurrentThumbURL != "https://img/q.jpg" ||
		snap.CurrentArtist != "The Artist" || snap.CurrentWebpageURL != "https://example.com/song" {
		t.Fatalf("queue-front metadata not surfaced in snapshot: %+v", snap)
	}
	if !snap.WaitingForVC {
		t.Error("expected WaitingForVC=true for idle queued player")
	}
	// The surfaced front track is the now-current surface: it must
	// not also appear in snap.Queue (it used to flash in the queue
	// list and vanish at pop time).
	if len(snap.Queue) != 0 {
		t.Errorf("surfaced front track repeated in Queue: %v", snap.Queue)
	}
}

func TestKeepAliveStaysJoinedBetweenTracks(t *testing.T) {
	m, voice, _ := newTestManager(6)
	m.idleTimeout = 5 * time.Second // override helper's 30ms before starting workers
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songA played", func() bool { return voice.musicCount("songA#") >= 6 })
	waitFor(t, "idle after songA", func() bool {
		snap, _ := m.Snapshot(testRef)
		return snap.State == StateIdle && snap.Running
	})
	time.Sleep(150 * time.Millisecond)
	if _, left, _ := voice.snapshot(); left != 0 {
		t.Fatalf("voice left during keep-alive idle (left=%d)", left)
	}

	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songB played after keep-alive wake", func() bool { return voice.musicCount("songB#") >= 6 })

	m.Stop(testRef)
	waitFor(t, "left after stop", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})
}

func TestSkipWhilePausedStartsNextPlaying(t *testing.T) {
	m, voice, _ := newTestManager(400)
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songA playing", func() bool { return voice.musicCount("songA#") >= 2 })

	if _, ok := m.TogglePause(testRef); !ok {
		t.Fatal("TogglePause returned ok=false")
	}
	if _, ok := m.Skip(testRef); !ok {
		t.Fatal("Skip returned ok=false")
	}
	// Next track must start audibly on its own (skip clears paused).
	waitFor(t, "songB playing after skip-while-paused", func() bool { return voice.musicCount("songB#") >= 2 })
}

func TestSeekRestartsProducerAtOffset(t *testing.T) {
	m, voice, prod := newTestManager(500) // 500 * 2ms = 1s nominal duration... use seek 300ms below
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "seekSong", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "music playing", func() bool { return voice.musicCount("seekSong#") >= 3 })

	if !m.Seek(testRef, 300*time.Millisecond) {
		t.Fatal("Seek returned false")
	}
	waitFor(t, "producer restarted", func() bool { return len(prod.Starts()) >= 2 })

	starts := prod.Starts()
	second := starts[1]
	if second.path != "/fake/seekSong" {
		t.Fatalf("second start path = %q", second.path)
	}
	if second.offset < 280*time.Millisecond || second.offset > 1500*time.Millisecond {
		t.Fatalf("seek offset = %v, want ~300ms", second.offset)
	}
}

func TestSkipWithEmptyQueueKeepsCurrent(t *testing.T) {
	m, voice, _ := newTestManager(400)
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "onlySong", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "onlySong playing", func() bool { return voice.musicCount("onlySong#") >= 3 })

	// Empty queue: skip is a no-op — current track keeps playing.
	snap, ok := m.Skip(testRef)
	if ok {
		t.Fatal("Skip with empty queue returned ok=true")
	}
	if snap.CurrentTitle != "onlySong" || len(snap.Queue) != 0 {
		t.Fatalf("snapshot after empty skip: current=%q queue=%d", snap.CurrentTitle, len(snap.Queue))
	}
	before := voice.musicCount("onlySong#")
	waitFor(t, "onlySong still playing after empty skip", func() bool {
		return voice.musicCount("onlySong#") > before+2
	})
	snap, _ = m.Snapshot(testRef)
	if snap.CurrentTitle != "onlySong" || snap.State != StatePlaying {
		t.Fatalf("current changed after empty skip: current=%q state=%s", snap.CurrentTitle, snap.State)
	}

	// With a queued track, skip works normally again.
	if _, _, _, err := m.Enqueue(ctx, testRef, "nextSong", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Skip(testRef); !ok {
		t.Fatal("Skip with queued track returned ok=false")
	}
	waitFor(t, "nextSong playing after skip", func() bool { return voice.musicCount("nextSong#") >= 2 })
}
