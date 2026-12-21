// Package bot implements the Telegram-facing side of the music bot using
// gotgbot: commands and the inline "now playing" panel with
// playback buttons. Actual audio streaming lives in internal/player and
// internal/assistant.
package bot

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/PaulSonOfLars/gotgbot/v2/ext/handlers"
	"github.com/PaulSonOfLars/gotgbot/v2/ext/handlers/filters/callbackquery"

	"musicbot/internal/player"
)

type panelState struct {
	messageID   int64
	gen         int64
	view        string // "player" or "queue"
	sig         string
	hasPhoto    bool
	photoFileID string
	thumbKey    string // cache key / URL identifying the shown thumbnail
	// trackKey identifies the track this message was SENT for (see
	// trackKeyOf). A different track reaching Playing/Paused means
	// a fresh player message at the end of the chat (old one
	// deleted) instead of editing this one in place.
	trackKey    string
	nextAllowed time.Time
}

// pendingMsgs tracks the /play command message and the bot's
// Buscando/Preparando status message so they can be deleted once the
// player panel appears (playing), leaving only the panel in chat.
type pendingMsgs struct {
	statusID  int64
	commandID int64
}

// Service wires gotgbot handlers to the player manager.
type Service struct {
	bot     *gotgbot.Bot
	players *player.Manager
	logger  *slog.Logger

	thumbDir   string
	ffmpegPath string

	// ownerID gates /clean and /admin (0 = unset, commands silent
	// for everyone); cacheCleaner wipes the audio cache preserving
	// in-use files; appURL is the public HTTPS base (APP_URL) the
	// /admin Mini App button points into (appURL + "/admin").
	ownerID      int64
	cacheCleaner func() (deleted int, freedBytes int64, preserved int)
	appURL       string
	httpClient   *http.Client

	// richSender/richEditor/richDeleter override the rich message
	// calls in tests.
	richSender  func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error)
	richEditor  func(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error
	richDeleter func(chatID, messageID int64)

	richMu     sync.Mutex
	richPanels map[int64]*richPanel
	// richCreating guards concurrent auto-creation sends per chat;
	// richRetryAt backs off auto-creation after a failed send.
	richCreating map[int64]bool
	richRetryAt  map[int64]time.Time

	mu      sync.Mutex
	panels  map[int64]*panelState
	pending map[int64][]pendingMsgs
	// stopped marks chats where playback was explicitly stopped:
	// all renders/edits are suppressed until the next /play, so a
	// stop never sends an empty player (worker/ticker/drain
	// notifications during teardown included).
	stopped map[int64]bool
	// joinErrNotified dedupes the plain "no active voice chat"
	// message per failure episode (error text per chat).
	joinErrNotified map[int64]string
	renderMu        sync.Mutex // serializes panel renders to avoid duplicate panels
}

func New(b *gotgbot.Bot, players *player.Manager, logger *slog.Logger, cacheDir, ffmpegPath string) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	thumbDir := ""
	if cacheDir != "" {
		thumbDir = filepath.Join(cacheDir, "thumbs")
	}
	svc := &Service{
		bot:             b,
		players:         players,
		logger:          logger,
		thumbDir:        thumbDir,
		ffmpegPath:      ffmpegPath,
		httpClient:      &http.Client{Timeout: 10 * time.Second},
		panels:          make(map[int64]*panelState),
		pending:         make(map[int64][]pendingMsgs),
		stopped:         make(map[int64]bool),
		joinErrNotified: make(map[int64]string),
		richPanels:      make(map[int64]*richPanel),
		richCreating:    make(map[int64]bool),
		richRetryAt:     make(map[int64]time.Time),
	}
	go svc.progressTicker()
	return svc
}

func (s *Service) Register(dispatcher *ext.Dispatcher) {
	for _, cmd := range []string{"start", "help"} {
		dispatcher.AddHandler(handlers.NewCommand(cmd, s.handleStart))
	}
	dispatcher.AddHandler(handlers.NewCommand("play", s.handlePlay))
	dispatcher.AddHandler(handlers.NewCommand("p", s.handlePlay))
	dispatcher.AddHandler(handlers.NewCommand("queue", s.handleQueue))
	dispatcher.AddHandler(handlers.NewCommand("fila", s.handleQueue))
	dispatcher.AddHandler(handlers.NewCommand("now", s.handleNow))
	dispatcher.AddHandler(handlers.NewCommand("agora", s.handleNow))
	dispatcher.AddHandler(handlers.NewCommand("skip", s.handleSkip))
	dispatcher.AddHandler(handlers.NewCommand("pause", s.handlePause))
	dispatcher.AddHandler(handlers.NewCommand("resume", s.handleResume))
	dispatcher.AddHandler(handlers.NewCommand("stop", s.handleStop))
	dispatcher.AddHandler(handlers.NewCommand("seek", s.handleSeek))
	dispatcher.AddHandler(handlers.NewCommand("richplayer", s.handleRichPlayer))
	dispatcher.AddHandler(handlers.NewCommand("clean", s.handleClean))
	dispatcher.AddHandler(handlers.NewCommand("admin", s.handleAdmin))
	dispatcher.AddHandler(handlers.NewCallback(callbackquery.Prefix("controls "), s.handleCallback))
}

// markStopped suppresses every player render/edit for the chat
// until the next /play (clearStopped). Set BEFORE calling
// players.Stop so even the stop-transition notifications (worker
// teardown, ticker, rich drain) stay silent: stopping sends
// nothing at all.
func (s *Service) markStopped(chatID int64) {
	s.mu.Lock()
	if s.stopped == nil {
		s.stopped = make(map[int64]bool)
	}
	s.stopped[chatID] = true
	s.mu.Unlock()
}

func (s *Service) clearStopped(chatID int64) {
	s.mu.Lock()
	delete(s.stopped, chatID)
	s.mu.Unlock()
}

func (s *Service) isStopped(chatID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped[chatID]
}

// isNoActiveVoiceChatSnapshot reports the join-failed, waiting
// state: worker idle, nothing current, LastError is the join
// failure ("no active voice chat ..."). The track was requeued at
// the front; no player should be shown for this — a plain message
// saying there is no call is sent instead (once per episode).
func isNoActiveVoiceChatSnapshot(snap player.Snapshot) bool {
	return snap.State == player.StateIdle && snap.Current == nil &&
		strings.Contains(snap.LastError, "no active voice chat")
}

const noActiveVoiceChatText = "⏳ Nenhuma call de voz ativa neste grupo.\n" +
	"Um admin precisa iniciar a chamada e depois usar /resume — a música continua na fila."

