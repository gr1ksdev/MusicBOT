package music

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"musicbot/internal/player"
)

func writeCacheFile(t *testing.T, dir, key string, size int, mtime time.Time) string {
	t.Helper()
	path := filepath.Join(dir, key+".webm")
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return path
}

func hexKey(n int) string { return fmt.Sprintf("%032x", n) }

func TestCleanupCacheEvictsOldestToHalf(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	// 6 files x 100 bytes, oldest first; cap 400 -> target 200.
	var paths []string
	for i := 0; i < 6; i++ {
		paths = append(paths, writeCacheFile(t, dir, hexKey(i+1), 100, now.Add(-time.Duration(60-i)*time.Minute)))
	}
	// Unmanaged file must never be counted or deleted.
	stray := filepath.Join(dir, "nao-mexe.txt")
	if err := os.WriteFile(stray, make([]byte, 10000), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := NewService(nil, dir, "ffprobe-inexistente", 2, slog.Default())
	svc.cacheMaxBytes = 400
	out := svc.cleanupCache(now)
	if !out.overCap || out.deleted != 4 || out.finalSize != 200 {
		t.Fatalf("eviction = %+v, want deleted=4 final=200", out)
	}
	for i, p := range paths {
		_, err := os.Stat(p)
		if i < 4 && !os.IsNotExist(err) {
			t.Errorf("oldest %d should be deleted", i)
		}
		if i >= 4 && err != nil {
			t.Errorf("recent %d should stay: %v", i, err)
		}
	}
	if _, err := os.Stat(stray); err != nil {
		t.Errorf("unmanaged file deleted: %v", err)
	}
}

func TestCleanupCacheBelowCapAndDisabled(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	p := writeCacheFile(t, dir, hexKey(1), 100, now.Add(-time.Hour))
	svc := NewService(nil, dir, "ffprobe-inexistente", 2, slog.Default())
	svc.cacheMaxBytes = 400
	if out := svc.cleanupCache(now); out.deleted != 0 || out.overCap {
		t.Fatalf("below cap eviction = %+v", out)
	}
	svc.WithCacheLimit(0)
	svc.cacheMaxBytes = 0
	// Even way over a would-be cap, disabled means no deletion.
	writeCacheFile(t, dir, hexKey(2), 10000, now.Add(-2*time.Hour))
	if out := svc.cleanupCache(now); out.deleted != 0 {
		t.Fatalf("disabled eviction = %+v", out)
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupCacheProtectsPlayingRecentAndActive(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-time.Hour)
	playing := writeCacheFile(t, dir, hexKey(1), 100, old)
	recent := writeCacheFile(t, dir, hexKey(2), 100, now.Add(-time.Minute))
	active := writeCacheFile(t, dir, hexKey(3), 100, old)
	cold1 := writeCacheFile(t, dir, hexKey(4), 100, old)
	cold2 := writeCacheFile(t, dir, hexKey(5), 100, old)
	svc := NewService(nil, dir, "ffprobe-inexistente", 2, slog.Default())
	svc.cacheMaxBytes = 400 // total 500, target 200: only cold files may go
	svc.WithProtectedPaths(func() []string { return []string{hexKey(1)} })
	defer svc.markActive(active)()
	out := svc.cleanupCache(now)
	if out.deleted != 2 {
		t.Fatalf("deleted = %d, want 2 cold files (%+v)", out.deleted, out)
	}
	for _, p := range []string{playing, recent, active} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("protected %s deleted", filepath.Base(p))
		}
	}
	for _, p := range []string{cold1, cold2} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("cold %s should be deleted", filepath.Base(p))
		}
	}
}

func TestCacheHitTouchesRecency(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-time.Hour)
	key := hexKey(7)
	path := writeCacheFile(t, dir, key, 100, old)
	svc := NewService(nil, dir, "ffprobe-inexistente-musicbot", 2, slog.Default())
	src := &player.QueueEntry{Title: "x", CacheKey: key, DurationEstimate: time.Minute}
	if _, ok := svc.cachedPrepared(context.Background(), src, path, SourceTypeTube, "audio/webm"); !ok {
		t.Fatal("expected cache hit via duration estimate")
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(st.ModTime()) > time.Minute {
		t.Errorf("mtime not refreshed on hit: %v", st.ModTime())
	}
}

func TestCleanCachePreservesInUse(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	playing := writeCacheFile(t, dir, hexKey(1), 100, now.Add(-time.Hour))
	cold := writeCacheFile(t, dir, hexKey(2), 200, now.Add(-time.Hour))
	recent := writeCacheFile(t, dir, hexKey(3), 300, now) // /clean apaga mesmo recente
	svc := NewService(nil, dir, "ffprobe-inexistente", 2, slog.Default())
	svc.WithProtectedPaths(func() []string { return []string{playing} })
	deleted, freed, preserved := svc.CleanCache()
	if deleted != 2 || freed != 500 || preserved != 1 {
		t.Fatalf("CleanCache = %d/%d/%d, want 2/500/1", deleted, freed, preserved)
	}
	if _, err := os.Stat(playing); err != nil {
		t.Errorf("playing deleted: %v", err)
	}
	for _, p := range []string{cold, recent} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be deleted", filepath.Base(p))
		}
	}
}
