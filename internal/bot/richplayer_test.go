package bot

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"

	"musicbot/internal/player"
)

func richSnap() player.Snapshot {
	return player.Snapshot{
		ChatID:            -100123,
		State:             player.StatePlaying,
		CurrentTitle:      "Mágica",
		CurrentArtist:     "Calcinha Preta",
		CurrentThumbURL:   "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		CurrentWebpageURL: "https://www.youtube.com/watch?v=abc",
		Position:          102 * time.Second,
		Current: &player.PreparedTrack{
			Title:           "Mágica",
			Duration:        270 * time.Second,
			RequestedByName: "Gabriel",
			Source:          "fallen",
		},
		Queue: []*player.QueueEntry{
			{ID: 7, Title: "Resenha dos Amigos 2.0", Artist: "DG", DurationEstimate: 256 * time.Second},
			{ID: 8, Title: "Mulher Casada", Artist: "Rey Vaqueiro", DurationEstimate: 188 * time.Second},
		},
	}
}

func blockTypes(msg gotgbot.InputRichMessage) []string {
	types := make([]string, 0, len(msg.Blocks))
	for _, b := range msg.Blocks {
		types = append(types, b.GetType())
	}
	return types
}

func TestRichPlayerMessagePlaying(t *testing.T) {
	msg, markup := richPlayerMessage(richSnap(), true)
	types := blockTypes(msg)
	if len(types) == 0 || types[0] != "photo" {
		t.Fatalf("first block = %v, want photo cover first", types)
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"heading", "list"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("blocks %v missing %s", types, want)
		}
	}
	for _, bad := range []string{"divider", "table", "details"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("blocks %v still contain %s (v4 mockup has none)", types, bad)
		}
	}
	if markup == nil || len(markup.InlineKeyboard) != 2 {
		t.Fatalf("markup = %+v, want 2 control rows", markup)
	}
	// Controls reuse the existing callbacks with Gabriel's colors.
	toggle := markup.InlineKeyboard[0][1]
	if toggle.CallbackData != "controls pause -100123" || toggle.Style != btnGreen {
		t.Fatalf("toggle = %+v", toggle)
	}
	// Second row is loop + stop: no 📃 queue button in the rich
	// player (the queue is inline in the message).
	if len(markup.InlineKeyboard[1]) != 2 {
		t.Fatalf("second row = %+v, want loop+stop only", markup.InlineKeyboard[1])
	}
	stop := markup.InlineKeyboard[1][1]
	if stop.CallbackData != "controls stop -100123" || stop.Style != btnRed {
		t.Fatalf("stop = %+v", stop)
	}
	for _, row := range markup.InlineKeyboard {
		for _, b := range row {
			if strings.Contains(b.CallbackData, "queue") {
				t.Fatalf("queue button still in rich controls: %+v", b)
			}
		}
	}

	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"type":"photo"`, "Mágica", "Calcinha Preta", "1:42 / 4:30",
		"Pedido por Gabriel", "Resenha dos Amigos 2.0", "Mulher Casada",
		"controls playnow -100123 7", "controls del -100123 8", "●", "━",
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("payload missing %q:\n%s", want, raw)
		}
	}
}

func TestRichPlayerMessageNoThumbNoQueue(t *testing.T) {
	snap := richSnap()
	snap.CurrentThumbURL = ""
	snap.CurrentWebpageURL = "" // no thumbnail to derive either
	snap.Queue = nil
	msg, markup := richPlayerMessage(snap, true)
	if richHasPhoto(msg) {
		t.Fatalf("photo block without thumbnail: %v", blockTypes(msg))
	}
	if strings.Contains(strings.Join(blockTypes(msg), ","), "list") {
		t.Fatalf("queue list block with empty queue: %v", blockTypes(msg))
	}
	if markup == nil {
		t.Fatal("controls missing while playing")
	}
}

func TestRichPlayerMessageNothingPlaying(t *testing.T) {
	msg, markup := richPlayerMessage(player.Snapshot{ChatID: -100123}, true)
	if markup != nil {
		t.Fatalf("markup = %+v, want nil when idle", markup)
	}
	raw, _ := json.Marshal(msg)
	if !strings.Contains(string(raw), "Nada tocando") {
		t.Fatalf("idle payload: %s", raw)
	}
}

func TestSendRichPlayerRetriesWithoutCover(t *testing.T) {
	var calls []gotgbot.InputRichMessage
	svc := &Service{logger: slog.Default()}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		calls = append(calls, msg)
		if richHasPhoto(msg) {
			return 0, errors.New("Bad Request: failed to get HTTP URL content")
		}
		return 42, nil
	}
	if err := svc.sendRichPlayer(richSnap()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || richHasPhoto(calls[1]) {
		t.Fatalf("calls = %d, second has photo = %v", len(calls), len(calls) > 1 && richHasPhoto(calls[1]))
	}
}

func TestSendRichPlayerErrorSurfaces(t *testing.T) {
	svc := &Service{logger: slog.Default()}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		return 0, errors.New("Bad Request: rich messages are not supported")
	}
	snap := richSnap()
	snap.CurrentThumbURL = ""
	snap.CurrentWebpageURL = ""
	if err := svc.sendRichPlayer(snap); err == nil {
		t.Fatal("expected error to surface")
	}
}

func TestRichPlayerV2NoTofuNoFooterTitleUnlinked(t *testing.T) {
	snap := richSnap()
	snap.Position = 0 // elapsed must still show as 0:00
	snap.Queue = snap.Queue[:1]
	snap.Queue[0].Title = "ZÉ VAQUEIRO 2023 - MUSICAS NOVAS ZÉ VAQUEIRO 2023 AS MELHORES"
	snap.Queue[0].WebpageURL = "https://www.youtube.com/watch?v=xyz"
	msg, _ := richPlayerMessage(snap, true)
	raw, _ := json.Marshal(msg)
	for _, bad := range []string{"▰", "▱", "Player Rich (teste)", "faixa(s)", `"type":"footer"`} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("payload still contains %q:\n%s", bad, raw)
		}
	}
	if !strings.Contains(string(raw), "0:00 / 4:30") {
		t.Fatalf("elapsed at zero missing:\n%s", raw)
	}
	if strings.Contains(string(raw), "A seguir") || strings.Contains(string(raw), "Ver fila") {
		t.Fatalf("queue header/collapsible still present:\n%s", raw)
	}
	// Queue title truncated, and no links at all in the payload
	// (v3 removed the source label/link).
	if strings.Contains(string(raw), "youtube.com") || strings.Contains(string(raw), "Fonte") {
		t.Fatalf("payload still carries source/link:\n%s", raw)
	}
	if strings.Contains(string(raw), "AS MELHORES") {
		t.Fatalf("queue title not truncated:\n%s", raw)
	}
}

func TestRichProgressBarAndClock(t *testing.T) {
	if got := richProgressBar(0, 100*time.Second); !strings.HasPrefix(got, "●") {
		t.Fatalf("0%% bar = %q", got)
	}
	if got := richProgressBar(50*time.Second, 100*time.Second); !strings.Contains(got, "━") || !strings.Contains(got, "●") || !strings.Contains(got, "─") {
		t.Fatalf("50%% bar = %q", got)
	}
	if got := richProgressBar(100*time.Second, 100*time.Second); strings.Contains(got, "─") {
		t.Fatalf("100%% bar = %q", got)
	}
	if got := richProgressBar(time.Second, 0); got != "" {
		t.Fatalf("unknown duration bar = %q", got)
	}
	if richClock(0) != "0:00" || richClock(-time.Second) != "0:00" || richClock(158*time.Second) != "2:38" {
		t.Fatal("richClock wrong")
	}
}

func TestRichCoverURLUpgrade(t *testing.T) {
	cases := map[[2]string]string{
		{"https://i.ytimg.com/vi/abc/mqdefault.jpg", ""}:   "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		{"https://i.ytimg.com/vi/abc/hqdefault.jpg", ""}:   "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		{"https://example.com/cover.png", ""}:              "https://example.com/cover.png",
		{"", "https://www.youtube.com/watch?v=abc123&t=4"}: "https://i.ytimg.com/vi/abc123/hqdefault.jpg",
		{"", "https://youtu.be/xyz"}:                       "https://i.ytimg.com/vi/xyz/hqdefault.jpg",
		{"", "https://example.com/track"}:                  "",
	}
	for in, want := range cases {
		if got := richCoverURL(in[0], in[1]); got != want {
			t.Fatalf("richCoverURL(%q,%q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestRichPlayerV4Layout(t *testing.T) {
	msg, _ := richPlayerMessage(richSnap(), true)
	for _, ty := range blockTypes(msg) {
		if ty == "divider" || ty == "table" || ty == "details" {
			t.Fatalf("v4 blocks still contain %s: %v", ty, blockTypes(msg))
		}
	}
	raw, _ := json.Marshal(msg)
	s := string(raw)
	for _, bad := range []string{"Fonte", "A seguir", "Ver fila", "📃"} {
		if strings.Contains(s, bad) {
			t.Fatalf("payload still contains %q:\n%s", bad, s)
		}
	}
	// Requester under the progress bar, queue tracks right below it.
	if strings.Index(s, "1:42 / 4:30") > strings.Index(s, "Pedido por Gabriel") ||
		strings.Index(s, "Pedido por Gabriel") > strings.Index(s, "Resenha dos Amigos 2.0") {
		t.Fatalf("order bar -> pedido -> fila broken:\n%s", s)
	}
	// Icon-only queue buttons, colors kept.
	for _, want := range []string{`"▷"`, `"🗑"`, `"style":"success"`, `"style":"danger"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("payload missing %q:\n%s", want, s)
		}
	}
	for _, bad := range []string{"▷ Tocar", "🗑 Remover"} {
		if strings.Contains(s, bad) {
			t.Fatalf("queue button still labeled %q:\n%s", bad, s)
		}
	}
}

