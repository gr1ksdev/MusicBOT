package bot

import (
	"fmt"
	"strings"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"

	"musicbot/internal/player"
)

// /richplayer is a TEST command: it sends a one-off Rich Message
// (Bot API sendRichMessage) snapshot of the current player state, in
// the layout approved from the mockup — cover photo block, heading
// title, progress, requester/source, collapsible queue and the usual
// colored controls as reply_markup. It does not replace the regular
// panel and is not refreshed by the ticker/render path; each command
// sends a fresh snapshot message. The control and queue buttons reuse
// the existing "controls <action> <chatID> [entryID]" callbacks, so
// they act on the real player through handleCallback.

func (s *Service) handleRichPlayer(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /richplayer num supergrupo. 🎧")
	}
	snap, _ := s.players.Snapshot(ref)
	snap.ChatID = ref.ID
	if err := s.sendRichPlayer(snap); err != nil {
		s.logger.Warn("rich player test failed", "chat_id", ref.ID, "error", err)
		return s.reply(ctx, "❌ O player Rich de teste falhou: "+err.Error())
	}
	return nil
}

// sendRichPlayer sends the rich snapshot; if Telegram rejects it and
// the message carried a cover photo (bad/expired thumbnail URL is the
// likely cause), it retries once without the photo block.
func (s *Service) sendRichPlayer(snap player.Snapshot) error {
	msg, markup := richPlayerMessage(snap, true)
	err := s.richSend(snap.ChatID, msg, markup)
	if err == nil {
		return nil
	}
	if !richHasPhoto(msg) {
		return err
	}
	s.logger.Warn("rich player rejected with cover, retrying without photo",
		"chat_id", snap.ChatID, "error", err)
	msg, markup = richPlayerMessage(snap, false)
	return s.richSend(snap.ChatID, msg, markup)
}

// richSend is the sendRichMessage call, indirected through a field so
// tests can substitute a fake sender.
func (s *Service) richSend(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
	if s.richSender != nil {
		return s.richSender(chatID, msg, markup)
	}
	opts := &gotgbot.SendRichMessageOpts{}
	if markup != nil {
		opts.ReplyMarkup = *markup
	}
	_, err := s.bot.SendRichMessage(chatID, msg, opts)
	return err
}

func richHasPhoto(msg gotgbot.InputRichMessage) bool {
	for _, b := range msg.Blocks {
		if _, ok := b.(gotgbot.InputRichBlockPhoto); ok {
			return true
		}
	}
	return false
}

func richText(s string) gotgbot.RichText { return gotgbot.RichTextString(s) }

func richPara(parts ...gotgbot.RichText) gotgbot.InputRichBlockParagraph {
	if len(parts) == 1 {
		return gotgbot.InputRichBlockParagraph{Text: parts[0]}
	}
	return gotgbot.InputRichBlockParagraph{Text: gotgbot.RichTextArray(parts)}
}

// richPlayerMessage builds the rich blocks + controls markup for a
// snapshot. withCover=false omits the photo block (retry path).
func richPlayerMessage(snap player.Snapshot, withCover bool) (gotgbot.InputRichMessage, *gotgbot.InlineKeyboardMarkup) {
	title := snap.CurrentTitle
	if snap.Current != nil && snap.Current.Title != "" {
		title = snap.Current.Title
	}
	playing := title != "" || snap.Current != nil

	var blocks []gotgbot.InputRichBlock

	if !playing {
		blocks = append(blocks,
			gotgbot.InputRichBlockSectionHeading{Text: richText("🎵 Music Bot"), Size: 2},
			richPara(richText("Nada tocando no momento. Use /play <música>.")),
		)
		if len(snap.Queue) > 0 {
			blocks = append(blocks, richQueueBlock(snap))
		}
		blocks = append(blocks, gotgbot.InputRichBlockFooter{
			Text: richText("Player Rich (teste) — snapshot do /richplayer"),
		})
		return gotgbot.InputRichMessage{Blocks: blocks}, nil
	}

	thumb := snap.CurrentThumbURL
	if thumb == "" && snap.Current != nil {
		thumb = snap.Current.ThumbnailURL
	}
	if withCover && (strings.HasPrefix(thumb, "https://") || strings.HasPrefix(thumb, "http://")) {
		blocks = append(blocks, gotgbot.InputRichBlockPhoto{
			Photo: gotgbot.InputMediaPhoto{Media: gotgbot.InputFileByURL(thumb)},
		})
	}

	status := "▶ Tocando agora"
	switch {
	case snap.Paused:
		status = "⏸ Pausado"
	case snap.State == player.StatePreparing:
		status = "⏳ Preparando..."
	case snap.WaitingForVC:
		status = "⏳ Aguardando voice chat"
	}
	blocks = append(blocks, richPara(gotgbot.RichTextBold{Text: richText(status)}))

	heading := truncateRunes(title, 140)
	var headingText gotgbot.RichText = richText(heading)
	if snap.CurrentWebpageURL != "" {
		headingText = gotgbot.RichTextUrl{Text: richText(heading), Url: snap.CurrentWebpageURL}
	}
	blocks = append(blocks, gotgbot.InputRichBlockSectionHeading{Text: headingText, Size: 2})

	if snap.CurrentArtist != "" {
		blocks = append(blocks, richPara(gotgbot.RichTextItalic{
			Text: richText(truncateRunes(snap.CurrentArtist, 80)),
		}))
	}

	if snap.Current != nil && snap.Current.Duration > 0 {
		pos := snap.Position
		if pos < 0 {
			pos = 0
		}
		if pos > snap.Current.Duration {
			pos = snap.Current.Duration
		}
		blocks = append(blocks, richPara(richText(fmt.Sprintf("%s\n%s / %s",
			richProgressBar(pos, snap.Current.Duration),
			formatDuration(pos), formatDuration(snap.Current.Duration)))))
	}

	var meta []string
	if snap.Current != nil && snap.Current.RequestedByName != "" {
		meta = append(meta, "Pedido por "+snap.Current.RequestedByName)
	}
	if src := richSourceLabel(snap); src != "" {
		meta = append(meta, "Fonte: "+src)
	}
	if snap.Loop {
		meta = append(meta, "🔁 loop ligado")
	}
	if len(meta) > 0 {
		blocks = append(blocks, richPara(richText(strings.Join(meta, " · "))))
	}

	if len(snap.Queue) > 0 {
		blocks = append(blocks, gotgbot.InputRichBlockDivider{})
		blocks = append(blocks, richQueueBlock(snap))
	}

	blocks = append(blocks, gotgbot.InputRichBlockFooter{
		Text: richText("Player Rich (teste) — snapshot do /richplayer, não atualiza sozinho"),
	})

	svc := &Service{}
	markup := svc.panelKeyboard(snap, snap.Generation, "player")
	return gotgbot.InputRichMessage{Blocks: blocks}, &markup
}

