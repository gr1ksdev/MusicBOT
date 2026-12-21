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

// The rich player is the MAIN player: a Rich Message (Bot API
// sendRichMessage) created automatically on first playback (or by
// /richplayer, which re-sends/refreshes it), registered per chat and
// edited in place (editMessageText with rich_message) in realtime.
// A new track reaching Playing/Paused resends it as a fresh message
// at the end of the chat (deleting the previous one); same-track
// updates — pause, seek, queue, progress, loop restart — edit.
// cover photo block, heading title, progress bar, requester, the
// retractable queue inline under it and the five colored controls
// as reply_markup. The classic panel is only a fallback while no
// rich panel could be created. Control and queue buttons reuse the
// "controls <action> <chatID> [entryID]" callbacks.

// richPanel tracks the live rich message of a chat.
type richPanel struct {
	messageID   int64
	sig         string // signature of the last applied payload
	lastEdit    time.Time
	nextAllowed time.Time // flood-control deadline
	pending     *richUpdate
	editing     bool // a drain goroutine owns this panel
	// queueOpen is the server-side open state of the queue details
	// block. Native summary taps are client-only (the bot never
	// learns of them) and every progress edit resends IsOpen, so
	// this flag — flipped by the 📃 toggle button — is what makes
	// the expanded/retracted state persist across edits.
	queueOpen bool
	// noCoverThumb is the cover URL Telegram rejected for the current
	// track; payloads are built without the photo block for it until
	// the track (and its supposed cover) changes.
	noCoverThumb string
	// trackKey identifies the track this message was SENT for (see
	// trackKeyOf). When a different track reaches Playing/Paused,
	// the player is resent as a new message at the end of the chat
	// and this one is deleted; pause/resume/seek/queue/progress
	// and loop restarts of the same track edit in place.
	trackKey string
}

// richAutoRetryBackoff spaces auto-creation retries after a failed
// send; creation is attempted again on the next player event after
// the window (the rich player must appear, but not hammer the API).
const richAutoRetryBackoff = 15 * time.Second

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
		if s.logger != nil {
			s.logger.Warn("rich player send failed", "chat_id", ref.ID, "error", err)
		}
		return s.reply(ctx, "❌ O player Rich falhou: "+err.Error())
	}
	return nil
}

// sendRichPlayer sends the rich message and registers it as the
// chat's live rich panel, replacing (and deleting) any previous
// one. If Telegram rejects it and the message carried a cover photo
// (bad/expired thumbnail URL is the likely cause), it retries once
// without the photo block. A replacement (track change or manual
// /richplayer) keeps the previous panel's queue open state; the
// no-cover degrade does NOT carry over — a new track gets its
// cover tried again.
func (s *Service) sendRichPlayer(snap player.Snapshot) error {
	// First panels start with the queue retracted; replacements
	// preserve the open state the user left it in.
	s.richMu.Lock()
	queueOpen := false
	if old := s.richPanels[snap.ChatID]; old != nil {
		queueOpen = old.queueOpen
	}
	s.richMu.Unlock()
	msg, markup := richPlayerMessageState(snap, true, queueOpen)
	messageID, err := s.richSend(snap.ChatID, msg, markup)
	failedThumb := ""
	if err != nil && richHasPhoto(msg) {
		if s.logger != nil {
			s.logger.Warn("rich player rejected with cover, retrying without photo",
				"chat_id", snap.ChatID, "error", err)
		}
		failedThumb = richThumbURL(snap)
		msg, markup = richPlayerMessageState(snap, false, queueOpen)
		messageID, err = s.richSend(snap.ChatID, msg, markup)
	}
	if err != nil {
		return err
	}
	s.registerRichPanel(snap.ChatID, messageID, richSignature(msg, markup), trackKeyOf(snap), queueOpen)
	if failedThumb != "" {
		s.richMu.Lock()
		if p := s.richPanels[snap.ChatID]; p != nil {
			p.noCoverThumb = failedThumb
		}
		s.richMu.Unlock()
	}
	s.richMu.Lock()
	if s.richRetryAt != nil {
		delete(s.richRetryAt, snap.ChatID)
	}
	s.richMu.Unlock()
	// Playback is really starting: clean up the /play command and
	// the Buscando/Preparando status (the classic render does the
	// same via deletePending; the rich path owns it when it is main).
	s.deletePending(snap.ChatID)
	return nil
}

