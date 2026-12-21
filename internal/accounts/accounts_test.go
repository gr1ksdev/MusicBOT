package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/pion/rtp"

	"musicbot/internal/assistant"
	"musicbot/internal/player"
)

// --- fakes ---

type fakeVoice struct {
	mu     sync.Mutex
	joined int64
}

func (v *fakeVoice) Join(_ context.Context, ref player.ChatRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.joined = ref.ID
	return nil
}
func (v *fakeVoice) WriteAudio(*rtp.Packet) error { return nil }
func (v *fakeVoice) Leave(context.Context, player.ChatRef) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.joined = 0
	return nil
}

type fakeSession struct {
	cfg   assistant.GotdConfig
	voice *fakeVoice
	done  chan struct{}

	mu          sync.Mutex
	ready       bool
	self        *tg.User
	runErr      error
	downloadErr error
	downloads   int

	// behavior from factory
	accountErr   error // Run returns this (account sessions)
	loginCode    string
	loginPass    string
	floodOnLogin bool
}

func (s *fakeSession) Ready() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.ready }
func (s *fakeSession) Self() *tg.User {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.self == nil {
		return nil
	}
	cp := *s.self
	return &cp
}
func (s *fakeSession) RunError() error            { s.mu.Lock(); defer s.mu.Unlock(); return s.runErr }
func (s *fakeSession) Done() <-chan struct{}      { return s.done }
func (s *fakeSession) Voice() player.VoiceSession { return s.voice }
func (s *fakeSession) DownloadMessageMedia(context.Context, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.downloads++
	return s.downloadErr
}
func (s *fakeSession) setDownloadErr(err error) {
	s.mu.Lock()
	s.downloadErr = err
	s.mu.Unlock()
}
func (s *fakeSession) downloadCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.downloads }

func (s *fakeSession) setReady() {
	s.mu.Lock()
	s.self = &tg.User{ID: 42, FirstName: "Conta", LastName: "Teste", Username: "conta_teste"}
	s.ready = true
	s.mu.Unlock()
}

func (s *fakeSession) Run(ctx context.Context) error {
	defer close(s.done)
	defer func() { s.mu.Lock(); s.ready = false; s.mu.Unlock() }()

	if s.cfg.LoginIO != nil {
		// Panel login session: drive the same prompt contract as
		// assistant.driveAuthSession.
		if s.floodOnLogin {
			err := tgerr.New(420, "FLOOD_WAIT_30")
			s.mu.Lock()
			s.runErr = err
			s.mu.Unlock()
			return err
		}
		for {
			s.cfg.OnLoginStep(assistant.LoginStepCode, "in your Telegram app/other logged-in sessions")
			code, err := s.cfg.LoginIO.Prompt("Enter the code: ")
			if err != nil {
				s.mu.Lock()
				s.runErr = err
				s.mu.Unlock()
				return err
			}
			if code == s.loginCode {
				break
			}
			s.cfg.LoginIO.Printf("Wrong code, try again.\n")
		}
		if s.loginPass != "" {
			for {
				s.cfg.OnLoginStep(assistant.LoginStepPassword, "dica")
				pwd, err := s.cfg.LoginIO.Password("2FA password: ")
				if err != nil {
					s.mu.Lock()
					s.runErr = err
					s.mu.Unlock()
					return err
				}
				if pwd == s.loginPass {
					break
				}
				s.cfg.LoginIO.Printf("Wrong 2FA password, try again.\n")
			}
		}
		s.cfg.OnLoginStep(assistant.LoginStepDone, "")
		if err := os.WriteFile(s.cfg.SessionFile, []byte("fake-session"), 0o600); err != nil {
			return err
		}
		s.setReady()
		<-ctx.Done()
		return nil
	}

	if s.accountErr != nil {
		s.mu.Lock()
		s.runErr = s.accountErr
		s.mu.Unlock()
		return s.accountErr
	}
	s.setReady()
	<-ctx.Done()
	return nil
}

type fakeFactory struct {
	mu           sync.Mutex
	sessions     []*fakeSession
	accountErr   error
	loginCode    string
	loginPass    string
	floodOnLogin bool
}

func (f *fakeFactory) make(cfg assistant.GotdConfig) (sessionHandle, error) {
	s := &fakeSession{
		cfg:          cfg,
		voice:        &fakeVoice{},
		done:         make(chan struct{}),
		accountErr:   f.accountErr,
		loginCode:    f.loginCode,
		loginPass:    f.loginPass,
		floodOnLogin: f.floodOnLogin,
	}
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	return s, nil
}