// notifyJoinErrorOnce sends the plain no-call message at most once
// per failure episode (same error text). Reports whether this call
// claimed the episode.
func (s *Service) notifyJoinErrorOnce(snap player.Snapshot) bool {
	s.mu.Lock()
	if s.joinErrNotified == nil {
		s.joinErrNotified = make(map[int64]string)
	}
	if s.joinErrNotified[snap.ChatID] == snap.LastError && snap.LastError != "" {
		s.mu.Unlock()
		return false
	}
	s.joinErrNotified[snap.ChatID] = snap.LastError
	s.mu.Unlock()
	if s.bot != nil {
		if _, err := s.bot.SendMessage(snap.ChatID, noActiveVoiceChatText, &gotgbot.SendMessageOpts{}); err != nil && s.logger != nil {
			s.logger.Debug("send no-active-voice-chat notice failed", "chat_id", snap.ChatID, "error", err)
		}
	}
	return true
}

func (s *Service) clearJoinErrorEpisode(chatID int64) {
	s.mu.Lock()
	delete(s.joinErrNotified, chatID)
	s.mu.Unlock()
}

// OnSnapshot is the player.Manager update callback. The rich player
// is the main player: richNotify creates it automatically on first
// playback and edits it in place; the classic panel render is the
// fallback (suppressed while a rich panel is live, see render).
func (s *Service) OnSnapshot(snap player.Snapshot) {
	if snap.ChatID == 0 || s.isStopped(snap.ChatID) {
		return
	}
	if isNoActiveVoiceChatSnapshot(snap) {
		// No call open: tear down any player, clean up the /play
		// command + status de busca, and say so in a plain message
		// (once per episode) instead of opening a player for a
		// track that cannot play.
		s.clearPanel(snap.ChatID)
		s.deletePending(snap.ChatID)
		s.notifyJoinErrorOnce(snap)
		return
	}
	if snap.State == player.StatePlaying || snap.State == player.StatePaused {
		s.clearJoinErrorEpisode(snap.ChatID)
	}
	s.richNotify(snap, true)
	s.render(snap, false)
}

// ---------- helpers ----------

func chatRef(ctx *ext.Context) (player.ChatRef, bool) {
	if ctx.EffectiveChat == nil {
		return player.ChatRef{}, false
	}
	chat := ctx.EffectiveChat
	ref := player.ChatRef{ID: chat.Id, Username: chat.Username}
	return ref, chat.Type == "supergroup"
}

func requesterName(ctx *ext.Context) (string, int64) {
	if ctx.EffectiveMessage != nil && ctx.EffectiveMessage.From != nil {
		u := ctx.EffectiveMessage.From
		return formatUser(u), u.Id
	}
	if ctx.EffectiveUser != nil {
		return formatUser(ctx.EffectiveUser), ctx.EffectiveUser.Id
	}
	return "alguém", 0
}

func formatUser(u *gotgbot.User) string {
	if u.Username != "" {
		return "@" + u.Username
	}
	if u.FirstName != "" {
		return u.FirstName
	}
	return "alguém"
}

func commandArgs(ctx *ext.Context) string {
	if ctx.EffectiveMessage == nil {
		return ""
	}
	fields := strings.Fields(ctx.EffectiveMessage.GetText())
	if len(fields) <= 1 {
		return ""
	}
	return strings.Join(fields[1:], " ")
}

func (s *Service) reply(ctx *ext.Context, text string) error {
	if ctx.EffectiveMessage == nil {
		return nil
	}
	_, err := ctx.EffectiveMessage.Reply(s.bot, text, nil)
	return err
}

func (s *Service) replyMsg(ctx *ext.Context, text string) (*gotgbot.Message, error) {
	if ctx.EffectiveMessage == nil {
		return nil, nil
	}
	return ctx.EffectiveMessage.Reply(s.bot, text, nil)
}

// editStatus edits a previously sent status message in place (used for the
// Buscando -> Preparando -> queued staged feedback in /play).
func (s *Service) editStatus(chatID, messageID int64, text string) {
	if messageID == 0 {
		return
	}
	if _, _, err := s.bot.EditMessageText(&gotgbot.EditMessageTextOpts{
		ChatId:    chatID,
		MessageId: messageID,
		Text:      text,
	}); err != nil && !isNotModified(err) {
		s.logger.Debug("edit status failed", "chat_id", chatID, "error", err)
	}
}

// editQueueNotice turns the status message into the standalone
// "added to queue" notice with a 🗑 button that deletes the notice
// itself (controls delnotice <chatID> <messageID>).
func (s *Service) editQueueNotice(chatID, messageID int64, text string) {
	if messageID == 0 {
		return
	}
	markup := gotgbot.InlineKeyboardMarkup{InlineKeyboard: [][]gotgbot.InlineKeyboardButton{{
		{
			Text:         "🗑",
			CallbackData: fmt.Sprintf("controls delnotice %d %d", chatID, messageID),
			Style:        btnRed,
		},
	}}}
	if _, _, err := s.bot.EditMessageText(&gotgbot.EditMessageTextOpts{
		ChatId:      chatID,
		MessageId:   messageID,
		Text:        text,
		ReplyMarkup: markup,
	}); err != nil && !isNotModified(err) {
		if s.logger != nil {
			s.logger.Debug("edit queue notice failed", "chat_id", chatID, "error", err)
		}
	}
}

func (s *Service) setPending(chatID, statusID, commandID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		s.pending = make(map[int64][]pendingMsgs)
	}
	s.pending[chatID] = append(s.pending[chatID], pendingMsgs{statusID: statusID, commandID: commandID})
}

// clearLastPending removes only the most recent pending entry (used on the
// /play error path, where that status stays visible as the error message).
func (s *Service) clearLastPending(chatID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := s.pending[chatID]
	if len(list) > 0 {
		s.pending[chatID] = list[:len(list)-1]
	}
}

// progressTicker periodically re-renders playing panels so the progress
// bar/elapsed time advances in near-real-time (signature buckets the
// position to 3s, so edits happen at most every ~3 seconds per panel).
func (s *Service) progressTicker() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if s.players == nil {
			continue
		}
		s.mu.Lock()
		seen := make(map[int64]bool, len(s.panels))
		chatIDs := make([]int64, 0, len(s.panels))
		for id := range s.panels {
			seen[id] = true
			chatIDs = append(chatIDs, id)
		}
		s.mu.Unlock()
		s.richMu.Lock()
		for id := range s.richPanels {
			if !seen[id] {
				chatIDs = append(chatIDs, id)
			}
		}
		s.richMu.Unlock()
		for _, id := range chatIDs {
			snap, ok := s.players.Snapshot(player.ChatRef{ID: id})
			if !ok {
				continue
			}
			if snap.State == player.StatePlaying || snap.State == player.StatePaused {
				s.render(snap, false)
				s.richNotify(snap, false)
			}
		}
	}
}

