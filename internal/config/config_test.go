package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadModeWebhookAliasAndURL(t *testing.T) {
	t.Setenv("MODE", "")
	t.Setenv("APP_MODE", "webhook")
	t.Setenv("APP_URL", "https://bot.example.com/")
	t.Setenv("WEBHOOK_URL", "")
	t.Setenv("PORT", "8443")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "webhook" {
		t.Errorf("Mode = %q, want webhook (via APP_MODE alias)", cfg.Mode)
	}
	if cfg.AppURL != "https://bot.example.com" {
		t.Errorf("AppURL = %q, want trimmed trailing slash", cfg.AppURL)
	}
	if cfg.Port != 8443 {
		t.Errorf("Port = %d, want 8443", cfg.Port)
	}
}

func TestLoadModePrecedenceAndDefaults(t *testing.T) {
	t.Setenv("MODE", "polling")
	t.Setenv("APP_MODE", "webhook")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != "polling" {
		t.Errorf("Mode = %q, want polling (MODE precedence over APP_MODE)", cfg.Mode)
	}
}

func TestLoadWebhookRequiresHTTPSAppURL(t *testing.T) {
	t.Setenv("MODE", "webhook")
	t.Setenv("APP_MODE", "")
	t.Setenv("APP_URL", "")
	t.Setenv("WEBHOOK_URL", "")
	if _, err := Load(); err == nil {
		t.Error("expected error when APP_URL missing in webhook mode")
	}
	t.Setenv("APP_URL", "http://bot.example.com")
	if _, err := Load(); err == nil {
		t.Error("expected error for non-HTTPS APP_URL")
	}
	t.Setenv("MODE", "bogus")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid MODE")
	}
}

func TestLoadFallenDefaultsAndOverrides(t *testing.T) {
	t.Setenv("FALLEN_API_KEY", "")
	t.Setenv("FALLEN_API_URL", "")
	t.Setenv("FALLEN_TIMEOUT_MS", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FallenAPIKey != "" {
		t.Errorf("FallenAPIKey = %q, want empty (desligada)", cfg.FallenAPIKey)
	}
	if cfg.FallenAPIURL != "https://api.onegrab.fun" {
		t.Errorf("FallenAPIURL = %q, want default", cfg.FallenAPIURL)
	}
	if cfg.FallenTimeoutMs != 30_000 {
		t.Errorf("FallenTimeoutMs = %d, want 30000", cfg.FallenTimeoutMs)
	}

	t.Setenv("FALLEN_API_KEY", "abc")
	t.Setenv("FALLEN_API_URL", "https://fallen.example.com/")
	t.Setenv("FALLEN_TIMEOUT_MS", "15000")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FallenAPIKey != "abc" || cfg.FallenAPIURL != "https://fallen.example.com" || cfg.FallenTimeoutMs != 15_000 {
		t.Errorf("fallen cfg = %q %q %d", cfg.FallenAPIKey, cfg.FallenAPIURL, cfg.FallenTimeoutMs)
	}

	t.Setenv("FALLEN_API_URL", "não-é-url")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid FALLEN_API_URL")
	}
	t.Setenv("FALLEN_API_URL", "https://api.onegrab.fun")
	t.Setenv("FALLEN_TIMEOUT_MS", "0")
	if _, err := Load(); err == nil {
		t.Error("expected error for non-positive FALLEN_TIMEOUT_MS")
	}
}

func TestGenerateWebhookSecret(t *testing.T) {
	a, err := GenerateWebhookSecret()
	if err != nil {
		t.Fatal(err)
	}
	b, err := GenerateWebhookSecret()
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 64 || len(b) != 64 {
		t.Errorf("secret lengths = %d/%d, want 64 hex chars", len(a), len(b))
	}
	if a == b {
		t.Error("two generated secrets must differ")
	}
	for _, r := range a {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			t.Errorf("secret contains non-hex char %q", r)
			break
		}
	}
}