func (f *fakeFactory) all() []*fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeSession(nil), f.sessions...)
}

// --- helpers ---

func testConfig(dir string) Config {
	return Config{Dir: dir, AppID: 123, AppHash: "hash"}
}

func newTestPool(t *testing.T, cfg Config, f *fakeFactory) *Pool {
	t.Helper()
	if f == nil {
		f = &fakeFactory{loginCode: "12345"}
	}
	p, err := createPool(cfg, f.make)
	if err != nil {
		t.Fatalf("createPool: %v", err)
	}
	p.pollInterval = 5 * time.Millisecond
	p.start()
	t.Cleanup(p.Shutdown)
	return p
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func waitFree(t *testing.T, p *Pool, id string) AccountView {
	t.Helper()
	var view AccountView
	waitFor(t, "account "+id+" free", func() bool {
		v, ok := p.Account(id)
		view = v
		return ok && v.State == StateFree
	})
	return view
}

func seedStore(t *testing.T, dir string, metas ...accountMeta) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, m := range metas {
		if !m.Legacy {
			if err := os.WriteFile(filepath.Join(dir, m.SessionFile), []byte("seed"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	data, err := json.Marshal(storeFile{Accounts: metas})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "accounts.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func permOf(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return st.Mode().Perm()
}

// --- tests ---

func TestLegacyMigrationStoreAndPerms(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "accounts")
	legacyFile := filepath.Join(root, "session.json")
	if err := os.WriteFile(legacyFile, []byte("legacy"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(dir)
	cfg.LegacySessionFile = legacyFile
	cfg.LegacyPhone = "+55 11 99999-0000"

	p := newTestPool(t, cfg, nil)
	views := p.List()
	if len(views) != 1 || !views[0].Legacy || views[0].ID != "legacy" {
		t.Fatalf("views = %+v, want single legacy account", views)
	}
	if strings.Contains(views[0].PhoneMasked, "99999") || views[0].PhoneMasked == "" {
		t.Fatalf("phone not masked: %q", views[0].PhoneMasked)
	}
	view := waitFree(t, p, "legacy")
	if view.Name != "Conta Teste" || view.Username != "conta_teste" {
		t.Fatalf("metadata from Self not applied: %+v", view)
	}
	// View JSON must not leak the session path or full phone.
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), legacyFile) || strings.Contains(string(raw), "5511999990000") {
		t.Fatalf("view leaks internals: %s", raw)
	}
	if got := permOf(t, dir); got != 0o700 {
		t.Errorf("dir perm = %o, want 700", got)
	}
	if got := permOf(t, filepath.Join(dir, "accounts.json")); got != 0o600 {
		t.Errorf("accounts.json perm = %o, want 600", got)
	}
	if got := permOf(t, legacyFile); got != 0o600 {
		t.Errorf("legacy session perm = %o, want 600 (chmod on start)", got)
	}
	storeRaw, _ := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if strings.Contains(string(storeRaw), "5511999990000") {
		t.Fatalf("store contains full phone: %s", storeRaw)
	}
	// Legacy file was not moved.
	if _, err := os.Stat(legacyFile); err != nil {
		t.Fatalf("legacy session file moved/gone: %v", err)
	}

	// Reopen: no duplicate legacy.
	p.Shutdown()
	p2 := newTestPool(t, cfg, nil)
	if views := p2.List(); len(views) != 1 {
		t.Fatalf("after reopen views = %+v, want 1", views)
	}
	waitFree(t, p2, "legacy")
}

func TestLegacyFreshPoolFromPhoneOnlyAndNoResurrectAfterRemove(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "accounts")
	legacyFile := filepath.Join(root, "session.json") // does not exist
	cfg := testConfig(dir)
	cfg.LegacySessionFile = legacyFile
	cfg.LegacyPhone = "+5511999990000"
	// Session needs login: factory account sessions fail ErrNeedsLogin.
	f := &fakeFactory{accountErr: assistant.ErrNeedsLogin}
	p := newTestPool(t, cfg, f)
	waitFor(t, "legacy needs_login", func() bool {
		v, ok := p.Account("legacy")
		return ok && v.State == StateNeedsLogin
	})

	// Explicit removal deletes the (here absent) legacy file slot and
	// tombstones the migration: reopening must not resurrect it even
	// though the .env phone is still configured.
	if err := p.Remove("legacy", false); err != nil {
		t.Fatalf("Remove legacy: %v", err)
	}
	p.Shutdown()
	p2 := newTestPool(t, cfg, &fakeFactory{})
	if views := p2.List(); len(views) != 0 {
		t.Fatalf("legacy resurrected after removal: %+v", views)
	}
}

func TestAcquireReleaseNoAccountAndRemoveBusy(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	seedStore(t, dir,
		accountMeta{ID: "acc_a", SessionFile: "acc_a.session", CreatedAt: time.Now()},
		accountMeta{ID: "acc_b", SessionFile: "acc_b.session", CreatedAt: time.Now()},
	)
	p := newTestPool(t, testConfig(dir), nil)
	waitFree(t, p, "acc_a")
	waitFree(t, p, "acc_b")
	// Seeded session files got chmod'ed 0600 on start.
	if got := permOf(t, filepath.Join(dir, "acc_a.session")); got != 0o600 {
		t.Errorf("session perm = %o, want 600", got)
	}

	ctx := context.Background()
	voice1, release1, err := p.Acquire(ctx, player.ChatRef{ID: -1001})
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	voice2, release2, err := p.Acquire(ctx, player.ChatRef{ID: -1002})
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if voice1 == voice2 {
		t.Fatal("two chats got the same voice session")
	}
	if _, _, err := p.Acquire(ctx, player.ChatRef{ID: -1003}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("Acquire 3 err = %v, want ErrNoAccount", err)
	}
	views := p.List()
	if views[0].State != StateBusy || views[0].ChatID != -1001 || views[1].State != StateBusy || views[1].ChatID != -1002 {
		t.Fatalf("busy views = %+v", views)
	}

	// Busy removal needs force.
	if err := p.Remove("acc_a", false); err == nil {
		t.Fatal("Remove busy without force should fail")
	}
	// Release is idempotent and frees the account.
	release1()
	release1()
	waitFree(t, p, "acc_a")
	_, release3, err := p.Acquire(ctx, player.ChatRef{ID: -1003})
	if err != nil {
		t.Fatalf("Acquire after release: %v", err)
	}
	release3()
	release2()

	// Force-remove a busy account deletes meta + session file.
	_, release4, err := p.Acquire(ctx, player.ChatRef{ID: -1009})
	if err != nil {
		t.Fatal(err)
	}
	defer release4() // release after removal must be a safe no-op
	busyID := ""
	for _, v := range p.List() {
		if v.State == StateBusy {
			busyID = v.ID
		}
	}
	if err := p.Remove(busyID, true); err != nil {
		t.Fatalf("force Remove: %v", err)
	}
	if _, ok := p.Account(busyID); ok {
		t.Fatal("removed account still listed")
	}
	if _, err := os.Stat(filepath.Join(dir, busyID+".session")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("session file not deleted: %v", err)
	}
	if err := p.Remove("nope", false); err == nil {
		t.Fatal("Remove unknown should fail")
	}
}

func TestDownloadPrefersFreeAndFallsBack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	seedStore(t, dir,
		accountMeta{ID: "acc_a", SessionFile: "acc_a.session", CreatedAt: time.Now()},
		accountMeta{ID: "acc_b", SessionFile: "acc_b.session", CreatedAt: time.Now()},
	)
	f := &fakeFactory{loginCode: "12345"}
	p := newTestPool(t, testConfig(dir), f)
	waitFree(t, p, "acc_a")
	waitFree(t, p, "acc_b")
	sessions := f.all()
	if len(sessions) != 2 {
		t.Fatalf("sessions = %d, want 2", len(sessions))
	}
	ctx := context.Background()
	dest := filepath.Join(t.TempDir(), "out.bin")

	// First account fails the download: second is tried.
	sessions[0].setDownloadErr(errors.New("sem acesso ao canal"))
	if err := p.DownloadMessageMedia(ctx, "https://t.me/c/1/2", dest); err != nil {
		t.Fatalf("DownloadMessageMedia fallback: %v", err)
	}
	if sessions[0].downloadCount() != 1 || sessions[1].downloadCount() != 1 {
		t.Fatalf("downloads = %d/%d, want 1/1", sessions[0].downloadCount(), sessions[1].downloadCount())
	}

	// Busy account is deprioritized but still usable as fallback.
	_, release, err := p.Acquire(ctx, player.ChatRef{ID: -1001}) // acc_a busy
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	sessions[0].setDownloadErr(nil)
	sessions[1].setDownloadErr(errors.New("falhou"))
	if err := p.DownloadMessageMedia(ctx, "https://t.me/c/1/2", dest); err != nil {
		t.Fatalf("DownloadMessageMedia busy fallback: %v", err)
	}
	// Free acc_b tried before busy acc_a.
	if sessions[1].downloadCount() != 2 || sessions[0].downloadCount() != 2 {
		t.Fatalf("downloads = %d/%d, want 2/2", sessions[0].downloadCount(), sessions[1].downloadCount())
	}
}

func TestDownloadNoReadyAccount(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	p := newTestPool(t, testConfig(dir), nil)
	err := p.DownloadMessageMedia(context.Background(), "https://t.me/c/1/2", filepath.Join(t.TempDir(), "x"))
	if err == nil || !strings.Contains(err.Error(), "nenhuma conta") {
		t.Fatalf("err = %v, want PT no-account error", err)
	}
	if _, _, err := p.Acquire(context.Background(), player.ChatRef{ID: 1}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("Acquire empty pool err = %v", err)
	}
}

func TestLoginCodePasswordDoneAndReplace(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	seedStore(t, dir, accountMeta{ID: "acc_old", SessionFile: "acc_old.session", CreatedAt: time.Now()})
	f := &fakeFactory{loginCode: "12345", loginPass: "segredo2fa"}
	p := newTestPool(t, testConfig(dir), f)
	waitFree(t, p, "acc_old")

	view, err := p.StartLogin("+55 11 98888-7777", "acc_old")
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	if view.Step != LoginStepCode {
		t.Fatalf("step = %q, want code (%+v)", view.Step, view)
	}
	if strings.Contains(view.PhoneMasked, "98888") || !strings.Contains(view.Hint, "app do Telegram") {
		t.Fatalf("view = %+v, want masked phone + PT hint", view)
	}
	// Duplicate login for the same number is rejected.
	if _, err := p.StartLogin("+5511988887777", ""); err == nil {
		t.Fatal("duplicate StartLogin should fail")
	}
	// Password before code is rejected.
	if _, err := p.SubmitPassword(view.ID, "x"); err == nil {
		t.Fatal("SubmitPassword during code step should fail")
	}

	// Submit* waits for the reaction: the panel does not poll.
	wrongView, err := p.SubmitCode(view.ID, "00000")
	if err != nil {
		t.Fatalf("SubmitCode wrong: %v", err)
	}
	if wrongView.Step != LoginStepCode || !strings.Contains(wrongView.Error, "incorreto") {
		t.Fatalf("wrong-code view = %+v, want code step + feedback", wrongView)
	}
	passView, err := p.SubmitCode(view.ID, "12345")
	if err != nil {
		t.Fatalf("SubmitCode right: %v", err)
	}
	if passView.Step != LoginStepPassword || passView.Hint != "dica" {
		t.Fatalf("after code view = %+v, want password step with hint", passView)
	}
	if _, err := p.SubmitPassword(view.ID, "errada"); err != nil {
		t.Fatalf("SubmitPassword wrong: %v", err)
	}
	waitFor(t, "wrong-password feedback", func() bool {
		v, _ := p.Login(view.ID)
		return v.Step == LoginStepPassword && strings.Contains(v.Error, "incorreta")
	})
	doneView, err := p.SubmitPassword(view.ID, "segredo2fa")
	if err != nil {
		t.Fatalf("SubmitPassword right: %v", err)
	}
	if doneView.Step != LoginStepDone || doneView.Account == nil {
		t.Fatalf("after password view = %+v, want done with account", doneView)
	}
	done, _ := p.Login(view.ID)
	newID := done.Account.ID
	if newID == "" || newID == "acc_old" {
		t.Fatalf("new account id = %q", newID)
	}
	// Old account replaced: gone from list, session file deleted.
	if _, ok := p.Account("acc_old"); ok {
		t.Fatal("replaced account still listed")
	}
	if _, err := os.Stat(filepath.Join(dir, "acc_old.session")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old session not deleted: %v", err)
	}
	// New session promoted to final file 0600; tmp gone.
	if got := permOf(t, filepath.Join(dir, newID+".session")); got != 0o600 {
		t.Errorf("new session perm = %o, want 600", got)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Fatalf("tmp session left behind: %s", e.Name())
		}
	}
	waitFree(t, p, newID)
	// Nothing secret persisted.
	storeRaw, _ := os.ReadFile(filepath.Join(dir, "accounts.json"))
	for _, secret := range []string{"5511988887777", "12345", "segredo2fa"} {
		if strings.Contains(string(storeRaw), secret) {
			t.Fatalf("store contains secret %q: %s", secret, storeRaw)
		}
	}
}

func TestLoginCancelExpiryAndValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	cfg := testConfig(dir)
	cfg.LoginTimeout = 200 * time.Millisecond
	p := newTestPool(t, cfg, nil)

	if _, err := p.StartLogin("11999990000", ""); err == nil {
		t.Fatal("phone without country code should fail")
	}
	if _, err := p.StartLogin("+5511999990000", "acc_missing"); err == nil {
		t.Fatal("replace missing account should fail")
	}

	view, err := p.StartLogin("+5511999990000", "")
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	if err := p.CancelLogin(view.ID); err != nil {
		t.Fatalf("CancelLogin: %v", err)
	}
	waitFor(t, "login cancelled view", func() bool {
		v, _ := p.Login(view.ID)
		return v.Step == LoginStepError && strings.Contains(v.Error, "cancelado")
	})
	if len(p.List()) != 0 {
		t.Fatalf("cancelled login created account: %+v", p.List())
	}

	// Expiry: no code submitted within LoginTimeout.
	view2, err := p.StartLogin("+5511977776666", "")
	if err != nil {
		t.Fatalf("StartLogin 2: %v", err)
	}
	waitFor(t, "login expired view", func() bool {
		v, _ := p.Login(view2.ID)
		return v.Step == LoginStepError && strings.Contains(v.Error, "expirado")
	})
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Fatalf("tmp session left after expiry: %s", e.Name())
		}
	}
	if _, err := p.SubmitCode(view2.ID, "12345"); err == nil {
		t.Fatal("SubmitCode after expiry should fail")
	}
}

