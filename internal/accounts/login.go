package accounts

// Panel-driven login: StartLogin(phone, replaceID) sends the Telegram
// login code through a throwaway session whose prompts are answered
// by SubmitCode/SubmitPassword (assistant.LoginIO over channels, the
// existing driveAuthSession flow). The session is written to a
// temporary file and only becomes a pool account after Ready+Self:
// then it is stopped, the file renamed to <id>.session and the
// account started normally (brief reconnect). Failure, cancel or the
// 10-minute expiry deletes the temporary session. Codes and passwords
// are never logged, persisted or exposed — only the masked phone.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/tg"

	"musicbot/internal/assistant"
)

// Login steps exposed in LoginView.Step.
const (
	LoginStepStarting  = "starting"   // sending the code
	LoginStepCode      = "code"       // waiting for SubmitCode
	LoginStepPassword  = "password"   // waiting for SubmitPassword (2FA)
	LoginStepEmail     = "email"      // waiting for SubmitEmail
	LoginStepEmailCode = "email_code" // waiting for SubmitCode (e-mail code)
	LoginStepFinishing = "finishing"  // authorized; promoting to account
	LoginStepDone      = "done"       // Account is set
	LoginStepError     = "error"      // Error is set (PT, no secrets)
)

// LoginView is the JSON-safe state of a login attempt. Error may be
// set while Step is still code/password (wrong code feedback).
type LoginView struct {
	ID          string       `json:"id"`
	Step        string       `json:"step"`
	PhoneMasked string       `json:"phoneMasked,omitempty"`
	Hint        string       `json:"hint,omitempty"`
	Error       string       `json:"error,omitempty"`
	Account     *AccountView `json:"account,omitempty"`
}

type loginAttempt struct {
	id          string
	newID       string // account id the promoted session will get
	phone       string // full number, memory only, never logged/exposed
	phoneMasked string
	replaceID   string
	tmpFile     string
	createdAt   time.Time

	ctx    context.Context
	cancel context.CancelFunc
	io     *channelLoginIO
	done   chan struct{}

	mu       sync.Mutex
	step     string
	hint     string
	feedback string // wrong-code style message shown without leaving the step
	errMsg   string // terminal error (step == error)
	reason   string // cancel/expire reason, PT
	account  *AccountView
	finished bool
}

func (att *loginAttempt) view() LoginView {
	att.mu.Lock()
	defer att.mu.Unlock()
	v := LoginView{
		ID:          att.id,
		Step:        att.step,
		PhoneMasked: att.phoneMasked,
		Hint:        att.hint,
		Account:     att.account,
	}
	if att.step == LoginStepError {
		v.Error = att.errMsg
	} else {
		v.Error = att.feedback
	}
	return v
}

func (att *loginAttempt) isFinished() bool {
	att.mu.Lock()
	defer att.mu.Unlock()
	return att.finished
}

func (att *loginAttempt) setStep(step, hint string) {
	att.mu.Lock()
	defer att.mu.Unlock()
	if att.finished {
		return
	}
	switch step {
	case assistant.LoginStepCode:
		att.step = LoginStepCode
		att.hint = translateCodeHint(hint)
	case assistant.LoginStepPassword:
		att.step = LoginStepPassword
		att.hint = hint // 2FA hint set by the account owner
	case assistant.LoginStepEmail:
		att.step = LoginStepEmail
		att.hint = ""
	case assistant.LoginStepEmailCode:
		att.step = LoginStepEmailCode
		att.hint = hint // masked e-mail pattern
	case assistant.LoginStepDone:
		att.step = LoginStepFinishing
		att.hint = ""
	case assistant.LoginStepError:
		// Terminal classification happens from the Run error in
		// runLogin; keep the current step until then.
	}
}

