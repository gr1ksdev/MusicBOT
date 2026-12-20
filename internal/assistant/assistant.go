// Package assistant connects a dedicated Telegram *user* account via MTProto
// (gotd) and makes it speak into group voice chats.
//
// A normal Bot API bot cannot join a voice chat; that is why this separate
// user-account connection exists. The bot (gotgbot) only handles commands
// and buttons, while this package owns the actual call.
package assistant

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"golang.org/x/term"

	gotdlog "github.com/gotd/log"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/calls"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"musicbot/internal/player"
)

var (
	ErrNoActiveCall = errors.New("no active voice chat in this group (an admin must start one first)")
	ErrBusy         = player.ErrVoiceBusy
	ErrNotConnected = errors.New("assistant account is not connected")
	ErrChatNotFound = errors.New("chat not found in assistant dialogs (assistant must join the group first)")
)

// ---------------- Dry-run session (development without credentials) ----------------

// DryRun is a VoiceSession that records packets instead of speaking. It lets
// the whole queue/download/player pipeline be exercised locally.
type DryRun struct {
	mu      sync.Mutex
	joined  *player.ChatRef
	packets int64
	silence int64
	logger  *slog.Logger
}

func NewDryRun(logger *slog.Logger) *DryRun {
	if logger == nil {
		logger = slog.Default()
	}
	return &DryRun{logger: logger}
}

func (d *DryRun) Join(_ context.Context, ref player.ChatRef) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := ref
	d.joined = &r
	d.logger.Info("dryrun: joined (fake) voice chat", "chat_id", ref.ID)
	return nil
}

func (d *DryRun) WriteAudio(pkt *rtp.Packet) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.joined == nil {
		return ErrNotConnected
	}
	d.packets++
	return nil
}

func (d *DryRun) Leave(_ context.Context, _ player.ChatRef) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.joined = nil
	d.logger.Info("dryrun: left (fake) voice chat", "packets", d.packets)
	return nil
}

func (d *DryRun) Packets() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.packets
}

// ---------------- gotd session ----------------

// Playback modes for GotdSession.
const (
	ModeWebRTC = "webrtc" // assistant speaks as a participant via RTP/WebRTC
	ModeRTMP   = "rtmp"   // ffmpeg publishes via RTMP stream key; everyone else listens
)

type GotdConfig struct {
	AppID       int
	AppHash     string
	SessionFile string
	// Phone is the assistant account number in international format
	// (e.g. +5511999999999). If empty, it is prompted on first login.
	Phone string
	// Mode is ModeWebRTC (default) or ModeRTMP.
	Mode string
	// FFmpegPath/FFprobePath are used by the RTMP publisher (and probing).
	FFmpegPath  string
	FFprobePath string
}

// GotdSession is a player.VoiceSession backed by one MTProto user account.
type GotdSession struct {
	client      *telegram.Client
	groupCall   *calls.GroupCall
	logger      *slog.Logger
	phone       string
	loginIO     loginIO
	mode        string
	ffmpegPath  string
	ffprobePath string

	// RTMP state (mode == ModeRTMP), guarded by mu.
	pubURL     string
	pubCall    *tg.InputGroupCall
	pubCreated bool

	readyCh   chan struct{}
	readyOnce sync.Once
	ready     atomicReady
	runErr    error
	self      *tg.User

	mu     sync.Mutex
	joined *player.ChatRef
	joinMu sync.Mutex
}

type atomicReady struct {
	mu sync.Mutex
	v  bool
}

func (a *atomicReady) set(v bool) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicReady) get() bool  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

