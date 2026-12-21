// Package accounts is the assistant-account pool: several Telegram
// user accounts, each with its own MTProto session and voice backend,
// handed out one per chat so several voice chats can play at the same
// time (player.VoicePool). Accounts are added/removed/logged-in from
// the admin panel (see login.go); the pre-pool single account from
// .env is migrated in as the "legacy" account without moving its
// session file.
//
// On disk (Config.Dir, default data/accounts, mode 0700):
//
//	accounts.json   metadata only (0600) — never a full phone number,
//	                code or password; phone is stored masked
//	<id>.session    gotd MTProto session per pool account (0600)
//
// The legacy account keeps using Config.LegacySessionFile in place.
// Removing an account deletes its metadata and its session file —
// including the legacy file when the legacy account is removed
// explicitly (a tombstone in accounts.json stops it from being
// re-migrated on the next start while the .env values remain).
package accounts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"musicbot/internal/assistant"
	"musicbot/internal/player"
)

// State is an account's pool state, as exposed in AccountView.
type State string

const (
	StateFree       State = "free"        // connected, available for a call
	StateBusy       State = "busy"        // reserved by a chat (see ChatID)
	StateConnecting State = "connecting"  // session starting / reconnecting
	StateNeedsLogin State = "needs_login" // no valid session; login via panel
	StateRevoked    State = "revoked"     // Telegram revoked the session
	StateError      State = "error"       // other failure; see Error
)

// ErrNoAccount is returned by Acquire when no account can take a call.
var ErrNoAccount = errors.New("nenhuma conta assistente livre: todas estão ocupadas/desconectadas ou nenhuma foi cadastrada — veja o painel de contas")

// Config configures the pool. Dir/AppID/AppHash/Mode/VoiceEngine and
// the legacy fields mirror the bot config (.env).
type Config struct {
	// Dir holds accounts.json and the per-account session files.
	// Default "data/accounts". Created/chmod'ed 0700.
	Dir     string
	AppID   int
	AppHash string
	// Mode is assistant.ModeWebRTC (default) or assistant.ModeRTMP.
	Mode string
	// VoiceEngine is assistant.EngineGotd (default) or
	// assistant.EngineNTgCalls; each account gets its own backend
	// instance via assistant.NewVoiceSession.
	VoiceEngine string
	FFmpegPath  string
	FFprobePath string
	// LegacySessionFile/LegacyPhone are the pre-pool single account
	// from .env (ASSISTANT_SESSION_FILE / TELEGRAM_ASSISTANT_PHONE).
	// The file is used in place, never moved.
	LegacySessionFile string
	LegacyPhone       string
	Logger            *slog.Logger
	// LoginTimeout bounds a panel login attempt (code + 2FA).
	// Default 10 minutes.
	LoginTimeout time.Duration
}

// AccountView is the JSON-safe view of one account for the admin
// panel. It never carries a session path or a full phone number.
type AccountView struct {
	ID          string    `json:"id"`
	Name        string    `json:"name,omitempty"`
	Username    string    `json:"username,omitempty"`
	PhoneMasked string    `json:"phoneMasked,omitempty"`
	State       State     `json:"state"`
	ChatID      int64     `json:"chatId,omitempty"`
	Legacy      bool      `json:"legacy,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	Error       string    `json:"error,omitempty"`
}

// accountMeta is the persisted metadata (accounts.json). SessionFile
// is internal: a basename inside Dir for pool accounts, the configured
// path for the legacy account. Never expose it in a view.
type accountMeta struct {
	ID          string    `json:"id"`
	Name        string    `json:"name,omitempty"`
	Username    string    `json:"username,omitempty"`
	PhoneMasked string    `json:"phoneMasked,omitempty"`
	Legacy      bool      `json:"legacy,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	SessionFile string    `json:"sessionFile"`
}

type storeFile struct {
	Accounts []accountMeta `json:"accounts"`
	// LegacyDismissed stops the .env account from being re-migrated
	// after an explicit removal/replacement.
	LegacyDismissed bool `json:"legacyDismissed,omitempty"`
}

