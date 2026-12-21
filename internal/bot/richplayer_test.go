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
			// Stable track identity: title tweaks in tests below
			// stay the SAME track (edit), only a different
			// CacheKey is a track change (resend).
			CacheKey: "magica-key",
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
	msg, markup := richPlayerMessageState(richSnap(), true, true)
	types := blockTypes(msg)
	if len(types) == 0 || types[0] != "photo" {
		t.Fatalf("first block = %v, want photo cover first", types)
	}
	joined := strings.Join(types, ",")
	for _, want := range []string{"heading"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("blocks %v missing %s", types, want)
		}
	}
	for _, bad := range []string{"divider", "table"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("main player blocks %v contain %s", types, bad)
		}
	}
	if markup == nil || len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 4 {
		t.Fatalf("markup = %+v, want a single row of 4 action buttons", markup)
	}
	// One toggle slot: while playing it shows II (pause) in red;
	// replay/skip blue, stop red — [[II][⥁][‣‣I][▢]].
	toggle := markup.InlineKeyboard[0][0]
	if toggle.Text != "II" || toggle.CallbackData != "controls pause -100123" || toggle.Style != btnRed {
		t.Fatalf("toggle (playing) = %+v, want II/pause/danger", toggle)
	}
	stop := markup.InlineKeyboard[0][3]
	if stop.Text != "▢" || stop.CallbackData != "controls stop -100123" || stop.Style != btnRed {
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
		"Pedido por Gabriel", "▰", "▱",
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
	msg, markup := richPlayerMessageState(snap, true, true)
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
	msg, markup := richPlayerMessageState(player.Snapshot{ChatID: -100123}, true, true)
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
	msg, _ := richPlayerMessageState(snap, true, true)
	raw, _ := json.Marshal(msg)
	for _, bad := range []string{"Player Rich (teste)", "faixa(s)", `"type":"footer"`} {
		if strings.Contains(string(raw), bad) {
			t.Fatalf("payload still contains %q:\n%s", bad, raw)
		}
	}
	// Original bar at position 0: empty elapsed (classic formatDuration).
	if !strings.Contains(string(raw), "  / 4:30") {
		t.Fatalf("zero-progress original bar missing:\n%s", raw)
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

func TestProgressBarOriginal(t *testing.T) {
	// 12 cells ▰ (filled) / ▱ (empty), with the boundary cell
	// half-painted (◧) while the playhead is inside it.
	if got, want := progressBar(0, 100*time.Second), strings.Repeat("▱", 12); got != want {
		t.Fatalf("0%% bar = %q, want %q", got, want)
	}
	if got, want := progressBar(50*time.Second, 100*time.Second), strings.Repeat("▰", 6)+strings.Repeat("▱", 6); got != want {
		t.Fatalf("50%% bar = %q, want %q", got, want)
	}
	// 37.5%: 4 full + half-painted boundary + 7 empty.
	if got, want := progressBar(75*time.Second, 200*time.Second), strings.Repeat("▰", 4)+"◧"+strings.Repeat("▱", 7); got != want {
		t.Fatalf("half-cell bar = %q, want %q", got, want)
	}
	if got, want := progressBar(100*time.Second, 100*time.Second), strings.Repeat("▰", 12); got != want {
		t.Fatalf("100%% bar = %q, want %q", got, want)
	}
	if got := progressBar(time.Second, 0); got != "" {
		t.Fatalf("unknown duration bar = %q", got)
	}
}

func TestRichCoverURLUpgrade(t *testing.T) {
	cases := map[[2]string]string{
		{"https://i.ytimg.com/vi/abc/mqdefault.jpg", ""}:       "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		{"https://i.ytimg.com/vi/abc/mqdefault.jpg?sqp=x", ""}: "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		{"http://i.ytimg.com/vi/abc/mqdefault.jpg", ""}:        "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		{"https://i.ytimg.com/vi/abc/hqdefault.jpg", ""}:       "https://i.ytimg.com/vi/abc/hqdefault.jpg",
		{"https://example.com/cover.png", ""}:                  "https://example.com/cover.png",
		{"", "https://www.youtube.com/watch?v=abc123&t=4"}:     "https://i.ytimg.com/vi/abc123/hqdefault.jpg",
		{"", "https://youtu.be/xyz"}:                           "https://i.ytimg.com/vi/xyz/hqdefault.jpg",
		{"", "https://example.com/track"}:                      "",
	}
	for in, want := range cases {
		if got := richCoverURL(in[0], in[1]); got != want {
			t.Fatalf("richCoverURL(%q,%q) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func TestRichPlayerV4Layout(t *testing.T) {
	msg, markup := richPlayerMessageState(richSnap(), true, true)
	for _, ty := range blockTypes(msg) {
		if ty == "divider" || ty == "table" {
			t.Fatalf("main player blocks contain %s: %v", ty, blockTypes(msg))
		}
	}
	raw, _ := json.Marshal(msg)
	s := string(raw)
	for _, bad := range []string{"Fonte", "A seguir"} {
		if strings.Contains(s, bad) {
			t.Fatalf("main payload still contains %q:\n%s", bad, s)
		}
	}
	// Requester under the progress bar, queue tracks below it
	// (inside the native details block).
	if strings.Index(s, "1:42 / 4:30") > strings.Index(s, "Pedido por Gabriel") ||
		strings.Index(s, "Pedido por Gabriel") > strings.Index(s, "Resenha dos Amigos 2.0") {
		t.Fatalf("order bar -> pedido -> fila broken:\n%s", s)
	}
	// Controls markup: single toggle slot (II red while playing),
	// replay/skip blue, stop red.
	mraw, _ := json.Marshal(markup)
	for _, want := range []string{`"II"`, `"⥁"`, `"‣‣I"`, `"▢"`, `"style":"primary"`, `"style":"danger"`} {
		if !strings.Contains(string(mraw), want) {
			t.Fatalf("markup missing %q:\n%s", want, mraw)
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
	msg, _ := richPlayerMessageState(snap, true, true)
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
	mu       sync.Mutex
	svc      *Service
	sent     []int64
	edited   []int64
	deleted  []int64
	editErr  error
	sendErr  error
	attempts int
	nextID   int64
	done     chan struct{}
}

func newRichFake() *richFake {
	f := &richFake{nextID: 100, done: make(chan struct{}, 64)}
	f.svc = &Service{logger: slog.Default(), richPanels: map[int64]*richPanel{}}
	f.svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.attempts++
		if f.sendErr != nil {
			return 0, f.sendErr
		}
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
	// Further notifies are no-ops (no spam). The failing update
	// itself costs 2 edits: the photo attempt plus the coverless
	// degrade retry, which also fails here.
	f.svc.richNotify(snap, true)
	time.Sleep(50 * time.Millisecond)
	if _, edited, _ := f.counts(); len(edited) != 2 {
		t.Fatalf("edits after unregister: %v, want 2 (photo retry degraded, then unregistered)", edited)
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

func TestRichQueueSectionRetracted(t *testing.T) {
	snap := richSnap()
	// Inline in the player message: native details block only,
	// no duplicate inline toggle button. Closed by default
	// (no is_open); /queue flips the server-side state.
	msg, _ := richPlayerMessageState(snap, true, false)
	if !strings.Contains(strings.Join(blockTypes(msg), ","), "details") {
		t.Fatalf("queue is not a native details block in the player: %v", blockTypes(msg))
	}
	raw, _ := json.Marshal(msg)
	if !strings.Contains(string(raw), "📃 Fila: 2 faixas") {
		t.Fatalf("details summary missing:\n%s", raw)
	}
	if strings.Contains(string(raw), "Ver fila") || strings.Contains(string(raw), "Recolher") || strings.Contains(string(raw), "controls queue") {
		t.Fatalf("duplicate inline queue toggle still present:\n%s", raw)
	}
	if !strings.Contains(string(raw), "controls playnow -100123 7") || !strings.Contains(string(raw), "controls del -100123 8") {
		t.Fatalf("queue list buttons missing inside details:\n%s", raw)
	}
	if strings.Contains(string(raw), `"is_open":true`) {
		t.Fatalf("queue must start retracted:\n%s", raw)
	}
	msg, _ = richPlayerMessageState(snap, true, true)
	raw, _ = json.Marshal(msg)
	if !strings.Contains(string(raw), `"is_open":true`) || strings.Contains(string(raw), "Recolher") {
		t.Fatalf("open state payload broken:\n%s", raw)
	}
}

func TestRichNotifyAutoCreatesWithRetryBackoff(t *testing.T) {
	var mu sync.Mutex
	attempts := 0
	fail := true
	var firstMsg *gotgbot.InputRichMessage
	var lastEdit string
	done := make(chan struct{}, 16)
	svc := &Service{logger: slog.Default(), richPanels: map[int64]*richPanel{}}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		attempts++
		if firstMsg == nil {
			m := msg
			firstMsg = &m
		}
		if fail {
			return 0, errors.New("rich messages are not supported")
		}
		return 77, nil
	}
	svc.richEditor = func(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		raw, _ := json.Marshal(msg)
		mu.Lock()
		lastEdit = string(raw)
		mu.Unlock()
		done <- struct{}{}
		return nil
	}
	svc.richDeleter = func(chatID, messageID int64) {}

	snap := richSnap()
	snap.CurrentThumbURL = ""
	snap.CurrentWebpageURL = ""
	svc.richNotify(snap, true)
	mu.Lock()
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1 (auto-create on first playback event)", attempts)
	}
	mu.Unlock()
	if svc.hasRichPanel(snap.ChatID) {
		t.Fatal("panel registered despite failed send")
	}
	// Backoff: an immediate retry must not hammer the API.
	svc.richNotify(snap, true)
	mu.Lock()
	if attempts != 1 {
		t.Fatalf("attempts during backoff = %d, want still 1", attempts)
	}
	mu.Unlock()
	// After the backoff window, creation is retried and succeeds.
	svc.richMu.Lock()
	svc.richRetryAt[snap.ChatID] = time.Now().Add(-time.Second)
	svc.richMu.Unlock()
	mu.Lock()
	fail = false
	mu.Unlock()
	svc.richNotify(snap, true)
	mu.Lock()
	if attempts != 2 {
		t.Fatalf("attempts after backoff = %d, want 2", attempts)
	}
	mu.Unlock()
	if !svc.hasRichPanel(snap.ChatID) {
		t.Fatal("rich panel not created after retry succeeded")
	}
	if firstMsg != nil && !strings.Contains(strings.Join(blockTypes(*firstMsg), ","), "details") {
		t.Fatalf("auto-created panel queue is not a native details block: %v", blockTypes(*firstMsg))
	}
	// Next event edits the main player (paused), queue inline.
	snap.Paused = true
	svc.richNotify(snap, true)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for edit")
	}
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(lastEdit, "Resenha dos Amigos 2.0") {
		t.Fatalf("edit missing queue track:\n%s", lastEdit)
	}
}

func TestRichEditBadCoverDegradesAndStaysCoverless(t *testing.T) {
	var mu sync.Mutex
	var photos []bool
	done := make(chan struct{}, 16)
	svc := &Service{logger: slog.Default(), richPanels: map[int64]*richPanel{}}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		return 42, nil
	}
	svc.richEditor = func(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		has := richHasPhoto(msg)
		mu.Lock()
		photos = append(photos, has)
		mu.Unlock()
		done <- struct{}{}
		if has {
			return errors.New("Bad Request: failed to get HTTP URL content")
		}
		return nil
	}
	svc.richDeleter = func(chatID, messageID int64) {}

	snap := richSnap()
	if err := svc.sendRichPlayer(snap); err != nil {
		t.Fatal(err)
	}
	wait := func() {
		t.Helper()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for rich edit")
		}
	}
	snap.Paused = true
	svc.richNotify(snap, true)
	wait() // photo edit: rejected
	wait() // coverless retry: accepted
	time.Sleep(20 * time.Millisecond)
	if svc.richPanelsLen() != 1 {
		t.Fatal("panel unregistered after cover rejection; it must degrade instead")
	}
	mu.Lock()
	if len(photos) != 2 || !photos[0] || photos[1] {
		t.Fatalf("edit photos = %v, want [photo coverless]", photos)
	}
	mu.Unlock()

	// Same track, new event: the rejected cover must not come back.
	snap2 := richSnap()
	snap2.CurrentTitle = "Outra Faixa"
	snap2.Current.Title = "Outra Faixa"
	svc.richNotify(snap2, true)
	wait()
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(photos) != 3 || photos[2] {
		t.Fatalf("edit photos after degrade = %v, want third edit coverless", photos)
	}
}

// richPanelsLen is a small test helper (locked registry size).
func (s *Service) richPanelsLen() int {
	s.richMu.Lock()
	defer s.richMu.Unlock()
	return len(s.richPanels)
}

func TestRenderSuppressedWhileRichLive(t *testing.T) {
	// Stale classic state: view stuck on "queue" from an earlier
	// /queue — this used to bypass the rich guard and render the
	// classic panel alongside the rich player.
	svc := &Service{
		logger:     slog.Default(),
		panels:     map[int64]*panelState{-100123: {view: "queue", messageID: 55, sig: "x"}},
		richPanels: map[int64]*richPanel{-100123: {messageID: 99}},
	}
	// bot is nil: any non-suppressed render would panic trying to
	// send/edit, so returning cleanly proves suppression.
	svc.render(richSnap(), true)
	if got := svc.panels[-100123].messageID; got != 55 {
		t.Fatalf("classic panel touched while rich live: messageID=%d, want untouched 55", got)
	}

	// Creation in flight (no panel registered yet) also suppresses.
	svc2 := &Service{
		logger:       slog.Default(),
		panels:       map[int64]*panelState{},
		richPanels:   map[int64]*richPanel{},
		richCreating: map[int64]bool{-100123: true},
	}
	svc2.render(richSnap(), true)
}

func TestSendRichPlayerDeletesClassicPanel(t *testing.T) {
	var mu sync.Mutex
	svc := &Service{
		logger:     slog.Default(),
		panels:     map[int64]*panelState{-100123: {view: "queue", messageID: 55, sig: "x", hasPhoto: true}},
		richPanels: map[int64]*richPanel{},
	}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		return 99, nil
	}
	svc.richDeleter = func(chatID, messageID int64) {}
	if err := svc.sendRichPlayer(richSnap()); err != nil {
		t.Fatal(err)
	}
	p := svc.panels[-100123]
	if p == nil || p.messageID != 0 || p.sig != "" || p.view != "player" {
		t.Fatalf("classic panel state after rich takeover = %+v, want cleared", p)
	}
	if !svc.hasRichPanel(-100123) {
		t.Fatal("rich panel not registered")
	}
}

func TestStoppedSuppressesAllRendersUntilPlay(t *testing.T) {
	var mu sync.Mutex
	sends := 0
	svc := &Service{
		logger:     slog.Default(),
		panels:     map[int64]*panelState{-100123: {messageID: 55, sig: "x"}},
		richPanels: map[int64]*richPanel{},
	}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		sends++
		return 99, nil
	}
	svc.richDeleter = func(chatID, messageID int64) {}

	// Stopped: worker/ticker/callback renders and rich notifies are
	// all silent — no sends, no edits, no auto-create (bot is nil,
	// so any attempt to actually send would panic).
	svc.markStopped(-100123)
	svc.richNotify(richSnap(), true)
	svc.render(richSnap(), true)
	svc.OnSnapshot(richSnap())
	mu.Lock()
	if sends != 0 {
		t.Fatalf("rich sends while stopped = %d, want 0", sends)
	}
	mu.Unlock()
	if got := svc.panels[-100123].messageID; got != 55 {
		t.Fatalf("classic panel touched while stopped: messageID=%d, want 55", got)
	}

	// Next /play lifts the suppression: rich auto-creates again.
	svc.clearStopped(-100123)
	svc.richNotify(richSnap(), true)
	mu.Lock()
	defer mu.Unlock()
	if sends != 1 {
		t.Fatalf("rich sends after clearStopped = %d, want 1", sends)
	}
}

func TestNoActiveVoiceChatSnapshotNoPlayerAndNoticeOnce(t *testing.T) {
	var mu sync.Mutex
	sends := 0
	deletedRich := 0
	svc := &Service{
		logger:     slog.Default(),
		panels:     map[int64]*panelState{-100123: {messageID: 55, sig: "x"}},
		richPanels: map[int64]*richPanel{-100123: {messageID: 99}},
	}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		sends++
		return 100, nil
	}
	svc.richDeleter = func(chatID, messageID int64) {
		mu.Lock()
		defer mu.Unlock()
		deletedRich++
	}

	snap := richSnap()
	snap.State = player.StateIdle
	snap.Current = nil
	snap.LastError = "no active voice chat in this group (an admin must start one first)"
	snap.Queue = nil

	// First failure event: existing panels torn down, no rich
	// auto-create, notice claimed once (bot is nil in tests, so no
	// actual send happens — the claim is the observable part).
	svc.OnSnapshot(snap)
	if svc.hasRichPanel(-100123) {
		t.Fatal("rich panel still live after no-call failure")
	}
	mu.Lock()
	if sends != 0 || deletedRich != 1 {
		t.Fatalf("sends=%d deletedRich=%d, want 0/1", sends, deletedRich)
	}
	mu.Unlock()
	if got := svc.panels[-100123].messageID; got != 0 {
		t.Fatalf("classic panel not cleared: messageID=%d", got)
	}
	if svc.notifyJoinErrorOnce(snap) {
		t.Fatal("second no-call notice for same episode should be deduped")
	}
	// Render/richNotify are silent for this snapshot (bot nil would
	// panic on any send attempt).
	svc.render(snap, true)
	svc.richNotify(snap, true)
	mu.Lock()
	if sends != 0 {
		t.Fatalf("rich sends for no-call snapshot = %d, want 0", sends)
	}
	mu.Unlock()
	// A fresh attempt (e.g. /resume) re-arms the notice.
	svc.clearJoinErrorEpisode(-100123)
	if !svc.notifyJoinErrorOnce(snap) {
		t.Fatal("notice not re-armed after clearJoinErrorEpisode")
	}
}

func TestRichAutoCreateWaitsForPlaying(t *testing.T) {
	var mu sync.Mutex
	sends := 0
	svc := &Service{logger: slog.Default(), richPanels: map[int64]*richPanel{}}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		sends++
		return 55, nil
	}
	svc.richDeleter = func(chatID, messageID int64) {}

	// Preparing: title/cover are known but the join has not been
	// verified yet — no player may be sent.
	snap := richSnap()
	snap.State = player.StatePreparing
	snap.Current = nil
	svc.richNotify(snap, true)
	mu.Lock()
	if sends != 0 {
		t.Fatalf("rich sends while Preparing = %d, want 0", sends)
	}
	mu.Unlock()
	if svc.hasRichPanel(snap.ChatID) {
		t.Fatal("rich panel created before playback started")
	}

	// Playing (join succeeded): now the player appears.
	snap.State = player.StatePlaying
	snap.Current = &player.PreparedTrack{Title: "Mágica", Duration: 270 * time.Second, RequestedByName: "Gabriel"}
	svc.richNotify(snap, true)
	mu.Lock()
	defer mu.Unlock()
	if sends != 1 {
		t.Fatalf("rich sends at Playing = %d, want 1", sends)
	}
}