// deletePending deletes the tracked /play command and Buscando/Preparando
// status messages. Requires the bot to be a group admin with delete
// permission; failures are ignored (messages simply stay).
func (s *Service) deletePending(chatID int64) {
	s.mu.Lock()
	list := s.pending[chatID]
	if len(list) > 0 {
		delete(s.pending, chatID)
	}
	s.mu.Unlock()
	if len(list) == 0 || s.bot == nil {
		return
	}
	logDebug := func(msg string, err error) {
		if s.logger != nil {
			s.logger.Debug(msg, "chat_id", chatID, "error", err)
		}
	}
	for _, p := range list {
		if p.statusID != 0 {
			if _, err := s.bot.DeleteMessage(chatID, p.statusID, nil); err != nil {
				logDebug("delete status message failed", err)
			}
		}
		if p.commandID != 0 && p.commandID != p.statusID {
			if _, err := s.bot.DeleteMessage(chatID, p.commandID, nil); err != nil {
				logDebug("delete /play command failed (bot needs delete permission)", err)
			}
		}
	}
}

// shouldSuppressPanel reports whether a first panel should be withheld
// until playback actually starts. Forced renders (/now, /queue) and
// error/waiting states still show a panel.
func shouldSuppressPanel(snap player.Snapshot, hasExisting bool, force bool) bool {
	if hasExisting || force {
		return false
	}
	if snap.State == player.StatePreparing {
		return true
	}
	if snap.State == player.StateIdle && snap.Current == nil && snap.LastError == "" && !snap.WaitingForVC {
		return true
	}
	return false
}

func formatDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	d = d.Round(time.Second)
	mins := int(d.Minutes())
	secs := int(d.Seconds()) % 60
	if mins >= 60 {
		return fmt.Sprintf("%d:%02d:%02d", mins/60, mins%60, secs)
	}
	return fmt.Sprintf("%d:%02d", mins, secs)
}

// ---------- commands ----------

func (s *Service) handleStart(b *gotgbot.Bot, ctx *ext.Context) error {
	return s.reply(ctx, "🎵 Music Bot\n\n"+
		"Use /play <nome ou URL> num supergrupo com voice chat ativo.\n"+
		"Depois use os botões do player para pausar, pular, repetir e ver a fila.\n\n"+
		"Comandos: /play /queue /now /skip /pause /resume /stop /seek <segundos>\n"+
		"O player principal é a Rich Message (criada sozinha ao tocar); /richplayer reenvia/atualiza.")
}

func (s *Service) handlePlay(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /play num supergrupo com voice chat. 🎧")
	}
	query := commandArgs(ctx)
	if query == "" {
		return s.reply(ctx, "Uso: /play <nome da música ou URL>\nEx.: /play blinding lights")
	}
	name, userID := requesterName(ctx)

	// Staged feedback (like other music bots): Buscando -> Preparando ->
	// queued. The download/convert/join stages happen right after this in
	// the playback worker, mirrored by the panel's "Preparando..." state.
	status, _ := s.replyMsg(ctx, "🔍 Buscando...\n⏳ Preparando a música em alta qualidade...")

	// NOTE: pending deletion tracking is registered only after Enqueue
	// in the starts-now case below. Registering it before Enqueue would
	// let the Enqueue notify render delete the status before we can
	// turn it into a queue notice.
	// A fresh /play lifts any stop suppression so playback renders
	// again (the Enqueue notify below is the first snapshot), and
	// re-arms the no-call notice for a new failure episode.
	s.clearStopped(ref.ID)
	s.clearJoinErrorEpisode(ref.ID)
	snap, _, added, err := s.players.Enqueue(context.Background(), ref, query, name, userID)
	if err != nil {
		if status != nil {
			s.editStatus(ref.ID, status.MessageId, "❌ Não consegui preparar essa música:\n"+err.Error())
			return nil
		}
		return s.reply(ctx, "❌ Não consegui preparar essa música:\n"+err.Error())
	}

	firstTitle := query
	if added > 0 && len(snap.Queue) >= added {
		firstTitle = snap.Queue[len(snap.Queue)-added].Title
	} else if snap.CurrentTitle != "" {
		firstTitle = snap.CurrentTitle
	}
	queuedBehind := snap.CurrentTitle != "" && snap.CurrentTitle != firstTitle

	if queuedBehind {
		// A track is already current/playing: turn the status into a
		// standalone queue notice (kept visible, NOT deleted by later
		// panel renders) and delete only the /play command message.
		// The existing panel is merely edited (queue count) by render.
		if status != nil {
			s.editQueueNotice(ref.ID, status.MessageId, queueNoticeText(firstTitle, added))
		} else {
			_ = s.reply(ctx, queueNoticeText(firstTitle, added))
		}
		if ctx.EffectiveMessage != nil {
			if _, derr := s.bot.DeleteMessage(ref.ID, ctx.EffectiveMessage.MessageId, nil); derr != nil {
				s.logger.Debug("delete /play command failed", "chat_id", ref.ID, "error", derr)
			}
		}
		return nil
	}

	if status != nil {
		// Starts now: leave the Buscando/Preparando status standing
		// during preparation; render() deletes it (and the /play
		// command) when the panel first appears already playing.
		if ctx.EffectiveMessage != nil {
			s.setPending(ref.ID, status.MessageId, ctx.EffectiveMessage.MessageId)
		}
		return nil
	}
	return s.reply(ctx, fmt.Sprintf("🎵 Na fila: %s", firstTitle))
}

func queueNoticeText(title string, added int) string {
	if added > 1 {
		return fmt.Sprintf("🎵 “%s” foi adicionada à fila (+%d músicas)", title, added-1)
	}
	return fmt.Sprintf("🎵 “%s” foi adicionada à fila", title)
}

func (s *Service) handleQueue(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /queue num supergrupo. 🎧")
	}
	snap, ok := s.players.Snapshot(ref)
	if !ok || (snap.Current == nil && len(snap.Queue) == 0 && snap.CurrentTitle == "") {
		return s.reply(ctx, "📃 A fila está vazia. Use /play <música>.")
	}
	if isNoActiveVoiceChatSnapshot(snap) {
		return s.reply(ctx, noActiveVoiceChatText)
	}
	// Rich is main: force its inline queue open instead of opening
	// the classic queue view next to it. Classic queue view remains
	// the fallback when no rich panel could be created.
	s.richNotify(snap, true)
	if s.richActiveOrCreating(ref.ID) {
		s.setRichQueueOpen(ref.ID, true)
		s.richNotify(snap, true)
		return nil
	}
	s.setView(ref.ID, "queue")
	s.render(snap, true)
	return nil
}

func (s *Service) handleNow(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /now num supergrupo. 🎧")
	}
	s.setView(ref.ID, "player")
	snap, ok := s.players.Snapshot(ref)
	if !ok || (snap.Current == nil && len(snap.Queue) == 0 && snap.CurrentTitle == "") {
		return s.reply(ctx, "Nada tocando no momento. Use /play <música>.")
	}
	if isNoActiveVoiceChatSnapshot(snap) {
		return s.reply(ctx, noActiveVoiceChatText)
	}
	// Rich is main: refresh/create it; classic render is the fallback
	// when no rich panel could be created (send failing/backing off).
	s.richNotify(snap, true)
	if s.richActiveOrCreating(ref.ID) {
		return nil
	}
	s.render(snap, true)
	return nil
}