// sessionHandle is one account's MTProto session + voice backend.
// The real implementation wraps assistant.GotdSession; tests fake it.
type sessionHandle interface {
	Run(ctx context.Context) error
	Ready() bool
	Self() *tg.User
	RunError() error
	Done() <-chan struct{}
	Voice() player.VoiceSession
	DownloadMessageMedia(ctx context.Context, link, destPath string) error
}

type sessionFactory func(cfg assistant.GotdConfig) (sessionHandle, error)

type realSession struct {
	gotd  *assistant.GotdSession
	voice player.VoiceSession
}

func (s *realSession) Run(ctx context.Context) error { return s.gotd.Run(ctx) }
func (s *realSession) Ready() bool                   { return s.gotd.Ready() }
func (s *realSession) Self() *tg.User                { return s.gotd.Self() }
func (s *realSession) RunError() error               { return s.gotd.RunError() }
func (s *realSession) Done() <-chan struct{}         { return s.gotd.Done() }
func (s *realSession) Voice() player.VoiceSession    { return s.voice }
func (s *realSession) DownloadMessageMedia(ctx context.Context, link, dest string) error {
	return s.gotd.DownloadMessageMedia(ctx, link, dest)
}

// account is the runtime state of one pooled account.
type account struct {
	meta    accountMeta
	session sessionHandle
	cancel  context.CancelFunc
	done    chan struct{} // closed when the Run goroutine returns

	// Guarded by Pool.mu.
	state   State // non-busy state; busy overlays it in views
	busy    bool
	chatID  int64
	errMsg  string
	removed bool
}

func (a *account) viewLocked() AccountView {
	st := a.state
	chatID := int64(0)
	if a.busy {
		st = StateBusy
		chatID = a.chatID
	}
	return AccountView{
		ID:          a.meta.ID,
		Name:        a.meta.Name,
		Username:    a.meta.Username,
		PhoneMasked: a.meta.PhoneMasked,
		State:       st,
		ChatID:      chatID,
		Legacy:      a.meta.Legacy,
		CreatedAt:   a.meta.CreatedAt,
		Error:       a.errMsg,
	}
}

// Pool is the assistant-account pool. It implements player.VoicePool
// and the music TelegramMediaDownloader seam.
type Pool struct {
	cfg          Config
	dir          string
	logger       *slog.Logger
	factory      sessionFactory
	loginTimeout time.Duration
	pollInterval time.Duration
	now          func() time.Time

	ctx    context.Context
	cancel context.CancelFunc

	mu              sync.Mutex
	accounts        map[string]*account
	order           []string
	legacyDismissed bool
	logins          map[string]*loginAttempt
	closed          bool
}

var _ player.VoicePool = (*Pool)(nil)

// NewPool loads (or creates) the pool store, migrates the legacy .env
// account if present, and starts every account's session in the
// background. Accounts that fail to connect stay listed with their
// state/error instead of failing the whole pool. Call Shutdown to
// stop all sessions.
func NewPool(cfg Config) (*Pool, error) {
	p, err := createPool(cfg, nil)
	if err != nil {
		return nil, err
	}
	p.start()
	return p, nil
}

