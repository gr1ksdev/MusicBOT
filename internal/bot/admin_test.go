package bot

import (
	"strings"
	"testing"
)

func TestAdminCommandOwnerOnly(t *testing.T) {
	// Sem OWNER_ID: silêncio total, mesmo com APP_URL.
	svc := &Service{}
	svc.WithAdminApp(0, "https://app.example.com")
	if _, _, ok := svc.adminCommand(999); ok {
		t.Errorf("sem OWNER_ID deveria ser silêncio")
	}
	// Não-dono: silêncio total.
	svc.WithAdminApp(111, "https://app.example.com")
	if _, _, ok := svc.adminCommand(222); ok {
		t.Errorf("não-dono deveria ser silêncio")
	}
	// Dono com APP_URL: botão Mini App web_app pra APP_URL+"/admin".
	text, markup, ok := svc.adminCommand(111)
	if !ok || text == "" || markup == nil || len(markup.InlineKeyboard) != 1 || len(markup.InlineKeyboard[0]) != 1 {
		t.Fatalf("dono com APP_URL: ok=%v text=%q markup=%+v", ok, text, markup)
	}
	btn := markup.InlineKeyboard[0][0]
	if btn.WebApp == nil || btn.WebApp.Url != "https://app.example.com/admin" {
		t.Errorf("botão = %+v, want web_app https://app.example.com/admin", btn)
	}
	if btn.CallbackData != "" || btn.Url != "" {
		t.Errorf("botão web_app não pode ter callback/url: %+v", btn)
	}
	// Barra final na APP_URL não duplica.
	svc.WithAdminApp(111, "https://app.example.com/")
	_, markup, _ = svc.adminCommand(111)
	if got := markup.InlineKeyboard[0][0].WebApp.Url; got != "https://app.example.com/admin" {
		t.Errorf("APP_URL com barra final: url = %q", got)
	}
}

func TestAdminCommandOwnerWithoutAppURL(t *testing.T) {
	svc := &Service{}
	svc.WithAdminApp(111, "")
	text, markup, ok := svc.adminCommand(111)
	if !ok || markup != nil {
		t.Fatalf("dono sem APP_URL: ok=%v markup=%+v, want aviso sem botão", ok, markup)
	}
	if !strings.Contains(text, "APP_URL") {
		t.Errorf("aviso deveria dizer o que falta configurar: %q", text)
	}
	// Não-dono continua em silêncio mesmo sem APP_URL.
	if _, _, ok := svc.adminCommand(222); ok {
		t.Errorf("não-dono sem APP_URL deveria ser silêncio")
	}
}

func TestWithAdminAppDoesNotWipeOwnerClean(t *testing.T) {
	cleaner := func() (int, int64, int) { return 1, 0, 0 }
	svc := &Service{}
	svc.WithOwnerClean(111, cleaner).WithAdminApp(0, "https://app.example.com")
	if _, ok := svc.cleanCommand(111); !ok {
		t.Errorf("WithAdminApp(0, ...) apagou o owner do /clean")
	}
	if _, _, ok := svc.adminCommand(111); !ok {
		t.Errorf("/admin deveria responder pro dono vindo do WithOwnerClean")
	}
	// Ordem inversa também funciona.
	svc2 := &Service{}
	svc2.WithAdminApp(111, "https://app.example.com").WithOwnerClean(111, cleaner)
	if _, _, ok := svc2.adminCommand(111); !ok {
		t.Errorf("/admin quebrou com WithOwnerClean depois")
	}
	if _, ok := svc2.cleanCommand(111); !ok {
		t.Errorf("/clean quebrou com WithAdminApp antes")
	}
}