func (s *Service) handleSkip(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /skip num supergrupo. 🎧")
	}
	snap, ok := s.players.Skip(ref)
	if !ok {
		if snap.CurrentTitle != "" && len(snap.Queue) == 0 {
			return s.reply(ctx, "Não tem música na fila — a atual continua tocando. 🎵")
		}
		return s.reply(ctx, "Nada para pular.")
	}
	return s.reply(ctx, "⏭ Pulando...")
}

func (s *Service) handlePause(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /pause num supergrupo. 🎧")
	}
	snap, ok := s.players.TogglePause(ref)
	if !ok {
		return s.reply(ctx, "Nada tocando no momento.")
	}
	if snap.Paused {
		return s.reply(ctx, "⏸ Pausado.")
	}
	return s.reply(ctx, "▶ Continuando.")
}

func (s *Service) handleResume(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /resume num supergrupo. 🎧")
	}
	// An explicit /resume is a new attempt: allow the no-call
	// message to fire again if this attempt also fails to join.
	s.clearJoinErrorEpisode(ref.ID)
	snap, _ := s.players.Snapshot(ref)
	if snap.Paused {
		s.players.TogglePause(ref)
		snap, _ = s.players.Snapshot(ref)
	}
	if !snap.Running {
		// Worker stopped (e.g. after a join failure): actually restart it
		// instead of only flipping the paused flag.
		if _, err := s.players.Resume(ref); err != nil {
			if errors.Is(err, player.ErrNothingPlaying) {
				return s.reply(ctx, "Nada na fila. Use /play <música>.")
			}
			return s.reply(ctx, "❌ "+err.Error())
		}
		return s.reply(ctx, "▶ Iniciando... se o voice chat ainda não estiver aberto, inicie-o como admin.")
	}
	return s.reply(ctx, "▶ Continuando.")
}

func (s *Service) handleStop(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /stop num supergrupo. 🎧")
	}
	s.markStopped(ref.ID)
	_, had := s.players.Stop(ref)
	s.clearPanel(ref.ID)
	if !had {
		return s.reply(ctx, "Já está parado.")
	}
	return s.reply(ctx, "⏹ Parado. Fila limpa.")
}

func (s *Service) handleSeek(b *gotgbot.Bot, ctx *ext.Context) error {
	ref, isSuper := chatRef(ctx)
	if !isSuper {
		return s.reply(ctx, "Use /seek num supergrupo. 🎧")
	}
	arg := strings.TrimSpace(commandArgs(ctx))
	secs, err := strconv.Atoi(arg)
	if err != nil {
		return s.reply(ctx, "Uso: /seek <segundos> (negativo volta, positivo avança)\nEx.: /seek -30 ou /seek 45")
	}
	if !s.players.Seek(ref, time.Duration(secs)*time.Second) {
		return s.reply(ctx, "Não consegui aplicar o seek agora.")
	}
	return s.reply(ctx, fmt.Sprintf("⏩ Seek de %s.", formatSigned(secs)))
}

func formatSigned(secs int) string {
	if secs >= 0 {
		return "+" + strconv.Itoa(secs) + "s"
	}
	return strconv.Itoa(secs) + "s"
}

// ---------- callbacks (buttons) ----------

func (s *Service) handleCallback(b *gotgbot.Bot, ctx *ext.Context) error {
	cq := ctx.CallbackQuery
	if cq == nil || cq.Message == nil {
		return nil
	}
	chat := cq.Message.GetChat()
	chatID := chat.Id

	answer := func(text string) {
		_, _ = b.AnswerCallbackQuery(cq.Id, &gotgbot.AnswerCallbackQueryOpts{Text: text})
	}

	// Callback format: "controls <action> <chatID> [entryID]".
	fields := strings.Fields(cq.Data)
	if len(fields) < 3 || fields[0] != "controls" {
		answer("Botão inválido.")
		return nil
	}
	cbChatID, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || cbChatID != chatID {
		answer("Botão inválido.")
		return nil
	}
	action := fields[1]

	ref := player.ChatRef{ID: chatID, Username: chat.Username}

	switch action {
	case "queue":
		if s.hasRichPanel(chatID) {
			// Rich player: flip the persisted queue state; the
			// edit that follows carries it as IsOpen.
			s.toggleRichQueue(chatID)
			if snap, ok := s.players.Snapshot(ref); ok {
				s.richNotify(snap, true)
			}
			answer("")
			return nil
		}
		s.setView(chatID, "queue")
		answer("")
	case "back":
		s.setView(chatID, "player")
		answer("")
	case "pause", "resume":
		if cur, has := s.players.Snapshot(ref); has {
			if action == "pause" && cur.Paused {
				answer("⏸ Pausado")
				return nil
			}
			if action == "resume" && !cur.Paused {
				answer("▶ Continuando")
				return nil
			}
		}
		snap, ok := s.players.TogglePause(ref)
		if !ok {
			answer("Nada tocando.")
			return nil
		}
		if snap.Paused {
			answer("⏸ Pausado")
		} else {
			answer("▶ Continuando")
		}
	case "skip":
		snap, ok := s.players.Skip(ref)
		if !ok {
			if snap.CurrentTitle != "" && len(snap.Queue) == 0 {
				answer("Sem música na fila — a atual continua 🎵")
			} else {
				answer("Nada para pular.")
			}
			return nil
		}
		answer("⏭ Pulando")
	case "stop":
		s.markStopped(chatID)
		s.players.Stop(ref)
		s.clearPanel(chatID)
		answer("⏹ Parado")
		return nil
	case "replay":
		_, loop := s.players.ToggleLoop(ref)
		if loop {
			answer("🔁 Loop ligado")
		} else {
			answer("Loop desligado")
		}
	case "seekback":
		s.players.Seek(ref, -30*time.Second)
		answer("⏪ -30s")
	case "seekfwd":
		s.players.Seek(ref, 30*time.Second)
		answer("⏩ +30s")
	case "delnotice":
		if len(fields) < 4 {
			answer("Botão inválido.")
			return nil
		}
		targetID, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			answer("Botão inválido.")
			return nil
		}
		if _, err := b.DeleteMessage(chatID, targetID, nil); err != nil {
			answer("Não consegui apagar (sem permissão?)")
			return nil
		}
		answer("🗑 Mensagem apagada")
		return nil
	case "playnow", "del":
		if len(fields) < 4 {
			answer("Botão inválido.")
			return nil
		}
		entryID, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil {
			answer("Botão inválido.")
			return nil
		}
		if action == "playnow" {
			if _, ok := s.players.PlayNowQueued(ref, entryID); !ok {
				answer("Essa faixa não está mais na fila.")
				return nil
			}
			answer("▶ Tocando agora")
		} else {
			if _, ok := s.players.RemoveQueued(ref, entryID); !ok {
				answer("Essa faixa não está mais na fila.")
				return nil
			}
			answer("🗑 Removida da fila")
		}
	default:
		answer("Ação desconhecida.")
		return nil
	}

	if snap, ok := s.players.Snapshot(ref); ok {
		s.render(snap, true)
	}
	return nil
}

