// Package music adapts the TypeTube-Go SDK to the player's Preparer
// interface: resolve a query/URL, pick a stream suitable for a voice chat,
// download it completely to disk and validate/cache the result.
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
	"time"

	typetube "github.com/playeon/TypeTube-Go"

	"musicbot/internal/player"
	"musicbot/internal/stream"
)

// Service implements player.Preparer on top of TypeTube-Go.
type Service struct {
	client      *typetube.TypeTubeClient
	cacheDir    string
	ffprobePath string
	workers     int
	chunkSize   int64
	logger      *slog.Logger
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

// Quota proxies the TypeTube quota endpoint (diagnostics/-check).
func (s *Service) Quota() (map[string]any, error) {
	return s.client.Quota()
}

// Resolve turns user input into one or more queue entries (a playlist URL
// expands to many). Text searches default to YouTube Music; URLs are
// auto-detected by TypeTube, with youtube.com/youtu.be/shorts links
// normalized to music.youtube.com (the plain-YouTube pipeline rejects
// many music IDs upstream).
func (s *Service) Resolve(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error) {
	return s.resolveEntries(ctx, input, requestedByName, requestedByID)
}

func (s *Service) resolveEntries(ctx context.Context, input, requestedByName string, requestedByID int64) ([]*player.QueueEntry, error) {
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
	}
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
		})
	}
	if len(entries) == 0 {
		return nil, false
	}
	return entries, true
}

// Prepare downloads (or reuses from cache) the entry's audio file and
// validates it with ffprobe when available.
func (s *Service) Prepare(ctx context.Context, entry *player.QueueEntry) (*player.PreparedTrack, error) {
	if err := os.MkdirAll(s.cacheDir, 0o755); err != nil {
		return nil, err
	}

	// Playlist entries carry no stream URL at enqueue time; resolve the
	// single track lazily now (spreading quota calls over playback).
	src := entry
	if src.StreamURL == "" {
		resolved, rerr := s.resolveEntries(ctx, src.Input, src.RequestedByName, src.RequestedByID)
		if rerr != nil {
			return nil, fmt.Errorf("resolver faixa: %w", rerr)
		}
		var one *player.QueueEntry
		for _, e := range resolved {
			if e.StreamURL != "" {
				one = e
				break
			}
		}
		if one == nil {
			if len(resolved) == 0 {
				return nil, fmt.Errorf("stream não encontrado para %q", entry.Title)
			}
			one = resolved[0]
		}
		if one.StreamURL == "" {
			return nil, fmt.Errorf("stream não encontrado para %q", entry.Title)
		}
		cpy := *entry
		cpy.StreamURL = one.StreamURL
		cpy.MimeType = one.MimeType
		if cpy.ThumbnailURL == "" {
			cpy.ThumbnailURL = one.ThumbnailURL
		}
		if cpy.Artist == "" {
			cpy.Artist = one.Artist
		}
		if cpy.WebpageURL == "" {
			cpy.WebpageURL = one.WebpageURL
		}
		if cpy.DurationEstimate == 0 {
			cpy.DurationEstimate = one.DurationEstimate
		}
		src = &cpy
	}

	ext := extFromMime(src.MimeType)
	finalPath := filepath.Join(s.cacheDir, src.CacheKey+ext)

	if st, err := os.Stat(finalPath); err == nil && st.Size() > 0 {
		if probe, perr := stream.ProbeFile(ctx, s.ffprobePath, finalPath); perr == nil && probe.Duration > 0 {
			return preparedFrom(src, finalPath, probe.Duration), nil
		}
		// Corrupt/incomplete cache entry: re-download.
		_ = os.Remove(finalPath)
	}

	partPath := finalPath + ".part"
	_ = os.Remove(partPath)
	lastPct := -1
	onProgress := func(p typetube.DownloadProgress) {
		pct := int(p.Percent)
		if pct >= lastPct+10 || pct >= 100 {
			lastPct = pct
			s.logger.Info("downloading track", "title", entry.Title, "percent", pct, "speed_kbps", int(p.SpeedBps/1024))
		}
	}
	res, err := typetube.DownloadStreamURL(src.StreamURL, "downloading", partPath, s.workers, s.chunkSize, onProgress)
	if err != nil {
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("download TypeTube falhou: %w", err)
	}
	if res == nil || res.Size <= 0 {
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("download TypeTube retornou arquivo vazio para %q", entry.Title)
	}

	probe, perr := stream.ProbeFile(ctx, s.ffprobePath, partPath)
	if perr != nil && !errors.Is(perr, stream.ErrProbeUnavailable) {
		_ = os.Remove(partPath)
		return nil, fmt.Errorf("arquivo baixado inválido: %w", perr)
	}
	duration := src.DurationEstimate
	if perr == nil {
		if probe.Duration <= 0 {
			_ = os.Remove(partPath)
			return nil, fmt.Errorf("arquivo baixado sem duração válida: %q", entry.Title)
		}
		duration = probe.Duration
	} else {
		s.logger.Warn("ffprobe indisponível; usando duração estimada", "file", partPath, "error", perr)
	}

	if err := os.Rename(partPath, finalPath); err != nil {
		// Cross-device or racing cache writes: fall back to copy semantics.
		if rmErr := os.Remove(finalPath); rmErr == nil {
			if err2 := os.Rename(partPath, finalPath); err2 == nil {
				return preparedFrom(src, finalPath, duration), nil
			}
		}
		return nil, fmt.Errorf("mover cache: %w", err)
	}
	return preparedFrom(src, finalPath, duration), nil
}

func preparedFrom(entry *player.QueueEntry, path string, duration time.Duration) *player.PreparedTrack {
	return &player.PreparedTrack{
		Title:           entry.Title,
		FilePath:        path,
		MimeType:        entry.MimeType,
		Duration:        duration,
		RequestedByName: entry.RequestedByName,
		Input:           entry.Input,
		WebpageURL:      entry.WebpageURL,
		ThumbnailURL:    entry.ThumbnailURL,
		Artist:          entry.Artist,
		CacheKey:        entry.CacheKey,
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
