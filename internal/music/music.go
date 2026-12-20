// Package music adapts the music providers to the player's Preparer
// interface: resolve a query/URL, download the track completely to disk
// and validate/cache the result.
//
// Provider order (product decision): FallenAPI is primary — it
// searches YouTube by text, resolves Spotify/Apple Music/SoundCloud/
// etc. links and downloads tracks (including YouTube ones). TypeTube
// is the complement/reserve: it takes over when FallenAPI fails
// recoverably (quota/429, 5xx, timeout, network, no confident search
// match) or is not configured. Its cdnurl usually points at a Telegram
// channel message, fetched through the assistant account
// (TelegramMediaDownloader).
package music

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	typetube "github.com/playeon/TypeTube-Go"

	"musicbot/internal/player"
	"musicbot/internal/stream"
)

const (
	SourceFallen   = "fallen"
	SourceTypeTube = "typetube"
)

// Service implements player.Preparer: FallenAPI primary, TypeTube reserve.
type Service struct {
	client      *typetube.TypeTubeClient
	fallen      *FallenClient
	cacheDir    string
	ffprobePath string
	workers     int
	chunkSize   int64
	logger      *slog.Logger

	// Cache size governance (see cache.go).
	cacheMaxBytes  int64
	protectedPaths func() []string
	cleanupMu      sync.Mutex
	activeMu       sync.Mutex
	activePaths    map[string]int

	// Test hooks for the reserve provider (nil = real TypeTube calls).
	resolveReserve  func(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error)
	downloadReserve func(ctx context.Context, src *player.QueueEntry, partPath string) error
}

func NewService(client *typetube.TypeTubeClient, cacheDir, ffprobePath string, workers int, logger *slog.Logger) *Service {
	if workers <= 0 {
		workers = 4
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		client:      client,
		cacheDir:    cacheDir,
		ffprobePath: ffprobePath,
		workers:     workers,
		// 1 MiB chunks: with 8 MiB chunks, typical songs (3–6 MB) fall
		// into the SDK's single-stream path and ignore parallel workers,
		// which is painfully slow when the CDN throttles one connection.
		chunkSize: 1024 * 1024,
		logger:    logger,
	}
}

// WithFallen enables the FallenAPI as primary provider. A nil or
// unconfigured client leaves TypeTube working alone.
func (s *Service) WithFallen(c *FallenClient) *Service {
	s.fallen = c
	if c.Configured() {
		s.logger.Info("FallenAPI ativa como provedor principal (TypeTube é a reserva)", "base_url", c.BaseURL())
	} else {
		s.logger.Warn("FallenAPI desligada (FALLEN_API_KEY não definida): usando só TypeTube")
	}
	return s
}

// WithTelegramDownloader wires the assistant account as fetcher for
// t.me cdnurl media (the FallenAPI's usual delivery form). Without it,
// t.me cdnurls fall back to the reserve provider.
func (s *Service) WithTelegramDownloader(d TelegramMediaDownloader) *Service {
	if s.fallen == nil {
		s.fallen = NewFallenClient("", "", 0)
	}
	s.fallen.WithTelegramDownloader(d)
	return s
}

// FallenConfigured reports whether the primary provider is enabled.
func (s *Service) FallenConfigured() bool { return s.fallen.Configured() }

// Quota proxies the TypeTube quota endpoint (diagnostics/-check).
func (s *Service) Quota() (map[string]any, error) {
	return s.client.Quota()
}

// Resolve turns user input into one or more queue entries (a playlist URL
// expands to many). With FallenAPI configured it is primary for both
// platform links (Spotify, Apple Music, SoundCloud, ...) and text
// searches (YouTube search, best-scored result — see search.go),
// falling back to TypeTube on recoverable failures. YouTube links
// resolve through TypeTube; their download still tries FallenAPI first
// in Prepare. Non-recoverable Fallen failures (key refused, bad input)
// do not spend the reserve, same as platform links always behaved.
func (s *Service) Resolve(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, fmt.Errorf("input vazio")
	}
	if s.fallen.Configured() && IsFallenPlatformURL(input) {
		entries, err := s.resolveFallenEntries(ctx, input, requestedByName, requestedByID)
		if err == nil {
			return entries, nil
		}
		if !IsRecoverableFallenError(err) {
			return nil, err
		}
		s.logger.Warn("FallenAPI falhou ao resolver link; usando TypeTube (reserva)", "error", err)
	}
	if s.fallen.Configured() && !isURL(input) {
		entries, err := s.resolveFallenSearch(ctx, input, requestedByName, requestedByID)
		if err == nil {
			return entries, nil
		}
		if !IsRecoverableFallenError(err) {
			return nil, err
		}
		s.logger.Warn("FallenAPI falhou na busca; usando TypeTube (reserva)", "query", input, "error", err)
	}
	return s.resolveTypeTubeEntries(ctx, input, requestedByName, requestedByID)
}