// createPool loads the store/migration but does not start sessions
// yet (tests tweak pollInterval before start).
func createPool(cfg Config, factory sessionFactory) (*Pool, error) {
	if cfg.Dir == "" {
		cfg.Dir = "data/accounts"
	}
	if cfg.Mode == "" {
		cfg.Mode = assistant.ModeWebRTC
	}
	if cfg.Mode != assistant.ModeWebRTC && cfg.Mode != assistant.ModeRTMP {
		return nil, fmt.Errorf("modo de reprodução inválido %q (use %q ou %q)", cfg.Mode, assistant.ModeWebRTC, assistant.ModeRTMP)
	}
	if cfg.VoiceEngine == "" {
		cfg.VoiceEngine = assistant.EngineGotd
	}
	if cfg.VoiceEngine != assistant.EngineGotd && cfg.VoiceEngine != assistant.EngineNTgCalls {
		return nil, fmt.Errorf("VOICE_ENGINE desconhecido %q (use \"gotd\" ou \"ntgcalls\")", cfg.VoiceEngine)
	}
	if cfg.AppID == 0 || cfg.AppHash == "" {
		return nil, fmt.Errorf("TELEGRAM_APP_ID/TELEGRAM_APP_HASH obrigatórios para o pool de contas")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	loginTimeout := cfg.LoginTimeout
	if loginTimeout <= 0 {
		loginTimeout = 10 * time.Minute
	}
	if factory == nil {
		factory = func(gcfg assistant.GotdConfig) (sessionHandle, error) {
			gotd, err := assistant.NewGotd(gcfg, logger)
			if err != nil {
				return nil, err
			}
			if gcfg.LoginIO != nil {
				// Throwaway login session: never joins a call, so
				// do not spin up a voice engine (NTgCalls native
				// instance) for it.
				return &realSession{gotd: gotd, voice: gotd}, nil
			}
			voice, err := assistant.NewVoiceSession(gotd, cfg.VoiceEngine, logger)
			if err != nil {
				return nil, err
			}
			return &realSession{gotd: gotd, voice: voice}, nil
		}
	}

	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("criar diretório de contas: %w", err)
	}
	// MkdirAll does not chmod an existing dir; the store holds
	// session credentials, so tighten it either way.
	_ = os.Chmod(cfg.Dir, 0o700)

	ctx, cancel := context.WithCancel(context.Background())
	p := &Pool{
		cfg:          cfg,
		dir:          cfg.Dir,
		logger:       logger,
		factory:      factory,
		loginTimeout: loginTimeout,
		pollInterval: 200 * time.Millisecond,
		now:          time.Now,
		ctx:          ctx,
		cancel:       cancel,
		accounts:     make(map[string]*account),
		logins:       make(map[string]*loginAttempt),
	}
	if err := p.load(); err != nil {
		cancel()
		return nil, err
	}
	return p, nil
}

// start launches every loaded account's session.
func (p *Pool) start() {
	p.mu.Lock()
	for _, id := range p.order {
		p.startAccountLocked(p.accounts[id])
	}
	p.mu.Unlock()
}

