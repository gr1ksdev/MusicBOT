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
		return gotgbot.InputRichMessage{Blocks: blocks}, nil
	}

	thumb := snap.CurrentThumbURL
	if thumb == "" && snap.Current != nil {
		thumb = snap.Current.ThumbnailURL
	}
	thumb = richCoverURL(thumb, snap.CurrentWebpageURL)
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

	// No link on the heading: a linked heading renders blue and huge
	// in both clients (v1 screenshots). The source link lives in the
	// meta line below instead.
	blocks = append(blocks, gotgbot.InputRichBlockSectionHeading{
		Text: richText(truncateRunes(title, 90)), Size: 3,
	})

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
		blocks = append(blocks, richPara(richText(fmt.Sprintf("%s %s / %s",
			richProgressBar(pos, snap.Current.Duration),
			richClock(pos), richClock(snap.Current.Duration)))))
	}

	var meta []gotgbot.RichText
	addMeta := func(t gotgbot.RichText) {
		if len(meta) > 0 {
			meta = append(meta, richText(" · "))
		}
		meta = append(meta, t)
	}
	if snap.Current != nil && snap.Current.RequestedByName != "" {
		addMeta(richText("Pedido por " + snap.Current.RequestedByName))
	}
	if src := richSourceLabel(snap); src != "" {
		if snap.CurrentWebpageURL != "" {
			addMeta(gotgbot.RichTextArray{richText("Fonte: "),
				gotgbot.RichTextUrl{Text: richText(src), Url: snap.CurrentWebpageURL}})
		} else {
			addMeta(richText("Fonte: " + src))
		}
	}
	if snap.Loop {
		addMeta(richText("🔁 loop ligado"))
	}
	if len(meta) > 0 {
		blocks = append(blocks, richPara(meta...))
	}

	if len(snap.Queue) > 0 {
		blocks = append(blocks, gotgbot.InputRichBlockDivider{})
		blocks = append(blocks, richQueueBlock(snap))
	}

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
		line := truncateRunes(e.Title, 48)
		if e.Artist != "" {
			line += " — " + truncateRunes(e.Artist, 24)
		}
		if d := formatDuration(e.DurationEstimate); d != "" {
			line += " · " + d
		}
		// No link: linked queue titles rendered as giant blue
		// multi-line blocks in both clients (v1 screenshots).
		text := richText(line)
		items = append(items, gotgbot.InputRichBlockListItem{
			Value: int64(i + 1),
			Type:  "1",
			Blocks: []gotgbot.InputRichBlock{
				gotgbot.InputRichBlockParagraph{Text: text},
				gotgbot.InputRichBlockButtons{Buttons: []gotgbot.RichMessageButton{
					{Text: richText("▷ Tocar"), Style: btnGreen, CallbackData: cbID("playnow", e.ID)},
					{Text: richText("🗑 Remover"), Style: btnRed, CallbackData: cbID("del", e.ID)},
				}},
			},
		})
	}
	summary := fmt.Sprintf("A seguir · %d %s", len(snap.Queue), richFaixas(len(snap.Queue)))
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

// richProgressBar is the character progress bar (Rich Messages have
// no native progress block). It uses ● ━ ─, which render in both
// Telegram Desktop and Android; the v1 ▰▱ glyphs showed as tofu
// boxes in both clients (Gabriel's screenshots).
func richProgressBar(pos, total time.Duration) string {
	if total <= 0 {
		return ""
	}
	const cells = 16
	filled := int(pos * time.Duration(cells) / total)
	if filled < 0 {
		filled = 0
	}
	if filled > cells {
		filled = cells
	}
	if filled == cells {
		return strings.Repeat("━", cells-1) + "●"
	}
	return strings.Repeat("━", filled) + "●" + strings.Repeat("─", cells-filled-1)
}

// richClock formats a position/duration always showing a value:
// formatDuration returns "" for 0, which made the elapsed time
// vanish at the start of a track (" / 2:38" in the v1 screenshots).
func richClock(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	if s := formatDuration(d); s != "" {
		return s
	}
	return "0:00"
}

func richFaixas(n int) string {
	if n == 1 {
		return "faixa"
	}
	return "faixas"
}

// richCoverURL upgrades small YouTube thumbnails to hqdefault
// (480x360) and derives one from the watch URL when no thumbnail is
// known. maxresdefault is avoided: it 404s on many videos, which
// would cost the cover entirely via the no-photo retry.
func richCoverURL(thumb, webpage string) string {
	for _, small := range []string{"/default.jpg", "/mqdefault.jpg", "/sddefault.jpg"} {
		if strings.HasSuffix(thumb, small) {
			return strings.TrimSuffix(thumb, small) + "/hqdefault.jpg"
		}
	}
	if thumb != "" {
		return thumb
	}
	if id := youtubeVideoID(webpage); id != "" {
		return "https://i.ytimg.com/vi/" + id + "/hqdefault.jpg"
	}
	return ""
}

func youtubeVideoID(u string) string {
	for _, marker := range []string{"youtube.com/watch?v=", "youtu.be/", "youtube.com/shorts/"} {
		if i := strings.Index(u, marker); i >= 0 {
			rest := u[i+len(marker):]
			if j := strings.IndexAny(rest, "&#?/"); j >= 0 {
				rest = rest[:j]
			}
			return rest
		}
	}
	return ""
}
