package music

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// FallenAPI is the primary music provider when configured: it resolves
// links from Spotify/Apple Music/SoundCloud/etc. and downloads tracks
// (including YouTube ones). TypeTube remains the text-search provider
// and the reserve/fallback. The API shape below mirrors the integration
// used by other Telegram music bots (e.g. YukkiMusic):
//
//	GET {base}/api/get_url?url=<link>  -> {"results":[{title,id,url,thumbnail,duration}]}
//	GET {base}/api/track?url=<track>   -> {"cdnurl":"https://..."}
//
// Auth is the X-API-Key header; keys come from @FallenApiBot (/apikey).
const DefaultFallenBaseURL = "https://beta.fallenapi.fun"

const (
	fallenMaxJSONBytes     = 2 << 20   // 2 MiB
	fallenMaxDownloadBytes = 256 << 20 // 256 MiB, generous for a song file
)

// FallenTrack is one track returned by /api/get_url.
type FallenTrack struct {
	Title     string
	ID        string
	URL       string
	Thumbnail string
	Artist    string
	Duration  time.Duration
}

// FallenError is a sanitized FallenAPI failure. It never carries the API
// key, the request URL or a CDN URL, so it is safe to log and to surface
// to users. Recoverable errors (quota/429, 5xx, timeout, network,
// t.me CDN links) trigger the TypeTube reserve; non-recoverable ones
// (bad/not-found input, auth) do not.
type FallenError struct {
	Op          string
	StatusCode  int
	Recoverable bool
	msg         string
}

func (e *FallenError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("FallenAPI %s: HTTP %d (%s)", e.Op, e.StatusCode, e.msg)
	}
	return fmt.Sprintf("FallenAPI %s: %s", e.Op, e.msg)
}

// IsRecoverableFallenError reports whether err is a Fallen failure that
// should fall back to the reserve provider.
func IsRecoverableFallenError(err error) bool {
	var fe *FallenError
	return errors.As(err, &fe) && fe.Recoverable
}

// FallenClient talks to the FallenAPI. A nil client (or empty key)
// means the provider is disabled.
type FallenClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	// maxDownloadBytes is overridable in tests.
	maxDownloadBytes int64
}

// NewFallenClient builds a client. timeout bounds each HTTP request
// (API call and CDN download separately); <= 0 uses 30s.
func NewFallenClient(baseURL, apiKey string, timeout time.Duration) *FallenClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultFallenBaseURL
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return &FallenClient{
		baseURL:          strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		apiKey:           strings.TrimSpace(apiKey),
		httpClient:       &http.Client{Timeout: timeout},
		maxDownloadBytes: fallenMaxDownloadBytes,
	}
}

// Configured reports whether the provider can be used.
func (c *FallenClient) Configured() bool {
	return c != nil && c.apiKey != "" && c.baseURL != ""
}

// BaseURL returns the configured base URL (no credentials in it).
func (c *FallenClient) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

type fallenTrackJSON struct {
	Title     string          `json:"title"`
	ID        string          `json:"id"`
	URL       string          `json:"url"`
	Thumbnail string          `json:"thumbnail"`
	Artist    string          `json:"artist"`
	Uploader  string          `json:"uploader"`
	Duration  json.RawMessage `json:"duration"`
}

type fallenResultsJSON struct {
	Results []fallenTrackJSON `json:"results"`
}

type fallenTrackResponseJSON struct {
	CDNURL string `json:"cdnurl"`
}

// ResolveURL expands a platform link (track/album/playlist) into tracks
// via /api/get_url.
func (c *FallenClient) ResolveURL(ctx context.Context, rawURL string) ([]FallenTrack, error) {
	if !c.Configured() {
		return nil, &FallenError{Op: "get_url", msg: "não configurada (FALLEN_API_KEY vazia)"}
	}
	var resp fallenResultsJSON
	if err := c.getJSON(ctx, "get_url", "/api/get_url", rawURL, &resp); err != nil {
		return nil, err
	}
	tracks := make([]FallenTrack, 0, len(resp.Results))
	for _, r := range resp.Results {
		title := strings.TrimSpace(r.Title)
		trackURL := strings.TrimSpace(r.URL)
		if title == "" || trackURL == "" {
			continue
		}
		artist := strings.TrimSpace(r.Artist)
		if artist == "" {
			artist = strings.TrimSpace(r.Uploader)
		}
		tracks = append(tracks, FallenTrack{
			Title:     title,
			ID:        strings.TrimSpace(r.ID),
			URL:       trackURL,
			Thumbnail: strings.TrimSpace(r.Thumbnail),
			Artist:    artist,
			Duration:  parseFallenDuration(r.Duration),
		})
	}
	if len(tracks) == 0 {
		return nil, &FallenError{Op: "get_url", msg: "nenhuma faixa retornada para o link"}
	}
	return tracks, nil
}

