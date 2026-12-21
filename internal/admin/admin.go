// Package admin serve o painel administrativo do MusicBOT como
// Telegram Mini App: a página em GET /admin e a API JSON em
// /api/admin/*. O acesso é só do dono: toda chamada à API precisa do
// initData assinado pelo Telegram no header X-Telegram-Init-Data,
// validado contra o token do bot e o OWNER_ID (ver ValidateInitData).
//
// O pacote não conhece o pool de contas, o cache nem o player: quem
// liga tudo no main implementa as interfaces Accounts, Cache e Calls
// com adaptadores finos. Montagem (sem StripPrefix, o handler conhece
// os caminhos completos):
//
//	adminHandler := admin.New(admin.Config{
//		BotToken: cfg.BotToken,
//		OwnerID:  cfg.OwnerID,
//		Accounts: poolAdapter,
//		Cache:    cacheAdapter,
//		Calls:    callsAdapter,
//		Logger:   logger,
//	})
//	mux.Handle("/admin", adminHandler)
//	mux.Handle("/admin/", adminHandler)
//	mux.Handle("/api/admin/", adminHandler)
package admin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// AccountView é uma conta assistente como o painel enxerga. State
// esperado: "free", "in_use", "revoked" ou "connecting" (o painel
// traduz e mostra qualquer outro valor como veio). PhoneMasked e
// Error devem vir mascarados do adaptador: nunca telefone completo,
// código ou senha.
type AccountView struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Username    string     `json:"username,omitempty"`
	PhoneMasked string     `json:"phone_masked,omitempty"`
	State       string     `json:"state"`
	ChatID      int64      `json:"chat_id,omitempty"`
	Legacy      bool       `json:"legacy,omitempty"`
	CreatedAt   *time.Time `json:"created_at,omitempty"`
	Error       string     `json:"error,omitempty"`
}

// LoginView é o estado de um login em andamento. Step esperado:
// "code" (aguardando o código), "password" (aguardando a senha 2FA,
// com Hint opcional) ou "done" (concluído, com Account preenchida).
// Error, quando presente, é mostrado no painel sem sair do passo —
// ex.: código errado. Deve vir em PT e sem segredo.
type LoginView struct {
	ID          string       `json:"id"`
	Step        string       `json:"step"`
	PhoneMasked string       `json:"phone_masked,omitempty"`
	Hint        string       `json:"hint,omitempty"`
	Error       string       `json:"error,omitempty"`
	Account     *AccountView `json:"account,omitempty"`
}

// CallView é uma call ativa. PositionSec/DurationSec em segundos
// (DurationSec 0 = desconhecida, painel esconde a barra).
type CallView struct {
	ChatID      int64  `json:"chat_id"`
	Title       string `json:"title,omitempty"`
	Artist      string `json:"artist,omitempty"`
	State       string `json:"state,omitempty"`
	PositionSec int64  `json:"position_sec"`
	DurationSec int64  `json:"duration_sec"`
	QueueLen    int    `json:"queue_len"`
}

// CacheView é o uso do cache de faixas contra o teto configurado.
type CacheView struct {
	UsedBytes int64 `json:"used_bytes"`
	CapBytes  int64 `json:"cap_bytes"`
	Files     int   `json:"files"`
}

// StatusView é a resposta de GET /api/admin/status.
type StatusView struct {
	Accounts []AccountView `json:"accounts"`
	Calls    []CallView    `json:"calls"`
	Cache    CacheView     `json:"cache"`
}

// CacheCleanView é a resposta de POST /api/admin/cache/clean.
type CacheCleanView struct {
	OK         bool  `json:"ok"`
	Deleted    int   `json:"deleted"`
	FreedBytes int64 `json:"freed_bytes"`
	Preserved  int   `json:"preserved"`
}

// Accounts é o pool de contas assistentes visto pelo painel. Os
// métodos de login recebem os dados já validados pelo handler
// (telefone normalizado para "+<dígitos>", código só com dígitos).
// Erros retornados viram resposta genérica, a menos que sejam
// *UserError — aí a mensagem (PT, sem segredo) vai para o painel.
type Accounts interface {
	List() []AccountView
	StartLogin(phone, replaceID string) (LoginView, error)
	SubmitCode(id, code string) (LoginView, error)
	SubmitPassword(id, pwd string) (LoginView, error)
	CancelLogin(id string) error
	Remove(id string, force bool) error
}

// Cache é o cache de faixas em disco.
type Cache interface {
	Status() (usedBytes, capBytes int64, files int)
	Clean() (deleted int, freedBytes int64, preserved int)
}

// Calls lista as calls ativas agora.
type Calls interface {
	ActiveCalls() []CallView
}