// load reads accounts.json and applies the legacy migration. Called
// once from newPool, before any goroutine starts (mu not needed yet,
// but saveLocked documents the locking; load holds it for uniformity
// via the caller-free path below).
func (p *Pool) load() error {
	path := filepath.Join(p.dir, "accounts.json")
	var store storeFile
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		_ = os.Chmod(path, 0o600)
		if err := json.Unmarshal(data, &store); err != nil {
			// Never overwrite a corrupt store: it may hold the only
			// copy of the account metadata.
			return fmt.Errorf("ler %s: %w", path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		// Fresh pool; migration below may create the store.
	default:
		return fmt.Errorf("ler %s: %w", path, err)
	}
	p.legacyDismissed = store.LegacyDismissed

	seen := make(map[string]bool)
	hasLegacy := false
	for _, meta := range store.Accounts {
		if meta.ID == "" || seen[meta.ID] {
			continue
		}
		seen[meta.ID] = true
		if meta.Legacy {
			hasLegacy = true
		}
		p.accounts[meta.ID] = &account{meta: meta, state: StateConnecting}
		p.order = append(p.order, meta.ID)
	}

	changed := false
	if !hasLegacy && !p.legacyDismissed && p.cfg.LegacySessionFile != "" {
		_, statErr := os.Stat(p.cfg.LegacySessionFile)
		fileExists := statErr == nil
		// Migrate when the legacy session exists. On a fresh pool
		// (no accounts yet) also surface the .env account from its
		// phone alone, as needs_login, so the first login happens
		// in the panel instead of a terminal prompt. Once other
		// accounts exist, a missing legacy file means it was
		// already migrated/removed — do not resurrect it.
		if fileExists || (len(p.order) == 0 && assistant.NormalizePhone(p.cfg.LegacyPhone) != "") {
			created := p.now()
			if st, err := os.Stat(p.cfg.LegacySessionFile); err == nil {
				created = st.ModTime()
			}
			meta := accountMeta{
				ID:          "legacy",
				PhoneMasked: assistant.MaskPhone(assistant.NormalizePhone(p.cfg.LegacyPhone)),
				Legacy:      true,
				CreatedAt:   created,
				SessionFile: p.cfg.LegacySessionFile,
			}
			p.accounts[meta.ID] = &account{meta: meta, state: StateConnecting}
			p.order = append(p.order, meta.ID)
			changed = true
			p.logger.Info("conta legada do .env migrada para o pool (arquivo de sessão mantido no lugar)",
				"account_id", meta.ID, "phone", meta.PhoneMasked)
		}
	}
	if changed {
		p.mu.Lock()
		err := p.saveLocked()
		p.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// saveLocked persists metadata atomically (tmp + rename, 0600).
// Caller holds p.mu.
func (p *Pool) saveLocked() error {
	store := storeFile{LegacyDismissed: p.legacyDismissed}
	for _, id := range p.order {
		if a, ok := p.accounts[id]; ok {
			store.Accounts = append(store.Accounts, a.meta)
		}
	}
	data, err := json.MarshalIndent(store, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(p.dir, "accounts.json.tmp")
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("gravar contas: %w", err)
	}
	_ = os.Chmod(tmp, 0o600) // WriteFile keeps old perms on existing tmp
	if err := os.Rename(tmp, filepath.Join(p.dir, "accounts.json")); err != nil {
		return fmt.Errorf("gravar contas: %w", err)
	}
	_ = os.Chmod(filepath.Join(p.dir, "accounts.json"), 0o600)
	return nil
}

// sessionPath resolves an account's session file. Pool accounts store
// only a basename; the legacy account stores its configured path.
func (p *Pool) sessionPath(meta accountMeta) string {
	if meta.Legacy {
		return meta.SessionFile
	}
	return filepath.Join(p.dir, filepath.Base(meta.SessionFile))
}

// gotdConfig builds the assistant config for one account session.
// Pool accounts never prompt on the terminal: an unauthorized session
// fails with assistant.ErrNeedsLogin and surfaces as needs_login.
func (p *Pool) gotdConfig(meta accountMeta) assistant.GotdConfig {
	phone := ""
	if meta.Legacy {
		phone = p.cfg.LegacyPhone
	}
	return assistant.GotdConfig{
		AppID:                p.cfg.AppID,
		AppHash:              p.cfg.AppHash,
		SessionFile:          p.sessionPath(meta),
		Phone:                phone,
		Mode:                 p.cfg.Mode,
		FFmpegPath:           p.cfg.FFmpegPath,
		FFprobePath:          p.cfg.FFprobePath,
		DisableTerminalLogin: true,
	}
}

// startAccountLocked creates the session and launches Run + watcher.
// Caller holds p.mu; factory must be quick (client construction only).
func (p *Pool) startAccountLocked(a *account) {
	if a.session != nil {
		return
	}
	// Tighten an existing session file before gotd touches it
	// (FileStorage writes 0600 but never chmods an existing file).
	if path := p.sessionPath(a.meta); path != "" {
		if _, err := os.Stat(path); err == nil {
			_ = os.Chmod(path, 0o600)
		}
	}
	sess, err := p.factory(p.gotdConfig(a.meta))
	if err != nil {
		a.state = StateError
		a.errMsg = err.Error()
		p.logger.Warn("criar sessão da conta assistente falhou", "account_id", a.meta.ID, "error", err)
		return
	}
	a.session = sess
	a.state = StateConnecting
	a.errMsg = ""
	ctx, cancel := context.WithCancel(p.ctx)
	a.cancel = cancel
	a.done = make(chan struct{})
	go func() {
		_ = sess.Run(ctx)
		close(a.done)
	}()
	go p.watchAccount(a)
}

// watchAccount tracks readiness (connecting -> free, metadata from
// Self) and classifies the Run exit (needs_login/revoked/error).
func (p *Pool) watchAccount(a *account) {
	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()
	announced := false
	for {
		select {
		case <-a.done:
			p.mu.Lock()
			if !a.removed && p.ctx.Err() == nil {
				state, msg := classifyRunError(a.session.RunError())
				a.state = state
				a.errMsg = msg
				p.logger.Warn("conta assistente desconectou", "account_id", a.meta.ID, "state", string(state), "error", msg)
			}
			p.mu.Unlock()
			return
		case <-ticker.C:
			if announced || !a.session.Ready() {
				continue
			}
			announced = true
			p.mu.Lock()
			if a.state == StateConnecting {
				a.state = StateFree
				a.errMsg = ""
			}
			if self := a.session.Self(); self != nil {
				name := strings.TrimSpace(self.FirstName + " " + self.LastName)
				if name != a.meta.Name || self.Username != a.meta.Username {
					a.meta.Name = name
					a.meta.Username = self.Username
					if err := p.saveLocked(); err != nil {
						p.logger.Warn("salvar metadados da conta falhou", "account_id", a.meta.ID, "error", err)
					}
				}
			}
			p.logger.Info("conta assistente conectada", "account_id", a.meta.ID, "username", a.meta.Username)
			p.mu.Unlock()
		}
	}
}

// List returns every account view, in pool order (acquisition order).
func (p *Pool) List() []AccountView {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]AccountView, 0, len(p.order))
	for _, id := range p.order {
		if a, ok := p.accounts[id]; ok {
			out = append(out, a.viewLocked())
		}
	}
	return out
}

// Accounts is an alias for List.
func (p *Pool) Accounts() []AccountView { return p.List() }

// Account returns one account view by id.
func (p *Pool) Account(id string) (AccountView, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.accounts[id]
	if !ok {
		return AccountView{}, false
	}
	return a.viewLocked(), true
}

// Acquire reserves a free, connected account for ref (player.VoicePool).
// It never blocks waiting for an account: with none free it returns
// ErrNoAccount immediately. The release func is idempotent.
func (p *Pool) Acquire(ctx context.Context, ref player.ChatRef) (player.VoiceSession, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, nil, ErrNoAccount
	}
	for _, id := range p.order {
		a := p.accounts[id]
		if a == nil || a.busy || a.state != StateFree || a.session == nil || !a.session.Ready() {
			continue
		}
		a.busy = true
		a.chatID = ref.ID
		voice := a.session.Voice()
		p.logger.Info("conta assistente reservada para call", "account_id", a.meta.ID, "chat_id", ref.ID)
		var once sync.Once
		release := func() {
			once.Do(func() {
				p.mu.Lock()
				a.busy = false
				a.chatID = 0
				if a.state == StateFree && (a.session == nil || !a.session.Ready()) {
					// Died mid-call; watcher refines the state.
					a.state = StateConnecting
				}
				p.mu.Unlock()
				p.logger.Info("conta assistente liberada", "account_id", a.meta.ID, "chat_id", ref.ID)
			})
		}
		return voice, release, nil
	}
	return nil, nil, ErrNoAccount
}

