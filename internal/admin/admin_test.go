package admin

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testToken = "123456:token-de-teste"
	testOwner = int64(424242)
)

var testNow = time.Date(2026, 12, 20, 21, 0, 0, 0, time.UTC)

// signInitData monta um initData como o Telegram faria.
func signInitData(token string, userID int64, authDate time.Time) string {
	values := url.Values{}
	values.Set("auth_date", fmt.Sprint(authDate.Unix()))
	values.Set("query_id", "AAE-de-teste")
	values.Set("user", fmt.Sprintf(`{"id":%d,"first_name":"Dono","username":"dono"}`, userID))

	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+values.Get(k))
	}
	secretMAC := hmac.New(sha256.New, []byte("WebAppData"))
	secretMAC.Write([]byte(token))
	mac := hmac.New(sha256.New, secretMAC.Sum(nil))
	mac.Write([]byte(strings.Join(parts, "\n")))
	values.Set("hash", hex.EncodeToString(mac.Sum(nil)))
	return values.Encode()
}

func validInitData() string {
	return signInitData(testToken, testOwner, testNow.Add(-time.Minute))
}

type fakeAccounts struct {
	mu           sync.Mutex
	list         []AccountView
	loginView    LoginView
	err          error
	startPhone   string
	startReplace string
	codeID, code string
	pwdID, pwd   string
	cancelID     string
	removeID     string
	removeForce  bool
	calls        int
}

func (f *fakeAccounts) List() []AccountView { return f.list }

func (f *fakeAccounts) StartLogin(phone, replaceID string) (LoginView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.startPhone, f.startReplace = phone, replaceID
	return f.loginView, f.err
}

func (f *fakeAccounts) SubmitCode(id, code string) (LoginView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.codeID, f.code = id, code
	return f.loginView, f.err
}

func (f *fakeAccounts) SubmitPassword(id, pwd string) (LoginView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.pwdID, f.pwd = id, pwd
	return f.loginView, f.err
}

func (f *fakeAccounts) CancelLogin(id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.cancelID = id
	return f.err
}

func (f *fakeAccounts) Remove(id string, force bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.removeID, f.removeForce = id, force
	return f.err
}

type fakeCache struct {
	used, capBytes int64
	files          int
	deleted        int
	freed          int64
	preserved      int
	cleaned        bool
}

func (f *fakeCache) Status() (int64, int64, int) { return f.used, f.capBytes, f.files }
func (f *fakeCache) Clean() (int, int64, int) {
	f.cleaned = true
	return f.deleted, f.freed, f.preserved
}

type fakeCalls struct{ calls []CallView }

func (f *fakeCalls) ActiveCalls() []CallView { return f.calls }

func newTestHandler(cfg Config) (*handler, http.Handler) {
	if cfg.BotToken == "" {
		cfg.BotToken = testToken
	}
	if cfg.OwnerID == 0 {
		cfg.OwnerID = testOwner
	}
	h := New(cfg).(*handler)
	// Relógio fixo; o teste de rate limit troca por um que avança.
	h.now = func() time.Time { return testNow }
	return h, h
}