func TestRichQueueTogglePersistsAcrossProgressEdits(t *testing.T) {
	var mu sync.Mutex
	var sentMsgs []gotgbot.InputRichMessage
	var editedRaws []string
	var deletedIDs []int64
	done := make(chan struct{}, 16)
	svc := &Service{logger: slog.Default(), richPanels: map[int64]*richPanel{}}
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) (int64, error) {
		mu.Lock()
		defer mu.Unlock()
		sentMsgs = append(sentMsgs, msg)
		return int64(100 + len(sentMsgs)), nil
	}
	svc.richEditor = func(chatID, messageID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		raw, _ := json.Marshal(msg)
		mu.Lock()
		editedRaws = append(editedRaws, string(raw))
		mu.Unlock()
		done <- struct{}{}
		return nil
	}
	svc.richDeleter = func(chatID, messageID int64) {
		mu.Lock()
		defer mu.Unlock()
		deletedIDs = append(deletedIDs, messageID)
	}
	waitEdit := func() string {
		t.Helper()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for rich edit")
		}
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		return editedRaws[len(editedRaws)-1]
	}

	snap := richSnap()
	svc.richNotify(snap, true) // auto-create: ONE message (player incl. queue)
	mu.Lock()
	if len(sentMsgs) != 1 {
		t.Fatalf("sent messages = %d, want 1 (queue inline in the player)", len(sentMsgs))
	}
	mu.Unlock()

	// Toggle open via the server-side button state; the next edit
	// carries is_open:true...
	svc.toggleRichQueue(snap.ChatID)
	snap.Paused = true
	svc.richNotify(snap, true)
	if raw := waitEdit(); !strings.Contains(raw, `"is_open":true`) || strings.Contains(raw, "Recolher") {
		t.Fatalf("toggle-open edit missing is_open or carries duplicate toggle:\n%s", raw)
	}
	// ...and a later progress-only edit keeps it open (persisted).
	snap2 := snap
	snap2.Position += 30 * time.Second
	svc.richNotify(snap2, true)
	if raw := waitEdit(); !strings.Contains(raw, `"is_open":true`) {
		t.Fatalf("progress edit retracted the queue:\n%s", raw)
	}
	// Toggle closed again: payload drops is_open.
	svc.toggleRichQueue(snap.ChatID)
	snap3 := snap2
	snap3.Paused = false
	snap3.Position += 30 * time.Second
	svc.richNotify(snap3, true)
	if raw := waitEdit(); strings.Contains(raw, `"is_open":true`) || strings.Contains(raw, "Ver fila") {
		t.Fatalf("toggle-closed edit should be retracted without duplicate toggle:\n%s", raw)
	}
	// Clearing removes the single player message.
	svc.clearRichPanel(snap.ChatID)
	mu.Lock()
	defer mu.Unlock()
	if len(deletedIDs) != 1 {
		t.Fatalf("deleted = %v, want the single player message", deletedIDs)
	}
}