// clearPanel deletes the panel message (when the bot has permission) and
// resets its tracking state, so no empty idle panel is sent afterwards.
// Deleting is best-effort: without delete permission the panel stays, but
// its tracked messageID is cleared so renders stop resurrecting it.
func (s *Service) clearPanel(chatID int64) {
	s.clearRichPanel(chatID)
	s.deleteClassicPanel(chatID)
}

// deleteClassicPanel deletes the classic panel message (best-effort)
// and resets its tracking state. Also used when a rich panel takes
// over a chat, so the two players never coexist.
func (s *Service) deleteClassicPanel(chatID int64) {
	s.mu.Lock()
	p := s.panels[chatID]
	var messageID int64
	if p != nil {
		messageID = p.messageID
		p.messageID = 0
		p.view = "player"
		p.sig = ""
		p.hasPhoto = false
		p.photoFileID = ""
		p.thumbKey = ""
		p.trackKey = ""
		p.nextAllowed = time.Time{}
	}
	s.mu.Unlock()
	if messageID != 0 && s.bot != nil {
		if _, err := s.bot.DeleteMessage(chatID, messageID, nil); err != nil && s.logger != nil {
			s.logger.Debug("delete classic panel failed", "chat_id", chatID, "error", err)
		}
	}
}

func (s *Service) setView(chatID int64, view string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.panels[chatID]; p != nil {
		p.view = view
	}
}

// ---------- panel rendering ----------

