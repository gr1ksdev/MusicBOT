package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PaulSonOfLars/gotgbot/v2"
	"github.com/PaulSonOfLars/gotgbot/v2/ext"
	"github.com/PaulSonOfLars/gotgbot/v2/ext/handlers"
)

// Regression: the webhook handler was registered with an empty
// gotgbot prefix, so every Telegram update 404'd and no command
// ever arrived. This mounts the mux exactly like run() does
// (admin + webhook) with a real updater and a fake bot.
func TestWebhookMuxDeliversUpdates(t *testing.T) {
	received := make(chan string, 1)
	dispatcher := ext.NewDispatcher(nil)
	dispatcher.AddHandler(handlers.NewCommand("ping", func(b *gotgbot.Bot, ctx *ext.Context) error {
		received <- ctx.EffectiveMessage.Text
		return nil
	}))
	updater := ext.NewUpdater(dispatcher, nil)
	defer func() { _ = updater.Stop() }()

	botClient := &gotgbot.Bot{
		Token:     "123456:test-token",
		BotClient: &gotgbot.BaseBotClient{},
	}
	const secret = "test-secret"
	if err := updater.AddWebhook(botClient, webhookPath, &ext.AddWebhookOpts{SecretToken: secret}); err != nil {
		t.Fatalf("AddWebhook: %v", err)
	}

	adminHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	srv := httptest.NewServer(newHTTPMux(adminHandler, updater, true))
	defer srv.Close()

	update := `{"update_id":1,"message":{"message_id":1,"date":1,` +
		`"chat":{"id":42,"type":"private"},` +
		`"from":{"id":7,"is_bot":false,"first_name":"Test"},` +
		`"text":"/ping"}}`

	post := func(secretHeader string) int {
		req, err := http.NewRequest(http.MethodPost, srv.URL+webhookPath, strings.NewReader(update))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		if secretHeader != "" {
			req.Header.Set("X-Telegram-Bot-Api-Secret-Token", secretHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST webhook: %v", err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := post("wrong-secret"); code != http.StatusUnauthorized {
		t.Fatalf("wrong secret: got status %d, want 401", code)
	}
	if code := post(secret); code != http.StatusOK {
		t.Fatalf("right secret: got status %d, want 200 (404 = prefix regression)", code)
	}
	select {
	case text := <-received:
		if text != "/ping" {
			t.Fatalf("handler got %q, want /ping", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("update never reached the dispatcher")
	}

	// Admin routes keep answering alongside the webhook.
	resp, err := http.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("GET /admin: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("GET /admin: got status %d, want %d", resp.StatusCode, http.StatusTeapot)
	}
}