// resolveFallenSearch searches YouTube by text via FallenAPI and queues
// the best-scored result. No result sharing any query word is a
// recoverable failure, so the reserve searches instead of the bot
// playing an unrelated song. The entry carries the result's YouTube
// URL as SourceURL: Prepare downloads via FallenAPI /api/track first,
// and the TypeTube reserve resolves that same URL if Fallen fails.
func (s *Service) resolveFallenSearch(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error) {
	tracks, err := s.fallen.Search(ctx, input)
	if err != nil {
		return nil, err
	}
	idx, score, ok := pickSearchResult(input, tracks)
	if !ok {
		return nil, &FallenError{Op: "search", Recoverable: true, msg: "nenhum resultado compatível com a busca"}
	}
	tr := tracks[idx]
	s.logger.Info("busca FallenAPI escolheu faixa",
		"query", input, "title", tr.Title, "channel", tr.Artist,
		"position", idx+1, "results", len(tracks), "score", score, "id", tr.ID)
	return []*player.QueueEntry{{
		Input:            input,
		Title:            tr.Title,
		RequestedByName:  requestedByName,
		RequestedByID:    requestedByID,
		DurationEstimate: tr.Duration,
		MimeType:         "audio/mpeg",
		CacheKey:         fallenCacheKey(tr),
		WebpageURL:       tr.URL,
		ThumbnailURL:     tr.Thumbnail,
		Artist:           tr.Artist,
		Source:           SourceFallen,
		SourceURL:        tr.URL,
	}}, nil
}

// resolveFallenEntries expands a platform link via FallenAPI
// /api/get_url. Album/playlist links become many entries (capped like
// TypeTube playlists); downloads happen lazily in Prepare.
func (s *Service) resolveFallenEntries(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error) {
	tracks, err := s.fallen.ResolveURL(ctx, input)
	if err != nil {
		return nil, err
	}
	entries := make([]*player.QueueEntry, 0, len(tracks))
	for _, tr := range tracks {
		if len(entries) >= maxPlaylistEntries {
			break
		}
		entryInput := input
		if len(tracks) > 1 {
			// Playlist/album: each entry carries its own track URL so
			// the reserve provider can resolve it individually.
			entryInput = tr.URL
		}
		entries = append(entries, &player.QueueEntry{
			Input:            entryInput,
			Title:            tr.Title,
			RequestedByName:  requestedByName,
			RequestedByID:    requestedByID,
			DurationEstimate: tr.Duration,
			MimeType:         "audio/mpeg",
			CacheKey:         fallenCacheKey(tr),
			WebpageURL:       tr.URL,
			ThumbnailURL:     tr.Thumbnail,
			Artist:           tr.Artist,
			Source:           SourceFallen,
			SourceURL:        tr.URL,
		})
	}
	if len(entries) == 0 {
		return nil, &FallenError{Op: "get_url", msg: "nenhuma faixa retornada para o link"}
	}
	return entries, nil
}

func fallenCacheKey(tr FallenTrack) string {
	seed := "fallen|" + tr.URL
	if tr.ID != "" {
		seed += "|" + tr.ID
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:16])
}