func TestLoginFloodWait(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	f := &fakeFactory{loginCode: "12345", floodOnLogin: true}
	p := newTestPool(t, testConfig(dir), f)
	view, err := p.StartLogin("+5511999990000", "")
	if err != nil {
		t.Fatalf("StartLogin: %v", err)
	}
	waitFor(t, "flood error view", func() bool {
		v, _ := p.Login(view.ID)
		return v.Step == LoginStepError && strings.Contains(v.Error, "aguardar")
	})
	if len(p.List()) != 0 {
		t.Fatalf("flood login created account: %+v", p.List())
	}
}

func TestAccountRevokedState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "accounts")
	seedStore(t, dir, accountMeta{ID: "acc_a", SessionFile: "acc_a.session", CreatedAt: time.Now()})
	f := &fakeFactory{accountErr: tgerr.New(401, "SESSION_REVOKED")}
	p := newTestPool(t, testConfig(dir), f)
	waitFor(t, "revoked state", func() bool {
		v, ok := p.Account("acc_a")
		return ok && v.State == StateRevoked && strings.Contains(v.Error, "revogada")
	})
	if _, _, err := p.Acquire(context.Background(), player.ChatRef{ID: 1}); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("Acquire revoked err = %v", err)
	}
}

func TestClassifyRunError(t *testing.T) {
	cases := []struct {
		err   error
		state State
	}{
		{assistant.ErrNeedsLogin, StateNeedsLogin},
		{tgerr.New(401, "AUTH_KEY_UNREGISTERED"), StateRevoked},
		{tgerr.New(401, "SESSION_REVOKED"), StateRevoked},
		{tgerr.New(420, "FLOOD_WAIT_60"), StateError},
		{errors.New("connection reset"), StateError},
		{nil, StateError},
	}
	for _, c := range cases {
		state, msg := classifyRunError(c.err)
		if state != c.state || msg == "" {
			t.Errorf("classifyRunError(%v) = %s %q, want %s", c.err, state, msg, c.state)
		}
	}
}

func TestNewPoolValidation(t *testing.T) {
	dir := t.TempDir()
	if _, err := createPool(Config{Dir: dir}, nil); err == nil {
		t.Fatal("missing AppID/AppHash should fail")
	}
	cfg := testConfig(dir)
	cfg.Mode = "bogus"
	if _, err := createPool(cfg, nil); err == nil {
		t.Fatal("bad mode should fail")
	}
	cfg = testConfig(dir)
	cfg.VoiceEngine = "bogus"
	if _, err := createPool(cfg, nil); err == nil {
		t.Fatal("bad voice engine should fail")
	}
	// Corrupt store is an error, never overwritten.
	dir2 := filepath.Join(t.TempDir(), "accounts")
	if err := os.MkdirAll(dir2, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "accounts.json"), []byte("{oops"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := createPool(testConfig(dir2), (&fakeFactory{}).make); err == nil {
		t.Fatal("corrupt store should fail")
	}
	raw, _ := os.ReadFile(filepath.Join(dir2, "accounts.json"))
	if string(raw) != "{oops" {
		t.Fatalf("corrupt store overwritten: %s", raw)
	}
}