func TestRichPlayerShowsIdleLastError(t *testing.T) {
	snap := richSnap()
	snap.State = player.StateIdle
	snap.LastError = "preview exploded"
	msg, _ := richPlayerMessageState(snap, true, true)
	raw, _ := json.Marshal(msg)
	if !strings.Contains(string(raw), "⚠️ preview exploded") {
		t.Fatalf("idle LastError not surfaced in rich player:\n%s", raw)
	}
}

// otherTrackSnap is richSnap playing a genuinely different track.
func otherTrackSnap() player.Snapshot {
	snap := richSnap()
	snap.CurrentTitle = "Outra Faixa"
	snap.Current.Title = "Outra Faixa"
	snap.Current.CacheKey = "outra-key"
	snap.Position = 0
	return snap
}

func TestRichTrackChangeResendsAndDeletesOld(t *testing.T) {
	f := newRichFake()
	snap := richSnap()
	f.svc.richNotify(snap, true) // auto-create for track A
	sent, _, _ := f.counts()
	if len(sent) != 1 {
		t.Fatalf("sent = %v, want 1 auto-created player", sent)
	}
	first := sent[0]
	// Queue left open by the user must survive the resend; the
	// no-cover degrade of track A must not carry to track B.
	f.svc.toggleRichQueue(snap.ChatID)
	f.svc.richMu.Lock()
	f.svc.richPanels[snap.ChatID].noCoverThumb = "https://i.ytimg.com/vi/abc/hqdefault.jpg"
	f.svc.richMu.Unlock()

	// Track B starts playing: NEW message at the end, old deleted,
	// no edit of the old one.
	f.svc.richNotify(otherTrackSnap(), true)
	sent, edited, deleted := f.counts()
	if len(sent) != 2 || len(deleted) != 1 || deleted[0] != first || len(edited) != 0 {
		t.Fatalf("track change: sent=%v edited=%v deleted=%v, want resend+delete old, no edit", sent, edited, deleted)
	}
	f.svc.richMu.Lock()
	p := f.svc.richPanels[snap.ChatID]
	queueOpen, noCover, key := p.queueOpen, p.noCoverThumb, p.trackKey
	f.svc.richMu.Unlock()
	if !queueOpen || noCover != "" || key != "k:outra-key" {
		t.Fatalf("resent panel queueOpen=%v noCover=%q trackKey=%q, want true/\"\"/k:outra-key", queueOpen, noCover, key)
	}

	// Same track B again (ticker/repeated snapshot): no resend.
	f.svc.richNotify(otherTrackSnap(), false)
	// Pause of B edits the live message in place.
	paused := otherTrackSnap()
	paused.Paused = true
	paused.State = player.StatePaused
	f.svc.richNotify(paused, true)
	f.waitEdit(t)
	sent, edited, deleted = f.counts()
	if len(sent) != 2 || len(deleted) != 1 {
		t.Fatalf("same track resent: sent=%v deleted=%v", sent, deleted)
	}
	if len(edited) != 1 || edited[0] != sent[1] {
		t.Fatalf("pause edited = %v, want [%d]", edited, sent[1])
	}
}