// resolveTypeTubeEntries is the reserve path: text searches (only when
// FallenAPI is off or its search failed) default to YouTube Music;
// URLs are auto-detected by TypeTube, with
// youtube.com/youtu.be/shorts links normalized to music.youtube.com
// (the plain-YouTube pipeline rejects many music IDs upstream).
func (s *Service) resolveTypeTubeEntries(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error) {
	if s.resolveReserve != nil {
		return s.resolveReserve(ctx, input, requestedByName, requestedByID)
	}
	_ = ctx // TypeTube-Go calls are synchronous; ctx is checked by callers.
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, fmt.Errorf("input vazio")
	}

	var (
		res *typetube.ResolvedMedia
		err error
	)
	if isURL(input) {
		normalized := normalizeYouTubeURL(input)
		res, err = s.client.Resolve(normalized, nil)
		if err != nil && normalized != input {
			if res2, err2 := s.client.Resolve(input, nil); err2 == nil {
				res, err = res2, nil
			} else {
				return nil, typeTubeErr(err)
			}
		}
	} else {
		res, err = s.client.Music(input, map[string]any{"platform": "youtube-music"})
	}
	if err != nil {
		return nil, typeTubeErr(err)
	}
	if res == nil || len(res.Data) == 0 {
		return nil, fmt.Errorf("TypeTube não retornou dados para %q", input)
	}

	streamURL, mimeType, serr := SelectVoiceStream(res.Data)
	if serr != nil {
		if entries, ok := playlistEntries(res.Data, input, requestedByName, requestedByID); ok {
			return entries, nil
		}
		return nil, serr
	}

	title := firstString(res.Data, "title", "name")
	if title == "" {
		title = input
	}
	entry := &player.QueueEntry{
		Input:            input,
		Title:            title,
		RequestedByName:  requestedByName,
		RequestedByID:    requestedByID,
		DurationEstimate: parseDurationValue(firstAny(res.Data, "duration", "durationMs", "duration_ms", "lengthSeconds")),
		StreamURL:        streamURL,
		MimeType:         mimeType,
		CacheKey:         cacheKeyFor(input, res.Data),
		WebpageURL:       webpageURLFrom(res.Data, input),
		ThumbnailURL:     thumbnailURLFrom(res.Data),
		Artist:           artistFrom(res.Data),
		Source:           SourceTypeTube,
	}
	entry.SourceURL = entry.WebpageURL
	return []*player.QueueEntry{entry}, nil
}

// normalizeYouTubeURL rewrites youtube.com/youtu.be/shorts watch links to
// music.youtube.com equivalents (which the TypeTube music pipeline accepts
// reliably), preserving the list parameter when present.
func normalizeYouTubeURL(input string) string {
	u, err := url.Parse(input)
	if err != nil {
		return input
	}
	host := strings.ToLower(u.Hostname())
	if host == "music.youtube.com" {
		return input
	}
	isYT := host == "youtube.com" || host == "www.youtube.com" || host == "m.youtube.com"
	var id string
	switch {
	case host == "youtu.be":
		id = strings.TrimPrefix(u.Path, "/")
		if i := strings.Index(id, "/"); i >= 0 {
			id = id[:i]
		}
	case isYT && u.Path == "/watch":
		id = u.Query().Get("v")
	case isYT && strings.HasPrefix(u.Path, "/shorts/"):
		rest := strings.TrimPrefix(u.Path, "/shorts/")
		if i := strings.Index(rest, "/"); i >= 0 {
			rest = rest[:i]
		}
		id = rest
	case isYT && u.Path == "/playlist":
		u.Host = "music.youtube.com"
		return u.String()
	default:
		return input
	}
	if id == "" {
		return input
	}
	q := url.Values{"v": []string{id}}
	if list := u.Query().Get("list"); list != "" {
		q.Set("list", list)
	}
	return "https://music.youtube.com/watch?" + q.Encode()
}

const maxPlaylistEntries = 25

// playlistEntries expands a playlist-shaped payload (videos[] from Resolve
// or tracks[] from Playlist) into queue entries. Stream URLs are resolved
// lazily in Prepare, spreading TypeTube quota calls over playback time.
func playlistEntries(data map[string]any, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, bool) {
	var list []any
	for _, k := range []string{"videos", "tracks", "entries", "items"} {
		if arr, ok := data[k].([]any); ok && len(arr) > 0 {
			list = arr
			break
		}
	}
	if len(list) == 0 {
		return nil, false
	}
	entries := make([]*player.QueueEntry, 0, len(list))
	for _, item := range list {
		if len(entries) >= maxPlaylistEntries {
			break
		}
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		entryURL := firstString(m, "url", "webpage_url", "webpageUrl")
		id := firstString(m, "id", "videoId", "video_id")
		if entryURL == "" && id != "" {
			entryURL = "https://www.youtube.com/watch?v=" + id
		}
		if entryURL == "" {
			continue
		}
		title := firstString(m, "title", "name")
		if title == "" {
			title = id
		}
		if title == "" {
			continue
		}
		entries = append(entries, &player.QueueEntry{
			Input:            entryURL,
			Title:            title,
			RequestedByName:  requestedByName,
			RequestedByID:    requestedByID,
			DurationEstimate: parseDurationValue(firstAny(m, "duration", "durationMs", "duration_ms", "lengthSeconds")),
			CacheKey:         cacheKeyFor(entryURL, m),
			WebpageURL:       webpageURLFrom(m, entryURL),
			ThumbnailURL:     thumbnailURLFrom(m),
			Artist:           artistFrom(m),
			Source:           SourceTypeTube,
			SourceURL:        entryURL,
		})
	}
	if len(entries) == 0 {
		return nil, false
	}
	return entries, true
}

