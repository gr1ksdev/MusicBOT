package assistant

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// --- fakes ---

type fakeIO struct {
	codes     []string
	passwords []string
	out       strings.Builder
}

func (f *fakeIO) Prompt(string) (string, error) {
	if len(f.codes) == 0 {
		return "", errors.New("no more code inputs")
	}
	v := f.codes[0]
	f.codes = f.codes[1:]
	return v, nil
}

func (f *fakeIO) Password(string) (string, error) {
	if len(f.passwords) == 0 {
		return "", errors.New("no more password inputs")
	}
	v := f.passwords[0]
	f.passwords = f.passwords[1:]
	return v, nil
}

func (f *fakeIO) Printf(format string, args ...any) {
	f.out.WriteString(format + "\n")
	_ = args
}

type fakeAuthSession struct {
	passwordCalls int
	startState    auth.State
}

func (s *fakeAuthSession) Start(context.Context) (auth.State, error) {
	if s.startState != nil {
		return s.startState, nil
	}
	return auth.WaitCode{Type: &tg.AuthSentCodeTypeApp{}}, nil
}

func (s *fakeAuthSession) Code(_ context.Context, code string) (auth.State, error) {
	if code == "12345" {
		return auth.WaitPassword{Hint: "dica"}, nil
	}
	return auth.WaitCode{Type: &tg.AuthSentCodeTypeApp{}}, tgerr.New(400, "PHONE_CODE_INVALID")
}

func (s *fakeAuthSession) Resend(context.Context, string) (auth.State, error) {
	return auth.WaitCode{Type: &tg.AuthSentCodeTypeSMS{}}, nil
}

func (s *fakeAuthSession) Password(context.Context, auth.PasswordHashFunc) (auth.State, error) {
	s.passwordCalls++
	if s.passwordCalls == 1 {
		return auth.WaitPassword{}, auth.ErrPasswordInvalid
	}
	return auth.Ready{}, nil
}

func (s *fakeAuthSession) SetEmail(context.Context, string) (auth.State, error) {
	return auth.WaitEmailCode{Pattern: "a**@g***.com"}, nil
}

func (s *fakeAuthSession) EmailCode(context.Context, string) (auth.State, error) {
	return auth.Ready{}, nil
}

// --- tests ---

func TestDriveAuthSessionPhoneCodeAnd2FAWithRetries(t *testing.T) {
	io := &fakeIO{
		codes:     []string{"00000", "12345"},  // wrong code, then right code
		passwords: []string{"wrong", "secret"}, // wrong 2FA, then right 2FA
	}
	sess := &fakeAuthSession{}

	if err := driveAuthSession(context.Background(), sess, io, nil); err != nil {
		t.Fatalf("driveAuthSession: %v", err)
	}
	out := io.out.String()
	if !strings.Contains(out, "Wrong code") {
		t.Errorf("expected wrong-code feedback, got:\n%s", out)
	}
	if !strings.Contains(out, "Wrong 2FA password") {
		t.Errorf("expected wrong-password feedback, got:\n%s", out)
	}
	if !strings.Contains(out, "login OK") {
		t.Errorf("expected success message, got:\n%s", out)
	}
	if len(io.codes) != 0 || len(io.passwords) != 0 {
		t.Errorf("inputs not fully consumed: codes=%v passwords=%v", io.codes, io.passwords)
	}
}

func TestDriveAuthSessionUnregisteredNumber(t *testing.T) {
	io := &fakeIO{}
	sess := &fakeAuthSession{startState: auth.WaitRegistration{}}

	err := driveAuthSession(context.Background(), sess, io, nil)
	if err == nil || !strings.Contains(err.Error(), "not registered") {
		t.Fatalf("expected not-registered error, got %v", err)
	}
}

func TestValidPhoneAndNormalize(t *testing.T) {
	if got := normalizePhone("+55 11 99999-9999"); got != "+5511999999999" {
		t.Errorf("normalizePhone = %q", got)
	}
	if !validPhone("+5511999999999") {
		t.Error("expected +5511999999999 to be valid")
	}
	if validPhone("abc") {
		t.Error("expected abc to be invalid")
	}
	if validPhone("+55 11") {
		t.Error("expected short number to be invalid after normalization path")
	}
}
