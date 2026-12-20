package bot

import (
	"strings"
	"testing"
)

func TestCleanCommandOwnerOnly(t *testing.T) {
	calls := 0
	cleaner := func() (int, int64, int) { calls++; return 12, 34 * 1024 * 1024, 1 }

	// Sem OWNER_ID: silêncio total, nem chama a limpeza.
	svc := &Service{}
	svc.WithOwnerClean(0, cleaner)
	if _, ok := svc.cleanCommand(999); ok || calls != 0 {
		t.Errorf("sem OWNER_ID deveria ser silêncio (ok/calls)")
	}
	// Não-dono: silêncio total.
	svc.WithOwnerClean(111, cleaner)
	if _, ok := svc.cleanCommand(222); ok || calls != 0 {
		t.Errorf("não-dono deveria ser silêncio")
	}
	// Dono: limpa e responde com números.
	text, ok := svc.cleanCommand(111)
	if !ok || calls != 1 {
		t.Fatalf("dono: ok=%v calls=%d", ok, calls)
	}
	if !strings.Contains(text, "12 arquivo(s)") || !strings.Contains(text, "34 MB") || !strings.Contains(text, "1 em uso") {
		t.Errorf("resposta = %q", text)
	}
}