// Prepare downloads (or reuses from cache) the entry's audio file and
// validates it with ffprobe when available.
//
// Download order: FallenAPI first (when configured and the entry has a
// track URL), TypeTube as reserve on recoverable Fallen failures. Cache
// files are per-provider — Fallen files get a "-fallen.mp3" suffix so
// they never collide with a TypeTube Opus file of the same track, and
// legacy TypeTube cache names are preserved.
func (s *Service) Prepare(ctx context.Context, entry *player.QueueEntry) (*player.PreparedTrack, error) {
	prepared, err := s.prepare(ctx, entry)
	if err == nil {
		// Eviction runs in the background, off the play path.
		s.CleanupCacheAsync()
	}
	return prepared, err
}

func (s *Service) prepare(ctx context.Context, entry *player.QueueEntry) (*player.PreparedTrack, error) {
	if err := os.MkdirAll(s.cacheDir, 0o755); err != nil {
		return nil, err
	}
	cpy := *entry
	src := &cpy
	if src.CacheKey == "" {
		src.CacheKey = cacheKeyFor(src.Input, nil)
	}

	fallenPath := filepath.Join(s.cacheDir, src.CacheKey+"-fallen.mp3")
	// Protect this track's cache files from eviction while preparing.
	defer s.markActive(fallenPath,
		filepath.Join(s.cacheDir, src.CacheKey+".webm"),
		filepath.Join(s.cacheDir, src.CacheKey+".m4a"),
		filepath.Join(s.cacheDir, src.CacheKey+".mp3"),
		filepath.Join(s.cacheDir, src.CacheKey+".ogg"),
		filepath.Join(s.cacheDir, src.CacheKey+".audio"))()
	trackURL := fallenTrackURL(src)
	fallenEnabled := s.fallen.Configured() && trackURL != ""

	// Cache first (either provider's file avoids spending quota).
	if fallenEnabled {
		if prepared, ok := s.cachedPrepared(ctx, src, fallenPath, SourceFallen, "audio/mpeg"); ok {
			return prepared, nil
		}
	}
	for _, cand := range s.typeTubeCacheCandidates(src) {
		if prepared, ok := s.cachedPrepared(ctx, src, cand.path, SourceTypeTube, cand.mime); ok {
			return prepared, nil
		}
	}

	var fallenErr error
	if fallenEnabled {
		prepared, err := s.downloadAndCache(ctx, src, fallenPath, SourceFallen, "audio/mpeg", func(partPath string) error {
			return s.fallen.DownloadTrack(ctx, trackURL, partPath)
		})
		if err == nil {
			return prepared, nil
		}
		if !IsRecoverableFallenError(err) {
			return nil, err
		}
		fallenErr = err
		s.logger.Warn("FallenAPI falhou no download; usando TypeTube (reserva)", "title", src.Title, "error", err)
	}

	// Reserve: resolve the stream lazily (playlist/Fallen entries carry
	// no TypeTube stream URL) and download through TypeTube.
	if err := s.ensureTypeTubeStream(ctx, src); err != nil {
		if fallenErr != nil {
			return nil, fmt.Errorf("FallenAPI falhou (%v) e reserva TypeTube também: %w", fallenErr, err)
		}
		return nil, err
	}
	finalPath := filepath.Join(s.cacheDir, src.CacheKey+extFromMime(src.MimeType))
	prepared, err := s.downloadAndCache(ctx, src, finalPath, SourceTypeTube, src.MimeType, func(partPath string) error {
		return s.downloadTypeTube(ctx, src, partPath)
	})
	if err != nil {
		if fallenErr != nil {
			return nil, fmt.Errorf("FallenAPI falhou (%v) e reserva TypeTube também: %w", fallenErr, err)
		}
		return nil, err
	}
	return prepared, nil
}