func TestRichLoopRestartSameTrackDoesNotResend(t *testing.T) {
	f := newRichFake()
	snap := richSnap()
	snap.Loop = true
	snap.Position = 269 * time.Second
	f.svc.richNotify(snap, true)
	// Loop restarts the same prepared track from 0: edit only.
	snap.Position = 0
	f.svc.richNotify(snap, true)
	f.waitEdit(t)
	sent, edited, deleted := f.counts()
	if len(sent) != 1 || len(deleted) != 0 || len(edited) != 1 || edited[0] != sent[0] {
		t.Fatalf("loop restart: sent=%v edited=%v deleted=%v, want single player edited", sent, edited, deleted)
	}
}

func TestRichPreparingNextTrackEditsThenPlayingResends(t *testing.T) {
	f := newRichFake()
	f.svc.richNotify(richSnap(), true)
	sent, _, _ := f.counts()
	first := sent[0]

	// Next track still preparing (join unverified): edit in place,
	// never resend yet.
	prep := otherTrackSnap()
	prep.State = player.StatePreparing
	prep.Current = nil
	f.svc.richNotify(prep, true)
	f.waitEdit(t)
	if sent, _, deleted := f.counts(); len(sent) != 1 || len(deleted) != 0 {
		t.Fatalf("preparing resent: sent=%v deleted=%v", sent, deleted)
	}
	// It actually starts playing: now resend + delete old.
	f.svc.richNotify(otherTrackSnap(), true)
	sent, _, deleted := f.counts()
	if len(sent) != 2 || len(deleted) != 1 || deleted[0] != first {
		t.Fatalf("playing after preparing: sent=%v deleted=%v", sent, deleted)
	}
}