// DownloadTrack resolves the CDN URL for trackURL via /api/track and
// downloads the file to destPath. A t.me CDN link is reported as a
// recoverable error (v1 does not fetch Telegram message media), so the
// caller falls back to the reserve provider.
func (c *FallenClient) DownloadTrack(ctx context.Context, trackURL, destPath string) error {
	if !c.Configured() {
		return &FallenError{Op: "track", msg: "não configurada (FALLEN_API_KEY vazia)"}
	}
	var resp fallenTrackResponseJSON
	if err := c.getJSON(ctx, "track", "/api/track", trackURL, &resp); err != nil {
		return err
	}
	cdnURL := strings.TrimSpace(resp.CDNURL)
	if cdnURL == "" {
		return &FallenError{Op: "track", Recoverable: true, msg: "resposta sem cdnurl"}
	}
	if isTelegramLink(cdnURL) {
		return &FallenError{Op: "track", Recoverable: true, msg: "cdnurl é link t.me (não suportado nesta versão)"}
	}
	return c.downloadFile(ctx, cdnURL, destPath)
}

func (c *FallenClient) getJSON(ctx context.Context, op, endpoint, rawURL string, out any) error {
	apiURL := c.baseURL + endpoint + "?url=" + url.QueryEscape(rawURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return &FallenError{Op: op, msg: "montar requisição falhou"}
	}
	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fallenTransportError(op, ctx, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Drain a bounded amount; the body is deliberately not included
		// in the error (it could echo input or credentials).
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fallenStatusError(op, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, fallenMaxJSONBytes+1))
	if err != nil {
		return fallenTransportError(op, ctx, err)
	}
	if len(body) > fallenMaxJSONBytes {
		return &FallenError{Op: op, Recoverable: true, msg: "resposta JSON grande demais"}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return &FallenError{Op: op, Recoverable: true, msg: "resposta JSON inválida"}
	}
	return nil
}

func (c *FallenClient) downloadFile(ctx context.Context, cdnURL, destPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cdnURL, nil)
	if err != nil {
		return &FallenError{Op: "download", Recoverable: true, msg: "cdnurl inválida"}
	}
	// Deliberately no X-API-Key here: the CDN is a third-party host and
	// must not receive our credential.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fallenTransportError("download", ctx, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return fallenStatusError("download", resp.StatusCode)
	}
	if resp.ContentLength > c.maxDownloadBytes {
		return &FallenError{Op: "download", Recoverable: true, msg: "arquivo grande demais"}
	}
	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("criar arquivo de download: %w", err)
	}
	written, copyErr := io.Copy(f, io.LimitReader(resp.Body, c.maxDownloadBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		return fallenTransportError("download", ctx, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("fechar arquivo de download: %w", closeErr)
	}
	if written > c.maxDownloadBytes {
		_ = os.Remove(destPath)
		return &FallenError{Op: "download", Recoverable: true, msg: "arquivo grande demais"}
	}
	if written <= 0 {
		_ = os.Remove(destPath)
		return &FallenError{Op: "download", Recoverable: true, msg: "arquivo vazio"}
	}
	return nil
}

func fallenStatusError(op string, status int) error {
	switch {
	case status == http.StatusTooManyRequests:
		return &FallenError{Op: op, StatusCode: status, Recoverable: true, msg: "quota/rate limit excedido"}
	case status >= 500:
		return &FallenError{Op: op, StatusCode: status, Recoverable: true, msg: "erro do servidor"}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return &FallenError{Op: op, StatusCode: status, msg: "chave recusada (confira FALLEN_API_KEY)"}
	case status == http.StatusBadRequest || status == http.StatusNotFound || status == http.StatusUnprocessableEntity:
		return &FallenError{Op: op, StatusCode: status, msg: "link inválido ou faixa não encontrada"}
	default:
		return &FallenError{Op: op, StatusCode: status, Recoverable: status == http.StatusRequestTimeout, msg: "resposta inesperada"}
	}
}

func fallenTransportError(op string, ctx context.Context, err error) error {
	// Never wrap the raw error: *url.Error embeds the full request URL
	// (query included, and the CDN URL on downloads).
	if ctx != nil && ctx.Err() != nil {
		return &FallenError{Op: op, Recoverable: true, msg: "cancelado/timeout"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return &FallenError{Op: op, Recoverable: true, msg: "timeout de rede"}
	}
	return &FallenError{Op: op, Recoverable: true, msg: "falha de rede"}
}

// parseFallenDuration accepts seconds as number or string ("213", "3:33").
func parseFallenDuration(raw json.RawMessage) time.Duration {
	if len(raw) == 0 {
		return 0
	}
	var secs float64
	if err := json.Unmarshal(raw, &secs); err == nil {
		return durationFromNumber(secs)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if n, perr := strconv.ParseFloat(strings.TrimSpace(s), 64); perr == nil {
			return durationFromNumber(n)
		}
		return parseDurationValue(s)
	}
	return 0
}

// fallenPlatformHosts are the link hosts the FallenAPI resolves via
// /api/get_url. Matching is by host suffix, so subdomains count.
var fallenPlatformHosts = []string{
	"spotify.com",
	"music.apple.com",
	"soundcloud.com",
	"jiosaavn.com",
	"saavn.com",
	"deezer.com",
	"tidal.com",
	"gaana.com",
	"twitch.tv",
	"kick.com",
	"mxplayer.in",
}

// IsFallenPlatformURL reports whether input is a link the FallenAPI
// resolves natively (Spotify, Apple Music, SoundCloud, ...).
func IsFallenPlatformURL(input string) bool {
	u, err := url.Parse(strings.TrimSpace(input))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, h := range fallenPlatformHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}

func isTelegramLink(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "t.me" || host == "telegram.me" || strings.HasSuffix(host, ".t.me")
}