// fallenTrackURL picks the URL handed to FallenAPI /api/track.
func fallenTrackURL(src *player.QueueEntry) string {
	for _, cand := range []string{src.SourceURL, src.WebpageURL, src.Input} {
		cand = strings.TrimSpace(cand)
		if isURL(cand) && !looksLikeMediaFile(cand) {
			return cand
		}
	}
	return ""
}

type cacheCandidate struct {
	path string
	mime string
}

func (s *Service) typeTubeCacheCandidates(src *player.QueueEntry) []cacheCandidate {
	if src.MimeType != "" && src.Source != SourceFallen {
		return []cacheCandidate{{filepath.Join(s.cacheDir, src.CacheKey+extFromMime(src.MimeType)), src.MimeType}}
	}
	// Mime unknown until the reserve resolves the track; probe the
	// extensions TypeTube downloads have used.
	var out []cacheCandidate
	for _, e := range []struct{ ext, mime string }{
		{".webm", "audio/webm; codecs=opus"},
		{".m4a", "audio/mp4"},
		{".mp3", "audio/mpeg"},
		{".ogg", "audio/ogg"},
		{".audio", ""},
	} {
		out = append(out, cacheCandidate{filepath.Join(s.cacheDir, src.CacheKey+e.ext), e.mime})
	}
	return out
}

// cachedPrepared returns a PreparedTrack when path holds a cached
// file. A probe hiccup (ffprobe error, or a container whose header
// carries no duration — Telegram-served WebM does this) must not
// delete a good cache file and force a re-download: fall back to the
// duration estimate, and when even that is missing keep the file and
// log why the cache was skipped instead of silently re-fetching.
func (s *Service) cachedPrepared(ctx context.Context, src *player.QueueEntry, path, source, mime string) (*player.PreparedTrack, bool) {
	st, err := os.Stat(path)
	if err != nil || st.Size() <= 0 {
		return nil, false
	}
	probe, perr := stream.ProbeFile(ctx, s.ffprobePath, path)
	if perr == nil && probe.Duration > 0 {
		s.touchCacheFile(path)
		s.logger.Info("track cache hit", "title", src.Title, "provider", source, "file", path)
		return preparedFrom(src, path, probe.Duration, source, mime), true
	}
	if src.DurationEstimate > 0 {
		s.touchCacheFile(path)
		s.logger.Info("track cache hit (duração estimada; probe sem duração)",
			"title", src.Title, "provider", source, "file", path, "probe_error", perr)
		return preparedFrom(src, path, src.DurationEstimate, source, mime), true
	}
	s.logger.Warn("cache ignorado: probe sem duração e sem estimativa (arquivo mantido)",
		"title", src.Title, "file", path, "probe_error", perr)
	return nil, false
}

// downloadAndCache runs download into finalPath+".part", validates with
// ffprobe and renames into the cache. A Fallen file that fails probing
// is reported as recoverable so the reserve provider gets its chance.
func (s *Service) downloadAndCache(ctx context.Context, src *player.QueueEntry, finalPath, source, mime string, download func(partPath string) error) (*player.PreparedTrack, error) {
	partPath := finalPath + ".part"
	defer s.markActive(finalPath, partPath)()
	_ = os.Remove(partPath)
	if err := download(partPath); err != nil {
		_ = os.Remove(partPath)
		return nil, err
	}
	if st, err := os.Stat(partPath); err != nil || st.Size() <= 0 {
		_ = os.Remove(partPath)
		if source == SourceFallen {
			return nil, &FallenError{Op: "download", Recoverable: true, msg: "arquivo vazio"}
		}
		return nil, fmt.Errorf("download retornou arquivo vazio para %q", src.Title)
	}

	probe, perr := stream.ProbeFile(ctx, s.ffprobePath, partPath)
	if perr != nil && !errors.Is(perr, stream.ErrProbeUnavailable) {
		_ = os.Remove(partPath)
		if source == SourceFallen {
			return nil, &FallenError{Op: "download", Recoverable: true, msg: "arquivo baixado inválido"}
		}
		return nil, fmt.Errorf("arquivo baixado inválido: %w", perr)
	}
	duration := src.DurationEstimate
	if perr == nil {
		if probe.Duration <= 0 {
			_ = os.Remove(partPath)
			if source == SourceFallen {
				return nil, &FallenError{Op: "download", Recoverable: true, msg: "arquivo sem duração válida"}
			}
			return nil, fmt.Errorf("arquivo baixado sem duração válida: %q", src.Title)
		}
		duration = probe.Duration
	} else {
		s.logger.Warn("ffprobe indisponível; usando duração estimada", "file", partPath, "error", perr)
	}

	if err := os.Rename(partPath, finalPath); err != nil {
		// Cross-device or racing cache writes: fall back to copy semantics.
		if rmErr := os.Remove(finalPath); rmErr == nil {
			if err2 := os.Rename(partPath, finalPath); err2 == nil {
				return preparedFrom(src, finalPath, duration, source, mime), nil
			}
		}
		return nil, fmt.Errorf("mover cache: %w", err)
	}
	s.logger.Info("track downloaded", "title", src.Title, "provider", source)
	return preparedFrom(src, finalPath, duration, source, mime), nil
}