// setFeedback records wrong-code/password feedback from the auth
// flow's Printf messages, translated to PT. Unknown messages are
// dropped rather than shown raw.
func (att *loginAttempt) setFeedback(msg string) {
	var pt string
	switch {
	case strings.Contains(msg, "Wrong code"):
		pt = "Código incorreto, tente de novo."
	case strings.Contains(msg, "Code expired"):
		pt = "Código expirado; cancele e comece o login de novo."
	case strings.Contains(msg, "Wrong 2FA password"):
		pt = "Senha de verificação em duas etapas incorreta."
	case strings.Contains(msg, "Cannot resend"):
		pt = "Ainda não dá para reenviar o código; confira o app do Telegram."
	case strings.Contains(msg, "asked to wait"):
		pt = "Telegram pediu para aguardar antes de tentar de novo."
	case strings.Contains(msg, "E-mail error"), strings.Contains(msg, "e-mail code"):
		pt = "Erro no e-mail informado; confira e tente de novo."
	default:
		return
	}
	att.mu.Lock()
	if !att.finished {
		att.feedback = pt
	}
	att.mu.Unlock()
}

func (att *loginAttempt) clearFeedback() {
	att.mu.Lock()
	att.feedback = ""
	att.mu.Unlock()
}

func (att *loginAttempt) finish(step, errMsg string, account *AccountView) {
	att.mu.Lock()
	att.step = step
	att.errMsg = errMsg
	att.feedback = ""
	if account != nil {
		att.account = account
	}
	att.finished = true
	att.mu.Unlock()
	close(att.done)
}

// cancelWith aborts the attempt with a PT reason shown in the view.
func (att *loginAttempt) cancelWith(reason string) {
	att.mu.Lock()
	if att.reason == "" {
		att.reason = reason
	}
	att.mu.Unlock()
	att.cancel()
}

func translateCodeHint(hint string) string {
	switch {
	case strings.Contains(hint, "Telegram app"):
		return "Código enviado para o app do Telegram (sessões conectadas)."
	case strings.Contains(hint, "SMS"):
		return "Código enviado por SMS."
	case strings.Contains(hint, "phone call"):
		return "Código enviado por ligação."
	case strings.Contains(hint, "e-mail"):
		return "Código enviado por e-mail."
	default:
		return "Código de login enviado."
	}
}

// channelLoginIO answers the auth flow's prompts from the panel.
// Prompt/Password block until Submit* delivers a value or the attempt
// is cancelled/expires. Values are never logged.
type channelLoginIO struct {
	att      *loginAttempt
	promptCh chan string
	passCh   chan string
}

func (io *channelLoginIO) Prompt(string) (string, error) {
	select {
	case v := <-io.promptCh:
		return v, nil
	case <-io.att.ctx.Done():
		return "", errors.New("login cancelado")
	}
}

func (io *channelLoginIO) Password(string) (string, error) {
	select {
	case v := <-io.passCh:
		return v, nil
	case <-io.att.ctx.Done():
		return "", errors.New("login cancelado")
	}
}

func (io *channelLoginIO) Printf(format string, args ...any) {
	io.att.setFeedback(fmt.Sprintf(format, args...))
}

