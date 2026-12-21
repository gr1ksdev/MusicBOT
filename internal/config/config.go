package config

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds all runtime configuration for the bot. Values come from the
// process environment, optionally loaded from a local .env file.
type Config struct {
	TelegramBotToken  string
	TypeTubeAPIKey    string
	TypeTubeTransport string
	TypeTubeTimeoutMs int
	// FallenAPI is the primary download/resolve provider when a key is
	// set; empty key disables it and TypeTube works alone (search +
	// download). Keys come from @FallenApiBot (/apikey).
	FallenAPIKey    string
	FallenAPIURL    string
	FallenTimeoutMs int
	TelegramAppID   int
	TelegramAppHash string
	AssistantMode   string // "gotd", "rtmp" or "dryrun"
	// VoiceEngine selects who negotiates/transmits the group call in
	// gotd mode: "gotd" (default, pion WebRTC, pure Go) or "ntgcalls"
	// (native NTgCalls via CGO, build tag ntgcalls). The assistant
	// account/session stays gotd either way.
	VoiceEngine      string
	Mode             string // "polling" (default) or "webhook" (update delivery)
	AppURL           string // public base URL in webhook mode (https://...)
	Port             int    // internal listen port in webhook mode
	AssistantSession string
	AssistantPhone   string // optional; prompted at first login when empty
	// AccountsDir holds the assistant-account pool: accounts.json
	// metadata plus one MTProto session file per account. Treat the
	// whole directory like a password (it is gitignored via data/).
	AccountsDir string
	CacheDir    string
	// CacheMaxMB caps the downloaded-audio cache; when it grows past
	// the cap the least recently used files are evicted down to about
	// half. 0 (or negative) disables eviction.
	CacheMaxMB int
	// IdleLeaveSeconds is how long the assistant stays in the voice
	// chat after the queue empties before leaving and freeing the
	// account. Default 60; 0 leaves immediately; negative resets
	// to the default. A paused track does not count as idle.
	IdleLeaveSeconds int
	// OwnerID gates owner-only admin commands (/clean). 0 = unset:
	// those commands stay completely silent for everyone.
	OwnerID         int64
	FFmpegPath      string
	FFprobePath     string
	OpusBitrate     string
	DownloadWorkers int
}