// NewGotd creates (but does not yet connect) the MTProto client. Call Run.
func NewGotd(cfg GotdConfig, logger *slog.Logger) (*GotdSession, error) {
	if cfg.AppID == 0 || cfg.AppHash == "" {
		return nil, fmt.Errorf("AppID/AppHash obrigatórios para o modo gotd")
	}
	if cfg.SessionFile == "" {
		cfg.SessionFile = "data/session.json"
	}
	if logger == nil {
		logger = slog.Default()
	}

	dispatcher := tg.NewUpdateDispatcher()

	opts := telegram.Options{
		SessionStorage: &session.FileStorage{Path: cfg.SessionFile},
		UpdateHandler:  dispatcher,
	}
	client := telegram.NewClient(cfg.AppID, cfg.AppHash, opts)

	// Surface the calls lib's own diagnostics (e.g. "no
	// server-reflexive candidate; sending host-only offer") instead
	// of the default no-op logger: when a join burns its retries,
	// that line is the difference between guessing and knowing.
	// The lib exposes no ICE knobs (STUN/timeouts are hardcoded),
	// so visibility is the only lever on this path.
	gc := calls.NewGroupCall(client.API(), calls.Options{Logger: slogGotdLogger{logger}})
	gc.Register(dispatcher)
	gc.OnParticipants(func(parts []tg.GroupCallParticipant) {
		logger.Debug("group call participants updated", "count", len(parts))
	})

	mode := cfg.Mode
	if mode == "" {
		mode = ModeWebRTC
	}
	ffmpegPath := cfg.FFmpegPath
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	ffprobePath := cfg.FFprobePath
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}
	return &GotdSession{
		client:      client,
		groupCall:   gc,
		logger:      logger,
		phone:       normalizePhone(cfg.Phone),
		loginIO:     newTerminalLoginIO(),
		mode:        mode,
		ffmpegPath:  ffmpegPath,
		ffprobePath: ffprobePath,
		readyCh:     make(chan struct{}),
	}, nil
}

// Run connects, logs in if needed (phone + code + 2FA on first run) and
// blocks until ctx is cancelled. It must be called in its own goroutine.
func (s *GotdSession) Run(ctx context.Context) error {
	defer s.finishReady()

	err := s.client.Run(ctx, func(ctx context.Context) error {
		if err := s.ensureAuthorized(ctx); err != nil {
			return err
		}
		self, err := s.client.Self(ctx)
		if err != nil {
			return fmt.Errorf("self: %w", err)
		}
		s.mu.Lock()
		s.self = self
		s.mu.Unlock()
		s.ready.set(true)
		s.logger.Info("assistant connected", "user_id", self.ID, "username", self.Username)
		<-ctx.Done()
		return nil
	})
	s.runErr = err
	return err
}

func (s *GotdSession) finishReady() {
	s.readyOnce.Do(func() { close(s.readyCh) })
}

func (s *GotdSession) ensureAuthorized(ctx context.Context) error {
	status, err := s.client.Auth().Status(ctx)
	if err != nil {
		return fmt.Errorf("auth status: %w", err)
	}
	if status.Authorized {
		return nil
	}

	phone := strings.TrimSpace(s.phone)
	if phone != "" {
		if !validPhone(phone) {
			return fmt.Errorf("TELEGRAM_ASSISTANT_PHONE inválido: %q (use o formato internacional, ex.: +5511999999999)", phone)
		}
	} else {
		s.logger.Warn("assistant session not authorized; phone login required")
		for attempts := 0; attempts < 5 && phone == ""; attempts++ {
			entered, perr := s.loginIO.prompt("Assistant phone number (international, e.g. +5511999999999): ")
			if perr != nil {
				return fmt.Errorf("prompt phone: %w (set TELEGRAM_ASSISTANT_PHONE in .env or run interactively)", perr)
			}
			phone = normalizePhone(entered)
			if phone != "" && !validPhone(phone) {
				s.loginIO.printf("Invalid phone number %q, try again.\n", entered)
				phone = ""
			}
		}
	}
	if phone == "" {
		return fmt.Errorf("phone number is required for assistant login (set TELEGRAM_ASSISTANT_PHONE or run interactively)")
	}

	s.loginIO.printf("Sending login code to %s ...\n", maskPhone(phone))
	sess := auth.NewSession(s.client.Auth(), phone, auth.SessionOptions{})
	return driveAuthSession(ctx, sess, s.loginIO)
}

// authSession is the subset of *auth.Session used by driveAuthSession.
type authSession interface {
	Start(ctx context.Context) (auth.State, error)
	Code(ctx context.Context, code string) (auth.State, error)
	Resend(ctx context.Context, reason string) (auth.State, error)
	Password(ctx context.Context, hash auth.PasswordHashFunc) (auth.State, error)
	SetEmail(ctx context.Context, email string) (auth.State, error)
	EmailCode(ctx context.Context, code string) (auth.State, error)
}