func TestFirstExecutable(t *testing.T) {
	dir := t.TempDir()
	nonexec := filepath.Join(dir, "tool-noexec")
	if err := os.WriteFile(nonexec, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := filepath.Join(dir, "ffmpeg")
	if err := os.WriteFile(exec, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := firstExecutable(nonexec); got != "" {
		t.Errorf("firstExecutable(non-exec) = %q, want empty", got)
	}
	if got := firstExecutable(nonexec, exec); got != exec {
		t.Errorf("firstExecutable = %q, want %q", got, exec)
	}
	if got := firstExecutable(filepath.Join(dir, "missing"), exec); got != exec {
		t.Errorf("firstExecutable with missing first = %q, want %q", got, exec)
	}
}

func TestLoadVoiceEngine(t *testing.T) {
	t.Setenv("ASSISTANT_MODE", "gotd")
	t.Setenv("VOICE_ENGINE", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VoiceEngine != "gotd" {
		t.Errorf("VoiceEngine = %q, want gotd default", cfg.VoiceEngine)
	}

	t.Setenv("VOICE_ENGINE", "NTgCalls")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VoiceEngine != "ntgcalls" {
		t.Errorf("VoiceEngine = %q, want ntgcalls", cfg.VoiceEngine)
	}

	t.Setenv("VOICE_ENGINE", "bogus")
	if _, err := Load(); err == nil {
		t.Error("bogus VOICE_ENGINE must error")
	}

	t.Setenv("VOICE_ENGINE", "ntgcalls")
	t.Setenv("ASSISTANT_MODE", "dryrun")
	if _, err := Load(); err == nil {
		t.Error("ntgcalls + dryrun must error")
	}
	t.Setenv("ASSISTANT_MODE", "rtmp")
	if _, err := Load(); err == nil {
		t.Error("removed rtmp assistant mode must error")
	}
}

func TestLoadCacheMaxMB(t *testing.T) {
	t.Setenv("CACHE_MAX_MB", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheMaxMB != 500 {
		t.Errorf("CacheMaxMB = %d, want 500 default", cfg.CacheMaxMB)
	}
	t.Setenv("CACHE_MAX_MB", "2048")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheMaxMB != 2048 {
		t.Errorf("CacheMaxMB = %d, want 2048 override", cfg.CacheMaxMB)
	}
	t.Setenv("CACHE_MAX_MB", "-1")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheMaxMB != 0 {
		t.Errorf("CacheMaxMB = %d, want 0 (limpeza desligada)", cfg.CacheMaxMB)
	}
	t.Setenv("CACHE_MAX_MB", "bogus")
	if _, err := Load(); err == nil {
		t.Error("bogus CACHE_MAX_MB must error")
	}
}

func TestLoadOwnerID(t *testing.T) {
	t.Setenv("OWNER_ID", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OwnerID != 0 {
		t.Errorf("OwnerID = %d, want 0 unset", cfg.OwnerID)
	}
	t.Setenv("OWNER_ID", "7595607953")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OwnerID != 7595607953 {
		t.Errorf("OwnerID = %d", cfg.OwnerID)
	}
	t.Setenv("OWNER_ID", "bogus")
	if _, err := Load(); err == nil {
		t.Error("bogus OWNER_ID must error")
	}
}

func TestLoadAccountsDirAndPollingAppURL(t *testing.T) {
	t.Setenv("MODE", "polling")
	t.Setenv("APP_MODE", "")
	t.Setenv("APP_URL", "https://bot.example.com")
	t.Setenv("WEBHOOK_URL", "")
	t.Setenv("ACCOUNTS_DIR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountsDir != "data/accounts" {
		t.Errorf("AccountsDir = %q, want data/accounts", cfg.AccountsDir)
	}
	t.Setenv("ACCOUNTS_DIR", "/srv/contas")
	cfg, err = Load()
	if err != nil || cfg.AccountsDir != "/srv/contas" {
		t.Errorf("AccountsDir override = %q, err=%v", cfg.AccountsDir, err)
	}
	// APP_URL serves the admin miniapp even in polling: non-HTTPS is
	// rejected there too (Telegram refuses it for Mini Apps).
	t.Setenv("APP_URL", "http://bot.example.com")
	if _, err := Load(); err == nil {
		t.Error("expected error for non-HTTPS APP_URL in polling mode")
	}
}

func TestLoadIdleLeaveSeconds(t *testing.T) {
	t.Setenv("IDLE_LEAVE_SECONDS", "")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdleLeaveSeconds != 60 {
		t.Errorf("IdleLeaveSeconds = %d, want default 60", cfg.IdleLeaveSeconds)
	}
	t.Setenv("IDLE_LEAVE_SECONDS", "0")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdleLeaveSeconds != 0 {
		t.Errorf("IdleLeaveSeconds = %d, want 0 (sair na hora)", cfg.IdleLeaveSeconds)
	}
	t.Setenv("IDLE_LEAVE_SECONDS", "-5")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdleLeaveSeconds != 60 {
		t.Errorf("IdleLeaveSeconds = %d, want 60 (negativo volta ao padrão)", cfg.IdleLeaveSeconds)
	}
	t.Setenv("IDLE_LEAVE_SECONDS", "abc")
	if _, err := Load(); err == nil {
		t.Error("expected error for invalid IDLE_LEAVE_SECONDS")
	}
}
