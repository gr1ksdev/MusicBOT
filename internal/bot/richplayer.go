package bot

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"

	"musicbot/internal/player"
)

// /richplayer is a TEST command: it sends a Rich Message (Bot API
// sendRichMessage) player in the layout approved from the mockup —
// cover photo block, heading title, progress bar, requester,
// collapsible queue and the usual colored controls as reply_markup.
// It does not replace the regular panel, but the rich message is
// realtime: it is registered per chat and edited in place
// (editMessageText with rich_message) as the player state changes.
// The control and queue buttons reuse the existing
// "controls <action> <chatID> [entryID]" callbacks, so they act on
// the real player through handleCallback.

// richPanel tracks the live rich message of a chat.
type richPanel struct {
	messageID   int64
	sig         string // signature of the last applied payload
	lastEdit    time.Time
	nextAllowed time.Time // flood-control deadline
	pending     *richUpdate
	editing     bool // a drain goroutine owns this panel
}

type richUpdate struct {
	snap   player.Snapshot
	urgent bool // player event (vs. progress tick)
}

// richMinEditInterval throttles progress-only edits; player events
// (pause/skip/queue change) edit immediately. Signature dedupe and
// retry_after handling apply on top of this.
const richMinEditInterval = 5 * time.Second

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

// sendRichPlayer sends the rich message and registers it as the
// chat's live rich panel, replacing (and deleting) any previous
// one. If Telegram rejects it and the message carried a cover photo
// (bad/expired thumbnail URL is the likely cause), it retries once
// without the photo block.
func (s *Service) sendRichPlayer(snap player.Snapshot) error {
	msg, markup := richPlayerMessage(snap, true)
	messageID, err := s.richSend(snap.ChatID, msg, markup)
	if err != nil && richHasPhoto(msg) {
		s.logger.Warn("rich player rejected with cover, retrying without photo",
			"chat_id", snap.ChatID, "error", err)
		msg, markup = richPlayerMessage(snap, false)
		messageID, err = s.richSend(snap.ChatID, msg, markup)
	}
	if err != nil {
		return err
	}
	s.registerRichPanel(snap.ChatID, messageID, richSignature(msg, markup))
	return nil
}

// registerRichPanel makes messageID the chat's live rich message,
// deleting the previous one so only one updates.
func (s *Service) registerRichPanel(chatID, messageID int64, sig string) {
	s.richMu.Lock()
	if s.richPanels == nil {
		s.richPanels = make(map[int64]*richPanel)
	}
	var oldID int64
	if old := s.richPanels[chatID]; old != nil {
		oldID = old.messageID
	}
	s.richPanels[chatID] = &richPanel{messageID: messageID, sig: sig, lastEdit: time.Now()}
	s.richMu.Unlock()
	if oldID != 0 && oldID != messageID {
		s.richDelete(chatID, oldID)
	}
}

// clearRichPanel unregisters and deletes the chat's rich message
// (stop / queue finished), mirroring clearPanel for the panel.
func (s *Service) clearRichPanel(chatID int64) {
	s.richMu.Lock()
	p := s.richPanels[chatID]
	var messageID int64
	if p != nil {
		messageID = p.messageID
		delete(s.richPanels, chatID)
	}
	s.richMu.Unlock()
	if messageID != 0 {
		s.richDelete(chatID, messageID)
	}
}

// richNotify queues a realtime update for the chat's rich message,
// if any. It never blocks the caller (player worker / ticker):
// updates coalesce latest-wins in a per-chat drain goroutine.
func (s *Service) richNotify(snap player.Snapshot, urgent bool) {
	if snap.ChatID == 0 {
		return
	}
	// Queue finished naturally: delete like stop does, instead of
	// leaving a stale "now playing" behind. Errors keep the message
	// so the failure stays visible.
	if snap.State == player.StateIdle && snap.Current == nil &&
		len(snap.Queue) == 0 && snap.LastError == "" && !snap.WaitingForVC {
		s.clearRichPanel(snap.ChatID)
		return
	}
	s.richMu.Lock()
	p := s.richPanels[snap.ChatID]
	if p == nil {
		s.richMu.Unlock()
		return
	}
	p.pending = &richUpdate{snap: snap, urgent: urgent || (p.pending != nil && p.pending.urgent)}
	start := !p.editing
	if start {
		p.editing = true
	}
	s.richMu.Unlock()
	if start {
		go s.richDrain(snap.ChatID, p)
	}
}

