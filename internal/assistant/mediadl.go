package assistant

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/gotd/td/tg"

	"musicbot/internal/music"
	"musicbot/internal/player"
)

// maxMessageMediaBytes caps a Telegram message download, consistent
// with the FallenAPI HTTP download limit.
const maxMessageMediaBytes = 256 << 20 // 256 MiB

// DownloadMessageMedia implements music.TelegramMediaDownloader: it
// fetches the document attached to a t.me message link through the
// assistant account. The FallenAPI/OneGrab cdnurl commonly points at a
// message in a Telegram channel, so this is the primary download path
// in practice. Errors never embed the link, so callers may log them
// (the music package still sanitizes before surfacing).
func (s *GotdSession) DownloadMessageMedia(ctx context.Context, link, destPath string) error {
	ref, ok := music.ParseTelegramMessageLink(link)
	if !ok {
		return fmt.Errorf("link de mensagem do Telegram não suportado")
	}

	// Prepare runs before the join; the assistant connects at startup
	// in its own goroutine. Wait briefly for it instead of failing the
	// first track, but never hang the queue: on timeout the caller
	// falls back to the reserve provider.
	readyCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err := s.waitReady(readyCtx)
	cancel()
	if err != nil {
		return ErrNotConnected
	}

	ch, err := s.resolveMessageChannel(ctx, ref)
	if err != nil {
		return err
	}

	res, err := s.client.API().ChannelsGetMessages(ctx, &tg.ChannelsGetMessagesRequest{
		Channel: &tg.InputChannel{ChannelID: ch.ID, AccessHash: ch.AccessHash},
		ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: ref.MessageID}},
	})
	if err != nil {
		return fmt.Errorf("buscar mensagem do canal: %w", err)
	}
	doc, err := documentFromMessages(res, ref.MessageID)
	if err != nil {
		return err
	}
	if doc.Size > maxMessageMediaBytes {
		return fmt.Errorf("mídia da mensagem grande demais (%d bytes)", doc.Size)
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("criar arquivo de download: %w", err)
	}
	location := &tg.InputDocumentFileLocation{
		ID:            doc.ID,
		AccessHash:    doc.AccessHash,
		FileReference: doc.FileReference,
		ThumbSize:     "",
	}
	_, dlErr := s.client.Downloader().
		Download(s.client.API(), location).
		WithThreads(4).
		Stream(ctx, f)
	closeErr := f.Close()
	if dlErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("baixar mídia da mensagem: %w", dlErr)
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("fechar arquivo de download: %w", closeErr)
	}
	if st, err := os.Stat(destPath); err != nil || st.Size() <= 0 || st.Size() > maxMessageMediaBytes {
		_ = os.Remove(destPath)
		return fmt.Errorf("mídia da mensagem vazia ou grande demais")
	}
	s.logger.Info("mídia de mensagem do Telegram baixada", "channel_id", ch.ID, "message_id", ref.MessageID, "mime_type", doc.MimeType)
	return nil
}

func (s *GotdSession) resolveMessageChannel(ctx context.Context, ref music.TelegramMessageRef) (*tg.Channel, error) {
	if ref.Username != "" {
		return s.resolveChannel(ctx, player.ChatRef{Username: ref.Username})
	}
	// t.me/c/<id>/... carries no access hash; the channel must be in
	// the assistant's dialogs (i.e. the assistant joined it).
	return s.findChannelInDialogs(ctx, ref.ChannelID)
}

func documentFromMessages(res tg.MessagesMessagesClass, messageID int) (*tg.Document, error) {
	var messages []tg.MessageClass
	switch r := res.(type) {
	case *tg.MessagesChannelMessages:
		messages = r.Messages
	case *tg.MessagesMessages:
		messages = r.Messages
	case *tg.MessagesMessagesSlice:
		messages = r.Messages
	default:
		return nil, fmt.Errorf("resposta inesperada ao buscar mensagem: %T", res)
	}
	for _, m := range messages {
		msg, ok := m.(*tg.Message)
		if !ok || msg.ID != messageID {
			continue
		}
		media, ok := msg.Media.(*tg.MessageMediaDocument)
		if !ok {
			return nil, fmt.Errorf("mensagem sem documento de mídia")
		}
		doc, ok := media.Document.(*tg.Document)
		if !ok || doc == nil {
			return nil, fmt.Errorf("mensagem sem documento válido")
		}
		return doc, nil
	}
	return nil, fmt.Errorf("mensagem não encontrada no canal (assistente precisa ter acesso a ele)")
}