// StartLogin begins a panel login for phone (international format,
// e.g. +5511999999999). When replaceID names an existing account, it
// is removed after the new login succeeds ("trocar conta"); a busy
// account cannot be replaced. The returned view is already at the
// code/password step in the common case; poll Login(id) otherwise.
func (p *Pool) StartLogin(phone, replaceID string) (LoginView, error) {
	phone = assistant.NormalizePhone(phone)
	if !strings.HasPrefix(phone, "+") || !assistant.ValidPhone(phone) {
		return LoginView{}, fmt.Errorf("telefone inválido: informe com código do país, ex.: +5511999999999")
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return LoginView{}, fmt.Errorf("pool de contas encerrado")
	}
	if replaceID != "" {
		old, ok := p.accounts[replaceID]
		if !ok {
			p.mu.Unlock()
			return LoginView{}, fmt.Errorf("conta %q não encontrada para substituir", replaceID)
		}
		if old.busy {
			p.mu.Unlock()
			return LoginView{}, fmt.Errorf("conta em uso numa call; encerre a call antes de trocar")
		}
	}
	// Prune finished attempts and reject duplicates still running.
	for id, att := range p.logins {
		if att.isFinished() {
			if p.now().Sub(att.createdAt) > p.loginTimeout {
				delete(p.logins, id)
			}
			continue
		}
		if att.phone == phone {
			p.mu.Unlock()
			return LoginView{}, fmt.Errorf("já existe um login em andamento para este número")
		}
		if replaceID != "" && att.replaceID == replaceID {
			p.mu.Unlock()
			return LoginView{}, fmt.Errorf("já existe um login em andamento para substituir esta conta")
		}
	}
	newID := newAccountID()
	for p.accounts[newID] != nil {
		newID = newAccountID()
	}
	ctx, cancel := context.WithCancel(p.ctx)
	att := &loginAttempt{
		id:          "login_" + newID[len("acc_"):],
		newID:       newID,
		phone:       phone,
		phoneMasked: assistant.MaskPhone(phone),
		replaceID:   replaceID,
		// *.session so .gitignore covers it even outside data/.
		tmpFile:   filepath.Join(p.dir, newID+".tmp.session"),
		createdAt: p.now(),
		ctx:       ctx,
		cancel:    cancel,
		done:      make(chan struct{}),
		step:      LoginStepStarting,
	}
	att.io = &channelLoginIO{att: att, promptCh: make(chan string, 1), passCh: make(chan string, 1)}
	p.logins[att.id] = att
	p.mu.Unlock()

	p.logger.Info("login de conta assistente iniciado pelo painel",
		"login_id", att.id, "phone", att.phoneMasked, "replace_id", replaceID)
	go p.runLogin(att)
	// Expiry: the whole attempt (code + 2FA) gets LoginTimeout.
	go func() {
		timer := time.NewTimer(p.loginTimeout)
		defer timer.Stop()
		select {
		case <-att.done:
		case <-timer.C:
			att.cancelWith(fmt.Sprintf("Login expirado (%s sem concluir); comece de novo.", loginTimeoutLabel(p.loginTimeout)))
		}
	}()

	// Wait briefly for the first step so the panel can go straight
	// to the code field; slow networks just poll Login(id).
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		v := att.view()
		if v.Step != LoginStepStarting {
			return v, nil
		}
		select {
		case <-att.done:
			return att.view(), nil
		case <-time.After(20 * time.Millisecond):
		}
	}
	return att.view(), nil
}

// Login returns the current view of a login attempt.
func (p *Pool) Login(id string) (LoginView, bool) {
	p.mu.Lock()
	att, ok := p.logins[id]
	p.mu.Unlock()
	if !ok {
		return LoginView{}, false
	}
	return att.view(), true
}

func (p *Pool) loginByID(id string) (*loginAttempt, error) {
	p.mu.Lock()
	att, ok := p.logins[id]
	p.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("login %q não encontrado (pode ter expirado)", id)
	}
	if att.isFinished() {
		return nil, fmt.Errorf("login já encerrado")
	}
	return att, nil
}

// SubmitCode delivers the phone (or e-mail) login code. The code is
// never logged or stored.
func (p *Pool) SubmitCode(id, code string) (LoginView, error) {
	att, err := p.loginByID(id)
	if err != nil {
		return LoginView{}, err
	}
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 16 || strings.ContainsAny(code, " \t\n") {
		return att.view(), fmt.Errorf("código inválido")
	}
	step := att.view().Step
	if step != LoginStepCode && step != LoginStepEmailCode {
		return att.view(), fmt.Errorf("login não está aguardando código (passo atual: %s)", step)
	}
	att.clearFeedback()
	select {
	case att.io.promptCh <- code:
		return p.waitAfterSubmit(att, step), nil
	default:
		return att.view(), fmt.Errorf("código já enviado; aguarde a resposta")
	}
}

