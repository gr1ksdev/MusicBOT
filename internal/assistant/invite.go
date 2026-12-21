package assistant

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"musicbot/internal/player"
)

// InviteProblem classifies why the assistant could not be brought
// into a group automatically, so the bot layer can explain it in the
// chat in plain Portuguese (never a raw error).
type InviteProblem int

const (
	// InviteNoPermission: the bot is not an admin with the
	// can_invite_users right, so it cannot create an invite link.
	InviteNoPermission InviteProblem = iota
	// InviteFailed: the invite attempt failed for another reason
	// (link refused, account banned, flood, ...).
	InviteFailed
	// InviteApprovalPending: the group requires admin approval for
	// new members; the join request was sent and is pending.
	InviteApprovalPending
)

// ErrNoInvitePermission is returned by InviteHelper.CreateInviteLink
// when the bot lacks admin + can_invite_users in the chat.
var ErrNoInvitePermission = errors.New("bot is not an admin with invite-users permission in this group")

// ErrInviteApprovalPending means the assistant's join request is
// waiting for a group admin to approve it.
var ErrInviteApprovalPending = errors.New("assistant join request pending admin approval")

// InviteHelper is the Bot API side of bringing the assistant account
// into a group it is not a member of yet. It is implemented by the
// bot layer (internal/bot) and injected through GotdConfig, so this
// package never talks to the Bot API itself.
//
// CreateInviteLink checks the bot's own admin rights first and only
// then creates a single-use, short-lived invite link; it returns
// ErrNoInvitePermission (without creating anything) when the bot is
// not an admin with can_invite_users.
//
// NotifyInviteProblem tells the group what happened, at most once
// per episode (the implementation owns the anti-spam cooldown).
// assistantUsername may be empty.
type InviteHelper interface {
	CreateInviteLink(ctx context.Context, chatID int64) (string, error)
	NotifyInviteProblem(ctx context.Context, chatID int64, problem InviteProblem, assistantUsername string)
}

// Test seams (nil = real MTProto calls).
type inviteOps struct {
	resolveChannel func(ctx context.Context, ref player.ChatRef) (*tg.Channel, error)
	fullCall       func(ctx context.Context, ch *tg.Channel) (*tg.InputGroupCall, error)
	importInvite   func(ctx context.Context, hash string) error
	joinChannel    func(ctx context.Context, ch *tg.Channel) error
}

func (s *GotdSession) ops() inviteOps {
	ops := inviteOps{
		resolveChannel: s.resolveChannel,
		fullCall:       s.fullCall,
		importInvite: func(ctx context.Context, hash string) error {
			_, err := s.client.API().MessagesImportChatInvite(ctx, hash)
			return err
		},
		joinChannel: func(ctx context.Context, ch *tg.Channel) error {
			_, err := s.client.API().ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{
				Channel: &tg.InputChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
			})
			return err
		},
	}
	if s.testOps != nil {
		if s.testOps.resolveChannel != nil {
			ops.resolveChannel = s.testOps.resolveChannel
		}
		if s.testOps.fullCall != nil {
			ops.fullCall = s.testOps.fullCall
		}
		if s.testOps.importInvite != nil {
			ops.importInvite = s.testOps.importInvite
		}
		if s.testOps.joinChannel != nil {
			ops.joinChannel = s.testOps.joinChannel
		}
	}
	return ops
}

func (s *GotdSession) assistantUsername() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.self == nil {
		return ""
	}
	return s.self.Username
}

// resolveGroupCall finds the active InputGroupCall for a chat ref.
// When the assistant account is not a member of the group yet, it
// tries to bring itself in once — public group: join by username
// directly; private group: single-use invite link created by the
// bot (admin + can_invite_users required) imported via MTProto —
// then resolves again. If that is not possible, the group gets a
// clear message (via the InviteHelper) and the join fails visibly,
// with the track staying queued for /resume.
func (s *GotdSession) resolveGroupCall(ctx context.Context, ref player.ChatRef) (*tg.InputGroupCall, error) {
	ops := s.ops()
	ch, err := ops.resolveChannel(ctx, ref)
	if err == nil && !ch.Left {
		return ops.fullCall(ctx, ch)
	}
	if err != nil && !errors.Is(err, ErrChatNotFound) {
		return nil, err
	}

	// Assistant is not in the group (private: not in dialogs;
	// public: resolved but Left).
	if err := s.ensureInChat(ctx, ref, ch, ops); err != nil {
		return nil, err
	}

	ch, err = ops.resolveChannel(ctx, ref)
	if err != nil {
		s.logger.Warn("assistente entrou no grupo mas o grupo não resolveu", "chat_id", ref.ID, "error", err)
		return nil, err
	}
	if ch.Left {
		return nil, ErrChatNotFound
	}
	return ops.fullCall(ctx, ch)
}