// DownloadMessageMedia downloads a Telegram message media file through
// a connected account (preferring a free one, then any ready one —
// downloading while the account plays is fine). It tries each ready
// account in turn: channel access differs per account. Implements the
// music.TelegramMediaDownloader seam.
func (p *Pool) DownloadMessageMedia(ctx context.Context, link, destPath string) error {
	p.mu.Lock()
	var free, busy []*account
	for _, id := range p.order {
		a := p.accounts[id]
		if a == nil || a.session == nil || !a.session.Ready() {
			continue
		}
		if a.busy {
			busy = append(busy, a)
		} else {
			free = append(free, a)
		}
	}
	p.mu.Unlock()

	candidates := append(free, busy...)
	if len(candidates) == 0 {
		return errors.New("nenhuma conta assistente conectada para baixar a mídia do Telegram")
	}
	var lastErr error
	for _, a := range candidates {
		if err := a.session.DownloadMessageMedia(ctx, link, destPath); err != nil {
			lastErr = err
			p.logger.Warn("download de mídia pela conta falhou; tentando outra se houver",
				"account_id", a.meta.ID, "error", err)
			continue
		}
		return nil
	}
	return lastErr
}

// Remove deletes an account: session stopped, metadata and session
// file removed (the legacy file too, when removing the legacy account
// explicitly). A busy account needs force=true, which ends its call
// session immediately.
func (p *Pool) Remove(id string, force bool) error {
	p.mu.Lock()
	a, ok := p.accounts[id]
	if !ok {
		p.mu.Unlock()
		return fmt.Errorf("conta %q não encontrada", id)
	}
	if a.busy && !force {
		chatID := a.chatID
		p.mu.Unlock()
		return fmt.Errorf("conta em uso na call do chat %d; encerre a call ou force a remoção", chatID)
	}
	// Cancel a pending login that was going to replace this account.
	for _, att := range p.logins {
		if att.replaceID == id && !att.isFinished() {
			att.cancelWith("Login cancelado: a conta a substituir foi removida.")
		}
	}
	err := p.removeLocked(a)
	p.mu.Unlock()
	if err != nil {
		return err
	}
	p.stopAndDelete(a)
	p.logger.Info("conta assistente removida", "account_id", id, "legacy", a.meta.Legacy)
	return nil
}