// ensureTypeTubeStream resolves the reserve stream URL lazily, spreading
// TypeTube quota calls over playback time.
func (s *Service) ensureTypeTubeStream(ctx context.Context, src *player.QueueEntry) error {
	if src.StreamURL != "" {
		return nil
	}
	input := src.Input
	if src.Source == SourceFallen && src.SourceURL != "" {
		input = src.SourceURL
	}
	resolved, err := s.resolveTypeTubeEntries(ctx, input, src.RequestedByName, src.RequestedByID)
	if err != nil {
		return fmt.Errorf("resolver faixa na reserva TypeTube: %w", err)
	}
	var one *player.QueueEntry
	for _, e := range resolved {
		if e.StreamURL != "" {
			one = e
			break
		}
	}
	if one == nil {
		return fmt.Errorf("stream não encontrado para %q", src.Title)
	}
	src.StreamURL = one.StreamURL
	src.MimeType = one.MimeType
	if src.ThumbnailURL == "" {
		src.ThumbnailURL = one.ThumbnailURL
	}
	if src.Artist == "" {
		src.Artist = one.Artist
	}
	if src.WebpageURL == "" {
		src.WebpageURL = one.WebpageURL
	}
	if src.DurationEstimate == 0 {
		src.DurationEstimate = one.DurationEstimate
	}
	return nil
}

func (s *Service) downloadTypeTube(ctx context.Context, src *player.QueueEntry, partPath string) error {
	if s.downloadReserve != nil {
		return s.downloadReserve(ctx, src, partPath)
	}
	lastPct := -1
	onProgress := func(p typetube.DownloadProgress) {
		pct := int(p.Percent)
		if pct >= lastPct+10 || pct >= 100 {
			lastPct = pct
			s.logger.Info("downloading track", "title", src.Title, "provider", SourceTypeTube, "percent", pct, "speed_kbps", int(p.SpeedBps/1024))
		}
	}
	res, err := typetube.DownloadStreamURL(src.StreamURL, "downloading", partPath, s.workers, s.chunkSize, onProgress)
	if err != nil {
		return fmt.Errorf("download TypeTube falhou: %w", err)
	}
	if res == nil || res.Size <= 0 {
		return fmt.Errorf("download TypeTube retornou arquivo vazio para %q", src.Title)
	}
	return nil
}

func preparedFrom(entry *player.QueueEntry, path string, duration time.Duration, source, mime string) *player.PreparedTrack {
	return &player.PreparedTrack{
		Title:           entry.Title,
		FilePath:        path,
		MimeType:        mime,
		Duration:        duration,
		RequestedByName: entry.RequestedByName,
		Input:           entry.Input,
		WebpageURL:      entry.WebpageURL,
		ThumbnailURL:    entry.ThumbnailURL,
		Artist:          entry.Artist,
		CacheKey:        entry.CacheKey,
		Source:          source,
	}
}