func TestRichTrackChangeSendFailureKeepsOldPanelAndRetries(t *testing.T) {
	f := newRichFake()
	f.svc.richNotify(richSnap(), true)
	sent, _, _ := f.counts()
	first := sent[0]

	f.mu.Lock()
	f.sendErr = errors.New("Bad Request: rich messages are not supported")
	f.mu.Unlock()
	// Resend fails: old panel stays registered and editable — the
	// pending edit lands on it showing the new track.
	f.svc.richNotify(otherTrackSnap(), true)
	f.waitEdit(t)
	sent, edited, deleted := f.counts()
	if len(sent) != 1 || len(deleted) != 0 || len(edited) != 1 || edited[0] != first {
		t.Fatalf("failed resend: sent=%v edited=%v deleted=%v, want old panel kept+edited", sent, edited, deleted)
	}
	// Backoff: immediate repeats (ticker) do not hammer the API.
	f.mu.Lock()
	attempts := f.attempts
	f.mu.Unlock()
	f.svc.richNotify(otherTrackSnap(), false)
	f.svc.richNotify(otherTrackSnap(), true)
	f.mu.Lock()
	if f.attempts != attempts {
		t.Fatalf("send attempts during backoff = %d, want %d", f.attempts, attempts)
	}
	f.sendErr = nil
	f.mu.Unlock()
	// After the backoff window the resend is retried and succeeds.
	f.svc.richMu.Lock()
	f.svc.richRetryAt[richSnap().ChatID] = time.Now().Add(-time.Second)
	f.svc.richMu.Unlock()
	f.svc.richNotify(otherTrackSnap(), true)
	sent, _, deleted = f.counts()
	if len(sent) != 2 || len(deleted) != 1 || deleted[0] != first {
		t.Fatalf("retry after backoff: sent=%v deleted=%v", sent, deleted)
	}
}