func do(t *testing.T, h http.Handler, method, path, body, initData string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if initData != "" {
		req.Header.Set("X-Telegram-Init-Data", initData)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestValidateInitData(t *testing.T) {
	cases := []struct {
		name     string
		initData string
		token    string
		owner    int64
		wantErr  bool
	}{
		{"válido", signInitData(testToken, testOwner, testNow.Add(-time.Minute)), testToken, testOwner, false},
		{"exatamente 24h", signInitData(testToken, testOwner, testNow.Add(-24*time.Hour)), testToken, testOwner, false},
		{"expirado", signInitData(testToken, testOwner, testNow.Add(-25*time.Hour)), testToken, testOwner, true},
		{"futuro dentro da tolerância", signInitData(testToken, testOwner, testNow.Add(4*time.Minute)), testToken, testOwner, false},
		{"futuro além da tolerância", signInitData(testToken, testOwner, testNow.Add(10*time.Minute)), testToken, testOwner, true},
		{"não é o dono", signInitData(testToken, 999, testNow), testToken, testOwner, true},
		{"token errado", signInitData("outro:token", testOwner, testNow), testToken, testOwner, true},
		{"vazio", "", testToken, testOwner, true},
		{"sem hash", "auth_date=1&user=%7B%22id%22%3A424242%7D", testToken, testOwner, true},
		{"dono não configurado", signInitData(testToken, testOwner, testNow), testToken, 0, true},
		{"token não configurado", signInitData(testToken, testOwner, testNow), "", testOwner, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateInitData(tc.initData, tc.token, tc.owner, testNow)
			if tc.wantErr && err == nil {
				t.Fatal("esperava erro, veio nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("não esperava erro, veio %v", err)
			}
		})
	}

	// Adulterar o user depois de assinar quebra a assinatura.
	good := signInitData(testToken, testOwner, testNow)
	values, err := url.ParseQuery(good)
	if err != nil {
		t.Fatal(err)
	}
	values.Set("user", `{"id":424242,"first_name":"Invasor"}`)
	if err := ValidateInitData(values.Encode(), testToken, testOwner, testNow); err == nil {
		t.Fatal("initData adulterado deveria falhar")
	}
}

func TestAPIRequiresAuth(t *testing.T) {
	cache := &fakeCache{}
	_, h := newTestHandler(Config{Cache: cache})

	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/admin/status", ""},
		{"POST", "/api/admin/accounts/login/start", `{"phone":"+5511900000000"}`},
		{"POST", "/api/admin/cache/clean", `{}`},
		{"DELETE", "/api/admin/accounts/abc", ""},
	} {
		rec := do(t, h, tc.method, tc.path, tc.body, "")
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s sem auth: status %d, quer 403", tc.method, tc.path, rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("%s %s sem auth: corpo %q sem erro JSON", tc.method, tc.path, rec.Body.String())
		}
	}
	// initData de outra pessoa também é 403 genérico.
	other := signInitData(testToken, 999, testNow)
	rec := do(t, h, "GET", "/api/admin/status", "", other)
	if rec.Code != http.StatusForbidden {
		t.Errorf("não-dono: status %d, quer 403", rec.Code)
	}
	if cache.cleaned {
		t.Error("cache foi limpo sem autenticação")
	}
}

func TestStatus(t *testing.T) {
	created := testNow.Add(-48 * time.Hour)
	accounts := &fakeAccounts{list: []AccountView{
		{ID: "a1", Name: "Conta Um", Username: "conta_um", PhoneMasked: "+55 •• ••••-0000",
			State: "in_use", ChatID: -100123, CreatedAt: &created},
		{ID: "a2", Name: "Conta Dois", State: "revoked", Legacy: true, Error: "sessão caiu"},
	}}
	cache := &fakeCache{used: 300 << 20, capBytes: 500 << 20, files: 42}
	calls := &fakeCalls{calls: []CallView{
		{ChatID: -100123, Title: "Faixa", Artist: "Artista", State: "playing",
			PositionSec: 65, DurationSec: 200, QueueLen: 3},
	}}
	_, h := newTestHandler(Config{Accounts: accounts, Cache: cache, Calls: calls})

	rec := do(t, h, "GET", "/api/admin/status", "", validInitData())
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, corpo %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, quer no-store", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, quer nosniff", got)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "https://telegram.org") {
		t.Errorf("CSP sem telegram.org: %q", csp)
	}

	var view StatusView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Accounts) != 2 || view.Accounts[0].State != "in_use" || !view.Accounts[1].Legacy {
		t.Errorf("contas inesperadas: %+v", view.Accounts)
	}
	if len(view.Calls) != 1 || view.Calls[0].QueueLen != 3 || view.Calls[0].PositionSec != 65 {
		t.Errorf("calls inesperadas: %+v", view.Calls)
	}
	if view.Cache.UsedBytes != 300<<20 || view.Cache.CapBytes != 500<<20 || view.Cache.Files != 42 {
		t.Errorf("cache inesperado: %+v", view.Cache)
	}
}