// richDrain applies pending updates for one panel until none are
// left. A panel replaced or cleared mid-flight stops the drain:
// identity is checked against the registry before every edit.
func (s *Service) richDrain(chatID int64, p *richPanel) {
	for {
		s.richMu.Lock()
		if s.richPanels[chatID] != p || p.pending == nil {
			p.editing = false
			s.richMu.Unlock()
			return
		}
		upd := p.pending
		p.pending = nil
		wait := time.Duration(0)
		if !p.nextAllowed.IsZero() {
			wait = time.Until(p.nextAllowed)
		}
		if !upd.urgent {
			if d := richMinEditInterval - time.Since(p.lastEdit); d > wait {
				wait = d
			}
		}
		s.richMu.Unlock()

		if wait > 0 {
			time.Sleep(wait)
			// A newer update may have arrived while waiting; it
			// wins, and this one is dropped.
			s.richMu.Lock()
			if p.pending != nil {
				s.richMu.Unlock()
				continue
			}
			s.richMu.Unlock()
		}

		msg, markup := richPlayerMessage(upd.snap, true)
		sig := richSignature(msg, markup)

		s.richMu.Lock()
		if s.richPanels[chatID] != p {
			p.editing = false
			s.richMu.Unlock()
			return
		}
		if sig == p.sig {
			s.richMu.Unlock()
			continue
		}
		messageID := p.messageID
		s.richMu.Unlock()

		err := s.richEdit(chatID, messageID, msg, markup)
		switch {
		case err == nil || isNotModified(err):
			s.richMu.Lock()
			if s.richPanels[chatID] == p {
				p.sig = sig
				p.lastEdit = time.Now()
				p.nextAllowed = time.Time{}
			}
			s.richMu.Unlock()
		case parseRetryAfter(err) > 0:
			// Flood control: keep the update (unless a newer one
			// already replaced it) and retry after the window.
			s.richMu.Lock()
			if s.richPanels[chatID] == p {
				p.nextAllowed = time.Now().Add(parseRetryAfter(err))
				if p.pending == nil {
					p.pending = upd
				}
			}
			s.richMu.Unlock()
		default:
			// Message deleted by the user or any other edit error:
			// stop updating instead of spamming retries/logs.
			s.logger.Debug("rich player edit failed, unregistering",
				"chat_id", chatID, "error", err)
			s.richMu.Lock()
			if s.richPanels[chatID] == p {
				delete(s.richPanels, chatID)
			}
			p.editing = false
			s.richMu.Unlock()
			return
		}
	}
}

