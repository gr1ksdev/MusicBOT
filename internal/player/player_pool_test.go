package player

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePool hands out distinct fake voices, one per chat, like the
// accounts pool. Exhausted pools fail Acquire immediately.
type fakePool struct {
	mu       sync.Mutex
	voices   []*fakeVoice
	next     int
	acquires int
	releases int
}

func newFakePool(n int) *fakePool {
	p := &fakePool{}
	for i := 0; i < n; i++ {
		p.voices = append(p.voices, &fakeVoice{})
	}
	return p
}

func (p *fakePool) Acquire(_ context.Context, _ ChatRef) (VoiceSession, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.next >= len(p.voices) {
		return nil, nil, errors.New("nenhuma conta assistente livre")
	}
	v := p.voices[p.next]
	p.next++
	p.acquires++
	var once sync.Once
	return v, func() {
		once.Do(func() {
			p.mu.Lock()
			p.releases++
			// Account returns to the pool for the next chat.
			for i, pv := range p.voices {
				if pv == v {
					p.next = i
					break
				}
			}
			p.mu.Unlock()
		})
	}, nil
}

func (p *fakePool) counts() (acquires, releases int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.acquires, p.releases
}

func newPoolTestManager(pool VoicePool, frames int) *Manager {
	return NewManager(Options{
		Preparer:    &fakePreparer{frames: frames, frameDur: 2 * time.Millisecond},
		VoicePool:   pool,
		Producer:    &fakeProducerFactory{frames: frames},
		Silence:     []byte{0},
		FrameDur:    2 * time.Millisecond,
		Startup:     2,
		SeekStart:   1,
		IdleTimeout: 30 * time.Millisecond,
	})
}

var (
	poolRefA = ChatRef{ID: -1001111111111, Username: "groupa"}
	poolRefB = ChatRef{ID: -1002222222222, Username: "groupb"}
)

func TestPoolTwoChatsPlaySimultaneously(t *testing.T) {
	pool := newFakePool(2)
	m := newPoolTestManager(pool, 400)
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, poolRefA, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := m.Enqueue(ctx, poolRefB, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}

	// Both chats stream at the same time, each on its own voice,
	// with no cross-talk.
	waitFor(t, "both chats playing on distinct voices", func() bool {
		return pool.voices[0].musicCount("songA#") >= 3 &&
			pool.voices[1].musicCount("songB#") >= 3
	})
	if got := pool.voices[0].musicCount("songB#"); got != 0 {
		t.Fatalf("voice A heard songB frames: %d", got)
	}
	if got := pool.voices[1].musicCount("songA#"); got != 0 {
		t.Fatalf("voice B heard songA frames: %d", got)
	}

	calls := m.ActiveCalls()
	if len(calls) != 2 {
		t.Fatalf("ActiveCalls = %d, want 2: %+v", len(calls), calls)
	}
	titles := map[int64]string{}
	for _, c := range calls {
		titles[c.ChatID] = c.CurrentTitle
		if c.State != StatePlaying && c.State != StatePreparing {
			t.Fatalf("call state = %s, want playing/preparing", c.State)
		}
	}
	if titles[poolRefA.ID] != "songA" || titles[poolRefB.ID] != "songB" {
		t.Fatalf("ActiveCalls titles = %v", titles)
	}

	m.Stop(poolRefA)
	m.Stop(poolRefB)
	waitFor(t, "both accounts released", func() bool {
		_, releases := pool.counts()
		return releases == 2
	})
	for i, v := range pool.voices {
		if _, left, _ := v.snapshot(); left < 1 {
			t.Fatalf("voice %d never left (left=%d)", i, left)
		}
	}
	if calls := m.ActiveCalls(); len(calls) != 0 {
		t.Fatalf("ActiveCalls after stop = %+v, want empty", calls)
	}
}

func TestPoolNoFreeAccountSurfacesErrorAndResumeRetries(t *testing.T) {
	pool := newFakePool(1)
	m := newPoolTestManager(pool, 400)
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, poolRefA, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songA playing", func() bool { return pool.voices[0].musicCount("songA#") >= 3 })

	// Second chat: no account free. The failure must be visible in
	// the snapshot (not a silent queue), track retained for resume.
	if _, _, _, err := m.Enqueue(ctx, poolRefB, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "no-account error in snapshot B", func() bool {
		snap, _ := m.Snapshot(poolRefB)
		return strings.Contains(snap.LastError, "nenhuma conta") && !snap.Running
	})
	snap, _ := m.Snapshot(poolRefB)
	if !snap.WaitingForVC || snap.CurrentTitle != "songB" {
		t.Fatalf("snapshot B = %+v, want waiting with songB retained", snap)
	}
	if calls := m.ActiveCalls(); len(calls) != 1 || calls[0].ChatID != poolRefA.ID {
		t.Fatalf("ActiveCalls = %+v, want only chat A", calls)
	}

	// Free the account; Resume picks the retained track up.
	m.Stop(poolRefA)
	waitFor(t, "account released", func() bool {
		_, releases := pool.counts()
		return releases == 1
	})
	if _, err := m.Resume(poolRefB); err != nil {
		t.Fatalf("Resume B: %v", err)
	}
	waitFor(t, "songB playing after resume", func() bool {
		return pool.voices[0].musicCount("songB#") >= 3
	})
	m.Stop(poolRefB)
	waitFor(t, "account released again", func() bool {
		_, releases := pool.counts()
		return releases == 2
	})
}

type failingResolvePreparer struct{ fakePreparer }

func (f *failingResolvePreparer) Resolve(ctx context.Context, input, name string, id int64) ([]*QueueEntry, error) {
	if input == "bad" {
		return nil, fmt.Errorf("não encontrado")
	}
	return f.fakePreparer.Resolve(ctx, input, name, id)
}

func TestPoolPrejoinReleasedWhenResolveFails(t *testing.T) {
	pool := newFakePool(1)
	m := NewManager(Options{
		Preparer:    &failingResolvePreparer{},
		VoicePool:   pool,
		Producer:    &fakeProducerFactory{frames: 400},
		Silence:     []byte{0},
		FrameDur:    2 * time.Millisecond,
		Startup:     2,
		SeekStart:   1,
		IdleTimeout: 30 * time.Millisecond,
	})
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, poolRefA, "bad", "@alice", 1); err == nil {
		t.Fatal("Enqueue bad should fail resolve")
	}
	// The speculative pre-join reserved the only account; the failed
	// resolve must leave the call and release it.
	waitFor(t, "prejoin account released", func() bool {
		_, releases := pool.counts()
		_, left, _ := pool.voices[0].snapshot()
		return releases == 1 && left >= 1
	})

	if _, _, _, err := m.Enqueue(ctx, poolRefA, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songA playing after failed resolve", func() bool {
		return pool.voices[0].musicCount("songA#") >= 3
	})
	m.Stop(poolRefA)
}

func TestActiveCallsExcludesKeepAliveIdle(t *testing.T) {
	m, voice, _ := newTestManager(6)
	m.idleTimeout = 5 * time.Second
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songA played", func() bool { return voice.musicCount("songA#") >= 6 })
	waitFor(t, "keep-alive idle", func() bool {
		snap, _ := m.Snapshot(testRef)
		return snap.State == StateIdle && snap.Running
	})
	if calls := m.ActiveCalls(); len(calls) != 0 {
		t.Fatalf("ActiveCalls during keep-alive = %+v, want empty", calls)
	}
	m.Stop(testRef)
}