// SelectVoiceStream picks the highest-quality audio stream available:
// Opus first (it can be stream-copied into the call with no re-encode loss),
// highest bitrate first; otherwise the highest-bitrate non-Opus stream.
// Exported for tests.
func SelectVoiceStream(media map[string]any) (streamURL, mimeType string, err error) {
	streams := streamsOf(media)
	if len(streams) == 0 {
		// Fall back to the SDK's own selector (handles bestAudio shapes).
		sel, serr := typetube.SelectAudioStream(media, "")
		if serr != nil {
			return "", "", fmt.Errorf("nenhum stream de áudio na resposta TypeTube")
		}
		u, _ := sel["url"].(string)
		m, _ := sel["mimeType"].(string)
		if u == "" {
			return "", "", fmt.Errorf("stream de áudio sem URL")
		}
		return u, m, nil
	}

	type candidate struct {
		url     string
		mime    string
		bitrate int64
		opus    bool
		cat     int
	}
	cands := make([]candidate, 0, len(streams))
	for _, st := range streams {
		u, _ := st["url"].(string)
		if u == "" {
			continue
		}
		mime, _ := st["mimeType"].(string)
		codec := strings.ToLower(firstString(st, "codec", "mimeType"))
		opus := strings.Contains(codec, "opus")
		br := bitrateOf(st)
		// Highest quality first: Opus (stream-copyable, no re-encode)
		// sorted by bitrate desc, then everything else by bitrate desc.
		cat := 1
		if opus {
			cat = 0
		}
		cands = append(cands, candidate{url: u, mime: mime, bitrate: br, opus: opus, cat: cat})
	}
	if len(cands) == 0 {
		return "", "", fmt.Errorf("nenhum stream de áudio com URL na resposta TypeTube")
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].cat != cands[j].cat {
			return cands[i].cat < cands[j].cat
		}
		return cands[i].bitrate > cands[j].bitrate
	})
	return cands[0].url, cands[0].mime, nil
}

// thumbnailURLFrom extracts the best thumbnail URL from a TypeTube payload.
// Observed shape (YouTube Music): "thumbnail" is a 544px URL string and
// "thumbnails" is a list of {url,width,height} maps.
func thumbnailURLFrom(media map[string]any) string {
	for _, k := range []string{"thumbnail", "thumbnailUrl", "thumbnail_url", "image", "artwork", "cover", "poster"} {
		if u := thumbFromValue(media[k]); u != "" {
			return u
		}
	}
	// thumbnails[]: pick the largest entry that is not absurdly big.
	best := ""
	bestArea := int64(-1)
	if list, ok := media["thumbnails"].([]any); ok {
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			u, _ := m["url"].(string)
			if u == "" {
				continue
			}
			area := numberValue(m["width"]) * numberValue(m["height"])
			if area > bestArea {
				bestArea = area
				best = u
			}
		}
	}
	return best
}

func thumbFromValue(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case map[string]any:
		if u, _ := x["url"].(string); u != "" {
			return u
		}
	case []any:
		for _, item := range x {
			if u := thumbFromValue(item); u != "" {
				return u
			}
		}
	}
	return ""
}

// artistFrom extracts a display artist: "artist" string, else the
// "artists" list (strings or maps), else author/channel fallbacks.
func artistFrom(media map[string]any) string {
	if a := firstString(media, "artist"); a != "" {
		return a
	}
	if list, ok := media["artists"].([]any); ok {
		names := []string{}
		for _, item := range list {
			switch x := item.(type) {
			case string:
				if x != "" {
					names = append(names, x)
				}
			case map[string]any:
				if n := firstString(x, "name", "title"); n != "" {
					names = append(names, n)
				}
			}
			if len(names) >= 3 {
				break
			}
		}
		if len(names) > 0 {
			return strings.Join(names, ", ")
		}
	}
	return firstString(media, "author", "channel", "uploader")
}

// webpageURLFrom finds the human-facing source page for a resolved track:
// explicit webpage fields first, then a top-level page URL, then a
// constructed YouTube watch URL from the media id, then the user's input URL.
func webpageURLFrom(media map[string]any, input string) string {
	if u := firstString(media, "webpage_url", "webpageUrl", "canonicalUrl", "originalUrl"); u != "" {
		return u
	}
	if u := firstString(media, "url"); u != "" && isURL(u) && !strings.Contains(u, "googlevideo") && !looksLikeMediaFile(u) {
		return u
	}
	if id := firstString(media, "id", "videoId", "video_id"); id != "" {
		platform := strings.ToLower(firstString(media, "platform"))
		host := "www.youtube.com"
		if strings.Contains(platform, "music") || strings.Contains(strings.ToLower(input), "music.youtube") {
			host = "music.youtube.com"
		}
		if strings.Contains(platform, "youtube") || strings.Contains(strings.ToLower(input), "youtu") {
			return "https://" + host + "/watch?v=" + id
		}
	}
	if isURL(input) {
		// Strip fragment; keep query (track ids live there).
		if u, err := url.Parse(input); err == nil {
			u.Fragment = ""
			return u.String()
		}
		return input
	}
	return ""
}