func (s *Service) render(snap player.Snapshot, force bool) {
	if s.isStopped(snap.ChatID) || isNoActiveVoiceChatSnapshot(snap) {
		return
	}
	// Renders arrive from many goroutines (enqueue handler, playback
	// worker, button callbacks). Serialize the whole read-decide-send
	// cycle or two concurrent renders can both decide to send a new
	// panel message, leaving orphan duplicates in the chat.
	s.renderMu.Lock()
	defer s.renderMu.Unlock()

	s.mu.Lock()
	panel := s.panels[snap.ChatID]
	view := "player"
	var pMessageID int64
	var pGen int64
	var pSig, pThumbKey, pPhotoFileID, pTrackKey string
	var pHasPhoto bool
	var pNextAllowed time.Time
	if panel != nil {
		if panel.view != "" {
			view = panel.view
		}
		pMessageID = panel.messageID
		pGen = panel.gen
		pSig = panel.sig
		pHasPhoto = panel.hasPhoto
		pThumbKey = panel.thumbKey
		pPhotoFileID = panel.photoFileID
		pTrackKey = panel.trackKey
		pNextAllowed = panel.nextAllowed
	}
	gen := snap.Generation
	if gen <= 0 {
		gen = 1
	}
	s.mu.Unlock()

	// The rich player is main: while one is live (or being created)
	// for this chat, the classic panel NEVER renders — any view,
	// forced or not. (The stale "queue" view in particular used to
	// leak classic renders alongside the rich player.) Without a
	// rich panel this is the fallback path and renders as before.
	if s.richActiveOrCreating(snap.ChatID) {
		return
	}

	caption, sig := s.panelCaption(snap, view)
	thumbURL := snap.CurrentThumbURL
	thumbKey := thumbKeyOf(snap)
	hasThumb := thumbURL != ""
	if shouldSuppressPanel(snap, pMessageID != 0, force) {
		// First panel waits until playback actually starts; the
		// Buscando/Preparando status covers the preparation phase.
		return
	}
	if !pNextAllowed.IsZero() && time.Now().Before(pNextAllowed) {
		// Telegram asked us to back off (flood control); the next
		// ticker tick after the window will render again because the
		// stored signature was not updated.
		return
	}
	if pMessageID != 0 && trackChanged(pTrackKey, snap) {
		// New track playing: the player goes out as a NEW message
		// at the end of the chat and the previous one is deleted,
		// instead of editing a message buried up in the history
		// (same semantics as the rich player; loop restarts and
		// pause/seek/queue edits never land here — see
		// trackChanged). Clearing the tracked ID before sending
		// makes a failed send retry as a fresh send on the next
		// render/tick, gated by the flood backoff the send sets.
		_, _ = s.bot.DeleteMessage(snap.ChatID, pMessageID, nil)
		s.mu.Lock()
		if p := s.panels[snap.ChatID]; p != nil && p.messageID == pMessageID {
			p.messageID = 0
		}
		s.mu.Unlock()
		pMessageID = 0
	}
	if pMessageID != 0 && pGen == gen && !force && pSig == sig {
		return
	}

	markup := s.panelKeyboard(snap, gen, view)

	// curKey is the identity of the track now shown; keepKey is
	// what edits record: the key the message was sent for (so a
	// preparing next track does not mask the resend when it starts
	// playing), adopting curKey only when none was recorded yet
	// (panel created idle/preparing).
	curKey := trackKeyOf(snap)
	keepKey := pTrackKey
	if keepKey == "" {
		keepKey = curKey
	}
	updatePanel := func(messageID int64, hasPhoto bool, photoFileID, tk, trackKey string) {
		s.mu.Lock()
		if s.panels[snap.ChatID] == nil {
			s.panels[snap.ChatID] = &panelState{}
		}
		p := s.panels[snap.ChatID]
		p.messageID = messageID
		p.gen = gen
		p.view = view
		p.sig = sig
		p.hasPhoto = hasPhoto
		p.photoFileID = photoFileID
		p.thumbKey = tk
		p.trackKey = trackKey
		p.nextAllowed = time.Time{}
		s.mu.Unlock()
	}
	sendText := func() bool {
		s.deletePending(snap.ChatID)
		msg, err := s.bot.SendMessage(snap.ChatID, caption, &gotgbot.SendMessageOpts{
			ParseMode:   "HTML",
			ReplyMarkup: markup,
		})
		if err != nil {
			s.logger.Warn("send panel failed", "chat_id", snap.ChatID, "error", err)
			if d := parseRetryAfter(err); d > 0 {
				s.setRetryAfter(snap.ChatID, d)
			}
			return false
		}
		updatePanel(msg.MessageId, false, "", thumbKey, curKey)
		return true
	}
	sendPhotoPanel := func() bool {
		s.deletePending(snap.ChatID)
		opts := &gotgbot.SendPhotoOpts{Caption: caption, ParseMode: "HTML", ReplyMarkup: markup}
		if path, err := s.ensureThumbFile(thumbURL); err == nil {
			if f, ferr := os.Open(path); ferr == nil {
				msg, serr := s.bot.SendPhoto(snap.ChatID, gotgbot.InputFileByReader("thumb.jpg", f), opts)
				_ = f.Close()
				if serr == nil {
					updatePanel(msg.MessageId, true, largestPhotoID(msg), thumbKey, curKey)
					return true
				}
				if d := parseRetryAfter(serr); d > 0 {
					s.setRetryAfter(snap.ChatID, d)
					return false
				}
				s.logger.Debug("sendPhoto upload failed, trying URL", "chat_id", snap.ChatID, "error", serr)
			}
		} else {
			s.logger.Debug("thumb download failed, trying URL", "chat_id", snap.ChatID, "error", err)
		}
		msg, err := s.bot.SendPhoto(snap.ChatID, gotgbot.InputFileByURL(thumbURL), opts)
		if err != nil {
			s.logger.Debug("sendPhoto URL failed", "chat_id", snap.ChatID, "error", err)
			if d := parseRetryAfter(err); d > 0 {
				s.setRetryAfter(snap.ChatID, d)
			}
			return false
		}
		updatePanel(msg.MessageId, true, largestPhotoID(msg), thumbKey, curKey)
		return true
	}

	if pMessageID != 0 {
		// Existing panel (any generation: reuse the same message across
		// worker restarts instead of deleting + resending a new player).
		// Any queued /play statuses are now reflected in the panel
		// (queue count), so clean them up here too.
		s.deletePending(snap.ChatID)
		handled := false
		if pHasPhoto {
			if !hasThumb && thumbKey != pThumbKey {
				// New track without a thumbnail: a photo message cannot
				// become text, so delete and recreate below.
				_, _ = s.bot.DeleteMessage(snap.ChatID, pMessageID, nil)
			} else if hasThumb && thumbKey != pThumbKey {
				media, closer := s.thumbMedia(thumbURL, caption)
				edited, _, err := s.bot.EditMessageMedia(*media, &gotgbot.EditMessageMediaOpts{
					ChatId:      snap.ChatID,
					MessageId:   pMessageID,
					ReplyMarkup: markup,
				})
				if closer != nil {
					_ = closer.Close()
				}
				if err == nil || isNotModified(err) {
					fid := largestPhotoID(edited)
					if fid == "" {
						fid = pPhotoFileID
					}
					updatePanel(pMessageID, true, fid, thumbKey, keepKey)
					handled = true
				} else if isMessageGone(err) {
					s.logger.Debug("editMessageMedia failed (message gone), recreating", "chat_id", snap.ChatID, "error", err)
				} else {
					// Transient/flood error: keep the existing panel and
					// retry on the next tick instead of sending a new
					// panel (which compounds flood limits/duplicates).
					s.setRetryAfter(snap.ChatID, parseRetryAfter(err))
					s.logger.Warn("editMessageMedia failed (transient), will retry", "chat_id", snap.ChatID, "error", err)
					return
				}
			} else {
				_, _, err := s.bot.EditMessageCaption(&gotgbot.EditMessageCaptionOpts{
					ChatId:      snap.ChatID,
					MessageId:   pMessageID,
					Caption:     caption,
					ParseMode:   "HTML",
					ReplyMarkup: markup,
				})
				if err == nil || isNotModified(err) {
					updatePanel(pMessageID, true, pPhotoFileID, pThumbKey, keepKey)
					handled = true
				} else if isMessageGone(err) {
					s.logger.Debug("editMessageCaption failed (message gone), recreating", "chat_id", snap.ChatID, "error", err)
				} else {
					s.setRetryAfter(snap.ChatID, parseRetryAfter(err))
					s.logger.Warn("editMessageCaption failed (transient), will retry", "chat_id", snap.ChatID, "error", err)
					return
				}
			}
		} else if hasThumb && thumbKey != pThumbKey {
			// Text panel -> photo only when the track changed. On the
			// same track, keep editing the existing text panel instead
			// of deleting/recreating it (duplicate player messages).
			_, _ = s.bot.DeleteMessage(snap.ChatID, pMessageID, nil)
		} else {
			_, _, err := s.bot.EditMessageText(&gotgbot.EditMessageTextOpts{
				ChatId:      snap.ChatID,
				MessageId:   pMessageID,
				Text:        caption,
				ParseMode:   "HTML",
				ReplyMarkup: markup,
			})
			if err == nil || isNotModified(err) {
				updatePanel(pMessageID, false, "", thumbKey, keepKey)
				handled = true
			} else if isMessageGone(err) {
				s.logger.Debug("editMessageText failed (message gone), recreating", "chat_id", snap.ChatID, "error", err)
			} else {
				s.setRetryAfter(snap.ChatID, parseRetryAfter(err))
				s.logger.Warn("editMessageText failed (transient), will retry", "chat_id", snap.ChatID, "error", err)
				return
			}
		}
		if handled {
			return
		}
		s.mu.Lock()
		if p := s.panels[snap.ChatID]; p != nil && p.messageID == pMessageID {
			p.messageID = 0
		}
		s.mu.Unlock()
	}

	if hasThumb && sendPhotoPanel() {
		return
	}
	sendText()
}