// ensureInChat makes one attempt to join the group. ch is the
// resolved channel when the group is public (nil for private).
func (s *GotdSession) ensureInChat(ctx context.Context, ref player.ChatRef, ch *tg.Channel, ops inviteOps) error {
	// Public group: the assistant can walk in by itself, no bot
	// permission involved.
	if ch != nil && ch.Left {
		err := ops.joinChannel(ctx, ch)
		if err == nil || tgerr.Is(err, "USER_ALREADY_PARTICIPANT") {
			s.logger.Info("conta assistente entrou no grupo público", "chat_id", ref.ID)
			return nil
		}
		if tgerr.Is(err, "INVITE_REQUEST_SENT") {
			return s.inviteProblem(ctx, ref, InviteApprovalPending, ErrInviteApprovalPending)
		}
		s.logger.Warn("assistente não conseguiu entrar no grupo público; tentando convite do bot",
			"chat_id", ref.ID, "error", err)
		// Fall through to the invite-link path (e.g. join-by-username
		// restricted but invites allowed).
	}

	if s.inviteHelper == nil {
		return ErrChatNotFound
	}
	link, err := s.inviteHelper.CreateInviteLink(ctx, ref.ID)
	if err != nil {
		if errors.Is(err, ErrNoInvitePermission) {
			return s.inviteProblem(ctx, ref, InviteNoPermission,
				fmt.Errorf("%w: %w", ErrChatNotFound, ErrNoInvitePermission))
		}
		s.logger.Warn("bot não conseguiu criar link de convite pra assistente", "chat_id", ref.ID, "error", err)
		return s.inviteProblem(ctx, ref, InviteFailed,
			fmt.Errorf("%w: create invite link: %v", ErrChatNotFound, err))
	}
	hash := inviteHash(link)
	if hash == "" {
		s.logger.Warn("link de convite em formato inesperado", "chat_id", ref.ID)
		return s.inviteProblem(ctx, ref, InviteFailed,
			fmt.Errorf("%w: unexpected invite link format", ErrChatNotFound))
	}
	// Never log the link/hash: it is a credential while valid.
	if err := ops.importInvite(ctx, hash); err != nil {
		if tgerr.Is(err, "USER_ALREADY_PARTICIPANT") {
			return nil
		}
		if tgerr.Is(err, "INVITE_REQUEST_SENT") {
			return s.inviteProblem(ctx, ref, InviteApprovalPending, ErrInviteApprovalPending)
		}
		s.logger.Warn("assistente não conseguiu entrar pelo link de convite", "chat_id", ref.ID, "error", err)
		return s.inviteProblem(ctx, ref, InviteFailed,
			fmt.Errorf("%w: import invite: %v", ErrChatNotFound, err))
	}
	s.logger.Info("conta assistente entrou no grupo pelo convite do bot", "chat_id", ref.ID)
	return nil
}

// inviteProblem notifies the group (helper owns the cooldown) and
// returns the join error to surface.
func (s *GotdSession) inviteProblem(ctx context.Context, ref player.ChatRef, problem InviteProblem, err error) error {
	if s.inviteHelper != nil {
		s.inviteHelper.NotifyInviteProblem(ctx, ref.ID, problem, s.assistantUsername())
	}
	return err
}

// inviteHash extracts the hash from t.me/+HASH and
// t.me/joinchat/HASH links.
func inviteHash(link string) string {
	link = strings.TrimSpace(link)
	for _, marker := range []string{"t.me/+", "telegram.me/+", "t.me/joinchat/", "telegram.me/joinchat/"} {
		if i := strings.Index(link, marker); i >= 0 {
			hash := link[i+len(marker):]
			if j := strings.IndexAny(hash, "/?#"); j >= 0 {
				hash = hash[:j]
			}
			return hash
		}
	}
	return ""
}