func Load() (*Config, error) {
	_ = loadDotEnv(".env")

	cfg := &Config{
		TelegramBotToken:  strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		TypeTubeAPIKey:    strings.TrimSpace(os.Getenv("TYPETUBE_API_KEY")),
		TypeTubeTransport: strings.ToLower(envOr("TYPETUBE_TRANSPORT", "rest")),
		FallenAPIKey:      strings.TrimSpace(os.Getenv("FALLEN_API_KEY")),
		FallenAPIURL:      strings.TrimRight(envOr("FALLEN_API_URL", "https://api.onegrab.fun"), "/"),
		TelegramAppHash:   strings.TrimSpace(firstEnv("TELEGRAM_APP_HASH", "APP_HASH")),
		AssistantMode:     strings.ToLower(strings.TrimSpace(os.Getenv("ASSISTANT_MODE"))),
		VoiceEngine:       strings.ToLower(envOr("VOICE_ENGINE", "gotd")),
		AssistantSession:  envOr("ASSISTANT_SESSION_FILE", "data/session.json"),
		AssistantPhone:    strings.TrimSpace(firstEnv("TELEGRAM_ASSISTANT_PHONE", "ASSISTANT_PHONE")),
		AccountsDir:       envOr("ACCOUNTS_DIR", "data/accounts"),
		CacheDir:          envOr("MUSIC_CACHE_DIR", "data/cache"),
		FFmpegPath:        envOr("FFMPEG_PATH", "ffmpeg"),
		FFprobePath:       envOr("FFPROBE_PATH", "ffprobe"),
		OpusBitrate:       envOr("OPUS_BITRATE", "192k"),
	}

	var err error
	cfg.TypeTubeTimeoutMs, err = envInt("TYPETUBE_TIMEOUT_MS", 30_000)
	if err != nil {
		return nil, err
	}
	cfg.FallenTimeoutMs, err = envInt("FALLEN_TIMEOUT_MS", 30_000)
	if err != nil {
		return nil, err
	}
	if cfg.FallenTimeoutMs <= 0 {
		return nil, fmt.Errorf("FALLEN_TIMEOUT_MS deve ser positivo, recebido %d", cfg.FallenTimeoutMs)
	}
	if parsed, perr := url.Parse(cfg.FallenAPIURL); perr != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return nil, fmt.Errorf("FALLEN_API_URL deve ser uma URL http(s) válida, recebido %q", cfg.FallenAPIURL)
	}
	cfg.CacheMaxMB, err = envInt("CACHE_MAX_MB", 500)
	if err != nil {
		return nil, err
	}
	if cfg.CacheMaxMB < 0 {
		cfg.CacheMaxMB = 0
	}
	cfg.IdleLeaveSeconds, err = envInt("IDLE_LEAVE_SECONDS", 60)
	if err != nil {
		return nil, err
	}
	if cfg.IdleLeaveSeconds < 0 {
		cfg.IdleLeaveSeconds = 60
	}
	if raw := strings.TrimSpace(os.Getenv("OWNER_ID")); raw != "" {
		cfg.OwnerID, err = strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("OWNER_ID inválido: %w", err)
		}
		if cfg.OwnerID < 0 {
			cfg.OwnerID = 0
		}
	}
	cfg.DownloadWorkers, err = envInt("DOWNLOAD_WORKERS", 6)
	if err != nil {
		return nil, err
	}
	if cfg.DownloadWorkers < 1 {
		cfg.DownloadWorkers = 1
	}
	if cfg.DownloadWorkers > 16 {
		cfg.DownloadWorkers = 16
	}

	cfg.Port, err = envInt("PORT", 8000)
	if err != nil {
		return nil, err
	}
	cfg.Mode = strings.ToLower(strings.TrimSpace(firstEnv("MODE", "APP_MODE")))
	if cfg.Mode == "" {
		cfg.Mode = "polling"
	}
	if cfg.Mode != "polling" && cfg.Mode != "webhook" {
		return nil, fmt.Errorf("MODE deve ser \"polling\" ou \"webhook\", recebido %q", cfg.Mode)
	}
	cfg.AppURL = strings.TrimRight(strings.TrimSpace(firstEnv("APP_URL", "WEBHOOK_URL")), "/")
	// APP_URL also serves the owner admin miniapp (/admin), including
	// in polling mode, so whenever it is set it must be public HTTPS
	// (Telegram refuses non-HTTPS Mini App URLs anyway).
	if cfg.AppURL != "" {
		parsed, perr := url.Parse(cfg.AppURL)
		if perr != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return nil, fmt.Errorf("APP_URL deve ser uma URL HTTPS válida, recebido %q", cfg.AppURL)
		}
	}
	if cfg.Mode == "webhook" {
		if cfg.AppURL == "" {
			return nil, fmt.Errorf("APP_URL é obrigatória no modo webhook (URL pública HTTPS, ex.: https://bot.exemplo.com)")
		}
		parsed, perr := url.Parse(cfg.AppURL)
		if perr != nil || parsed.Scheme != "https" || parsed.Host == "" {
			return nil, fmt.Errorf("APP_URL deve ser uma URL HTTPS válida no modo webhook, recebido %q", cfg.AppURL)
		}
		if cfg.Port < 1 || cfg.Port > 65535 {
			return nil, fmt.Errorf("PORT inválida para o modo webhook: %d", cfg.Port)
		}
	}

	appIDRaw := firstEnv("TELEGRAM_APP_ID", "APP_ID")
	if strings.TrimSpace(appIDRaw) != "" {
		cfg.TelegramAppID, err = strconv.Atoi(strings.TrimSpace(appIDRaw))
		if err != nil {
			return nil, fmt.Errorf("TELEGRAM_APP_ID inválido: %w", err)
		}
	}

	if cfg.AssistantMode == "" {
		if cfg.TelegramAppID != 0 && cfg.TelegramAppHash != "" {
			cfg.AssistantMode = "gotd"
		} else {
			cfg.AssistantMode = "dryrun"
		}
	}
	if cfg.AssistantMode != "gotd" && cfg.AssistantMode != "dryrun" && cfg.AssistantMode != "rtmp" {
		return nil, fmt.Errorf("ASSISTANT_MODE deve ser \"gotd\", \"rtmp\" ou \"dryrun\", recebido %q", cfg.AssistantMode)
	}
	if cfg.VoiceEngine != "gotd" && cfg.VoiceEngine != "ntgcalls" {
		return nil, fmt.Errorf("VOICE_ENGINE deve ser \"gotd\" ou \"ntgcalls\", recebido %q", cfg.VoiceEngine)
	}
	if cfg.VoiceEngine == "ntgcalls" && cfg.AssistantMode != "gotd" {
		return nil, fmt.Errorf("VOICE_ENGINE=ntgcalls exige ASSISTANT_MODE=gotd (a conta assistente continua gotd; recebido ASSISTANT_MODE=%q)", cfg.AssistantMode)
	}
	// Bundled ffmpeg support: when FFMPEG_PATH/FFPROBE_PATH are not set
	// explicitly, prefer project-local binaries (see scripts/fetch-ffmpeg.sh).
	if _, explicit := os.LookupEnv("FFMPEG_PATH"); !explicit {
		if p := firstExecutable("third_party/ffmpeg/ffmpeg", "bin/ffmpeg"); p != "" {
			cfg.FFmpegPath = p
		}
	}
	if _, explicit := os.LookupEnv("FFPROBE_PATH"); !explicit {
		if dir := filepath.Dir(cfg.FFmpegPath); dir != "." && dir != "" {
			if sibling := filepath.Join(dir, "ffprobe"); isExecutable(sibling) {
				cfg.FFprobePath = sibling
			}
		}
		if cfg.FFprobePath == "ffprobe" {
			if p := firstExecutable("third_party/ffmpeg/ffprobe", "bin/ffprobe"); p != "" {
				cfg.FFprobePath = p
			}
		}
	}

	if cfg.TypeTubeTransport != "rest" && cfg.TypeTubeTransport != "rpc" && cfg.TypeTubeTransport != "neat" {
		return nil, fmt.Errorf("TYPETUBE_TRANSPORT deve ser \"rest\" ou \"rpc\", recebido %q", cfg.TypeTubeTransport)
	}
	return cfg, nil
}