func TestStatusNilAdapters(t *testing.T) {
	_, h := newTestHandler(Config{})
	rec := do(t, h, "GET", "/api/admin/status", "", validInitData())
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, corpo %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"accounts":[]`) || !strings.Contains(body, `"calls":[]`) {
		t.Errorf("listas deveriam ser [] e não null: %s", body)
	}
	rec = do(t, h, "POST", "/api/admin/accounts/login/start", `{"phone":"+5511900000000"}`, validInitData())
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("login sem Accounts: status %d, quer 503", rec.Code)
	}
}

func TestLoginFlowPassThrough(t *testing.T) {
	accounts := &fakeAccounts{loginView: LoginView{ID: "login-1", Step: "code", PhoneMasked: "+55 •• ••••-0000"}}
	_, h := newTestHandler(Config{Accounts: accounts})
	initData := validInitData()

	rec := do(t, h, "POST", "/api/admin/accounts/login/start",
		`{"phone":"+55 (11) 90000-0000","replace_id":"a1"}`, initData)
	if rec.Code != http.StatusOK {
		t.Fatalf("start: status %d, corpo %s", rec.Code, rec.Body.String())
	}
	if accounts.startPhone != "+5511900000000" || accounts.startReplace != "a1" {
		t.Errorf("start repassou phone=%q replace=%q", accounts.startPhone, accounts.startReplace)
	}
	var view LoginView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.ID != "login-1" || view.Step != "code" {
		t.Errorf("view inesperada: %+v", view)
	}

	accounts.loginView = LoginView{ID: "login-1", Step: "password", Hint: "nome do gato"}
	rec = do(t, h, "POST", "/api/admin/accounts/login/code",
		`{"login_id":"login-1","code":"12 345"}`, initData)
	if rec.Code != http.StatusOK {
		t.Fatalf("code: status %d, corpo %s", rec.Code, rec.Body.String())
	}
	if accounts.codeID != "login-1" || accounts.code != "12345" {
		t.Errorf("code repassou id=%q code=%q", accounts.codeID, accounts.code)
	}

	accounts.loginView = LoginView{ID: "login-1", Step: "done",
		Account: &AccountView{ID: "a9", Name: "Nova", State: "free"}}
	rec = do(t, h, "POST", "/api/admin/accounts/login/password",
		`{"login_id":"login-1","password":"senha com espaço "}`, initData)
	if rec.Code != http.StatusOK {
		t.Fatalf("password: status %d, corpo %s", rec.Code, rec.Body.String())
	}
	if accounts.pwdID != "login-1" || accounts.pwd != "senha com espaço " {
		t.Errorf("password repassou id=%q pwd=%q (não pode aparar)", accounts.pwdID, accounts.pwd)
	}

	rec = do(t, h, "POST", "/api/admin/accounts/login/cancel",
		`{"login_id":"login-1"}`, initData)
	if rec.Code != http.StatusOK || accounts.cancelID != "login-1" {
		t.Errorf("cancel: status %d, cancelID=%q", rec.Code, accounts.cancelID)
	}
}

func TestLoginValidation(t *testing.T) {
	accounts := &fakeAccounts{}
	_, h := newTestHandler(Config{Accounts: accounts})
	initData := validInitData()

	cases := []struct {
		name, path, body string
		want             int
	}{
		{"telefone curto", "/api/admin/accounts/login/start", `{"phone":"123"}`, 400},
		{"telefone com letra", "/api/admin/accounts/login/start", `{"phone":"+55abc900000000"}`, 400},
		{"campo desconhecido", "/api/admin/accounts/login/start", `{"phone":"+5511900000000","x":1}`, 400},
		{"json quebrado", "/api/admin/accounts/login/start", `{`, 400},
		{"código com letra", "/api/admin/accounts/login/code", `{"login_id":"l1","code":"12a45"}`, 400},
		{"código curto", "/api/admin/accounts/login/code", `{"login_id":"l1","code":"12"}`, 400},
		{"sem login_id", "/api/admin/accounts/login/code", `{"code":"12345"}`, 400},
		{"senha vazia", "/api/admin/accounts/login/password", `{"login_id":"l1","password":""}`, 400},
	}
	for _, tc := range cases {
		rec := do(t, h, "POST", tc.path, tc.body, initData)
		if rec.Code != tc.want {
			t.Errorf("%s: status %d, quer %d (corpo %s)", tc.name, rec.Code, tc.want, rec.Body.String())
		}
	}
	if accounts.calls != 0 {
		t.Errorf("validação deixou passar %d chamadas ao serviço", accounts.calls)
	}

	// Content-Type errado e corpo gigante também não chegam ao serviço.
	req := httptest.NewRequest("POST", "/api/admin/accounts/login/start",
		strings.NewReader(`{"phone":"+5511900000000"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("X-Telegram-Init-Data", initData)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Errorf("content-type errado: status %d, quer 415", rec.Code)
	}

	big := `{"phone":"` + strings.Repeat("9", 64<<10) + `"}`
	rec2 := do(t, h, "POST", "/api/admin/accounts/login/start", big, initData)
	if rec2.Code != http.StatusBadRequest {
		t.Errorf("corpo gigante: status %d, quer 400", rec2.Code)
	}
	if accounts.calls != 0 {
		t.Errorf("serviço chamado %d vezes em requisições inválidas", accounts.calls)
	}
}

func TestRemoveAndCacheClean(t *testing.T) {
	accounts := &fakeAccounts{}
	cache := &fakeCache{deleted: 7, freed: 12345, preserved: 2}
	_, h := newTestHandler(Config{Accounts: accounts, Cache: cache})
	initData := validInitData()

	rec := do(t, h, "DELETE", "/api/admin/accounts/a1?force=1", "", initData)
	if rec.Code != http.StatusOK || accounts.removeID != "a1" || !accounts.removeForce {
		t.Errorf("remove force: status %d id=%q force=%v", rec.Code, accounts.removeID, accounts.removeForce)
	}
	rec = do(t, h, "DELETE", "/api/admin/accounts/a2", "", initData)
	if rec.Code != http.StatusOK || accounts.removeForce {
		t.Errorf("remove sem force: status %d force=%v", rec.Code, accounts.removeForce)
	}
	rec = do(t, h, "DELETE", "/api/admin/accounts/a2?force=talvez", "", initData)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("force inválido: status %d, quer 400", rec.Code)
	}

	rec = do(t, h, "POST", "/api/admin/cache/clean", `{}`, initData)
	if rec.Code != http.StatusOK {
		t.Fatalf("cache clean: status %d, corpo %s", rec.Code, rec.Body.String())
	}
	var view CacheCleanView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if !view.OK || view.Deleted != 7 || view.FreedBytes != 12345 || view.Preserved != 2 {
		t.Errorf("cache clean inesperado: %+v", view)
	}
}

