package music

import (
	"context"
	"crypto/tls"
	"crypto/x509"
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
	"syscall"
	"time"
)

// FallenAPI is the primary music provider when configured: it searches
// YouTube by text, resolves links from Spotify/Apple Music/SoundCloud/
// etc. and downloads tracks (including YouTube ones). TypeTube is the
// reserve/fallback. The API shape below follows the official OneGrab
// docs (https://api.onegrab.fun/docs):
//
//	GET {base}/api/search?query=<text>&platform=youtube&limit=10&type=track
//	                                             -> {"results":[{title,channel,id,url,thumbnail,duration}]}
//	GET {base}/api/get_url?url=<link>            -> {"results":[{title,id,url,thumbnail,duration}]}
//	GET {base}/api/track?url=<track>&video=false -> {"cdnurl":"https://..."}
//
// Auth is the X-API-Key header; keys come from @FallenApiBot (/apikey).
// The service currently lives at api.onegrab.fun.
const DefaultFallenBaseURL = "https://api.onegrab.fun"

const (
	fallenMaxJSONBytes     = 2 << 20   // 2 MiB
	fallenMaxDownloadBytes = 256 << 20 // 256 MiB, generous for a song file
)

// FallenTrack is one track returned by /api/get_url or /api/search.
// For search results Artist carries the result's channel.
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

// TelegramMediaDownloader downloads the media file of a Telegram
// message link (https://t.me/<username>/<msgID>) to destPath. The
// FallenAPI/OneGrab cdnurl commonly points at a message in a Telegram
// channel instead of a plain HTTP file, so the assistant account
// fetches it over MTProto. Implemented by internal/assistant; a nil
// downloader keeps the old behavior (recoverable error -> reserve).
type TelegramMediaDownloader interface {
	DownloadMessageMedia(ctx context.Context, link, destPath string) error
}