// SubmitPassword delivers the 2FA password, exactly as typed (no
// trimming). It is never logged or stored.
func (p *Pool) SubmitPassword(id, pwd string) (LoginView, error) {
	att, err := p.loginByID(id)
	if err != nil {
		return LoginView{}, err
	}
	if pwd == "" {
		return att.view(), fmt.Errorf("senha vazia")
	}
	step := att.view().Step
	if step != LoginStepPassword {
		return att.view(), fmt.Errorf("login não está aguardando senha (passo atual: %s)", step)
	}
	att.clearFeedback()
	select {
	case att.io.passCh <- pwd:
		return p.waitAfterSubmit(att, step), nil
	default:
		return att.view(), fmt.Errorf("senha já enviada; aguarde a resposta")
	}
}

// SubmitEmail delivers the e-mail Telegram asked to bind before
// sign-in (rare step between code and password).
func (p *Pool) SubmitEmail(id, email string) (LoginView, error) {
	att, err := p.loginByID(id)
	if err != nil {
		return LoginView{}, err
	}
	email = strings.TrimSpace(email)
	if email == "" || !strings.Contains(email, "@") {
		return att.view(), fmt.Errorf("e-mail inválido")
	}
	step := att.view().Step
	if step != LoginStepEmail {
		return att.view(), fmt.Errorf("login não está aguardando e-mail (passo atual: %s)", step)
	}
	att.clearFeedback()
	select {
	case att.io.promptCh <- email:
		return p.waitAfterSubmit(att, step), nil
	default:
		return att.view(), fmt.Errorf("e-mail já enviado; aguarde a resposta")
	}
}