func TestServiceErrorMapping(t *testing.T) {
	accounts := &fakeAccounts{err: NewUserError("Conta em uso numa call agora.")}
	_, h := newTestHandler(Config{Accounts: accounts})
	rec := do(t, h, "DELETE", "/api/admin/accounts/a1", "", validInitData())
	if rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "Conta em uso") {
		t.Errorf("UserError: status %d corpo %s", rec.Code, rec.Body.String())
	}

	accounts.err = &UserError{Msg: "Conflito.", Status: http.StatusConflict}
	rec = do(t, h, "DELETE", "/api/admin/accounts/a1", "", validInitData())
	if rec.Code != http.StatusConflict {
		t.Errorf("UserError 409: status %d", rec.Code)
	}

	// Erro interno não vaza detalhe (nem telefone) para o painel.
	accounts.err = errors.New("falha interna com +5511900000000 e segredo")
	rec = do(t, h, "DELETE", "/api/admin/accounts/a1", "", validInitData())
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("erro interno: status %d, quer 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "segredo") ||
		strings.Contains(rec.Body.String(), "90000") {
		t.Errorf("erro interno vazou detalhe: %s", rec.Body.String())
	}
}

func TestLoginRateLimit(t *testing.T) {
	accounts := &fakeAccounts{loginView: LoginView{ID: "l1", Step: "code"}}
	h, handler := newTestHandler(Config{Accounts: accounts})
	now := testNow
	h.now = func() time.Time { return now }
	initData := validInitData()

	for i := 0; i < loginRateLimit; i++ {
		rec := do(t, handler, "POST", "/api/admin/accounts/login/start",
			`{"phone":"+5511900000000"}`, initData)
		if rec.Code != http.StatusOK {
			t.Fatalf("tentativa %d: status %d, corpo %s", i+1, rec.Code, rec.Body.String())
		}
	}
	rec := do(t, handler, "POST", "/api/admin/accounts/login/start",
		`{"phone":"+5511900000000"}`, initData)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("acima do limite: status %d, quer 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 sem Retry-After")
	}
	// Status continua liberado; só login é limitado.
	rec = do(t, handler, "GET", "/api/admin/status", "", initData)
	if rec.Code != http.StatusOK {
		t.Errorf("status durante rate limit: %d, quer 200", rec.Code)
	}
	// Passada a janela, volta a aceitar.
	now = now.Add(loginRateWindow + time.Second)
	rec = do(t, handler, "POST", "/api/admin/accounts/login/start",
		`{"phone":"+5511900000000"}`, initData)
	if rec.Code != http.StatusOK {
		t.Errorf("depois da janela: status %d, quer 200", rec.Code)
	}
}

