package music

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Cache size governance: the downloaded-audio cache has a cap
// (CACHE_MAX_MB, default 500 MB). When it grows past the cap, the
// least recently used files are evicted until the cache is back to
// about half the cap — hot tracks stay, cold ones go, and eviction
// is rare instead of a cliff that deletes everything at once.
//
// "Used" is the file mtime: a cache hit touches the file, so recency
// survives restarts without any index on disk. Only files the bot
// itself manages are counted or deleted (32-hex cache key, optional
// "-fallen" suffix, known audio extensions) — anything else in the
// directory (thumbs/, stray files) is never touched.
//
// Safety: the currently playing track, the next queued/prefetching
// track (via the protected-paths provider wired from the player
// manager), files being downloaded/prepared right now, and anything
// touched in the last cacheProtectRecent window are never evicted.

const cacheProtectRecent = 10 * time.Minute

var managedCacheFile = regexp.MustCompile(`^[0-9a-f]{32}(-fallen)?\.(mp3|webm|m4a|ogg|audio)$`)

// WithCacheLimit sets the cache cap in megabytes. Zero or negative
// disables eviction entirely.
func (s *Service) WithCacheLimit(maxMB int) *Service {
	if maxMB <= 0 {
		s.cacheMaxBytes = 0
		return s
	}
	s.cacheMaxBytes = int64(maxMB) * 1024 * 1024
	return s
}

// WithProtectedPaths wires a provider of cache paths (or bare cache
// keys) that must never be evicted: the playing track and the
// next/prefetching one. Wired from the player manager in main.
func (s *Service) WithProtectedPaths(fn func() []string) *Service {
	s.protectedPaths = fn
	return s
}

// CleanupCacheAsync schedules a background eviction pass. It never
// blocks the caller (play path) and coalesces concurrent requests:
// if a pass is already running, this one is dropped — the running
// pass (or the next Prepare) will see the current size.
func (s *Service) CleanupCacheAsync() {
	if s.cacheMaxBytes <= 0 {
		return
	}
	if !s.cleanupMu.TryLock() {
		return
	}
	go func() {
		defer s.cleanupMu.Unlock()
		s.cleanupCache(time.Now())
	}()
}

type cacheEviction struct {
	deleted   int
	freed     int64
	finalSize int64
	overCap   bool
}

// cleanupCache runs one eviction pass and reports what it did. It is
// synchronous for tests; production calls it via CleanupCacheAsync.
func (s *Service) cleanupCache(now time.Time) cacheEviction {
	var out cacheEviction
	if s.cacheMaxBytes <= 0 {
		return out
	}
	entries, err := os.ReadDir(s.cacheDir)
	if err != nil {
		if !os.IsNotExist(err) {
			s.logger.Warn("cache: não consegui listar para limpeza", "dir", s.cacheDir, "error", err)
		}
		return out
	}
	type file struct {
		path  string
		size  int64
		mtime time.Time
	}
	var files []file
	var total int64
	for _, e := range entries {
		if e.IsDir() || !managedCacheFile.MatchString(e.Name()) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() <= 0 {
			continue
		}
		files = append(files, file{filepath.Join(s.cacheDir, e.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	out.finalSize = total
	if total <= s.cacheMaxBytes {
		return out
	}
	out.overCap = true
	target := s.cacheMaxBytes / 2
	protected := s.protectedSet()
	sort.Slice(files, func(i, j int) bool { return files[i].mtime.Before(files[j].mtime) })
	for _, f := range files {
		if total <= target {
			break
		}
		if protected[f.path] || now.Sub(f.mtime) < cacheProtectRecent {
			continue
		}
		if err := os.Remove(f.path); err != nil {
			if !os.IsNotExist(err) {
				s.logger.Warn("cache: falha ao apagar arquivo antigo", "file", f.path, "error", err)
			}
			continue
		}
		total -= f.size
		out.deleted++
		out.freed += f.size
	}
	out.finalSize = total
	s.logger.Info("cache limpo (teto atingido)",
		"deleted_files", out.deleted,
		"freed_mb", out.freed/(1024*1024),
		"final_mb", total/(1024*1024),
		"cap_mb", s.cacheMaxBytes/(1024*1024))
	return out
}

// protectedSet resolves the provider's paths/keys plus in-flight
// downloads into a set of absolute cache file paths.
func (s *Service) protectedSet() map[string]bool {
	out := map[string]bool{}
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if strings.ContainsRune(p, filepath.Separator) {
			out[filepath.Clean(p)] = true
			return
		}
		// Bare cache key: protect every provider variant of it.
		for _, suffix := range []string{"-fallen.mp3", ".webm", ".m4a", ".mp3", ".ogg", ".audio"} {
			out[filepath.Join(s.cacheDir, p+suffix)] = true
		}
	}
	if s.protectedPaths != nil {
		for _, p := range s.protectedPaths() {
			add(p)
		}
	}
	s.activeMu.Lock()
	for p := range s.activePaths {
		out[filepath.Clean(p)] = true
	}
	s.activeMu.Unlock()
	return out
}

// markActive protects paths while a Prepare/download touches them.
func (s *Service) markActive(paths ...string) func() {
	s.activeMu.Lock()
	if s.activePaths == nil {
		s.activePaths = map[string]int{}
	}
	for _, p := range paths {
		s.activePaths[filepath.Clean(p)]++
	}
	s.activeMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.activeMu.Lock()
			for _, p := range paths {
				k := filepath.Clean(p)
				if s.activePaths[k] <= 1 {
					delete(s.activePaths, k)
				} else {
					s.activePaths[k]--
				}
			}
			s.activeMu.Unlock()
		})
	}
}