// waitAfterSubmit blocks until the attempt visibly reacts to a
// submitted code/password/e-mail: next step, wrong-input feedback, or
// a terminal state. The panel does not poll, so Submit* must return
// the new step, not the one the operator just answered. Bounded so a
// stuck network cannot hang the HTTP handler forever; on timeout the
// current view is returned and the attempt keeps running.
func (p *Pool) waitAfterSubmit(att *loginAttempt, prevStep string) LoginView {
	deadline := time.Now().Add(30 * time.Second)
	for {
		v := att.view()
		if att.isFinished() || v.Error != "" ||
			(v.Step != prevStep && v.Step != LoginStepFinishing) {
			return v
		}
		if time.Now().After(deadline) {
			return v
		}
		select {
		case <-att.done:
			return att.view()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// CancelLogin aborts a login attempt and deletes its temporary
// session. The final view stays available via Login(id).
func (p *Pool) CancelLogin(id string) error {
	p.mu.Lock()
	att, ok := p.logins[id]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("login %q não encontrado (pode ter expirado)", id)
	}
	if att.isFinished() {
		return nil
	}
	att.cancelWith("Login cancelado.")
	return nil
}

// runLogin drives the throwaway login session and promotes it to a
// pool account on Ready+Self.
func (p *Pool) runLogin(att *loginAttempt) {
	fail := func(msg string) {
		_ = os.Remove(att.tmpFile)
		p.logger.Warn("login de conta assistente falhou", "login_id", att.id, "phone", att.phoneMasked, "error", msg)
		att.finish(LoginStepError, msg, nil)
	}

	sess, err := p.factory(assistant.GotdConfig{
		AppID:                p.cfg.AppID,
		AppHash:              p.cfg.AppHash,
		SessionFile:          att.tmpFile,
		Phone:                att.phone,
		Mode:                 p.cfg.Mode,
		FFmpegPath:           p.cfg.FFmpegPath,
		FFprobePath:          p.cfg.FFprobePath,
		LoginIO:              att.io,
		OnLoginStep:          att.setStep,
		DisableTerminalLogin: true,
	})
	if err != nil {
		fail("Erro ao iniciar o login: " + err.Error())
		return
	}

	// The login session gets its own context so promoting (stopping
	// it to rename the session file) is not mistaken for a cancel.
	sessCtx, sessCancel := context.WithCancel(att.ctx)
	defer sessCancel()
	runDone := make(chan error, 1)
	go func() { runDone <- sess.Run(sessCtx) }()

	ticker := time.NewTicker(p.pollInterval)
	defer ticker.Stop()
	for {
		select {
		case runErr := <-runDone:
			att.mu.Lock()
			reason := att.reason
			att.mu.Unlock()
			switch {
			case reason != "":
				fail(reason)
			case att.ctx.Err() != nil:
				fail("Login cancelado.")
			default:
				_, msg := classifyRunError(runErr)
				fail(msg)
			}
			return
		case <-ticker.C:
			if !sess.Ready() || sess.Self() == nil {
				continue
			}
			// Authorized. Stop the login session, promote the
			// session file and start the account for real.
			self := sess.Self()
			sessCancel()
			select {
			case <-runDone:
			case <-time.After(10 * time.Second):
				fail("Sessão de login não encerrou para concluir o cadastro; tente de novo.")
				return
			}
			if att.ctx.Err() != nil {
				att.mu.Lock()
				reason := att.reason
				att.mu.Unlock()
				if reason == "" {
					reason = "Login cancelado."
				}
				fail(reason)
				return
			}
			view, note, err := p.promoteLogin(att, self)
			if err != nil {
				fail(err.Error())
				return
			}
			p.logger.Info("login de conta assistente concluído",
				"login_id", att.id, "account_id", view.ID, "username", view.Username, "phone", att.phoneMasked)
			att.finish(LoginStepDone, "", view)
			if note != "" {
				// Shown in LoginView.Error without failing the login.
				att.mu.Lock()
				att.feedback = note
				att.mu.Unlock()
			}
			return
		}
	}
}

// promoteLogin renames the temporary session to its final file,
// registers the account, starts it, and removes the replaced account
// when there is one. Returns the new account's view.
func (p *Pool) promoteLogin(att *loginAttempt, self *tg.User) (*AccountView, string, error) {
	finalFile := att.newID + ".session"
	finalPath := filepath.Join(p.dir, finalFile)
	if _, err := os.Stat(att.tmpFile); err != nil {
		return nil, "", fmt.Errorf("sessão de login não foi gravada; tente de novo")
	}
	if err := os.Rename(att.tmpFile, finalPath); err != nil {
		return nil, "", fmt.Errorf("concluir cadastro da conta: %w", err)
	}
	_ = os.Chmod(finalPath, 0o600)

	meta := accountMeta{
		ID:          att.newID,
		Name:        strings.TrimSpace(self.FirstName + " " + self.LastName),
		Username:    self.Username,
		PhoneMasked: att.phoneMasked,
		CreatedAt:   p.now(),
		SessionFile: finalFile,
	}
	a := &account{meta: meta, state: StateConnecting}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = os.Remove(finalPath)
		return nil, "", fmt.Errorf("pool de contas encerrado")
	}
	p.accounts[meta.ID] = a
	p.order = append(p.order, meta.ID)
	// Replacement: remove the old account now that the new one is
	// in. If it entered a call during the login, keep both and say
	// so instead of killing the call.
	var replaced *account
	replaceNote := ""
	if att.replaceID != "" {
		if old, ok := p.accounts[att.replaceID]; ok {
			if old.busy {
				replaceNote = "Conta nova adicionada, mas a antiga entrou numa call e não foi removida."
			} else {
				replaced = old
				_ = p.removeLocked(old)
			}
		}
	}
	saveErr := p.saveLocked()
	p.startAccountLocked(a)
	view := a.viewLocked()
	p.mu.Unlock()

	if replaced != nil {
		p.stopAndDelete(replaced)
		p.logger.Info("conta assistente substituída via login", "old_id", replaced.meta.ID, "new_id", meta.ID)
	}
	if saveErr != nil {
		p.logger.Warn("salvar contas após login falhou", "account_id", meta.ID, "error", saveErr)
	}
	return &view, replaceNote, nil
}

func loginTimeoutLabel(d time.Duration) string {
	if d >= time.Minute {
		return fmt.Sprintf("%d min", int(d.Round(time.Minute)/time.Minute))
	}
	return d.String()
}
