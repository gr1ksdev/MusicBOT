package player

import (
	"context"
	"testing"
	"time"
)

// After the queue empties the assistant must leave the call once the
// idle deadline passes — and stray wakes must not restart it.
func TestIdleLeaveAfterDeadlineDespiteStrayWakes(t *testing.T) {
	m, voice, _ := newTestManager(6)
	m.idleTimeout = 200 * time.Millisecond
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
	// Hammer spurious wakes: none of these is real work.
	p := m.getOrCreate(testRef)
	for i := 0; i < 5; i++ {
		p.signalWake()
		_, _ = m.Resume(testRef)
		time.Sleep(60 * time.Millisecond)
	}
	waitFor(t, "left after idle deadline", func() bool {
		_, left, _ := voice.snapshot()
		snap, _ := m.Snapshot(testRef)
		return left >= 1 && !snap.Running
	})
}

// A new /play before the deadline cancels the leave without re-joining.
func TestIdleLeaveCancelledByNewPlay(t *testing.T) {
	m, voice, _ := newTestManager(6)
	m.idleTimeout = 5 * time.Second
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
	_, _, joinedBefore := voice.snapshot()
	if _, _, _, err := m.Enqueue(ctx, testRef, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songB played", func() bool { return voice.musicCount("songB#") >= 6 })
	_, left, joinedAfter := voice.snapshot()
	if !joinedBefore || !joinedAfter {
		t.Fatalf("should stay joined across idle wake: before=%v after=%v", joinedBefore, joinedAfter)
	}
	if left != 0 {
		t.Fatalf("left during idle wait (left=%d)", left)
	}
}

// IdleTimeout 0 leaves immediately when the queue empties; negative
// means the 60s default.
func TestIdleTimeoutZeroAndDefault(t *testing.T) {
	m, voice, _ := newTestManager(6)
	m.idleTimeout = 0
	defer m.Shutdown()
	if _, _, _, err := m.Enqueue(context.Background(), testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "left immediately with zero idle timeout", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})

	def := NewManager(Options{IdleTimeout: -1})
	defer def.Shutdown()
	if def.idleTimeout != 60*time.Second {
		t.Fatalf("default idleTimeout = %v, want 60s", def.idleTimeout)
	}
}

// Stop during idle wait leaves right away, not at the deadline.
func TestStopDuringIdleLeavesImmediately(t *testing.T) {
	m, voice, _ := newTestManager(6)
	m.idleTimeout = time.Hour
	defer m.Shutdown()
	if _, _, _, err := m.Enqueue(context.Background(), testRef, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "idle after songA", func() bool {
		snap, _ := m.Snapshot(testRef)
		return snap.State == StateIdle && snap.Running
	})
	m.Stop(testRef)
	waitFor(t, "left after stop during idle", func() bool {
		_, left, _ := voice.snapshot()
		return left >= 1
	})
}

// Idle leave releases the pooled account so another chat can use it.
func TestIdleLeaveReleasesPoolAccount(t *testing.T) {
	pool := newFakePool(1)
	m := newPoolTestManager(pool, 6)
	m.idleTimeout = 100 * time.Millisecond
	defer m.Shutdown()
	ctx := context.Background()

	if _, _, _, err := m.Enqueue(ctx, poolRefA, "songA", "@alice", 1); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "account released after idle leave", func() bool {
		_, releases := pool.counts()
		return releases >= 1
	})
	// The single account is free again for the other group.
	if _, _, _, err := m.Enqueue(ctx, poolRefB, "songB", "@bob", 2); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "songB played on released account", func() bool {
		return pool.voices[0].musicCount("songB#") >= 6
	})
}