// GenerateWebhookSecret returns a fresh random webhook secret token
// (64 hex chars) to be generated at every startup and registered with
// Telegram via setWebhook. It is never persisted or logged.
func GenerateWebhookSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("gerar secret do webhook: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// ValidateRun checks the settings that are mandatory to start serving.
func (c *Config) ValidateRun() error {
	if c.TelegramBotToken == "" {
		return fmt.Errorf("TELEGRAM_BOT_TOKEN é obrigatório")
	}
	if c.TypeTubeAPIKey == "" {
		return fmt.Errorf("TYPETUBE_API_KEY é obrigatória (pegue uma gratuita com @TypeTubeBot no Telegram)")
	}
	if c.AssistantMode == "gotd" || c.AssistantMode == "rtmp" {
		if c.TelegramAppID == 0 || c.TelegramAppHash == "" {
			return fmt.Errorf("modo gotd exige TELEGRAM_APP_ID e TELEGRAM_APP_HASH (my.telegram.org)")
		}
	}
	return nil
}

func isExecutable(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	return st.Mode().Perm()&0o111 != 0
}

func firstExecutable(candidates ...string) string {
	for _, c := range candidates {
		if isExecutable(c) {
			return c
		}
	}
	return ""
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func envInt(key string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s inválido: %w", key, err)
	}
	return n, nil
}

// loadDotEnv loads KEY=VALUE lines from path without overriding real env vars.
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, value)
		}
	}
	return sc.Err()
}