// FallenClient talks to the FallenAPI. A nil client (or empty key)
// means the provider is disabled.
type FallenClient struct {
	baseURL    string
	apiKey     string
	httpClient *http.Client
	// telegramDownloader fetches t.me cdnurl media; nil disables it.
	telegramDownloader TelegramMediaDownloader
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

// WithTelegramDownloader enables downloading t.me cdnurl media through
// the assistant account. Returns the client for chaining.
func (c *FallenClient) WithTelegramDownloader(d TelegramMediaDownloader) *FallenClient {
	if c != nil {
		c.telegramDownloader = d
	}
	return c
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
	Channel   string          `json:"channel"`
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
	if err := c.getJSON(ctx, "get_url", "/api/get_url", rawURL, nil, &resp); err != nil {
		return nil, err
	}
	tracks := fallenTracksFromResults(resp.Results)
	if len(tracks) == 0 {
		return nil, &FallenError{Op: "get_url", msg: "nenhuma faixa retornada para o link"}
	}
	return tracks, nil
}

// Search runs a text search on YouTube via /api/search and returns the
// results in API order. An empty slice (with nil error) means no match;
// picking which result to play is the caller's job (see search.go).
// Each result's URL goes to /api/track for the download.
func (c *FallenClient) Search(ctx context.Context, query string) ([]FallenTrack, error) {
	if !c.Configured() {
		return nil, &FallenError{Op: "search", msg: "não configurada (FALLEN_API_KEY vazia)"}
	}
	params := url.Values{
		"query":    {query},
		"platform": {"youtube"},
		"limit":    {"10"},
		"type":     {"track"},
	}
	var resp fallenResultsJSON
	if err := c.getJSONParams(ctx, "search", "/api/search", params, &resp); err != nil {
		return nil, err
	}
	return fallenTracksFromResults(resp.Results), nil
}

func fallenTracksFromResults(results []fallenTrackJSON) []FallenTrack {
	tracks := make([]FallenTrack, 0, len(results))
	for _, r := range results {
		title := strings.TrimSpace(r.Title)
		trackURL := strings.TrimSpace(r.URL)
		if title == "" || trackURL == "" {
			continue
		}
		artist := strings.TrimSpace(r.Artist)
		if artist == "" {
			artist = strings.TrimSpace(r.Channel)
		}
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
	return tracks
}

// DownloadTrack resolves the CDN URL for trackURL via /api/track and
// downloads the file to destPath. The cdnurl is commonly a t.me message
// link (the file lives in a Telegram channel); those are fetched via
// the assistant account when a TelegramMediaDownloader is wired, and
// reported as a recoverable error otherwise, so the caller falls back
// to the reserve provider.
func (c *FallenClient) DownloadTrack(ctx context.Context, trackURL, destPath string) error {
	if !c.Configured() {
		return &FallenError{Op: "track", msg: "não configurada (FALLEN_API_KEY vazia)"}
	}
	var resp fallenTrackResponseJSON
	// video=false asks for the audio file, as in the official example.
	extra := url.Values{"video": {"false"}}
	if err := c.getJSON(ctx, "track", "/api/track", trackURL, extra, &resp); err != nil {
		return err
	}
	cdnURL := strings.TrimSpace(resp.CDNURL)
	if cdnURL == "" {
		return &FallenError{Op: "track", Recoverable: true, msg: "resposta sem cdnurl"}
	}
	if isTelegramLink(cdnURL) {
		return c.downloadTelegramMedia(ctx, cdnURL, destPath)
	}
	return c.downloadFile(ctx, cdnURL, destPath)
}

func (c *FallenClient) getJSON(ctx context.Context, op, endpoint, rawURL string, extra url.Values, out any) error {
	query := url.Values{"url": {rawURL}}
	for key, values := range extra {
		for _, value := range values {
			query.Add(key, value)
		}
	}
	return c.getJSONParams(ctx, op, endpoint, query, out)
}

func (c *FallenClient) getJSONParams(ctx context.Context, op, endpoint string, query url.Values, out any) error {
	apiURL := c.baseURL + endpoint + "?" + query.Encode()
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
	// (query included, and the CDN URL on downloads). Classify only by
	// error type/sentinel, so the message stays safe to log while still
	// pointing at the cause (a dead host shows up as DNS/refused/EOF).
	if ctx != nil && ctx.Err() != nil {
		return &FallenError{Op: op, Recoverable: true, msg: "cancelado/timeout"}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &FallenError{Op: op, Recoverable: true, msg: "falha de rede (DNS)"}
	}
	var recordErr tls.RecordHeaderError
	var hostErr x509.HostnameError
	var certErr x509.CertificateInvalidError
	var authorityErr x509.UnknownAuthorityError
	if errors.As(err, &recordErr) || errors.As(err, &hostErr) ||
		errors.As(err, &certErr) || errors.As(err, &authorityErr) {
		return &FallenError{Op: op, Recoverable: true, msg: "falha de rede (TLS)"}
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return &FallenError{Op: op, Recoverable: true, msg: "falha de rede (conexão recusada)"}
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return &FallenError{Op: op, Recoverable: true, msg: "falha de rede (conexão encerrada/EOF)"}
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

// TelegramMessageRef identifies one message in a channel/supergroup,
// parsed from a t.me link. Exactly one of Username/ChannelID is set.
type TelegramMessageRef struct {
	Username  string // public channel username, without @
	ChannelID int64  // raw MTProto channel id, from t.me/c/<id>/...
	MessageID int
}

// ParseTelegramMessageLink parses https://t.me/<username>/<msgID> and
// https://t.me/c/<channelID>/<msgID> (telegram.me works too). Anything
// else — invite links, profiles, posts without id — is rejected.
func ParseTelegramMessageLink(rawURL string) (TelegramMessageRef, bool) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return TelegramMessageRef{}, false
	}
	host := strings.ToLower(u.Hostname())
	if host != "t.me" && host != "telegram.me" {
		return TelegramMessageRef{}, false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) == 3 && parts[0] == "c" {
		channelID, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || channelID <= 0 {
			return TelegramMessageRef{}, false
		}
		msgID, err := strconv.Atoi(parts[2])
		if err != nil || msgID <= 0 {
			return TelegramMessageRef{}, false
		}
		return TelegramMessageRef{ChannelID: channelID, MessageID: msgID}, true
	}
	if len(parts) != 2 {
		return TelegramMessageRef{}, false
	}
	msgID, err := strconv.Atoi(parts[1])
	if err != nil || msgID <= 0 {
		return TelegramMessageRef{}, false
	}
	username := parts[0]
	if !validTelegramUsername(username) {
		return TelegramMessageRef{}, false
	}
	return TelegramMessageRef{Username: username, MessageID: msgID}, true
}

func validTelegramUsername(s string) bool {
	if len(s) < 5 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_') {
			return false
		}
	}
	// Reserved t.me paths are not channel usernames.
	switch strings.ToLower(s) {
	case "joinchat", "addstickers", "share", "proxy", "socks", "iv", "bg", "setlanguage":
		return false
	}
	return true
}

func (c *FallenClient) downloadTelegramMedia(ctx context.Context, link, destPath string) error {
	if _, ok := ParseTelegramMessageLink(link); !ok {
		return &FallenError{Op: "track", Recoverable: true, msg: "cdnurl t.me em formato não suportado"}
	}
	if c.telegramDownloader == nil {
		return &FallenError{Op: "track", Recoverable: true, msg: "cdnurl é link t.me e o assistente não está disponível para baixar"}
	}
	if err := c.telegramDownloader.DownloadMessageMedia(ctx, link, destPath); err != nil {
		_ = os.Remove(destPath)
		// Sanitized on purpose: the raw error may embed the link.
		return &FallenError{Op: "track", Recoverable: true, msg: "download da mídia do Telegram (cdnurl t.me) falhou"}
	}
	st, err := os.Stat(destPath)
	if err != nil || st.Size() <= 0 {
		_ = os.Remove(destPath)
		return &FallenError{Op: "track", Recoverable: true, msg: "mídia do Telegram vazia"}
	}
	if st.Size() > c.maxDownloadBytes {
		_ = os.Remove(destPath)
		return &FallenError{Op: "track", Recoverable: true, msg: "arquivo grande demais"}
	}
	return nil
}