// panelCaption builds the HTML caption/text for the panel and a dedupe
// signature. The track title links to the source page when known.
func (s *Service) panelCaption(snap player.Snapshot, view string) (string, string) {
	if view == "queue" {
		var b strings.Builder
		b.WriteString("📃 <b>Fila</b>\n\n")
		if snap.CurrentTitle != "" {
			b.WriteString("▶ Tocando: " + esc(truncateRunes(snap.CurrentTitle, 80)) + "\n\n")
		}
		if len(snap.Queue) == 0 {
			b.WriteString("Nenhuma música na fila.")
		} else {
			// Titles/positions live on the queue buttons below; the
			// caption only summarizes.
			fmt.Fprintf(&b, "%d música(s) na fila — use os botões abaixo.", len(snap.Queue))
			if len(snap.Queue) > queueButtonLimit {
				fmt.Fprintf(&b, "\nMostrando %d de %d.", queueButtonLimit, len(snap.Queue))
			}
		}
		return strings.TrimSpace(b.String()), "queue|" + snap.CurrentTitle + "|" + snap.CurrentThumbURL + "|" + queueSig(snap.Queue)
	}

	title := snap.CurrentTitle
	if snap.Current != nil && snap.Current.Title != "" {
		title = snap.Current.Title
	}
	title = truncateRunes(title, 140)

	var b strings.Builder
	switch {
	case snap.State == player.StatePreparing:
		b.WriteString("⏳ <b>Preparando...</b>\n")
	case snap.Paused:
		b.WriteString("⏸ <b>Pausado</b>\n")
	case snap.State == player.StatePlaying:
		// No "playing now" header; the title line follows directly.
	default:
		b.WriteString("🎵 <b>Music Bot</b>\n")
	}

	if title != "" {
		if snap.CurrentWebpageURL != "" {
			fmt.Fprintf(&b, "<a href=\"%s\">%s</a>\n", esc(snap.CurrentWebpageURL), esc(title))
		} else {
			b.WriteString(esc(title) + "\n")
		}
	}
	if snap.CurrentArtist != "" {
		b.WriteString("🎤 " + esc(truncateRunes(snap.CurrentArtist, 80)) + "\n")
	}
	if snap.Current != nil {
		if d := formatDuration(snap.Current.Duration); d != "" {
			pos := snap.Position
			if pos < 0 {
				pos = 0
			}
			if pos > snap.Current.Duration {
				pos = snap.Current.Duration
			}
			fmt.Fprintf(&b, "%s %s / %s\n", progressBar(pos, snap.Current.Duration), formatDuration(pos), d)
		}
		if snap.Current.RequestedByName != "" {
			b.WriteString("Pedido por " + esc(snap.Current.RequestedByName) + "\n")
		}
	} else if snap.WaitingForVC {
		b.WriteString("Aguardando voice chat — inicie a chamada e use /resume.\n")
	}
	b.WriteString(fmt.Sprintf("📃 Fila: %d música(s)", len(snap.Queue)))
	if snap.Loop {
		b.WriteString(" • 🔁 loop ligado")
	}
	if snap.LastError != "" && snap.State == player.StateIdle {
		b.WriteString("\n\n⚠️ " + esc(snap.LastError))
	}

	// Position bucket (5s) drives the periodic progress refresh without
	// editing the message too often (Telegram flood limits).
	posBucket := 0
	if snap.Current != nil && snap.Current.Duration > 0 {
		posBucket = int(snap.Position.Seconds()) / 5
	}
	sig := string(snap.State) + "|" + title + "|" + snap.CurrentArtist + "|" + snap.CurrentWebpageURL + "|" + snap.CurrentThumbURL + "|" +
		strconv.FormatBool(snap.Paused) + "|" + strconv.FormatBool(snap.Loop) + "|" +
		strconv.Itoa(len(snap.Queue)) + "|" + queueSig(snap.Queue) + "|" + snap.LastError + "|" + strconv.Itoa(posBucket)
	return strings.TrimSpace(b.String()), sig
}

func esc(s string) string { return html.EscapeString(s) }

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

func progressBar(pos, total time.Duration) string {
	if total <= 0 {
		return ""
	}
	// 12 cells; the boundary cell is drawn
	// half-painted (◧) while the playhead is inside it, so progress
	// moves in half-cell steps instead of jumping whole squares.
	const cells = 12
	if pos < 0 {
		pos = 0
	}
	if pos > total {
		pos = total
	}
	scaled := int64(pos) * cells
	full := int(scaled / int64(total))
	frac := float64(scaled%int64(total)) / float64(total)
	if full >= cells {
		return strings.Repeat("▰", cells)
	}
	b := strings.Builder{}
	b.WriteString(strings.Repeat("▰", full))
	used := full
	if frac >= 0.75 {
		b.WriteString("▰")
		used++
	} else if frac >= 0.25 {
		b.WriteString("◧")
		used++
	}
	b.WriteString(strings.Repeat("▱", cells-used))
	return b.String()
}

// trackKeyOf identifies the prepared track of a snapshot for
// player-message resend decisions. Empty while no track is prepared
// (idle/preparing: the next track's identity is not settled yet, so
// no resend may fire). CacheKey/FilePath are stable for the whole
// playback of one prepared track; title+duration is the fallback
// when neither exists.
//
// Loop semantics (deliberate): a loop restart replays the SAME
// prepared track, so the key does not change and the player is
// edited in place — never resent. The same applies to the same
// song queued twice in a row. Only a genuinely different track
// reaching Playing/Paused resends the player as a new message.
func trackKeyOf(snap player.Snapshot) string {
	if snap.Current == nil {
		return ""
	}
	if snap.Current.CacheKey != "" {
		return "k:" + snap.Current.CacheKey
	}
	if snap.Current.FilePath != "" {
		return "f:" + snap.Current.FilePath
	}
	if snap.Current.Title != "" {
		return "t:" + snap.Current.Title + "|" + snap.Current.Duration.String()
	}
	return ""
}

// trackChanged reports whether snap shows a different track than
// the one a live player message was sent for (storedKey), already
// Playing/Paused. Pause/resume/seek/queue/progress of the same
// track, preparing of the next one and loop restarts all return
// false: those edit the existing message.
func trackChanged(storedKey string, snap player.Snapshot) bool {
	if storedKey == "" {
		return false
	}
	if snap.State != player.StatePlaying && snap.State != player.StatePaused {
		return false
	}
	key := trackKeyOf(snap)
	return key != "" && key != storedKey
}

func thumbKeyOf(snap player.Snapshot) string {
	if snap.Current != nil && snap.Current.CacheKey != "" {
		return "k:" + snap.Current.CacheKey
	}
	return "u:" + snap.CurrentThumbURL
}

func isNotModified(err error) bool {
	return err != nil && strings.Contains(err.Error(), "message is not modified")
}

var retryAfterRe = regexp.MustCompile(`(?i)retry after (\d+)`)