func TestTrackChangedIdentity(t *testing.T) {
	base := richSnap()
	stored := trackKeyOf(base)
	if stored != "k:magica-key" {
		t.Fatalf("trackKeyOf = %q", stored)
	}
	if trackChanged(stored, base) {
		t.Fatal("same track reported changed")
	}
	if !trackChanged(stored, otherTrackSnap()) {
		t.Fatal("different CacheKey not reported changed")
	}
	// Pause/resume/seek/queue of the same track: no change.
	same := richSnap()
	same.Paused = true
	same.State = player.StatePaused
	same.Position = 200 * time.Second
	same.Queue = nil
	if trackChanged(stored, same) {
		t.Fatal("pause/seek/queue of same track reported changed")
	}
	// Preparing/idle never resend, even for another title.
	prep := otherTrackSnap()
	prep.State = player.StatePreparing
	prep.Current = nil
	if trackChanged(stored, prep) {
		t.Fatal("preparing reported changed")
	}
	// No stored identity (panel created idle): adopt, don't resend.
	if trackChanged("", otherTrackSnap()) {
		t.Fatal("empty stored key reported changed")
	}
	// Title+duration fallback when CacheKey/FilePath are absent.
	a := richSnap()
	a.Current.CacheKey = ""
	b := otherTrackSnap()
	b.Current.CacheKey = ""
	if !trackChanged(trackKeyOf(a), b) {
		t.Fatal("title fallback: different title not changed")
	}
	if trackChanged(trackKeyOf(a), a) {
		t.Fatal("title fallback: same title reported changed (loop)")
	}
	// FilePath identity when CacheKey is absent.
	a.Current.FilePath = "/cache/a.opus"
	b.Current.FilePath = "/cache/b.opus"
	if !trackChanged(trackKeyOf(a), b) || trackChanged(trackKeyOf(a), a) {
		t.Fatal("filepath identity broken")
	}
}