func TestMethodAndNotFound(t *testing.T) {
	_, h := newTestHandler(Config{})
	initData := validInitData()

	rec := do(t, h, "GET", "/api/admin/accounts/login/start", "", initData)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Errorf("método errado: status %d Allow=%q", rec.Code, rec.Header().Get("Allow"))
	}
	rec = do(t, h, "POST", "/api/admin/status", `{}`, initData)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status: status %d, quer 405", rec.Code)
	}
	rec = do(t, h, "GET", "/api/admin/inexistente", "", initData)
	if rec.Code != http.StatusNotFound {
		t.Errorf("rota inexistente: status %d, quer 404", rec.Code)
	}
	rec = do(t, h, "GET", "/admin/extra", "", "")
	if rec.Code != http.StatusNotFound {
		t.Errorf("/admin/extra: status %d, quer 404", rec.Code)
	}
}

func TestPanelHTML(t *testing.T) {
	_, h := newTestHandler(Config{})
	for _, path := range []string{"/admin", "/admin/"} {
		rec := do(t, h, "GET", path, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("GET %s: Content-Type %q", path, ct)
		}
		body := rec.Body.String()
		for _, want := range []string{
			"https://telegram.org/js/telegram-web-app.js",
			"X-Telegram-Init-Data",
			"tg.ready()",
			"tg.expand()",
			"--tg-theme-",
			"/api/admin/status",
			"/api/admin/accounts/login/start",
			"/api/admin/accounts/login/code",
			"/api/admin/accounts/login/password",
			"/api/admin/cache/clean",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("GET %s: HTML sem %q", path, want)
			}
		}
		// Sem dados fictícios: nada de conta/call de exemplo embutida.
		for _, fake := range []string{"Fulano", "Lorem", "exemplo.com", "Conta Um", "Artista Exemplo"} {
			if strings.Contains(body, fake) {
				t.Errorf("GET %s: HTML contém dado fictício %q", path, fake)
			}
		}
	}
}