// loginIO abstracts terminal prompts so the auth flow is testable.
type loginIO interface {
	prompt(label string) (string, error)
	password(label string) (string, error)
	printf(format string, args ...any)
}

// driveAuthSession walks an auth.Session through phone-code, e-mail-code
// (when the server asks for it) and 2FA password states, retrying on wrong
// codes/passwords. It returns when the session is Ready.
func driveAuthSession(ctx context.Context, sess authSession, io loginIO) error {
	state, err := sess.Start(ctx)
	if err != nil {
		return fmt.Errorf("send login code: %w", err)
	}

	for attempts := 0; attempts < 100; attempts++ {
		switch st := state.(type) {
		case auth.Ready:
			io.printf("Assistant login OK.\n")
			return nil

		case auth.WaitCode:
			io.printf("Code sent (%s).%s\n", describeSentCodeType(st.Type), resendHint(st))
			code, err := io.prompt("Enter the code (or 'resend'): ")
			if err != nil {
				return fmt.Errorf("prompt code: %w", err)
			}
			code = strings.TrimSpace(code)
			if strings.EqualFold(code, "resend") {
				next, rerr := sess.Resend(ctx, "")
				state = next
				if rerr != nil {
					if errors.Is(rerr, auth.ErrCannotResend) {
						io.printf("Cannot resend yet (wait for the timeout or check your Telegram app).\n")
					} else {
						io.printf("Resend failed: %v\n", rerr)
					}
				}
				continue
			}
			if code == "" {
				continue
			}
			next, cerr := sess.Code(ctx, code)
			state = next
			if cerr != nil {
				if tgerr.Is(cerr, "PHONE_CODE_INVALID") {
					io.printf("Wrong code, try again.\n")
				} else if tgerr.Is(cerr, "PHONE_CODE_EXPIRED") {
					io.printf("Code expired — type 'resend' to get a new one.\n")
				} else if wait, ok := tgerr.AsFloodWait(cerr); ok {
					io.printf("Telegram asked to wait %s before trying again.\n", wait)
				} else {
					io.printf("Code error: %v\n", cerr)
				}
				continue
			}

		case auth.WaitPassword:
			if st.Hint != "" {
				io.printf("Two-step verification password required (hint: %s).\n", st.Hint)
			} else {
				io.printf("Two-step verification password required.\n")
			}
			pwd, err := io.password("2FA password: ")
			if err != nil {
				return fmt.Errorf("prompt 2FA password: %w", err)
			}
			next, perr := sess.Password(ctx, auth.PasswordHashFor([]byte(pwd)))
			state = next
			if perr != nil {
				if errors.Is(perr, auth.ErrPasswordInvalid) {
					io.printf("Wrong 2FA password, try again.\n")
				} else {
					io.printf("2FA error: %v\n", perr)
				}
				continue
			}

		case auth.WaitEmailAddress:
			email, err := io.prompt("Telegram asked for an e-mail to bind before sign-in. E-mail: ")
			if err != nil {
				return fmt.Errorf("prompt e-mail: %w", err)
			}
			next, eerr := sess.SetEmail(ctx, strings.TrimSpace(email))
			state = next
			if eerr != nil {
				io.printf("E-mail error: %v\n", eerr)
				continue
			}

		case auth.WaitEmailCode:
			code, err := io.prompt(fmt.Sprintf("Enter the e-mail code sent to %s: ", st.Pattern))
			if err != nil {
				return fmt.Errorf("prompt e-mail code: %w", err)
			}
			next, eerr := sess.EmailCode(ctx, strings.TrimSpace(code))
			state = next
			if eerr != nil {
				io.printf("E-mail code error: %v\n", eerr)
				continue
			}

		case auth.WaitRegistration:
			return fmt.Errorf("phone number is not registered on Telegram (sign-up/registration is intentionally not automated); register the assistant account in the Telegram app first")

		case auth.WaitPayment:
			return fmt.Errorf("Telegram requires payment for this login code (paid code); sign in with the Telegram app instead")

		default:
			return fmt.Errorf("unexpected auth state %T", state)
		}
	}
	return fmt.Errorf("too many login attempts")
}

