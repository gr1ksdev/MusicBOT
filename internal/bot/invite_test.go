package bot

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"

	"musicbot/internal/assistant"
)

type fakeInviteAPI struct {
	member     gotgbot.ChatMember
	memberErr  error
	link       *gotgbot.ChatInviteLink
	linkErr    error
	linkOpts   *gotgbot.CreateChatInviteLinkOpts
	sent       []string
	createCall int
}

func (f *fakeInviteAPI) GetChatMemberWithContext(context.Context, int64, int64, *gotgbot.GetChatMemberOpts) (gotgbot.ChatMember, error) {
	return f.member, f.memberErr
}

func (f *fakeInviteAPI) CreateChatInviteLinkWithContext(_ context.Context, _ int64, opts *gotgbot.CreateChatInviteLinkOpts) (*gotgbot.ChatInviteLink, error) {
	f.createCall++
	f.linkOpts = opts
	return f.link, f.linkErr
}

func (f *fakeInviteAPI) SendMessageWithContext(_ context.Context, _ int64, text string, _ *gotgbot.SendMessageOpts) (*gotgbot.Message, error) {
	f.sent = append(f.sent, text)
	return &gotgbot.Message{}, nil
}

func testInviteHelper(api *fakeInviteAPI) *inviteHelper {
	return &inviteHelper{
		api:      api,
		botID:    99,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:      time.Now,
		notified: make(map[string]time.Time),
	}
}

func TestCreateInviteLinkAdminWithPermission(t *testing.T) {
	api := &fakeInviteAPI{
		member: gotgbot.ChatMemberAdministrator{CanInviteUsers: true},
		link:   &gotgbot.ChatInviteLink{InviteLink: "https://t.me/+hash"},
	}
	h := testInviteHelper(api)
	link, err := h.CreateInviteLink(context.Background(), -1001)
	if err != nil || link != "https://t.me/+hash" {
		t.Fatalf("link=%q err=%v", link, err)
	}
	if api.linkOpts.MemberLimit != 1 || api.linkOpts.ExpireDate <= time.Now().Unix() {
		t.Fatalf("link opts = %+v (want single-use, short-lived)", api.linkOpts)
	}
}

func TestCreateInviteLinkNoPermission(t *testing.T) {
	for name, member := range map[string]gotgbot.ChatMember{
		"member":            gotgbot.ChatMemberMember{},
		"admin sem convite": gotgbot.ChatMemberAdministrator{CanInviteUsers: false},
	} {
		t.Run(name, func(t *testing.T) {
			api := &fakeInviteAPI{member: member}
			h := testInviteHelper(api)
			_, err := h.CreateInviteLink(context.Background(), -1001)
			if !errors.Is(err, assistant.ErrNoInvitePermission) {
				t.Fatalf("err = %v", err)
			}
			if api.createCall != 0 {
				t.Fatal("must not create a link without permission")
			}
		})
	}
}

func TestNotifyInviteProblemCooldownAndText(t *testing.T) {
	api := &fakeInviteAPI{}
	h := testInviteHelper(api)
	now := time.Now()
	h.now = func() time.Time { return now }

	h.NotifyInviteProblem(context.Background(), -1001, assistant.InviteNoPermission, "tocai_assistente")
	h.NotifyInviteProblem(context.Background(), -1001, assistant.InviteNoPermission, "tocai_assistente")
	if len(api.sent) != 1 {
		t.Fatalf("sent = %d, want 1 (cooldown)", len(api.sent))
	}
	if !strings.Contains(api.sent[0], "convidar usuários pelo link") ||
		!strings.Contains(api.sent[0], "@tocai_assistente") {
		t.Fatalf("text = %q", api.sent[0])
	}

	now = now.Add(inviteNotifyCooldown + time.Second)
	h.NotifyInviteProblem(context.Background(), -1001, assistant.InviteNoPermission, "")
	if len(api.sent) != 2 {
		t.Fatalf("sent = %d, want 2 after cooldown", len(api.sent))
	}
	if strings.Contains(api.sent[1], "manualmente") {
		t.Fatalf("no username => no manual hint: %q", api.sent[1])
	}
}