func richSignature(msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) string {
	raw, err := json.Marshal(struct {
		Msg    gotgbot.InputRichMessage      `json:"msg"`
		Markup *gotgbot.InlineKeyboardMarkup `json:"markup"`
	}{msg, markup})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// richSend is the sendRichMessage call, indirected through a field
// so tests can substitute a fake sender. Returns the message ID.
func (s *Service) richSend(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
	if s.richSender != nil {
		return s.richSender(chatID, msg, markup)
	}
	opts := &gotgbot.SendRichMessageOpts{}
	if markup != nil {
		opts.ReplyMarkup = *markup
	}
	sent, err := s.bot.SendRichMessage(chatID, msg, opts)
	if err != nil {
		return 0, err
	}
	return sent.MessageId, nil
}

// richEdit edits the live rich message in place.
func (s *Service) richEdit(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
	if s.richEditor != nil {
		return s.richEditor(chatID, messageID, msg, markup)
	}
	opts := &gotgbot.EditMessageTextOpts{
		ChatId:      chatID,
		MessageId:   messageID,
		RichMessage: &msg,
	}
	if markup != nil {
		opts.ReplyMarkup = *markup
	}
	_, _, err := s.bot.EditMessageText(opts)
	return err
}

func (s *Service) richDelete(chatID, messageID int64) {
	if s.richDeleter != nil {
		s.richDeleter(chatID, messageID)
		return
	}
	if s.bot == nil {
		return
	}
	if _, err := s.bot.DeleteMessage(chatID, messageID, nil); err != nil && s.logger != nil {
		s.logger.Debug("delete rich player failed", "chat_id", chatID, "error", err)
	}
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
			blocks = append(blocks, richQueueBlocks(snap)...)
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
	// in both clients (v1 screenshots).
	blocks = append(blocks, gotgbot.InputRichBlockSectionHeading{
		Text: richText(truncateRunes(title, 90)), Size: 3,
	})

	if snap.CurrentArtist != "" {
		blocks = append(blocks, richPara(gotgbot.RichTextItalic{
			Text: richText(truncateRunes(snap.CurrentArtist, 80)),
		}))
	}

	// Divider above the progress bar separates the track header
	// from the playback area (Gabriel's v3 layout).
	blocks = append(blocks, gotgbot.InputRichBlockDivider{})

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

	// Requester (and loop) under the progress bar; no source label.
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
	if snap.Loop {
		addMeta(richText("🔁 loop ligado"))
	}
	if len(meta) > 0 {
		blocks = append(blocks, richPara(meta...))
	}

	if len(snap.Queue) > 0 {
		blocks = append(blocks, gotgbot.InputRichBlockDivider{})
		blocks = append(blocks, richQueueBlocks(snap)...)
	}

	svc := &Service{}
	markup := svc.panelKeyboard(snap, snap.Generation, "player")
	return gotgbot.InputRichMessage{Blocks: blocks}, &markup
}

// richQueueBlocks renders the queue header as a compact two-cell
// table ("A seguir" left, track count right — opposite ends, as in
// the mockup) followed by the collapsible track list. Each track
// is a list item with title/artist/duration and icon-only
// play-now / delete buttons wired to the existing callbacks.
func richQueueBlocks(snap player.Snapshot) []gotgbot.InputRichBlock {
	cbID := func(action string, entryID int64) string {
		return fmt.Sprintf("controls %s %d %d", action, snap.ChatID, entryID)
	}
	count := fmt.Sprintf("%d %s", len(snap.Queue), richFaixas(len(snap.Queue)))
	if len(snap.Queue) > queueButtonLimit {
		count += fmt.Sprintf(" (mostrando %d)", queueButtonLimit)
	}
	header := gotgbot.InputRichBlockTable{
		IsCompact: true,
		Cells: [][]gotgbot.RichBlockTableCell{{
			{Text: gotgbot.RichTextBold{Text: richText("A seguir")}, Align: "left", Valign: "middle"},
			{Text: richText(count), Align: "right", Valign: "middle"},
		}},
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
		items = append(items, gotgbot.InputRichBlockListItem{
			Value: int64(i + 1),
			Type:  "1",
			Blocks: []gotgbot.InputRichBlock{
				gotgbot.InputRichBlockParagraph{Text: richText(line)},
				gotgbot.InputRichBlockButtons{Buttons: []gotgbot.RichMessageButton{
					{Text: richText("▷"), Style: btnGreen, CallbackData: cbID("playnow", e.ID)},
					{Text: richText("🗑"), Style: btnRed, CallbackData: cbID("del", e.ID)},
				}},
			},
		})
	}
	details := gotgbot.InputRichBlockDetails{
		Summary: gotgbot.RichTextBold{Text: richText("Ver fila")},
		Blocks:  []gotgbot.InputRichBlock{gotgbot.InputRichBlockList{Items: items}},
		IsOpen:  true,
	}
	return []gotgbot.InputRichBlock{header, details}
}

// richProgressBar is the character progress bar (Rich Messages have
// no native progress block and RichText has no font color, so it
// stays in the text color). It uses ● ━ ─, which render in both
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