func describeSentCodeType(t tg.AuthSentCodeTypeClass) string {
	switch t.(type) {
	case *tg.AuthSentCodeTypeApp:
		return "in your Telegram app/other logged-in sessions"
	case *tg.AuthSentCodeTypeSMS:
		return "by SMS"
	case *tg.AuthSentCodeTypeCall:
		return "by phone call (you will hear the digits)"
	case *tg.AuthSentCodeTypeFlashCall:
		return "by flash call"
	case *tg.AuthSentCodeTypeMissedCall:
		return "by missed call"
	case *tg.AuthSentCodeTypeFragmentSMS:
		return "by Fragment SMS"
	case *tg.AuthSentCodeTypeFirebaseSMS:
		return "by Firebase SMS"
	case *tg.AuthSentCodeTypeEmailCode:
		return "by e-mail"
	default:
		return fmt.Sprintf("%T", t)
	}
}

func resendHint(st auth.WaitCode) string {
	if st.NextType != nil {
		return " Type 'resend' if it does not arrive."
	}
	return ""
}

// normalizePhone removes spaces/hyphens commonly typed by humans.
func normalizePhone(s string) string {
	replacer := strings.NewReplacer(" ", "", "-", "", "\t", "")
	return replacer.Replace(strings.TrimSpace(s))
}