// Config liga o painel ao resto do bot. Accounts, Cache e Calls podem
// ser nil (o painel mostra vazio / serviço indisponível), mas sem
// BotToken ou OwnerID a API nega tudo com 403.
type Config struct {
	BotToken string
	OwnerID  int64
	Accounts Accounts
	Cache    Cache
	Calls    Calls
	Logger   *slog.Logger
}

// UserError marca um erro cuja mensagem pode ser mostrada no painel
// (em PT, sem telefone completo, código ou senha). Status HTTP
// opcional; 0 vira 400. Qualquer outro erro vira 500 genérico e só
// aparece no log do servidor.
type UserError struct {
	Msg    string
	Status int
}

func (e *UserError) Error() string { return e.Msg }

// NewUserError cria um *UserError com status 400.
func NewUserError(msg string) *UserError { return &UserError{Msg: msg} }

//go:embed panel.html
var panelHTML []byte

const (
	maxBodyBytes    = 16 << 10
	loginRateLimit  = 10
	loginRateWindow = time.Minute
)

type handler struct {
	cfg     Config
	log     *slog.Logger
	mux     *http.ServeMux
	limiter *rateLimiter
	now     func() time.Time
}

// New cria o handler do painel (página + API), pronto para montar em
// /admin, /admin/ e /api/admin/ no mux principal, sem StripPrefix.
func New(cfg Config) http.Handler {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	h := &handler{
		cfg:     cfg,
		log:     logger,
		limiter: newRateLimiter(loginRateLimit, loginRateWindow),
		now:     time.Now,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /admin", h.page)
	mux.HandleFunc("GET /admin/", h.page)
	mux.HandleFunc("GET /api/admin/status", h.api(h.status))
	mux.HandleFunc("POST /api/admin/accounts/login/start", h.api(h.rateLimited(h.loginStart)))
	mux.HandleFunc("POST /api/admin/accounts/login/code", h.api(h.rateLimited(h.loginCode)))
	mux.HandleFunc("POST /api/admin/accounts/login/password", h.api(h.rateLimited(h.loginPassword)))
	mux.HandleFunc("POST /api/admin/accounts/login/cancel", h.api(h.loginCancel))
	mux.HandleFunc("DELETE /api/admin/accounts/{id}", h.api(h.removeAccount))
	mux.HandleFunc("POST /api/admin/cache/clean", h.api(h.cacheClean))
	mux.HandleFunc("/", h.notFound)
	h.mux = mux
	return h
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "no-referrer")
	// O painel é uma página única com script/estilo inline e o SDK
	// oficial do Telegram; nada além disso pode carregar. O
	// frame-ancestors permite embutir no Telegram Web sem abrir para
	// qualquer site (nos apps, o Mini App abre em webview direto).
	header.Set("Content-Security-Policy",
		"default-src 'none'; "+
			"script-src 'self' https://telegram.org 'unsafe-inline'; "+
			"style-src 'unsafe-inline'; "+
			"img-src data:; "+
			"connect-src 'self'; "+
			"base-uri 'none'; "+
			"form-action 'none'; "+
			"frame-ancestors 'self' https://telegram.org https://web.telegram.org https://*.telegram.org")
	h.mux.ServeHTTP(w, r)
}

// api exige initData válido do dono em toda chamada. A falha é sempre
// o mesmo 403 genérico, sem dizer o motivo.
func (h *handler) api(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := ValidateInitData(r.Header.Get("X-Telegram-Init-Data"), h.cfg.BotToken, h.cfg.OwnerID, h.now()); err != nil {
			h.log.Debug("admin: acesso negado", "path", r.URL.Path, "ip", clientIP(r))
			writeError(w, http.StatusForbidden, "Acesso negado.")
			return
		}
		next(w, r)
	}
}

// rateLimited limita as tentativas de login (número/código/senha) a
// 10/min por IP+dono, para um toque repetido ou sessão vazada não
// virar flood de login no Telegram. Roda depois da autenticação.
func (h *handler) rateLimited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := clientIP(r) + "|" + strconv.FormatInt(h.cfg.OwnerID, 10)
		if ok, retryAfter := h.limiter.allow(key, h.now()); !ok {
			secs := int(retryAfter / time.Second)
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			writeError(w, http.StatusTooManyRequests, "Muitas tentativas de login. Aguarde um pouco e tente de novo.")
			return
		}
		next(w, r)
	}
}