func TestRichPlayerQueueOverflow(t *testing.T) {
	snap := richSnap()
	snap.Queue = nil
	for i := 0; i < 8; i++ {
		snap.Queue = append(snap.Queue, &player.QueueEntry{
			ID: int64(10 + i), Title: "Faixa", Artist: "Artista",
			RequestedByName: "Gabriel", DurationEstimate: time.Minute,
		})
	}
	msg, _ := richPlayerMessage(snap, true)
	raw, _ := json.Marshal(msg)
	s := string(raw)
	if !strings.Contains(s, "+3 faixas na fila — /fila") {
		t.Fatalf("overflow line missing:\n%s", s)
	}
	if n := strings.Count(s, "controls playnow"); n != richQueueLimit {
		t.Fatalf("inline queue items = %d, want %d", n, richQueueLimit)
	}
}

// richFake wires a Service with fake rich send/edit/delete and
// records every call.
type richFake struct {
	mu      sync.Mutex
	svc     *Service
	sent    []int64
	edited  []int64
	deleted []int64
	editErr error
	nextID  int64
	done    chan struct{}
}

func newRichFake() *richFake {
	f := &richFake{nextID: 100, done: make(chan struct{}, 64)}
	f.svc = &Service{logger: slog.Default(), richPanels: map[int64]*richPanel{}}
	f.svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.nextID++
		f.sent = append(f.sent, f.nextID)
		return f.nextID, nil
	}
	f.svc.richEditor = func(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		f.mu.Lock()
		f.edited = append(f.edited, messageID)
		err := f.editErr
		f.mu.Unlock()
		f.done <- struct{}{}
		return err
	}
	f.svc.richDeleter = func(chatID, messageID int64) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.deleted = append(f.deleted, messageID)
	}
	return f
}