func looksLikeMediaFile(u string) bool {
	lower := strings.ToLower(u)
	// Strip query for extension check.
	if i := strings.Index(lower, "?"); i >= 0 {
		lower = lower[:i]
	}
	for _, ext := range []string{".m4a", ".mp3", ".webm", ".opus", ".ogg", ".mp4", ".wav"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func streamsOf(media map[string]any) []map[string]any {
	var out []map[string]any
	if raw, ok := media["audioStreams"].([]any); ok {
		for _, item := range raw {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
	}
	if len(out) == 0 {
		if m, ok := media["bestAudio"].(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func bitrateOf(st map[string]any) int64 {
	for _, k := range []string{"bitrate", "audioBitrate", "bitrateKbps"} {
		v := numberValue(st[k])
		if v <= 0 {
			continue
		}
		if k == "bitrateKbps" {
			v *= 1000
		}
		return v
	}
	return 0
}

func numberValue(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int64:
		return x
	case float32:
		return int64(x)
	case float64:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	}
	return 0
}

func firstAny(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

// parseDurationValue accepts seconds, milliseconds, "mm:ss"/"h:mm:ss" strings
// and plain numeric strings. Values > 10000 are treated as milliseconds when
// they came from a *Ms field; callers pass the raw value only, so we use a
// heuristic: > 6 hours in seconds is implausible for a song, treat as ms.
func parseDurationValue(v any) time.Duration {
	switch x := v.(type) {
	case nil:
		return 0
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if strings.Contains(s, ":") {
			parts := strings.Split(s, ":")
			var total float64
			for _, p := range parts {
				n, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
				if err != nil {
					return 0
				}
				total = total*60 + n
			}
			return time.Duration(total * float64(time.Second))
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0
		}
		return durationFromNumber(f)
	default:
		f := float64(numberValue(v))
		if f == 0 {
			// Try float64 properly (numberValue already handles it, but
			// keep a safe path for completeness).
			if fv, ok := v.(float64); ok {
				f = fv
			}
		}
		return durationFromNumber(f)
	}
}

func durationFromNumber(f float64) time.Duration {
	if f <= 0 || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	if f > 6*3600 { // implausible as seconds for a track: assume ms
		return time.Duration(f) * time.Millisecond
	}
	return time.Duration(f * float64(time.Second))
}

func cacheKeyFor(input string, media map[string]any) string {
	seed := ""
	if isURL(input) {
		if u, err := url.Parse(input); err == nil {
			// Keep identity-bearing params (v/list), drop tracking noise.
			q := u.Query()
			keep := url.Values{}
			for _, k := range []string{"v", "list", "index", "t"} {
				if vs := q[k]; len(vs) > 0 {
					keep[k] = vs
				}
			}
			u.RawQuery = keep.Encode()
			u.Fragment = ""
			seed = u.String()
		} else {
			seed = input
		}
	} else {
		seed = strings.ToLower(strings.Join(strings.Fields(input), " "))
		if id := firstString(media, "id", "videoId", "video_id"); id != "" {
			seed += "|" + id
		}
	}
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:16])
}

func extFromMime(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(mime))
	switch {
	case strings.Contains(mime, "opus"):
		return ".webm"
	case strings.Contains(mime, "webm"):
		return ".webm"
	case strings.Contains(mime, "mp4"), strings.Contains(mime, "m4a"), strings.Contains(mime, "aac"):
		return ".m4a"
	case strings.Contains(mime, "mpeg"), strings.Contains(mime, "mp3"):
		return ".mp3"
	case strings.Contains(mime, "ogg"):
		return ".ogg"
	default:
		return ".audio"
	}
}

func isURL(s string) bool {
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func typeTubeErr(err error) error {
	var ttErr *typetube.TypeTubeError
	if errors.As(err, &ttErr) {
		if ttErr.IsRateLimited() {
			return fmt.Errorf("TypeTube: quota/rate limit excedido (%s %d): %s", ttErr.Code, ttErr.StatusCode, ttErr.Message)
		}
		return fmt.Errorf("TypeTube (%s %d): %s", ttErr.Code, ttErr.StatusCode, ttErr.Message)
	}
	return fmt.Errorf("TypeTube: %w", err)
}
