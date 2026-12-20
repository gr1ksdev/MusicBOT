package bot

import (
	"errors"
	"strings"
	"testing"
	"time"

	"musicbot/internal/player"
)

func TestPanelCaptionClickableTitleAndProgress(t *testing.T) {
	svc := &Service{}
	snap := player.Snapshot{
		State:             player.StatePlaying,
		CurrentTitle:      "Blinding <Lights> & \"Co\"",
		CurrentArtist:     "The Weeknd",
		CurrentWebpageURL: "https://music.youtube.com/watch?v=abc&x=1",
		Position:          100 * time.Second,
		Current: &player.PreparedTrack{
			Title:           "Blinding <Lights> & \"Co\"",
			Duration:        200 * time.Second,
			RequestedByName: "@a<b>",
		},
		Queue: []*player.QueueEntry{{Title: "Next Song"}},
	}

	caption, sig := svc.panelCaption(snap, "player")
	if sig == "" {
		t.Fatal("empty signature")
	}
	wantLink := `<a href="https://music.youtube.com/watch?v=abc&amp;x=1">Blinding &lt;Lights&gt; &amp; &#34;Co&#34;</a>`
	if !strings.Contains(caption, wantLink) {
		t.Errorf("caption missing escaped clickable title\nwant substring: %s\ngot:\n%s", wantLink, caption)
	}
	if !strings.Contains(caption, "▰▰▰▰▰▱▱▱▱▱ 1:40 / 3:20") {
		t.Errorf("caption missing progress bar\n%s", caption)
	}
	if !strings.Contains(caption, "@a&lt;b&gt;") {
		t.Errorf("caption should escape requester name\n%s", caption)
	}
	if strings.Contains(caption, "<Lights>") {
		t.Errorf("caption contains unescaped title HTML\n%s", caption)
	}
	if strings.Contains(caption, "Tocando agora") {
		t.Errorf("caption must not contain the 'Tocando agora' header\n%s", caption)
	}
}

func TestPanelKeyboardIconOnlyNoFonte(t *testing.T) {
	svc := &Service{}
	snap := player.Snapshot{
		State:             player.StatePlaying,
		CurrentWebpageURL: "https://music.youtube.com/watch?v=abc",
	}
	kb := svc.panelKeyboard(snap, 7, "player")
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.Url != "" {
				t.Errorf("URL button must not exist (Fonte removed), got %q -> %s", btn.Text, btn.Url)
			}
			if btn.CallbackData == "mb:7:toggle" && btn.Text != "⏸" {
				t.Errorf("pause button = %q, want icon-only ⏸", btn.Text)
			}
			if btn.CallbackData == "mb:7:skip" && btn.Text != "⏭" {
				t.Errorf("skip button = %q, want icon-only ⏭", btn.Text)
			}
		}
	}

	snap.Paused = true
	kb = svc.panelKeyboard(snap, 7, "player")
	for _, row := range kb.InlineKeyboard {
		for _, btn := range row {
			if btn.CallbackData == "mb:7:toggle" && btn.Text != "▶" {
				t.Errorf("paused toggle button = %q, want icon-only ▶", btn.Text)
			}
		}
	}
}

func TestShouldSuppressPanelWhilePreparing(t *testing.T) {
	preparing := player.Snapshot{State: player.StatePreparing, CurrentTitle: "X"}
	if !shouldSuppressPanel(preparing, false, false) {
		t.Error("first panel must be suppressed while preparing")
	}
	if shouldSuppressPanel(preparing, true, false) {
		t.Error("existing panel must never be suppressed")
	}
	if shouldSuppressPanel(preparing, false, true) {
		t.Error("forced render (/now, /queue) must bypass suppression")
	}

	playing := player.Snapshot{State: player.StatePlaying, CurrentTitle: "X"}
	if shouldSuppressPanel(playing, false, false) {
		t.Error("panel must appear once playing")
	}

	idleWithError := player.Snapshot{
		State:        player.StateIdle,
		LastError:    "voice join failed",
		Queue:        []*player.QueueEntry{{Title: "X"}},
		WaitingForVC: true,
	}
	if shouldSuppressPanel(idleWithError, false, false) {
		t.Error("error/waiting panel must not be suppressed")
	}

	idleQueued := player.Snapshot{
		State: player.StateIdle,
		Queue: []*player.QueueEntry{{Title: "X"}},
	}
	if !shouldSuppressPanel(idleQueued, false, false) {
		t.Error("idle before first pop should be suppressed (brief pre-pop state)")
	}
}

func TestPendingQueueLifecycle(t *testing.T) {
	svc := &Service{}
	svc.setPending(1, 111, 11)
	svc.setPending(1, 222, 22)
	if got := len(svc.pending[1]); got != 2 {
		t.Fatalf("pending len = %d, want 2", got)
	}
	svc.clearLastPending(1)
	if got := len(svc.pending[1]); got != 1 {
		t.Fatalf("after clearLastPending len = %d, want 1", got)
	}
	// deletePending with no bot configured still drains the queue.
	svc.deletePending(1)
	if got := len(svc.pending[1]); got != 0 {
		t.Fatalf("after deletePending len = %d, want 0", got)
	}
}

func TestParseRetryAfterAndMessageGone(t *testing.T) {
	err := errors.New("unable to sendMessage: Too Many Requests: retry after 10")
	if got := parseRetryAfter(err); got != 10*time.Second {
		t.Errorf("parseRetryAfter = %v, want 10s", got)
	}
	if got := parseRetryAfter(errors.New("some other error")); got != 0 {
		t.Errorf("parseRetryAfter(other) = %v, want 0", got)
	}
	if parseRetryAfter(nil) != 0 {
		t.Error("parseRetryAfter(nil) must be 0")
	}

	if !isMessageGone(errors.New("Bad Request: message to edit not found")) {
		t.Error("message to edit not found must be gone=true")
	}
	if isMessageGone(errors.New("Too Many Requests: retry after 10")) {
		t.Error("flood error must not be treated as message gone")
	}
	if isMessageGone(errors.New("Bad Request: message is not modified")) {
		t.Error("not-modified must not be treated as message gone")
	}
	if isMessageGone(nil) {
		t.Error("nil error must not be message gone")
	}
}

func TestQueueNoticeText(t *testing.T) {
	if got := queueNoticeText("Marlboro Rojo", 1, 1); got != "🎵 “Marlboro Rojo” foi adicionada à fila (posição 1)" {
		t.Errorf("single notice = %q", got)
	}
	if got := queueNoticeText("Song A", 3, 10); got != "🎵 “Song A” foi adicionada à fila (+9 músicas)" {
		t.Errorf("playlist notice = %q", got)
	}
}

func TestThumbKeyOf(t *testing.T) {
	snap := player.Snapshot{CurrentThumbURL: "https://img/x.jpg"}
	if got := thumbKeyOf(snap); got != "u:https://img/x.jpg" {
		t.Errorf("thumbKeyOf(url) = %q", got)
	}
	snap.Current = &player.PreparedTrack{CacheKey: "abc123"}
	if got := thumbKeyOf(snap); got != "k:abc123" {
		t.Errorf("thumbKeyOf(cachekey) = %q", got)
	}
}