// registerRichPanel makes messageID the chat's live rich message,
// deleting the previous one so only one updates.
func (s *Service) registerRichPanel(chatID, messageID int64, sig, trackKey string, queueOpen bool) {
	s.richMu.Lock()
	if s.richPanels == nil {
		s.richPanels = make(map[int64]*richPanel)
	}
	var oldID int64
	if old := s.richPanels[chatID]; old != nil {
		oldID = old.messageID
	}
	s.richPanels[chatID] = &richPanel{messageID: messageID, sig: sig, lastEdit: time.Now(), trackKey: trackKey, queueOpen: queueOpen}
	s.richMu.Unlock()
	if oldID != 0 && oldID != messageID {
		s.richDelete(chatID, oldID)
	}
	// Rich takes over the chat: remove any classic panel sent while
	// the rich player did not exist yet, so the two never coexist.
	s.deleteClassicPanel(chatID)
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

// setRichQueueOpen sets the server-side open state of the queue
// details block (used by /queue to force it open).
func (s *Service) setRichQueueOpen(chatID int64, open bool) {
	s.richMu.Lock()
	if p := s.richPanels[chatID]; p != nil {
		p.queueOpen = open
	}
	s.richMu.Unlock()
}

// toggleRichQueue flips the queue details block's open state.
func (s *Service) toggleRichQueue(chatID int64) {
	s.richMu.Lock()
	if p := s.richPanels[chatID]; p != nil {
		p.queueOpen = !p.queueOpen
	}
	s.richMu.Unlock()
}

// richShouldAutoCreate reports whether a snapshot warrants creating
// the rich panel when none is live. Only Playing/Paused qualify:
// those states are set by the worker AFTER the voice-chat join
// succeeded, so the player is verified to have a call before it is
// ever sent. (Preparing snapshots have title/cover already, but
// the join result is not known yet — creating then produced the
// create-then-delete flash on join failure. The status de busca
// covers the preparation phase instead.)
func richShouldAutoCreate(snap player.Snapshot) bool {
	return snap.State == player.StatePlaying || snap.State == player.StatePaused
}

func (s *Service) hasRichPanel(chatID int64) bool {
	s.richMu.Lock()
	defer s.richMu.Unlock()
	return s.richPanels[chatID] != nil
}

// richActiveOrCreating reports whether a rich panel is live or its
// auto-creation send is in flight — either way the classic panel
// must stay silent (no duplicates during the creation window).
func (s *Service) richActiveOrCreating(chatID int64) bool {
	s.richMu.Lock()
	defer s.richMu.Unlock()
	return s.richPanels[chatID] != nil || s.richCreating[chatID]
}

// richNotify is the rich player's entry point for player events. If
// a rich panel is live, the update coalesces latest-wins in a
// per-chat drain goroutine (never blocks beyond that). If none is
// live and the snapshot shows playback, the rich player is created
// right away — the rich player must appear — with a short backoff
// after a failed send so retries keep happening on later events
// without hammering the API. The caller that claims creation sends
// synchronously (one API call, like the classic first render);
// concurrent notifies during creation return immediately.
func (s *Service) richNotify(snap player.Snapshot, urgent bool) {
	if snap.ChatID == 0 || s.isStopped(snap.ChatID) {
		return
	}
	if isNoActiveVoiceChatSnapshot(snap) {
		// No player for a track that cannot join: tear down any
		// live rich panel (OnSnapshot sends the plain message).
		s.clearRichPanel(snap.ChatID)
		return
	}
	// Queue finished naturally: delete like stop does, instead of
	// leaving a stale "now playing" behind. Errors keep the message
	// so the failure stays visible.
	if snap.State == player.StateIdle && snap.Current == nil &&
		len(snap.Queue) == 0 && snap.LastError == "" && !snap.WaitingForVC {
		s.clearRichPanel(snap.ChatID)
		s.richMu.Lock()
		if s.richRetryAt != nil {
			delete(s.richRetryAt, snap.ChatID)
		}
		s.richMu.Unlock()
		return
	}
	s.richMu.Lock()
	p := s.richPanels[snap.ChatID]
	if p != nil && trackChanged(p.trackKey, snap) {
		// New track playing: resend the player as a NEW message at
		// the end of the chat (registerRichPanel deletes the old
		// one) instead of editing a message buried up in the
		// history. Only a real track-identity change lands here —
		// repeated snapshots, the progress ticker, pause/seek/queue
		// edits and loop restarts of the same track keep editing
		// in place (see trackChanged). The send is claimed per
		// chat like auto-creation so concurrent notifies cannot
		// double-send; a failed send keeps the old panel editable
		// (fall through to the pending edit below) and retries on
		// a later event after the usual backoff, because the old
		// panel's trackKey still names the previous track.
		if s.richCreating == nil {
			s.richCreating = make(map[int64]bool)
		}
		backoff := false
		if until, ok := s.richRetryAt[snap.ChatID]; ok && time.Now().Before(until) {
			backoff = true
		}
		if !s.richCreating[snap.ChatID] && !backoff {
			s.richCreating[snap.ChatID] = true
			s.richMu.Unlock()
			err := s.sendRichPlayer(snap)
			s.richMu.Lock()
			delete(s.richCreating, snap.ChatID)
			if err != nil {
				if s.richRetryAt == nil {
					s.richRetryAt = make(map[int64]time.Time)
				}
				s.richRetryAt[snap.ChatID] = time.Now().Add(richAutoRetryBackoff)
			}
			s.richMu.Unlock()
			if err == nil {
				return
			}
			if s.logger != nil {
				s.logger.Warn("rich player track-change resend failed, keeping old panel",
					"chat_id", snap.ChatID, "error", err)
			}
			s.richMu.Lock()
			p = s.richPanels[snap.ChatID]
			if p == nil {
				// Panel torn down (stop/idle) while sending: do
				// not fall into auto-creation and resurrect it.
				s.richMu.Unlock()
				return
			}
		}
	}
	if p != nil {
		if p.trackKey == "" && (snap.State == player.StatePlaying || snap.State == player.StatePaused) {
			// Panel created idle/preparing: adopt the first track
			// it shows instead of resending right after creation.
			p.trackKey = trackKeyOf(snap)
		}
		p.pending = &richUpdate{snap: snap, urgent: urgent || (p.pending != nil && p.pending.urgent)}
		start := !p.editing
		if start {
			p.editing = true
		}
		s.richMu.Unlock()
		if snap.State == player.StatePlaying || snap.State == player.StatePaused {
			// Playback really started (join verified): clean any
			// pending /play command + status de busca. Idempotent
			// (list is cleared on first call), so repeats are cheap.
			s.deletePending(snap.ChatID)
		}
		if start {
			go s.richDrain(snap.ChatID, p)
		}
		return
	}
	// No live panel: auto-create (claimed per chat, backed off on
	// failure).
	if !richShouldAutoCreate(snap) {
		s.richMu.Unlock()
		return
	}
	if s.richCreating == nil {
		s.richCreating = make(map[int64]bool)
	}
	if s.richCreating[snap.ChatID] {
		s.richMu.Unlock()
		return
	}
	if until, ok := s.richRetryAt[snap.ChatID]; ok && time.Now().Before(until) {
		s.richMu.Unlock()
		return
	}
	s.richCreating[snap.ChatID] = true
	s.richMu.Unlock()

	err := s.sendRichPlayer(snap)

	s.richMu.Lock()
	delete(s.richCreating, snap.ChatID)
	if err != nil {
		if s.richRetryAt == nil {
			s.richRetryAt = make(map[int64]time.Time)
		}
		s.richRetryAt[snap.ChatID] = time.Now().Add(richAutoRetryBackoff)
	}
	s.richMu.Unlock()
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("rich player auto-create failed, will retry",
				"chat_id", snap.ChatID, "error", err)
		}
		// Immediate classic fallback for this event (the creating
		// claim is already released, so the render guard lets it
		// through); the retry above will replace it with the rich
		// player and delete it on registration.
		if s.bot != nil {
			s.render(snap, false)
		}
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

		s.richMu.Lock()
		if s.richPanels[chatID] != p {
			p.editing = false
			s.richMu.Unlock()
			return
		}
		queueOpen := p.queueOpen
		noCover := p.noCoverThumb
		messageID := p.messageID
		s.richMu.Unlock()

		thumb := richThumbURL(upd.snap)
		withCover := thumb == "" || thumb != noCover
		msg, markup := richPlayerMessageState(upd.snap, withCover, queueOpen)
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
		s.richMu.Unlock()

		err := s.richEdit(chatID, messageID, msg, markup)
		if err != nil && richHasPhoto(msg) && thumb != "" && thumb != noCover && parseRetryAfter(err) == 0 && !isNotModified(err) {
			// The cover is the likely cause (bad/expired thumbnail):
			// degrade to a coverless edit for this track instead of
			// killing the realtime player, and remember the thumb so
			// later edits do not resurrect the rejected photo.
			msg2, markup2 := richPlayerMessageState(upd.snap, false, queueOpen)
			sig2 := richSignature(msg2, markup2)
			if err2 := s.richEdit(chatID, messageID, msg2, markup2); err2 == nil || isNotModified(err2) {
				s.richMu.Lock()
				if s.richPanels[chatID] == p {
					p.noCoverThumb = thumb
					p.sig = sig2
					p.lastEdit = time.Now()
					p.nextAllowed = time.Time{}
				}
				s.richMu.Unlock()
				continue
			} else {
				err = err2
			}
		}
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
			// stop updating instead of spamming retries. WARN once
			// (unregistering below guarantees it is not repeated):
			// a silently dead realtime player hid the frozen-bar
			// bug, and final failures must stay visible.
			if s.logger != nil {
				s.logger.Warn("rich player edit failed, unregistering",
					"chat_id", chatID, "error", err)
			}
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

// richThumbURL resolves the cover URL for a snapshot.
func richThumbURL(snap player.Snapshot) string {
	thumb := snap.CurrentThumbURL
	if thumb == "" && snap.Current != nil {
		thumb = snap.Current.ThumbnailURL
	}
	return richCoverURL(thumb, snap.CurrentWebpageURL)
}

// richPlayerMessage builds the rich blocks + controls markup for a
// snapshot with the queue expanded (direct-construction helper).
func richPlayerMessage(snap player.Snapshot, withCover bool) (gotgbot.InputRichMessage, *gotgbot.InlineKeyboardMarkup) {
	return richPlayerMessageState(snap, withCover, true)
}

// richPlayerMessageState builds the rich blocks + controls markup
// for a snapshot. withCover=false omits the photo block (degrade
// path). queueOpen is the server-side open state of the queue
// details block (see richQueueSection).
func richPlayerMessageState(snap player.Snapshot, withCover bool, queueOpen bool) (gotgbot.InputRichMessage, *gotgbot.InlineKeyboardMarkup) {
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
			blocks = append(blocks, richQueueSection(snap, queueOpen)...)
		}
		return gotgbot.InputRichMessage{Blocks: blocks}, nil
	}

	thumb := richThumbURL(snap)
	if withCover && strings.HasPrefix(thumb, "https://") {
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

	if snap.Current != nil && snap.Current.Duration > 0 {
		pos := snap.Position
		if pos < 0 {
			pos = 0
		}
		if pos > snap.Current.Duration {
			pos = snap.Current.Duration
		}
		// Original player's bar: 12 cells ▰/▱ (half-painted ◧ at
		// the playhead) and pos / total via
		// the classic formatDuration (elapsed is empty at 0, e.g.
		// "▱▱▱▱▱▱▱▱▱▱▱▱  / 2:38").
		blocks = append(blocks, richPara(richText(fmt.Sprintf("%s %s / %s",
			progressBar(pos, snap.Current.Duration),
			formatDuration(pos), formatDuration(snap.Current.Duration)))))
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

	// Surface idle errors the way the classic panel does (the
	// no-active-voice-chat case is intercepted earlier and never
	// builds a rich player at all).
	if snap.LastError != "" && snap.State == player.StateIdle {
		blocks = append(blocks, richPara(richText("⚠️ "+snap.LastError)))
	}

	if len(snap.Queue) > 0 {
		blocks = append(blocks, richQueueSection(snap, queueOpen)...)
	}

	svc := &Service{}
	markup := svc.panelKeyboard(snap, snap.Generation, "rich")
	return gotgbot.InputRichMessage{Blocks: blocks}, &markup
}

// richQueueLimit caps how many queued tracks render inline in the
// rich player (approved mockup: tracks straight under "Pedido por",
// no "A seguir" header, no collapsible "Ver fila"). The rest is
// summarized in one line pointing at /fila.
const richQueueLimit = 5

// richQueueSection renders the queue inside the player message as
// the native collapsible details block only (summary "📃 Fila: N
// faixas") — no extra inline toggle button duplicating it. The
// open state stays server-side (IsOpen resent on every progress
// edit; /queue forces it open); tapping the summary expands or
// collapses instantly in the client as a peek until the next edit.
func richQueueSection(snap player.Snapshot, queueOpen bool) []gotgbot.InputRichBlock {
	summary := fmt.Sprintf("📃 Fila: %d %s", len(snap.Queue), richFaixas(len(snap.Queue)))
	details := gotgbot.InputRichBlockDetails{
		Summary: gotgbot.RichTextBold{Text: richText(summary)},
		Blocks:  richQueueBlocks(snap),
		IsOpen:  queueOpen,
	}
	return []gotgbot.InputRichBlock{details}
}

// richQueueBlocks renders the queue inline: each track is a list
// item with bold title, artist · requester · duration, and
// icon-only play-now / delete buttons wired to the existing
// callbacks.
func richQueueBlocks(snap player.Snapshot) []gotgbot.InputRichBlock {
	cbID := func(action string, entryID int64) string {
		return fmt.Sprintf("controls %s %d %d", action, snap.ChatID, entryID)
	}
	items := make([]gotgbot.InputRichBlockListItem, 0, richQueueLimit)
	for i, e := range snap.Queue {
		if i >= richQueueLimit {
			break
		}
		// No link: linked queue titles rendered as giant blue
		// multi-line blocks in both clients (v1 screenshots).
		trackBlocks := []gotgbot.InputRichBlock{
			richPara(gotgbot.RichTextBold{Text: richText(truncateRunes(e.Title, 48))}),
		}
		var sub []string
		if e.Artist != "" {
			sub = append(sub, truncateRunes(e.Artist, 24))
		}
		if e.RequestedByName != "" {
			sub = append(sub, "pedido por "+e.RequestedByName)
		}
		if d := formatDuration(e.DurationEstimate); d != "" {
			sub = append(sub, d)
		}
		if len(sub) > 0 {
			trackBlocks = append(trackBlocks, richPara(richText(strings.Join(sub, " · "))))
		}
		trackBlocks = append(trackBlocks, gotgbot.InputRichBlockButtons{Buttons: []gotgbot.RichMessageButton{
			{Text: richText("▷"), Style: btnGreen, CallbackData: cbID("playnow", e.ID)},
			{Text: richText("🗑"), Style: btnRed, CallbackData: cbID("del", e.ID)},
		}})
		items = append(items, gotgbot.InputRichBlockListItem{
			Value:  int64(i + 1),
			Type:   "1",
			Blocks: trackBlocks,
		})
	}
	blocks := []gotgbot.InputRichBlock{gotgbot.InputRichBlockList{Items: items}}
	if rest := len(snap.Queue) - richQueueLimit; rest > 0 {
		blocks = append(blocks, richPara(richText(
			fmt.Sprintf("+%d %s na fila — /fila", rest, richFaixas(rest)))))
	}
	return blocks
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
	// Known cover hosts support HTTPS; upgrade so the photo block
	// (HTTPS-only) can use them instead of dropping the cover.
	if strings.HasPrefix(thumb, "http://i.ytimg.com/") || strings.HasPrefix(thumb, "http://yt3.googleusercontent.com/") {
		thumb = "https://" + strings.TrimPrefix(thumb, "http://")
	}
	// Tolerate query strings when matching the small-thumbnail
	// suffixes (the upgraded URL drops the query).
	base := thumb
	if i := strings.Index(base, "?"); i >= 0 {
		base = base[:i]
	}
	for _, small := range []string{"/default.jpg", "/mqdefault.jpg", "/sddefault.jpg"} {
		if strings.HasSuffix(base, small) {
			return strings.TrimSuffix(base, small) + "/hqdefault.jpg"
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
