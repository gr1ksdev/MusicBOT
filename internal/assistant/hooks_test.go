package assistant

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDriveAuthSessionReportsStepsWithoutSecrets(t *testing.T) {
	io := &fakeIO{codes: []string{"12345"}, passwords: []string{"segredo"}}
	sess := &fakeAuthSession{}
	var steps []string
	onStep := func(step, hint string) {
		steps = append(steps, step+":"+hint)
		if strings.Contains(hint, "12345") || strings.Contains(hint, "segredo") {
			t.Errorf("hint leaks secret: step=%s hint=%q", step, hint)
		}
	}
	// fakeAuthSession: code 12345 -> WaitPassword{Hint:"dica"},
	// first password attempt fails, second succeeds.
	io.passwords = []string{"errada", "segredo"}
	if err := driveAuthSession(context.Background(), sess, io, onStep); err != nil {
		t.Fatalf("driveAuthSession: %v", err)
	}
	joined := strings.Join(steps, " ")
	for _, want := range []string{LoginStepCode, LoginStepPassword + ":dica", LoginStepDone} {
		if !strings.Contains(joined, want) {
			t.Errorf("steps %q missing %q", joined, want)
		}
	}
}

func TestGotdConfigLoginHooksWiring(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	sessionFile := filepath.Join(dir, "session.json")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sessionFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	io := &fakeIO{}
	s, err := NewGotd(GotdConfig{
		AppID:                123,
		AppHash:              "hash",
		SessionFile:          sessionFile,
		LoginIO:              io,
		OnLoginStep:          func(string, string) {},
		DisableTerminalLogin: true,
	}, nil)
	if err != nil {
		t.Fatalf("NewGotd: %v", err)
	}
	if !s.customIO || !s.disableTerm || s.onLoginStep == nil {
		t.Fatalf("hooks not wired: customIO=%v disableTerm=%v onStep=%v", s.customIO, s.disableTerm, s.onLoginStep != nil)
	}
	if s.Ready() || s.Self() != nil || s.RunError() != nil {
		t.Fatal("fresh session must not be ready/self/error")
	}
	select {
	case <-s.Done():
		t.Fatal("Done closed before Run")
	default:
	}
	// Existing session file tightened to 0600 at construction.
	st, err := os.Stat(sessionFile)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("session perm = %o, want 600", st.Mode().Perm())
	}
}

func TestGotdSessionParentDirCreatedPrivate(t *testing.T) {
	sessionFile := filepath.Join(t.TempDir(), "a", "b", "session.json")
	if _, err := NewGotd(GotdConfig{AppID: 1, AppHash: "h", SessionFile: sessionFile}, nil); err != nil {
		t.Fatalf("NewGotd: %v", err)
	}
	st, err := os.Stat(filepath.Dir(sessionFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("session dir perm = %o, want 700", st.Mode().Perm())
	}
}

func TestPhoneHelpersExported(t *testing.T) {
	if got := NormalizePhone("+55 11 99999-0000"); got != "+5511999990000" {
		t.Errorf("NormalizePhone = %q", got)
	}
	if !ValidPhone("+5511999990000") || ValidPhone("abc") {
		t.Error("ValidPhone mismatch")
	}
	masked := MaskPhone("+5511999990000")
	if strings.Contains(masked, "99999") || !strings.HasSuffix(masked, "00") {
		t.Errorf("MaskPhone = %q", masked)
	}
}
