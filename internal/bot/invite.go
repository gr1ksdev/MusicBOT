package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"

	"musicbot/internal/assistant"
)

// inviteBotAPI is the slice of the Bot API the invite helper needs
// (faked in tests).
type inviteBotAPI interface {
	GetChatMemberWithContext(ctx context.Context, chatId int64, userId int64, opts *gotgbot.GetChatMemberOpts) (gotgbot.ChatMember, error)
	CreateChatInviteLinkWithContext(ctx context.Context, chatId int64, opts *gotgbot.CreateChatInviteLinkOpts) (*gotgbot.ChatInviteLink, error)
	SendMessageWithContext(ctx context.Context, chatId int64, text string, opts *gotgbot.SendMessageOpts) (*gotgbot.Message, error)
}

// inviteHelper implements assistant.InviteHelper with the Bot API:
// it checks the bot's own admin rights, creates a single-use invite
// link for the assistant account, and explains in the chat (once per
// cooldown window) when that is not possible.
type inviteHelper struct {
	api    inviteBotAPI
	botID  int64
	logger *slog.Logger
	now    func() time.Time

	mu       sync.Mutex
	notified map[string]time.Time // chatID:problem -> last notice
}

const inviteNotifyCooldown = 10 * time.Minute

// NewInviteHelper builds the helper the assistant sessions use to
// enter groups they are not members of yet.
func NewInviteHelper(b *gotgbot.Bot, logger *slog.Logger) assistant.InviteHelper {
	if logger == nil {
		logger = slog.Default()
	}
	return &inviteHelper{
		api:      b,
		botID:    b.Id,
		logger:   logger,
		now:      time.Now,
		notified: make(map[string]time.Time),
	}
}

// CreateInviteLink verifies the bot is an admin with can_invite_users
// before creating anything; without that right it returns
// assistant.ErrNoInvitePermission. The link is single-use
// (member_limit=1) and expires in 10 minutes.
func (h *inviteHelper) CreateInviteLink(ctx context.Context, chatID int64) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	member, err := h.api.GetChatMemberWithContext(ctx, chatID, h.botID, nil)
	if err != nil {
		return "", fmt.Errorf("get bot chat member: %w", err)
	}
	merged := member.MergeChatMember()
	canInvite := merged.Status == "creator" ||
		(merged.Status == "administrator" && merged.CanInviteUsers)
	if !canInvite {
		return "", assistant.ErrNoInvitePermission
	}

	link, err := h.api.CreateChatInviteLinkWithContext(ctx, chatID, &gotgbot.CreateChatInviteLinkOpts{
		Name:        "assistente de música",
		ExpireDate:  h.now().Add(10 * time.Minute).Unix(),
		MemberLimit: 1,
	})
	if err != nil {
		if isNoRightsError(err) {
			return "", assistant.ErrNoInvitePermission
		}
		return "", fmt.Errorf("create invite link: %w", err)
	}
	if link == nil || link.InviteLink == "" {
		return "", errors.New("create invite link: empty link returned")
	}
	return link.InviteLink, nil
}

func isNoRightsError(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not enough rights") ||
		strings.Contains(msg, "chat_admin_required") ||
		strings.Contains(msg, "need administrator rights")
}

// NotifyInviteProblem sends the plain-Portuguese explanation, at
// most once per chat+problem per cooldown window.
func (h *inviteHelper) NotifyInviteProblem(ctx context.Context, chatID int64, problem assistant.InviteProblem, assistantUsername string) {
	key := fmt.Sprintf("%d:%d", chatID, problem)
	h.mu.Lock()
	if last, ok := h.notified[key]; ok && h.now().Sub(last) < inviteNotifyCooldown {
		h.mu.Unlock()
		return
	}
	h.notified[key] = h.now()
	h.mu.Unlock()

	text := inviteProblemText(problem, assistantUsername)
	sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := h.api.SendMessageWithContext(sendCtx, chatID, text, nil); err != nil {
		h.logger.Warn("não consegui avisar o grupo sobre o convite da assistente",
			"chat_id", chatID, "error", err)
	}
}

func inviteProblemText(problem assistant.InviteProblem, assistantUsername string) string {
	manual := ""
	if assistantUsername != "" {
		manual = "\nOu adicionem a conta assistente manualmente: @" +
			strings.TrimPrefix(assistantUsername, "@")
	}
	switch problem {
	case assistant.InviteNoPermission:
		return "🎵 Minha conta assistente ainda não está neste grupo.\n" +
			"Preciso ser admin com a permissão de convidar usuários pelo link pra trazê-la automaticamente — aí é só dar /resume." +
			manual
	case assistant.InviteApprovalPending:
		return "🎵 Pedi pra minha conta assistente entrar neste grupo e o pedido está aguardando aprovação de um admin.\n" +
			"Assim que aprovarem, é só dar /resume — a música continua na fila."
	default:
		return "🎵 Não consegui trazer minha conta assistente pra este grupo agora.\n" +
			"Confiram se ela não está banida daqui e tentem /resume de novo daqui a pouco." +
			manual
	}
}