func (h *handler) page(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		writeError(w, http.StatusNotFound, "Não encontrado.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(panelHTML)
}

func (h *handler) status(w http.ResponseWriter, r *http.Request) {
	view := StatusView{
		Accounts: []AccountView{},
		Calls:    []CallView{},
	}
	if h.cfg.Accounts != nil {
		if list := h.cfg.Accounts.List(); list != nil {
			view.Accounts = list
		}
	}
	if h.cfg.Calls != nil {
		if calls := h.cfg.Calls.ActiveCalls(); calls != nil {
			view.Calls = calls
		}
	}
	if h.cfg.Cache != nil {
		used, capBytes, files := h.cfg.Cache.Status()
		view.Cache = CacheView{
			UsedBytes: max(used, 0),
			CapBytes:  max(capBytes, 0),
			Files:     max(files, 0),
		}
	}
	writeJSON(w, http.StatusOK, view)
}

type loginStartRequest struct {
	Phone     string `json:"phone"`
	ReplaceID string `json:"replace_id"`
}

func (h *handler) loginStart(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Accounts == nil {
		writeError(w, http.StatusServiceUnavailable, "Serviço de contas indisponível no momento.")
		return
	}
	var req loginStartRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	phone, ok := normalizePhone(req.Phone)
	if !ok {
		writeError(w, http.StatusBadRequest, "Número inválido. Use o formato internacional, ex.: +55 11 90000-0000.")
		return
	}
	replaceID := strings.TrimSpace(req.ReplaceID)
	if replaceID != "" && !validID(replaceID) {
		writeError(w, http.StatusBadRequest, "Conta para substituir inválida.")
		return
	}
	view, err := h.cfg.Accounts.StartLogin(phone, replaceID)
	if err != nil {
		h.writeServiceError(w, err, "Não foi possível iniciar o login. Tente novamente.")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type loginCodeRequest struct {
	LoginID string `json:"login_id"`
	Code    string `json:"code"`
}

func (h *handler) loginCode(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Accounts == nil {
		writeError(w, http.StatusServiceUnavailable, "Serviço de contas indisponível no momento.")
		return
	}
	var req loginCodeRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validID(strings.TrimSpace(req.LoginID)) {
		writeError(w, http.StatusBadRequest, "Login inválido. Comece de novo.")
		return
	}
	code := strings.ReplaceAll(strings.TrimSpace(req.Code), " ", "")
	if len(code) < 3 || len(code) > 10 || !allDigits(code) {
		writeError(w, http.StatusBadRequest, "Código inválido: digite só os números recebidos.")
		return
	}
	view, err := h.cfg.Accounts.SubmitCode(strings.TrimSpace(req.LoginID), code)
	if err != nil {
		h.writeServiceError(w, err, "Não foi possível confirmar o código. Tente novamente.")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type loginPasswordRequest struct {
	LoginID  string `json:"login_id"`
	Password string `json:"password"`
}

func (h *handler) loginPassword(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Accounts == nil {
		writeError(w, http.StatusServiceUnavailable, "Serviço de contas indisponível no momento.")
		return
	}
	var req loginPasswordRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validID(strings.TrimSpace(req.LoginID)) {
		writeError(w, http.StatusBadRequest, "Login inválido. Comece de novo.")
		return
	}
	// Senha não se apara: espaço pode fazer parte dela.
	if req.Password == "" || utf8.RuneCountInString(req.Password) > 1024 {
		writeError(w, http.StatusBadRequest, "Digite a senha de verificação em duas etapas.")
		return
	}
	view, err := h.cfg.Accounts.SubmitPassword(strings.TrimSpace(req.LoginID), req.Password)
	if err != nil {
		h.writeServiceError(w, err, "Não foi possível confirmar a senha. Tente novamente.")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type loginCancelRequest struct {
	LoginID string `json:"login_id"`
}

func (h *handler) loginCancel(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Accounts == nil {
		writeError(w, http.StatusServiceUnavailable, "Serviço de contas indisponível no momento.")
		return
	}
	var req loginCancelRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if !validID(strings.TrimSpace(req.LoginID)) {
		writeError(w, http.StatusBadRequest, "Login inválido. Comece de novo.")
		return
	}
	if err := h.cfg.Accounts.CancelLogin(strings.TrimSpace(req.LoginID)); err != nil {
		h.writeServiceError(w, err, "Não foi possível cancelar o login.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *handler) removeAccount(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Accounts == nil {
		writeError(w, http.StatusServiceUnavailable, "Serviço de contas indisponível no momento.")
		return
	}
	id := r.PathValue("id")
	if !validID(id) {
		writeError(w, http.StatusBadRequest, "Conta inválida.")
		return
	}
	force := false
	switch r.URL.Query().Get("force") {
	case "", "0", "false":
	case "1", "true":
		force = true
	default:
		writeError(w, http.StatusBadRequest, "Parâmetro force inválido.")
		return
	}
	if err := h.cfg.Accounts.Remove(id, force); err != nil {
		h.writeServiceError(w, err, "Não foi possível remover a conta. Tente novamente.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *handler) cacheClean(w http.ResponseWriter, r *http.Request) {
	if h.cfg.Cache == nil {
		writeError(w, http.StatusServiceUnavailable, "Cache indisponível no momento.")
		return
	}
	// Corpo é opcional aqui; drena com limite para não travar a conexão.
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4096))
	}
	deleted, freed, preserved := h.cfg.Cache.Clean()
	writeJSON(w, http.StatusOK, CacheCleanView{
		OK:         true,
		Deleted:    max(deleted, 0),
		FreedBytes: max(freed, 0),
		Preserved:  max(preserved, 0),
	})
}

// notFound responde 404 JSON, ou 405 quando o caminho existe mas o
// método não (o catch-all "/" esconderia o 405 automático do mux).
func (h *handler) notFound(w http.ResponseWriter, r *http.Request) {
	if method, ok := allowedMethod(r.URL.Path); ok {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "Método não permitido.")
		return
	}
	writeError(w, http.StatusNotFound, "Não encontrado.")
}

func allowedMethod(path string) (string, bool) {
	switch path {
	case "/admin", "/admin/", "/api/admin/status":
		return http.MethodGet, true
	case "/api/admin/accounts/login/start",
		"/api/admin/accounts/login/code",
		"/api/admin/accounts/login/password",
		"/api/admin/accounts/login/cancel",
		"/api/admin/cache/clean":
		return http.MethodPost, true
	}
	if rest, ok := strings.CutPrefix(path, "/api/admin/accounts/"); ok &&
		rest != "" && !strings.Contains(rest, "/") {
		return http.MethodDelete, true
	}
	return "", false
}

// writeServiceError expõe só mensagens marcadas como seguras
// (*UserError); o resto vira genérico e vai para o log sem os dados
// de entrada (telefone/código/senha nunca são logados aqui).
func (h *handler) writeServiceError(w http.ResponseWriter, err error, fallback string) {
	var userErr *UserError
	if errors.As(err, &userErr) && strings.TrimSpace(userErr.Msg) != "" {
		status := userErr.Status
		if status < 400 || status > 499 {
			status = http.StatusBadRequest
		}
		writeError(w, status, sanitizeUserMsg(userErr.Msg))
		return
	}
	h.log.Warn("admin: operação falhou", "err", err)
	writeError(w, http.StatusInternalServerError, fallback)
}

func sanitizeUserMsg(msg string) string {
	msg = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, strings.TrimSpace(msg))
	if utf8.RuneCountInString(msg) > 300 {
		msg = string([]rune(msg)[:300])
	}
	return msg
}

// decodeJSON lê um único objeto JSON com corpo limitado e campos
// conhecidos. Em erro já responde e devolve false.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Envie os dados em JSON.")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "Dados inválidos.")
		return false
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "Dados inválidos.")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// normalizePhone aceita "+55 (11) 90000-0000" e devolve "+5511900000000".
// Exige de 8 a 15 dígitos (limite do E.164).
func normalizePhone(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	var b strings.Builder
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '+' && i == 0:
			b.WriteByte(c)
		case c >= '0' && c <= '9':
			b.WriteByte(c)
			digits++
		case c == ' ' || c == '(' || c == ')' || c == '-' || c == '.':
			// separador visual, ignora
		default:
			return "", false
		}
	}
	if digits < 8 || digits > 15 {
		return "", false
	}
	return b.String(), true
}

// validID aceita IDs opacos curtos, sem espaço, controle ou barra.
func validID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if r <= 0x20 || r == 0x7f || r == '/' {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return len(s) > 0
}

// clientIP usa só o RemoteAddr: X-Forwarded-For é falsificável e,
// atrás de proxy, o limite compartilhado continua servindo para o
// único dono.
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// rateLimiter é uma janela deslizante em memória por chave.
type rateLimiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	limit  int
	window time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{hits: make(map[string][]time.Time), limit: limit, window: window}
}

// allow registra uma tentativa e diz se ela cabe no limite; se não
// couber, devolve quanto falta para liberar.
func (l *rateLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	if len(l.hits) > 512 {
		for k, ts := range l.hits {
			if ts = pruneHits(ts, cutoff); len(ts) == 0 {
				delete(l.hits, k)
			} else {
				l.hits[k] = ts
			}
		}
	}
	ts := pruneHits(l.hits[key], cutoff)
	if len(ts) >= l.limit {
		l.hits[key] = ts
		retry := ts[0].Add(l.window).Sub(now)
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	l.hits[key] = append(ts, now)
	return true, 0
}

func pruneHits(ts []time.Time, cutoff time.Time) []time.Time {
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}