// richQueueBlock renders the queue as a collapsible details block;
// each track is a list item with title/artist/duration and play-now /
// delete buttons wired to the existing controls callbacks.
func richQueueBlock(snap player.Snapshot) gotgbot.InputRichBlockDetails {
	cbID := func(action string, entryID int64) string {
		return fmt.Sprintf("controls %s %d %d", action, snap.ChatID, entryID)
	}
	items := make([]gotgbot.InputRichBlockListItem, 0, queueButtonLimit)
	for i, e := range snap.Queue {
		if i >= queueButtonLimit {
			break
		}
		line := truncateRunes(e.Title, 80)
		if e.Artist != "" {
			line += " — " + truncateRunes(e.Artist, 40)
		}
		if d := formatDuration(e.DurationEstimate); d != "" {
			line += " · " + d
		}
		var text gotgbot.RichText = richText(line)
		if e.WebpageURL != "" {
			text = gotgbot.RichTextUrl{Text: richText(line), Url: e.WebpageURL}
		}
		items = append(items, gotgbot.InputRichBlockListItem{
			Value: int64(i + 1),
			Type:  "1",
			Blocks: []gotgbot.InputRichBlock{
				gotgbot.InputRichBlockParagraph{Text: text},
				gotgbot.InputRichBlockButtons{Buttons: []gotgbot.RichMessageButton{
					{Text: richText("▷ Tocar agora"), Style: btnGreen, CallbackData: cbID("playnow", e.ID)},
					{Text: richText("🗑 Remover"), Style: btnRed, CallbackData: cbID("del", e.ID)},
				}},
			},
		})
	}
	summary := fmt.Sprintf("A seguir · %d faixa(s)", len(snap.Queue))
	if len(snap.Queue) > queueButtonLimit {
		summary += fmt.Sprintf(" (mostrando %d)", queueButtonLimit)
	}
	return gotgbot.InputRichBlockDetails{
		Summary: gotgbot.RichTextBold{Text: richText(summary)},
		Blocks:  []gotgbot.InputRichBlock{gotgbot.InputRichBlockList{Items: items}},
		IsOpen:  true,
	}
}

func richSourceLabel(snap player.Snapshot) string {
	if strings.Contains(snap.CurrentWebpageURL, "youtube.") ||
		strings.Contains(snap.CurrentWebpageURL, "youtu.be") {
		return "YouTube"
	}
	if snap.Current == nil {
		return ""
	}
	switch snap.Current.Source {
	case "fallen":
		return "Fallen/OneGrab"
	case "typetube":
		return "TypeTube"
	default:
		return snap.Current.Source
	}
}

// richProgressBar is the character progress bar (Rich Messages have no
// native progress block), wider than the panel's 10-cell bar.
func richProgressBar(pos, total time.Duration) string {
	if total <= 0 {
		return ""
	}
	const cells = 20
	filled := int(pos * time.Duration(cells) / total)
	if filled < 0 {
		filled = 0
	}
	if filled > cells {
		filled = cells
	}
	return strings.Repeat("▰", filled) + strings.Repeat("▱", cells-filled)
}