func (f *richFake) counts() (sent, edited, deleted []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.sent...),
		append([]int64(nil), f.edited...),
		append([]int64(nil), f.deleted...)
}

func (f *richFake) panels() int {
	f.svc.richMu.Lock()
	defer f.svc.richMu.Unlock()
	return len(f.svc.richPanels)
}

func (f *richFake) waitEdit(t *testing.T) {
	t.Helper()
	select {
	case <-f.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rich edit")
	}
	// Let the drain goroutine settle its bookkeeping.
	time.Sleep(20 * time.Millisecond)
}

func TestRichRealtimeRegisterReplaceAndEdit(t *testing.T) {
	f := newRichFake()
	snap := richSnap()
	if err := f.svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	sent, _, _ := f.counts()
	first := sent[0]
	// Second /richplayer replaces and deletes the first message.
	if err := f.svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	sent, _, deleted := f.counts()
	if len(deleted) != 1 || deleted[0] != first {
		t.Fatalf("deleted = %v, want [%d]", deleted, first)
	}
	// Urgent event (pause) edits the live message immediately.
	snap.Paused = true
	f.svc.richNotify(snap, true)
	f.waitEdit(t)
	_, edited, _ := f.counts()
	if len(edited) != 1 || edited[0] != sent[1] {
		t.Fatalf("edited = %v, want [%d]", edited, sent[1])
	}
	// Same state again: signature dedupe, no new edit.
	f.svc.richNotify(snap, true)
	time.Sleep(50 * time.Millisecond)
	if _, edited, _ := f.counts(); len(edited) != 1 {
		t.Fatalf("duplicate edit happened: %v", edited)
	}
}