// removeLocked detaches the account from the pool and persists.
// Caller holds p.mu and afterwards calls stopAndDelete.
func (p *Pool) removeLocked(a *account) error {
	a.removed = true
	delete(p.accounts, a.meta.ID)
	for i, oid := range p.order {
		if oid == a.meta.ID {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	if a.meta.Legacy {
		p.legacyDismissed = true
	}
	return p.saveLocked()
}

// stopAndDelete cancels the session, waits briefly for it to exit,
// then deletes the session file. Runs without p.mu.
func (p *Pool) stopAndDelete(a *account) {
	if a.cancel != nil {
		a.cancel()
	}
	if a.done != nil {
		select {
		case <-a.done:
		case <-time.After(10 * time.Second):
			p.logger.Warn("sessão da conta não encerrou a tempo; removendo arquivo mesmo assim", "account_id", a.meta.ID)
		}
	}
	if a.session != nil {
		if closer, ok := a.session.Voice().(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}
	if path := p.sessionPath(a.meta); path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			p.logger.Warn("apagar arquivo de sessão da conta falhou", "account_id", a.meta.ID, "error", err)
		}
	}
}

// Shutdown stops every account session and pending login. Idempotent.
func (p *Pool) Shutdown() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	var dones []chan struct{}
	var voices []player.VoiceSession
	for _, a := range p.accounts {
		if a.done != nil {
			dones = append(dones, a.done)
		}
		if a.session != nil {
			voices = append(voices, a.session.Voice())
		}
	}
	p.mu.Unlock()

	p.cancel() // account contexts and login attempts derive from it
	deadline := time.After(10 * time.Second)
	for _, done := range dones {
		select {
		case <-done:
		case <-deadline:
			p.logger.Warn("pool de contas: sessões não encerraram a tempo no shutdown")
			return
		}
	}
	for _, voice := range voices {
		if closer, ok := voice.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	}
}

func newAccountID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "acc_" + hex.EncodeToString(b[:])
}

// classifyRunError maps a session Run failure to a pool state and a
// PT message safe for the panel/log (no phone/code/password).
func classifyRunError(err error) (State, string) {
	if err == nil {
		return StateError, "Sessão encerrada."
	}
	if errors.Is(err, assistant.ErrNeedsLogin) {
		return StateNeedsLogin, "Conta precisa de login pelo painel."
	}
	if wait, ok := tgerr.AsFloodWait(err); ok {
		return StateError, fmt.Sprintf("Telegram pediu para aguardar %s (FLOOD_WAIT); tente de novo depois.", wait.Round(time.Second))
	}
	msg := err.Error()
	upper := strings.ToUpper(msg)
	switch {
	case tgerr.Is(err, "AUTH_KEY_UNREGISTERED", "SESSION_REVOKED", "AUTH_KEY_INVALID", "USER_DEACTIVATED", "USER_DEACTIVATED_BAN") ||
		strings.Contains(upper, "AUTH_KEY_UNREGISTERED") || strings.Contains(upper, "SESSION_REVOKED"):
		return StateRevoked, "Sessão revogada pelo Telegram: faça login novamente (trocar conta)."
	case strings.Contains(upper, "PHONE_NUMBER_BANNED"):
		return StateRevoked, "Número banido pelo Telegram."
	case strings.Contains(upper, "PHONE_NUMBER_INVALID"):
		return StateError, "Número de telefone inválido."
	case strings.Contains(upper, "PHONE_CODE_EXPIRED"):
		return StateError, "Código de login expirado; peça um novo."
	case strings.Contains(upper, "PHONE_CODE_INVALID"):
		return StateError, "Código de login inválido."
	case strings.Contains(upper, "FLOOD"):
		return StateError, "Telegram limitou as tentativas (flood); aguarde e tente de novo."
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return StateError, "Erro na sessão da conta: " + msg
}