// touchCacheFile refreshes recency on a cache hit so LRU eviction
// keeps hot tracks across restarts.
func (s *Service) touchCacheFile(path string) {
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		s.logger.Warn("cache: falha ao atualizar recência", "file", path, "error", err)
	}
}

// CacheStatus reports managed-cache usage for the admin panel:
// bytes used, cap in bytes (0 = eviction disabled) and file count.
// Only bot-managed audio files count, same rule as eviction/clean.
func (s *Service) CacheStatus() (usedBytes, capBytes int64, files int) {
	entries, err := os.ReadDir(s.cacheDir)
	if err != nil {
		return 0, s.cacheMaxBytes, 0
	}
	for _, e := range entries {
		if e.IsDir() || !managedCacheFile.MatchString(e.Name()) {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() > 0 {
			usedBytes += info.Size()
			files++
		}
	}
	return usedBytes, s.cacheMaxBytes, files
}

// CleanCache deletes the whole managed audio cache (owner /clean),
// preserving only files in use right now: playing, next/prefetching
// and downloads in flight. Queue, session and config are untouched.
// Serialized with the background eviction pass.
func (s *Service) CleanCache() (deleted int, freedBytes int64, preserved int) {
	s.cleanupMu.Lock()
	defer s.cleanupMu.Unlock()
	entries, err := os.ReadDir(s.cacheDir)
	if err != nil {
		if !os.IsNotExist(err) {
			s.logger.Warn("cache: não consegui listar para /clean", "dir", s.cacheDir, "error", err)
		}
		return 0, 0, 0
	}
	protected := s.protectedSet()
	for _, e := range entries {
		if e.IsDir() || !managedCacheFile.MatchString(e.Name()) {
			continue
		}
		path := filepath.Join(s.cacheDir, e.Name())
		if protected[path] {
			preserved++
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if err := os.Remove(path); err != nil {
			if !os.IsNotExist(err) {
				s.logger.Warn("cache: falha ao apagar no /clean", "file", path, "error", err)
			}
			continue
		}
		deleted++
		freedBytes += info.Size()
	}
	s.logger.Info("cache limpo pelo dono (/clean)",
		"deleted_files", deleted,
		"freed_mb", freedBytes/(1024*1024),
		"preserved_in_use", preserved)
	return deleted, freedBytes, preserved
}