func TestRichRealtimeStopAndIdleDelete(t *testing.T) {
	f := newRichFake()
	snap := richSnap()
	if err := f.svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	f.svc.clearRichPanel(snap.ChatID)
	sent, _, deleted := f.counts()
	if len(deleted) != 1 || deleted[0] != sent[0] {
		t.Fatalf("stop deleted = %v", deleted)
	}
	if f.panels() != 0 {
		t.Fatal("registry not cleared on stop")
	}
	// Natural end (idle, empty queue) also deletes.
	if err := f.svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	f.svc.richNotify(player.Snapshot{ChatID: snap.ChatID, State: player.StateIdle}, true)
	if _, _, deleted := f.counts(); f.panels() != 0 || len(deleted) != 2 {
		t.Fatalf("idle: panels=%d deleted=%v", f.panels(), deleted)
	}
}

func TestRichRealtimeEditErrorUnregisters(t *testing.T) {
	f := newRichFake()
	f.editErr = errors.New("Bad Request: message to edit not found")
	snap := richSnap()
	if err := f.svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	snap.Paused = true
	f.svc.richNotify(snap, true)
	f.waitEdit(t)
	if f.panels() != 0 {
		t.Fatal("registry not cleared after edit error")
	}
	// Further notifies are no-ops (no spam).
	f.svc.richNotify(snap, true)
	time.Sleep(50 * time.Millisecond)
	if _, edited, _ := f.counts(); len(edited) != 1 {
		t.Fatalf("edits after unregister: %v", edited)
	}
}

func TestRichRealtimeCoalescesLatestWins(t *testing.T) {
	f := newRichFake()
	release := make(chan struct{})
	var mu sync.Mutex
	var titles []string
	f.svc.richEditor = func(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		raw, _ := json.Marshal(msg)
		mu.Lock()
		titles = append(titles, string(raw))
		first := len(titles) == 1
		mu.Unlock()
		f.done <- struct{}{}
		if first {
			<-release // hold the first edit open
		}
		return nil
	}
	snap := richSnap()
	if err := f.svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	// First update starts editing and blocks; two more arrive and
	// must coalesce into a single follow-up edit with the latest.
	snap.Paused = true
	f.svc.richNotify(snap, true)
	f.waitEdit(t)
	snap2 := richSnap()
	snap2.CurrentTitle = "Intermediária"
	snap2.Current.Title = "Intermediária"
	f.svc.richNotify(snap2, true)
	snap3 := richSnap()
	snap3.CurrentTitle = "Última"
	snap3.Current.Title = "Última"
	f.svc.richNotify(snap3, true)
	close(release)
	f.waitEdit(t)
	time.Sleep(50 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(titles) != 2 {
		t.Fatalf("edits = %d, want 2 (blocked + coalesced)", len(titles))
	}
	if !strings.Contains(titles[1], "Última") || strings.Contains(titles[1], "Intermediária") {
		t.Fatalf("coalesced edit is not the latest:\n%s", titles[1])
	}
}