func validPhone(s string) bool {
	if s == "" {
		return false
	}
	digits := s
	if strings.HasPrefix(digits, "+") {
		digits = digits[1:]
	}
	if len(digits) < 7 || len(digits) > 15 {
		return false
	}
	for _, r := range digits {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func maskPhone(phone string) string {
	if len(phone) <= 4 {
		return phone
	}
	return phone[:3] + "•••" + phone[len(phone)-2:]
}

// ---- terminal login IO ----

type terminalLoginIO struct {
	reader *bufio.Reader
	out    io.Writer
	fd     int
	isTerm bool
}

func newTerminalLoginIO() *terminalLoginIO {
	fd := int(os.Stdin.Fd())
	return &terminalLoginIO{
		reader: bufio.NewReader(os.Stdin),
		out:    os.Stderr,
		fd:     fd,
		isTerm: term.IsTerminal(fd),
	}
}

func (t *terminalLoginIO) printf(format string, args ...any) {
	fmt.Fprintf(t.out, format, args...)
}

func (t *terminalLoginIO) prompt(label string) (string, error) {
	fmt.Fprint(t.out, label)
	line, err := t.reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

func (t *terminalLoginIO) password(label string) (string, error) {
	fmt.Fprint(t.out, label)
	if t.isTerm {
		b, err := term.ReadPassword(t.fd)
		fmt.Fprintln(t.out)
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	// Non-interactive stdin: fall back to a plain line read.
	line, err := t.reader.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// Ready reports whether the account is logged in and usable.
func (s *GotdSession) Ready() bool { return s.ready.get() }

const joinAttempts = 4

// joinAttemptTimeout bounds one ICE join attempt. The first attempt
// tends to hang for its whole budget on NAT/STUN warm-up while a retry
// connects in seconds (observed in production logs: attempt 1 burned
// the full 12s, attempt 2 joined in ~4s), so fail the first one fast
// at 6s and keep the full 12s of slack for the retries that actually
// connect. Total attempts are unchanged.
func joinAttemptTimeout(attempt int) time.Duration {
	if attempt <= 1 {
		return 6 * time.Second
	}
	return 12 * time.Second
}

// Join enters the active voice chat of ref using the assistant account.
func (s *GotdSession) Join(ctx context.Context, ref player.ChatRef) error {
	if err := s.waitReady(ctx); err != nil {
		return err
	}
	s.joinMu.Lock()
	defer s.joinMu.Unlock()

	s.mu.Lock()
	if s.joined != nil {
		if s.joined.ID == ref.ID {
			s.mu.Unlock()
			return nil
		}
		s.mu.Unlock()
		return ErrBusy
	}
	self := s.self
	s.mu.Unlock()
	if self == nil {
		return ErrNotConnected
	}

	if s.mode == ModeRTMP {
		return s.joinRTMP(ctx, ref)
	}

	call, err := s.resolveGroupCall(ctx, ref)
	if err != nil {
		return err
	}
	joinAs := &tg.InputPeerUser{UserID: self.ID, AccessHash: self.AccessHash}
	// The gotd transport gives up connecting after ~30s. On slow/flaky
	// networks ICE negotiation can exceed that, so retry a few times,
	// fully leaving (with a fresh context) between attempts to reset
	// the underlying PeerConnection before re-joining.
	var lastErr error
	for attempt := 1; attempt <= joinAttempts; attempt++ {
		started := time.Now()
		joinCtx, cancel := context.WithTimeout(ctx, joinAttemptTimeout(attempt))
		err := s.groupCall.Join(joinCtx, call, joinAs)
		cancel()
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = err
		if attempt < joinAttempts {
			// Intermediate failure that a retry may recover: INFO, not
			// WARN — this is the expected NAT/STUN warm-up path, not an
			// error the operator must act on. The final failure below
			// stays WARN.
			s.logger.Info("group call join attempt retrying", "attempt", attempt, "chat_id", ref.ID, "duration", time.Since(started).String(), "error", err)
		}
		leaveCtx, lcancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = s.groupCall.Leave(leaveCtx)
		lcancel()
		if attempt < joinAttempts {
			select {
			case <-ctx.Done():
				return fmt.Errorf("join group call: %w", ctx.Err())
			case <-time.After(1 * time.Second):
			}
		}
	}
	if lastErr != nil {
		// All attempts failed: this IS a real failure to enter the
		// call — keep it loud (WARN here, plus the player's
		// "voice join failed" WARN and the panel error).
		s.logger.Warn("group call join failed", "attempts", joinAttempts, "chat_id", ref.ID, "error", lastErr)
		return fmt.Errorf("join group call: %w", lastErr)
	}
	s.mu.Lock()
	r := ref
	s.joined = &r
	s.mu.Unlock()
	s.logger.Info("joined voice chat", "chat_id", ref.ID, "call_id", call.ID)
	return nil
}

func (s *GotdSession) WriteAudio(pkt *rtp.Packet) error {
	if s.mode == ModeRTMP {
		return fmt.Errorf("RTMP mode does not accept RTP packets (audio is published by ffmpeg)")
	}
	s.mu.Lock()
	joined := s.joined != nil
	s.mu.Unlock()
	if !joined {
		return ErrNotConnected
	}
	return s.groupCall.WriteAudio(pkt)
}

func (s *GotdSession) Leave(ctx context.Context, ref player.ChatRef) error {
	s.joinMu.Lock()
	defer s.joinMu.Unlock()
	s.mu.Lock()
	if s.joined == nil || s.joined.ID != ref.ID {
		s.mu.Unlock()
		return nil
	}
	mode := s.mode
	pubCall := s.pubCall
	pubCreated := s.pubCreated
	s.joined = nil
	s.pubURL = ""
	s.pubCall = nil
	s.pubCreated = false
	s.mu.Unlock()

	if mode == ModeRTMP {
		// The ffmpeg publisher has already been stopped by Publish
		// returning. Only discard the call if we created it.
		if pubCreated && pubCall != nil {
			discardCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if _, err := s.client.API().PhoneDiscardGroupCall(discardCtx, pubCall); err != nil {
				return fmt.Errorf("discard RTMP group call: %w", err)
			}
		}
		s.logger.Info("left RTMP voice chat", "chat_id", ref.ID)
		return nil
	}

	leaveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := s.groupCall.Leave(leaveCtx); err != nil {
		return fmt.Errorf("leave group call: %w", err)
	}
	s.logger.Info("left voice chat", "chat_id", ref.ID)
	return nil
}

func (s *GotdSession) waitReady(ctx context.Context) error {
	if s.ready.get() {
		return nil
	}
	select {
	case <-s.readyCh:
		if s.ready.get() {
			return nil
		}
		if s.runErr != nil {
			return fmt.Errorf("%w: %v", ErrNotConnected, s.runErr)
		}
		return ErrNotConnected
	case <-ctx.Done():
		return fmt.Errorf("%w: %v", ErrNotConnected, ctx.Err())
	case <-time.After(45 * time.Second):
		return ErrNotConnected
	}
}

// resolveChannel finds the supergroup/channel for a chat ref, by public
// username when available or by scanning recent dialogs.
func (s *GotdSession) resolveChannel(ctx context.Context, ref player.ChatRef) (*tg.Channel, error) {
	if ref.Username != "" {
		resolved, err := s.client.API().ContactsResolveUsername(ctx, &tg.ContactsResolveUsernameRequest{
			Username: strings.TrimPrefix(ref.Username, "@"),
		})
		if err != nil {
			return nil, fmt.Errorf("resolve username: %w", err)
		}
		for _, c := range resolved.Chats {
			if ch, ok := c.(*tg.Channel); ok {
				return ch, nil
			}
		}
		return nil, ErrChatNotFound
	}

	rawID := supergroupRawID(ref.ID)
	if rawID == 0 {
		return nil, fmt.Errorf("chat id %d is not a supergroup id", ref.ID)
	}
	return s.findChannelInDialogs(ctx, rawID)
}

// resolveGroupCall finds the active InputGroupCall for a chat ref.
func (s *GotdSession) resolveGroupCall(ctx context.Context, ref player.ChatRef) (*tg.InputGroupCall, error) {
	ch, err := s.resolveChannel(ctx, ref)
	if err != nil {
		return nil, err
	}
	return s.fullCall(ctx, ch)
}

func (s *GotdSession) fullCall(ctx context.Context, ch *tg.Channel) (*tg.InputGroupCall, error) {
	full, err := s.client.API().ChannelsGetFullChannel(ctx, &tg.InputChannel{
		ChannelID:  ch.ID,
		AccessHash: ch.AccessHash,
	})
	if err != nil {
		return nil, fmt.Errorf("get full channel: %w", err)
	}
	channelFull, ok := full.FullChat.(*tg.ChannelFull)
	if !ok {
		return nil, fmt.Errorf("unexpected full chat type %T", full.FullChat)
	}
	call, ok := channelFull.Call.(*tg.InputGroupCall)
	if !ok || call == nil {
		return nil, ErrNoActiveCall
	}
	return call, nil
}

func (s *GotdSession) findChannelInDialogs(ctx context.Context, rawID int64) (*tg.Channel, error) {
	res, err := s.client.API().MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
		Limit:      100,
		OffsetPeer: &tg.InputPeerEmpty{},
	})
	if err != nil {
		return nil, fmt.Errorf("get dialogs: %w", err)
	}
	var chats []tg.ChatClass
	switch r := res.(type) {
	case *tg.MessagesDialogs:
		chats = r.Chats
	case *tg.MessagesDialogsSlice:
		chats = r.Chats
	default:
		return nil, fmt.Errorf("unexpected dialogs type %T", res)
	}
	for _, c := range chats {
		if ch, ok := c.(*tg.Channel); ok && ch.ID == rawID {
			return ch, nil
		}
	}
	return nil, ErrChatNotFound
}

// supergroupRawID converts a Bot API supergroup id (-100<id>) to the raw
// MTProto channel id. Returns 0 for non-supergroup ids.
func supergroupRawID(botChatID int64) int64 {
	if botChatID < -1000000000000 {
		return -(botChatID) - 1000000000000
	}
	return 0
}

// slogGotdLogger adapts slog to gotd/log.Logger (levels intentionally
// share slog's numeric values).
type slogGotdLogger struct{ logger *slog.Logger }

func (a slogGotdLogger) Enabled(ctx context.Context, level gotdlog.Level) bool {
	return a.logger.Enabled(ctx, slog.Level(level))
}

func (a slogGotdLogger) Log(ctx context.Context, level gotdlog.Level, msg string, attrs ...gotdlog.Attr) {
	args := make([]any, 0, len(attrs)*2)
	for _, attr := range attrs {
		args = append(args, attr.Key, attr.Value.Any())
	}
	a.logger.Log(ctx, slog.Level(level), msg, args...)
}
