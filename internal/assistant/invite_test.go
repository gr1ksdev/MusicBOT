package assistant

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"musicbot/internal/player"
)

type fakeInviteHelper struct {
	link      string
	linkErr   error
	linkCalls int
	problems  []InviteProblem
	usernames []string
}

func (f *fakeInviteHelper) CreateInviteLink(context.Context, int64) (string, error) {
	f.linkCalls++
	return f.link, f.linkErr
}

func (f *fakeInviteHelper) NotifyInviteProblem(_ context.Context, _ int64, p InviteProblem, username string) {
	f.problems = append(f.problems, p)
	f.usernames = append(f.usernames, username)
}

func inviteTestSession(helper InviteHelper) *GotdSession {
	return &GotdSession{
		logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		inviteHelper: helper,
		self:         &tg.User{ID: 42, Username: "tocai_assistente"},
	}
}

var testCall = &tg.InputGroupCall{ID: 7}

func TestResolveGroupCallMemberUnchanged(t *testing.T) {
	helper := &fakeInviteHelper{}
	s := inviteTestSession(helper)
	s.testOps = &inviteOps{
		resolveChannel: func(context.Context, player.ChatRef) (*tg.Channel, error) {
			return &tg.Channel{ID: 1}, nil
		},
		fullCall: func(context.Context, *tg.Channel) (*tg.InputGroupCall, error) { return testCall, nil },
	}
	call, err := s.resolveGroupCall(context.Background(), player.ChatRef{ID: -1001})
	if err != nil || call != testCall {
		t.Fatalf("call=%v err=%v", call, err)
	}
	if helper.linkCalls != 0 || len(helper.problems) != 0 {
		t.Fatalf("helper should not be touched for members: %+v", helper)
	}
}

func TestResolveGroupCallPrivateAutoInvite(t *testing.T) {
	helper := &fakeInviteHelper{link: "https://t.me/+AbC123hash"}
	s := inviteTestSession(helper)
	resolves := 0
	var importedHash string
	s.testOps = &inviteOps{
		resolveChannel: func(context.Context, player.ChatRef) (*tg.Channel, error) {
			resolves++
			if resolves == 1 {
				return nil, ErrChatNotFound
			}
			return &tg.Channel{ID: 1}, nil
		},
		fullCall: func(context.Context, *tg.Channel) (*tg.InputGroupCall, error) { return testCall, nil },
		importInvite: func(_ context.Context, hash string) error {
			importedHash = hash
			return nil
		},
	}
	call, err := s.resolveGroupCall(context.Background(), player.ChatRef{ID: -1001})
	if err != nil || call != testCall {
		t.Fatalf("call=%v err=%v", call, err)
	}
	if importedHash != "AbC123hash" {
		t.Fatalf("imported hash = %q", importedHash)
	}
	if helper.linkCalls != 1 || len(helper.problems) != 0 {
		t.Fatalf("helper = %+v", helper)
	}
}

func TestResolveGroupCallNoPermissionNotifies(t *testing.T) {
	helper := &fakeInviteHelper{linkErr: ErrNoInvitePermission}
	s := inviteTestSession(helper)
	s.testOps = &inviteOps{
		resolveChannel: func(context.Context, player.ChatRef) (*tg.Channel, error) {
			return nil, ErrChatNotFound
		},
		importInvite: func(context.Context, string) error {
			t.Fatal("must not import without a link")
			return nil
		},
	}
	_, err := s.resolveGroupCall(context.Background(), player.ChatRef{ID: -1001})
	if !errors.Is(err, ErrChatNotFound) || !errors.Is(err, ErrNoInvitePermission) {
		t.Fatalf("err = %v", err)
	}
	if len(helper.problems) != 1 || helper.problems[0] != InviteNoPermission {
		t.Fatalf("problems = %v", helper.problems)
	}
	if helper.usernames[0] != "tocai_assistente" {
		t.Fatalf("username = %q", helper.usernames[0])
	}
}

func TestResolveGroupCallImportFailureNotifies(t *testing.T) {
	helper := &fakeInviteHelper{link: "https://t.me/joinchat/XyZ"}
	s := inviteTestSession(helper)
	s.testOps = &inviteOps{
		resolveChannel: func(context.Context, player.ChatRef) (*tg.Channel, error) {
			return nil, ErrChatNotFound
		},
		importInvite: func(context.Context, string) error {
			return tgerr.New(400, "USER_BANNED_IN_CHANNEL")
		},
	}
	_, err := s.resolveGroupCall(context.Background(), player.ChatRef{ID: -1001})
	if !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("err = %v", err)
	}
	if len(helper.problems) != 1 || helper.problems[0] != InviteFailed {
		t.Fatalf("problems = %v", helper.problems)
	}
}

func TestResolveGroupCallApprovalPending(t *testing.T) {
	helper := &fakeInviteHelper{link: "https://t.me/+hash"}
	s := inviteTestSession(helper)
	s.testOps = &inviteOps{
		resolveChannel: func(context.Context, player.ChatRef) (*tg.Channel, error) {
			return nil, ErrChatNotFound
		},
		importInvite: func(context.Context, string) error {
			return tgerr.New(400, "INVITE_REQUEST_SENT")
		},
	}
	_, err := s.resolveGroupCall(context.Background(), player.ChatRef{ID: -1001})
	if !errors.Is(err, ErrInviteApprovalPending) {
		t.Fatalf("err = %v", err)
	}
	if len(helper.problems) != 1 || helper.problems[0] != InviteApprovalPending {
		t.Fatalf("problems = %v", helper.problems)
	}
}

func TestResolveGroupCallPublicJoinsByUsername(t *testing.T) {
	helper := &fakeInviteHelper{}
	s := inviteTestSession(helper)
	resolves := 0
	joined := false
	s.testOps = &inviteOps{
		resolveChannel: func(context.Context, player.ChatRef) (*tg.Channel, error) {
			resolves++
			return &tg.Channel{ID: 1, Left: resolves == 1}, nil
		},
		fullCall: func(context.Context, *tg.Channel) (*tg.InputGroupCall, error) { return testCall, nil },
		joinChannel: func(context.Context, *tg.Channel) error {
			joined = true
			return nil
		},
	}
	call, err := s.resolveGroupCall(context.Background(), player.ChatRef{ID: -1001, Username: "grupo"})
	if err != nil || call != testCall || !joined {
		t.Fatalf("call=%v err=%v joined=%v", call, err, joined)
	}
	if helper.linkCalls != 0 {
		t.Fatalf("public join must not need a bot invite link")
	}
}

func TestInviteHash(t *testing.T) {
	cases := map[string]string{
		"https://t.me/+AbC":          "AbC",
		"https://t.me/joinchat/XyZ":  "XyZ",
		"https://telegram.me/+AbC?x": "AbC",
		"https://example.com/+AbC":   "",
		"":                           "",
	}
	for link, want := range cases {
		if got := inviteHash(link); got != want {
			t.Errorf("inviteHash(%q) = %q, want %q", link, got, want)
		}
	}
}
