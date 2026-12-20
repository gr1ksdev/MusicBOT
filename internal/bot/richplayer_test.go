package bot

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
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
	for _, want := range []string{"heading", "divider", "details", "footer"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("blocks %v missing %s", types, want)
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
	stop := markup.InlineKeyboard[1][2]
	if stop.CallbackData != "controls stop -100123" || stop.Style != btnRed {
		t.Fatalf("stop = %+v", stop)
	}

	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"type":"photo"`, "Mágica", "Calcinha Preta", "1:42 / 4:30",
		"Pedido por Gabriel", "Fonte: YouTube", "A seguir",
		"controls playnow -100123 7", "controls del -100123 8",
	} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("payload missing %q:\n%s", want, raw)
		}
	}
}

func TestRichPlayerMessageNoThumbNoQueue(t *testing.T) {
	snap := richSnap()
	snap.CurrentThumbURL = ""
	snap.Queue = nil
	msg, markup := richPlayerMessage(snap, true)
	if richHasPhoto(msg) {
		t.Fatalf("photo block without thumbnail: %v", blockTypes(msg))
	}
	if strings.Contains(strings.Join(blockTypes(msg), ","), "details") {
		t.Fatalf("details block with empty queue: %v", blockTypes(msg))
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
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		calls = append(calls, msg)
		if richHasPhoto(msg) {
			return errors.New("Bad Request: failed to get HTTP URL content")
		}
		return nil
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
	svc.richSender = func(chatID int64, msg gotgbot.InputRichMessage, markup *gotgbot.InlineKeyboardMarkup) error {
		return errors.New("Bad Request: rich messages are not supported")
	}
	snap := richSnap()
	snap.CurrentThumbURL = ""
	if err := svc.sendRichPlayer(snap); err == nil {
		t.Fatal("expected error to surface")
	}
}