// parseRetryAfter extracts Telegram's flood-wait duration, if present.
func parseRetryAfter(err error) time.Duration {
	if err == nil {
		return 0
	}
	m := retryAfterRe.FindStringSubmatch(err.Error())
	if m == nil {
		return 0
	}
	n, cerr := strconv.Atoi(m[1])
	if cerr != nil || n < 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// isMessageGone reports whether a panel edit failed because the message
// no longer exists (only then should the panel be recreated).
func isMessageGone(err error) bool {
	if err == nil || isNotModified(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "message to edit not found") ||
		strings.Contains(msg, "message_id_invalid") ||
		(strings.Contains(msg, "message") && strings.Contains(msg, "not found"))
}

// setRetryAfter records a per-chat flood-control deadline; renders are
// skipped until it passes (the stored signature is left untouched so the
// next render retries the same update).
func (s *Service) setRetryAfter(chatID int64, d time.Duration) {
	if d <= 0 {
		d = 5 * time.Second
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.panels == nil {
		s.panels = make(map[int64]*panelState)
	}
	p := s.panels[chatID]
	if p == nil {
		p = &panelState{}
		s.panels[chatID] = p
	}
	p.nextAllowed = time.Now().Add(d)
}

func largestPhotoID(msg *gotgbot.Message) string {
	if msg == nil || len(msg.Photo) == 0 {
		return ""
	}
	return msg.Photo[len(msg.Photo)-1].FileId
}

func queueSig(queue []*player.QueueEntry) string {
	parts := make([]string, 0, len(queue))
	for _, e := range queue {
		parts = append(parts, fmt.Sprintf("%d:%s", e.ID, e.Title))
	}
	return strings.Join(parts, ";")
}

// queueButtonLimit caps how many queued tracks get button rows in the
// queue view (the caption notes when more exist).
const queueButtonLimit = 10

// Button styles (Telegram Bot API): "success" = green, "danger" = red,
// "primary" = blue.
const (
	btnGreen = "success"
	btnRed   = "danger"
	btnBlue  = "primary"
)

func (s *Service) panelKeyboard(snap player.Snapshot, gen int64, view string) gotgbot.InlineKeyboardMarkup {
	// Callback format: "controls <action> <chatID> [entryID]".
	cb := func(action string) string { return fmt.Sprintf("controls %s %d", action, snap.ChatID) }
	cbID := func(action string, entryID int64) string {
		return fmt.Sprintf("controls %s %d %d", action, snap.ChatID, entryID)
	}

	if view == "queue" {
		rows := make([][]gotgbot.InlineKeyboardButton, 0, queueButtonLimit+1)
		for i, e := range snap.Queue {
			if i >= queueButtonLimit {
				break
			}
			titleBtn := gotgbot.InlineKeyboardButton{
				Text:     truncateRunes(e.Title, 28),
				Disabled: &gotgbot.DisabledButton{},
			}
			if e.WebpageURL != "" {
				titleBtn.Disabled = nil
				titleBtn.Url = e.WebpageURL
			}
			rows = append(rows, []gotgbot.InlineKeyboardButton{
				{Text: fmt.Sprintf("%d", i+1), Disabled: &gotgbot.DisabledButton{}},
				titleBtn,
				{Text: "▷", CallbackData: cbID("playnow", e.ID), Style: btnGreen},
				{Text: "🗑", CallbackData: cbID("del", e.ID), Style: btnRed},
			})
		}
		rows = append(rows, []gotgbot.InlineKeyboardButton{
			{Text: "⬅️", CallbackData: cb("back"), Style: btnBlue},
		})
		return gotgbot.InlineKeyboardMarkup{InlineKeyboard: rows}
	}

	// Single row for both the rich (main) and classic (fallback)
	// players. Play and pause are ONE slot, not two buttons: it
	// shows II (pause, red) while playing/pausable and ▷ (resume,
	// green) while paused — the pause icon takes the play icon's
	// place. Replay and skip are blue; stop is always red.
	toggleBtn := gotgbot.InlineKeyboardButton{Text: "II", CallbackData: cb("pause"), Style: btnRed}
	if snap.Paused {
		toggleBtn.Text = "▷"
		toggleBtn.CallbackData = cb("resume")
		toggleBtn.Style = btnGreen
	}
	loopLabel := "⥁"
	if snap.Loop {
		loopLabel = "⥁✓"
	}

	return gotgbot.InlineKeyboardMarkup{InlineKeyboard: [][]gotgbot.InlineKeyboardButton{{
		toggleBtn,
		{Text: loopLabel, CallbackData: cb("replay"), Style: btnBlue},
		{Text: "‣‣I", CallbackData: cb("skip"), Style: btnBlue},
		{Text: "▢", CallbackData: cb("stop"), Style: btnRed},
	}}}
}

// WithOwnerClean wires the owner-only /clean command: ownerID from
// OWNER_ID and the cache wipe function. Without it (or for anyone
// else) /clean is completely silent, same pattern as the owner's
// /swap in UnoKamikaze.
func (s *Service) WithOwnerClean(ownerID int64, cleaner func() (int, int64, int)) *Service {
	s.ownerID = ownerID
	s.cacheCleaner = cleaner
	return s
}

func (s *Service) handleClean(b *gotgbot.Bot, ctx *ext.Context) error {
	_, userID := requesterName(ctx)
	text, ok := s.cleanCommand(userID)
	if !ok {
		return nil // silêncio total pra não-dono / sem OWNER_ID
	}
	return s.reply(ctx, text)
}

// WithAdminApp wires the owner-only /admin command: ownerID from
// OWNER_ID and appURL from APP_URL (public HTTPS base of the Mini
// App). Independent of WithOwnerClean — call both, in any order;
// a zero ownerID here never wipes an owner set by WithOwnerClean.
func (s *Service) WithAdminApp(ownerID int64, appURL string) *Service {
	if ownerID != 0 {
		s.ownerID = ownerID
	}
	s.appURL = appURL
	return s
}

func (s *Service) handleAdmin(b *gotgbot.Bot, ctx *ext.Context) error {
	_, userID := requesterName(ctx)
	text, markup, ok := s.adminCommand(userID)
	if !ok {
		return nil // silêncio total pra não-dono / sem OWNER_ID
	}
	if ctx.EffectiveMessage == nil {
		return nil
	}
	opts := &gotgbot.SendMessageOpts{}
	if markup != nil {
		opts.ReplyMarkup = *markup
	}
	if _, err := ctx.EffectiveMessage.Reply(b, text, opts); err != nil {
		if markup != nil {
			// Inline web_app buttons are private-chat only in the
			// Bot API; in a group the send is rejected. Answer
			// without the button (and without leaking the URL).
			return s.reply(ctx, text+"\nAbre o /admin no privado com o bot pra usar o botão do painel.")
		}
		return err
	}
	return nil
}

// adminCommand is the testable core of /admin: only the owner gets
// an answer; without APP_URL the owner is told what to configure
// instead of receiving a dead button.
func (s *Service) adminCommand(userID int64) (string, *gotgbot.InlineKeyboardMarkup, bool) {
	if s.ownerID == 0 || userID != s.ownerID {
		return "", nil, false
	}
	base := strings.TrimRight(strings.TrimSpace(s.appURL), "/")
	if base == "" {
		return "⚠️ Painel admin não configurado: falta definir APP_URL (URL pública HTTPS do app) no ambiente do bot e reiniciar.", nil, true
	}
	markup := &gotgbot.InlineKeyboardMarkup{InlineKeyboard: [][]gotgbot.InlineKeyboardButton{{
		{
			Text:   "🛠 Abrir painel admin",
			WebApp: &gotgbot.WebAppInfo{Url: base + "/admin"},
			Style:  btnBlue,
		},
	}}}
	return "🛠 Painel admin:", markup, true
}

// cleanCommand is the testable core of /clean.
func (s *Service) cleanCommand(userID int64) (string, bool) {
	if s.ownerID == 0 || userID != s.ownerID || s.cacheCleaner == nil {
		return "", false
	}
	deleted, freed, preserved := s.cacheCleaner()
	text := fmt.Sprintf("🧹 Cache limpo: %d arquivo(s), %d MB liberados.", deleted, freed/(1024*1024))
	if preserved > 0 {
		text += fmt.Sprintf(" (%d em uso preservado(s) — tocando/próxima.)", preserved)
	}
	return text, true
}
