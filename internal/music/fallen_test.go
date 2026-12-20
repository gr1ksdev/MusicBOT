package music

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"musicbot/internal/player"
)

const testFallenKey = "chave-secreta-de-teste"

type fakeFallen struct {
	server       *httptest.Server
	getURLStatus int
	trackStatus  int
	searchStatus int
	results      []map[string]any
	searchRes    []map[string]any
	cdnURL       string // empty = serve /cdn.mp3 from this server
	seenAPIKey   string
	cdnAPIKey    string
	trackVideo   string
	searchQuery  url.Values
	getURLCalls  int
	trackCalls   int
	searchCalls  int
}

func newFakeFallen(t *testing.T) *fakeFallen {
	t.Helper()
	f := &fakeFallen{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/get_url", func(w http.ResponseWriter, r *http.Request) {
		f.getURLCalls++
		f.seenAPIKey = r.Header.Get("X-API-Key")
		if f.getURLStatus != 0 {
			w.WriteHeader(f.getURLStatus)
			fmt.Fprintf(w, `{"error":"falhou com a chave %s"}`, testFallenKey)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": f.results})
	})
	mux.HandleFunc("/api/search", func(w http.ResponseWriter, r *http.Request) {
		f.searchCalls++
		f.seenAPIKey = r.Header.Get("X-API-Key")
		f.searchQuery = r.URL.Query()
		if f.searchStatus != 0 {
			w.WriteHeader(f.searchStatus)
			fmt.Fprintf(w, `{"error":"falhou com a chave %s"}`, testFallenKey)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": f.searchRes})
	})
	mux.HandleFunc("/api/track", func(w http.ResponseWriter, r *http.Request) {
		f.trackCalls++
		f.seenAPIKey = r.Header.Get("X-API-Key")
		f.trackVideo = r.URL.Query().Get("video")
		if f.trackStatus != 0 {
			w.WriteHeader(f.trackStatus)
			fmt.Fprintf(w, `{"error":"falhou com a chave %s"}`, testFallenKey)
			return
		}
		cdn := f.cdnURL
		if cdn == "" {
			cdn = f.server.URL + "/cdn.mp3"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"cdnurl": cdn})
	})
	mux.HandleFunc("/cdn.mp3", func(w http.ResponseWriter, r *http.Request) {
		f.cdnAPIKey = r.Header.Get("X-API-Key")
		_, _ = w.Write([]byte("fake-mp3-bytes"))
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func spotifyResult() []map[string]any {
	return []map[string]any{{
		"title":     "Blinding Lights",
		"id":        "abc123",
		"url":       "https://www.youtube.com/watch?v=J7p4bzqLvCw",
		"thumbnail": "https://img/cover.jpg",
		"duration":  202,
	}}
}

// newTestService builds a Service with a fake Fallen server and reserve
// hooks that record their use. ffprobe is intentionally missing, so
// durations come from estimates.
func newTestService(t *testing.T, f *fakeFallen, withKey bool) (*Service, *int, *int) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := NewService(nil, t.TempDir(), "ffprobe-inexistente-musicbot", 2, logger)
	key := ""
	if withKey {
		key = testFallenKey
	}
	svc.WithFallen(NewFallenClient(f.server.URL, key, 5*time.Second))

	reserveResolves := new(int)
	reserveDownloads := new(int)
	svc.resolveReserve = func(_ context.Context, input, name string, id int64) ([]*player.QueueEntry, error) {
		*reserveResolves++
		return []*player.QueueEntry{{
			Input:            input,
			Title:            "Reserva",
			RequestedByName:  name,
			RequestedByID:    id,
			DurationEstimate: 200 * time.Second,
			StreamURL:        "https://stream.example/audio",
			MimeType:         "audio/webm; codecs=opus",
			CacheKey:         "reserva",
			WebpageURL:       "https://www.youtube.com/watch?v=RESERVA",
			Source:           SourceTypeTube,
		}}, nil
	}
	svc.downloadReserve = func(_ context.Context, _ *player.QueueEntry, partPath string) error {
		*reserveDownloads++
		return os.WriteFile(partPath, []byte("fake-opus-bytes"), 0o644)
	}
	return svc, reserveResolves, reserveDownloads
}

func TestFallenResolveSpotifyLink(t *testing.T) {
	f := newFakeFallen(t)
	f.results = spotifyResult()
	svc, reserveResolves, _ := newTestService(t, f, true)

	entries, err := svc.Resolve(context.Background(), "https://open.spotify.com/track/xyz", "@alice", 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Source != SourceFallen || e.Title != "Blinding Lights" {
		t.Errorf("entry = %+v", e)
	}
	if e.SourceURL != "https://www.youtube.com/watch?v=J7p4bzqLvCw" {
		t.Errorf("SourceURL = %q", e.SourceURL)
	}
	if e.DurationEstimate != 202*time.Second {
		t.Errorf("duration = %v", e.DurationEstimate)
	}
	if f.seenAPIKey != testFallenKey {
		t.Errorf("X-API-Key enviado = %q", f.seenAPIKey)
	}
	if *reserveResolves != 0 {
		t.Errorf("reserva resolve chamada %d vezes, want 0", *reserveResolves)
	}
}

func TestFallenResolvePlaylistCapsAt25(t *testing.T) {
	f := newFakeFallen(t)
	for i := 0; i < 30; i++ {
		f.results = append(f.results, map[string]any{
			"title":    fmt.Sprintf("Faixa %d", i),
			"id":       fmt.Sprintf("id%d", i),
			"url":      fmt.Sprintf("https://www.youtube.com/watch?v=v%d", i),
			"duration": 180,
		})
	}
	svc, _, _ := newTestService(t, f, true)

	entries, err := svc.Resolve(context.Background(), "https://open.spotify.com/playlist/xyz", "@alice", 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxPlaylistEntries {
		t.Fatalf("entries = %d, want %d", len(entries), maxPlaylistEntries)
	}
	if entries[1].Input != "https://www.youtube.com/watch?v=v1" {
		t.Errorf("entry de playlist Input = %q, want URL da faixa", entries[1].Input)
	}
}

func TestPrepareDownloadsFallenFirst(t *testing.T) {
	f := newFakeFallen(t)
	svc, _, reserveDownloads := newTestService(t, f, true)

	// Entry resolved by TypeTube search: download must try Fallen first.
	entry := &player.QueueEntry{
		Input:            "blinding lights",
		Title:            "Blinding Lights",
		DurationEstimate: 202 * time.Second,
		StreamURL:        "https://stream.example/audio",
		MimeType:         "audio/webm; codecs=opus",
		CacheKey:         "blinding",
		WebpageURL:       "https://www.youtube.com/watch?v=J7p4bzqLvCw",
		Source:           SourceTypeTube,
		SourceURL:        "https://www.youtube.com/watch?v=J7p4bzqLvCw",
	}
	prepared, err := svc.Prepare(context.Background(), entry)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Source != SourceFallen || prepared.MimeType != "audio/mpeg" {
		t.Errorf("prepared source/mime = %q/%q, want fallen/audio/mpeg", prepared.Source, prepared.MimeType)
	}
	if filepath.Base(prepared.FilePath) != "blinding-fallen.mp3" {
		t.Errorf("cache file = %q, want blinding-fallen.mp3 (sem colidir com Opus)", prepared.FilePath)
	}
	if *reserveDownloads != 0 {
		t.Errorf("reserva download chamada %d vezes, want 0", *reserveDownloads)
	}
	if f.cdnAPIKey != "" {
		t.Errorf("chave vazou pro CDN: X-API-Key = %q", f.cdnAPIKey)
	}
	if f.trackVideo != "false" {
		t.Errorf("/api/track video = %q, want false (áudio)", f.trackVideo)
	}
}

func TestPrepareFallsBackToReserveOn429(t *testing.T) {
	f := newFakeFallen(t)
	f.trackStatus = http.StatusTooManyRequests
	svc, _, reserveDownloads := newTestService(t, f, true)

	entry := &player.QueueEntry{
		Input:            "blinding lights",
		Title:            "Blinding Lights",
		DurationEstimate: 202 * time.Second,
		StreamURL:        "https://stream.example/audio",
		MimeType:         "audio/webm; codecs=opus",
		CacheKey:         "blinding",
		WebpageURL:       "https://www.youtube.com/watch?v=J7p4bzqLvCw",
		Source:           SourceTypeTube,
		SourceURL:        "https://www.youtube.com/watch?v=J7p4bzqLvCw",
	}
	prepared, err := svc.Prepare(context.Background(), entry)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Source != SourceTypeTube {
		t.Errorf("prepared source = %q, want typetube (reserva)", prepared.Source)
	}
	if filepath.Base(prepared.FilePath) != "blinding.webm" {
		t.Errorf("cache file = %q, want blinding.webm", prepared.FilePath)
	}
	if *reserveDownloads != 1 {
		t.Errorf("reserva download chamada %d vezes, want 1", *reserveDownloads)
	}
}

func TestPrepareFallsBackWhenCDNIsTelegramLink(t *testing.T) {
	f := newFakeFallen(t)
	f.cdnURL = "https://t.me/canal/123"
	svc, reserveResolves, reserveDownloads := newTestService(t, f, true)

	// Fallen-resolved entry: reserve must resolve the track URL itself.
	entry := &player.QueueEntry{
		Input:            "https://open.spotify.com/track/xyz",
		Title:            "Blinding Lights",
		DurationEstimate: 202 * time.Second,
		MimeType:         "audio/mpeg",
		CacheKey:         "fallenkey",
		WebpageURL:       "https://www.youtube.com/watch?v=J7p4bzqLvCw",
		Source:           SourceFallen,
		SourceURL:        "https://www.youtube.com/watch?v=J7p4bzqLvCw",
	}
	prepared, err := svc.Prepare(context.Background(), entry)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Source != SourceTypeTube {
		t.Errorf("prepared source = %q, want typetube (reserva)", prepared.Source)
	}
	if *reserveResolves != 1 || *reserveDownloads != 1 {
		t.Errorf("reserva resolve/download = %d/%d, want 1/1", *reserveResolves, *reserveDownloads)
	}
}

func TestResolveFallsBackToReserveOn5xx(t *testing.T) {
	f := newFakeFallen(t)
	f.getURLStatus = http.StatusBadGateway
	svc, reserveResolves, _ := newTestService(t, f, true)

	entries, err := svc.Resolve(context.Background(), "https://open.spotify.com/track/xyz", "@alice", 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Source != SourceTypeTube {
		t.Fatalf("entries = %+v, want 1 da reserva", entries)
	}
	if *reserveResolves != 1 {
		t.Errorf("reserva resolve chamada %d vezes, want 1", *reserveResolves)
	}
}

func TestResolveNonRecoverableDoesNotSpendReserve(t *testing.T) {
	f := newFakeFallen(t)
	f.getURLStatus = http.StatusNotFound
	svc, reserveResolves, _ := newTestService(t, f, true)

	if _, err := svc.Resolve(context.Background(), "https://open.spotify.com/track/inexistente", "@alice", 42); err == nil {
		t.Fatal("expected error for not-found link")
	}
	if *reserveResolves != 0 {
		t.Errorf("reserva chamada %d vezes p/ erro não recuperável, want 0", *reserveResolves)
	}
}

func TestNoKeyKeepsTypeTubeOnlyPath(t *testing.T) {
	f := newFakeFallen(t)
	f.results = spotifyResult()
	svc, reserveResolves, reserveDownloads := newTestService(t, f, false)

	if svc.FallenConfigured() {
		t.Fatal("FallenConfigured = true sem chave")
	}
	entries, err := svc.Resolve(context.Background(), "https://open.spotify.com/track/xyz", "@alice", 42)
	if err != nil {
		t.Fatal(err)
	}
	if entries[0].Source != SourceTypeTube || *reserveResolves != 1 {
		t.Fatalf("sem chave resolve deveria ser só TypeTube: %+v resolves=%d", entries[0], *reserveResolves)
	}
	prepared, err := svc.Prepare(context.Background(), entries[0])
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Source != SourceTypeTube || *reserveDownloads != 1 {
		t.Errorf("sem chave download deveria ser só TypeTube: source=%q downloads=%d", prepared.Source, *reserveDownloads)
	}
	if f.getURLCalls != 0 || f.trackCalls != 0 {
		t.Errorf("Fallen chamada sem chave: get_url=%d track=%d", f.getURLCalls, f.trackCalls)
	}
}

func TestFallenErrorNeverLeaksKey(t *testing.T) {
	f := newFakeFallen(t)
	f.getURLStatus = http.StatusUnauthorized
	svc, _, _ := newTestService(t, f, true)

	_, err := svc.Resolve(context.Background(), "https://open.spotify.com/track/xyz", "@alice", 42)
	if err == nil {
		t.Fatal("expected auth error")
	}
	if strings.Contains(err.Error(), testFallenKey) {
		t.Errorf("erro vazou a chave: %v", err)
	}
	if IsRecoverableFallenError(err) {
		t.Errorf("401 não deveria ser recuperável: %v", err)
	}
}

func TestIsFallenPlatformURL(t *testing.T) {
	cases := map[string]bool{
		"https://open.spotify.com/track/xyz":       true,
		"https://music.apple.com/br/song/x/123":    true,
		"https://soundcloud.com/artista/faixa":     true,
		"https://www.jiosaavn.com/song/x/abc":      true,
		"https://www.deezer.com/track/123":         true,
		"https://tidal.com/browse/track/123":       true,
		"https://www.youtube.com/watch?v=abc":      false,
		"https://music.youtube.com/watch?v=abc":    false,
		"blinding lights":                          false,
		"https://spotify.com.evil.example/track/x": false,
	}
	for in, want := range cases {
		if got := IsFallenPlatformURL(in); got != want {
			t.Errorf("IsFallenPlatformURL(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestDefaultFallenBaseURL(t *testing.T) {
	if DefaultFallenBaseURL != "https://api.onegrab.fun" {
		t.Errorf("DefaultFallenBaseURL = %q, want https://api.onegrab.fun", DefaultFallenBaseURL)
	}
	client := NewFallenClient("", testFallenKey, time.Second)
	if client.BaseURL() != "https://api.onegrab.fun" {
		t.Errorf("client BaseURL = %q, want default", client.BaseURL())
	}
}

func TestFallenTransportErrorClassification(t *testing.T) {
	secretURL := "https://api.onegrab.fun/api/track?url=https://example.com/" + testFallenKey
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"dns", &url.Error{Op: "Get", URL: secretURL, Err: &net.DNSError{Err: "no such host", Name: "api.onegrab.fun", IsNotFound: true}}, "falha de rede (DNS)"},
		{"refused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED), "falha de rede (conexão recusada)"},
		{"eof", fmt.Errorf("read: %w", io.ErrUnexpectedEOF), "falha de rede (conexão encerrada/EOF)"},
		{"reset", fmt.Errorf("read: %w", syscall.ECONNRESET), "falha de rede (conexão encerrada/EOF)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := fallenTransportError("track", context.Background(), tc.err)
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want containing %q", err, tc.want)
			}
			if !IsRecoverableFallenError(err) {
				t.Errorf("erro de transporte deveria ser recuperável: %v", err)
			}
			if strings.Contains(err.Error(), testFallenKey) || strings.Contains(err.Error(), "api.onegrab.fun") {
				t.Errorf("erro vazou URL/chave: %v", err)
			}
		})
	}
}

type fakeTelegramDownloader struct {
	err   error
	calls int
	link  string
}

func (f *fakeTelegramDownloader) DownloadMessageMedia(_ context.Context, link, destPath string) error {
	f.calls++
	f.link = link
	if f.err != nil {
		return f.err
	}
	return os.WriteFile(destPath, []byte("fake-telegram-mp3"), 0o644)
}

func fallenEntry() *player.QueueEntry {
	return &player.QueueEntry{
		Input:            "https://open.spotify.com/track/xyz",
		Title:            "Blinding Lights",
		DurationEstimate: 202 * time.Second,
		MimeType:         "audio/mpeg",
		CacheKey:         "fallenkey",
		WebpageURL:       "https://www.youtube.com/watch?v=J7p4bzqLvCw",
		Source:           SourceFallen,
		SourceURL:        "https://www.youtube.com/watch?v=J7p4bzqLvCw",
	}
}

func TestPrepareDownloadsTelegramCDNURLViaAssistant(t *testing.T) {
	f := newFakeFallen(t)
	f.cdnURL = "https://t.me/canaldemusica/123"
	svc, reserveResolves, reserveDownloads := newTestService(t, f, true)
	dl := &fakeTelegramDownloader{}
	svc.WithTelegramDownloader(dl)

	prepared, err := svc.Prepare(context.Background(), fallenEntry())
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Source != SourceFallen {
		t.Errorf("prepared source = %q, want fallen (cdnurl t.me baixado pelo assistente)", prepared.Source)
	}
	if dl.calls != 1 || dl.link != "https://t.me/canaldemusica/123" {
		t.Errorf("downloader calls/link = %d/%q", dl.calls, dl.link)
	}
	if *reserveResolves != 0 || *reserveDownloads != 0 {
		t.Errorf("reserva chamada %d/%d, want 0/0", *reserveResolves, *reserveDownloads)
	}
}

func TestPrepareFallsBackWhenTelegramDownloadFails(t *testing.T) {
	f := newFakeFallen(t)
	f.cdnURL = "https://t.me/canaldemusica/123"
	svc, reserveResolves, reserveDownloads := newTestService(t, f, true)
	svc.WithTelegramDownloader(&fakeTelegramDownloader{err: fmt.Errorf("sem acesso ao canal https://t.me/canaldemusica/123")})

	prepared, err := svc.Prepare(context.Background(), fallenEntry())
	if err != nil {
		t.Fatal(err)
	}
	if prepared.Source != SourceTypeTube {
		t.Errorf("prepared source = %q, want typetube (reserva)", prepared.Source)
	}
	if *reserveResolves != 1 || *reserveDownloads != 1 {
		t.Errorf("reserva resolve/download = %d/%d, want 1/1", *reserveResolves, *reserveDownloads)
	}
}

func TestParseTelegramMessageLink(t *testing.T) {
	valid := map[string]TelegramMessageRef{
		"https://t.me/canaldemusica/123":        {Username: "canaldemusica", MessageID: 123},
		"https://t.me/CanalDeMusica/7?single":   {Username: "CanalDeMusica", MessageID: 7},
		"https://telegram.me/canaldemusica/42/": {Username: "canaldemusica", MessageID: 42},
		"https://t.me/c/1234567890/55":          {ChannelID: 1234567890, MessageID: 55},
	}
	for in, want := range valid {
		got, ok := ParseTelegramMessageLink(in)
		if !ok || got != want {
			t.Errorf("ParseTelegramMessageLink(%q) = %+v, %v; want %+v", in, got, ok, want)
		}
	}
	invalid := []string{
		"https://t.me/canaldemusica",
		"https://t.me/canaldemusica/abc",
		"https://t.me/canaldemusica/0",
		"https://t.me/joinchat/AAAAAEabc123",
		"https://t.me/+AbCdEfGhIjKlMnOp",
		"https://t.me/c/123",
		"https://t.me/c/abc/123",
		"https://example.com/canaldemusica/123",
		"canaldemusica/123",
		"",
	}
	for _, in := range invalid {
		if got, ok := ParseTelegramMessageLink(in); ok {
			t.Errorf("ParseTelegramMessageLink(%q) = %+v, want invalid", in, got)
		}
	}
}
