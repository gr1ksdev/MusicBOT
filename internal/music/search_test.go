package music

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestFallenSearchParamsAndParse(t *testing.T) {
	f := newFakeFallen(t)
	f.searchRes = []map[string]any{{
		"title":     "Liberdade Provisória",
		"channel":   "Henrique e Juliano",
		"id":        "vid123",
		"url":       "https://www.youtube.com/watch?v=vid123",
		"thumbnail": "https://img/thumb.jpg",
		"duration":  187,
		"platform":  "youtube",
		"views":     "1.2M",
	}}
	client := NewFallenClient(f.server.URL, testFallenKey, 5*time.Second)

	tracks, err := client.Search(context.Background(), "henrique e juliano liberdade provisoria")
	if err != nil {
		t.Fatal(err)
	}
	if len(tracks) != 1 {
		t.Fatalf("tracks = %d, want 1", len(tracks))
	}
	tr := tracks[0]
	if tr.Artist != "Henrique e Juliano" {
		t.Errorf("Artist (channel) = %q", tr.Artist)
	}
	if tr.Duration != 187*time.Second || tr.ID != "vid123" {
		t.Errorf("track = %+v", tr)
	}
	q := f.searchQuery
	if q.Get("query") != "henrique e juliano liberdade provisoria" ||
		q.Get("platform") != "youtube" || q.Get("limit") != "10" || q.Get("type") != "track" {
		t.Errorf("params da busca = %v", q)
	}
	if f.seenAPIKey != testFallenKey {
		t.Errorf("X-API-Key enviado = %q", f.seenAPIKey)
	}
}

func TestResolveTextSearchPicksRightSinger(t *testing.T) {
	f := newFakeFallen(t)
	f.searchRes = []map[string]any{
		{ // 1º resultado: cover de outro cantor — era isso que tocava.
			"title":    "Liberdade Provisória (Cover)",
			"channel":  "João Cover Oficial",
			"id":       "cover1",
			"url":      "https://www.youtube.com/watch?v=cover1",
			"duration": 190,
		},
		{
			"title":     "Henrique e Juliano - Liberdade Provisória",
			"channel":   "Henrique e Juliano",
			"id":        "certo1",
			"url":       "https://www.youtube.com/watch?v=certo1",
			"thumbnail": "https://img/certo.jpg",
			"duration":  187,
		},
	}
	svc, reserveResolves, _ := newTestService(t, f, true)
	var logBuf bytes.Buffer
	svc.logger = slog.New(slog.NewTextHandler(&logBuf, nil))

	entries, err := svc.Resolve(context.Background(), "henrique e juliano liberdade provisória", "@alice", 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	e := entries[0]
	if e.Source != SourceFallen || e.SourceURL != "https://www.youtube.com/watch?v=certo1" {
		t.Errorf("entry = %+v, want faixa certa via fallen", e)
	}
	if e.Artist != "Henrique e Juliano" || e.Input != "henrique e juliano liberdade provisória" {
		t.Errorf("entry artist/input = %q/%q", e.Artist, e.Input)
	}
	if e.DurationEstimate != 187*time.Second || e.ThumbnailURL != "https://img/certo.jpg" {
		t.Errorf("entry duration/thumb = %v/%q", e.DurationEstimate, e.ThumbnailURL)
	}
	if *reserveResolves != 0 {
		t.Errorf("reserva chamada %d vezes, want 0", *reserveResolves)
	}
	logged := logBuf.String()
	if !strings.Contains(logged, "busca FallenAPI escolheu faixa") || !strings.Contains(logged, "position=2") {
		t.Errorf("log da escolha ausente: %s", logged)
	}
	if strings.Contains(logged, testFallenKey) {
		t.Errorf("log vazou a chave: %s", logged)
	}
}

func TestPickSearchResultPenalties(t *testing.T) {
	tracks := []FallenTrack{
		{Title: "Evidências - Karaokê", Artist: "Karaoke Brasil", URL: "https://www.youtube.com/watch?v=k", Duration: 280 * time.Second},
		{Title: "Evidências (Ao Vivo)", Artist: "Chitãozinho & Xororó", URL: "https://www.youtube.com/watch?v=v", Duration: 300 * time.Second},
		{Title: "Chitãozinho & Xororó - Evidências", Artist: "Chitãozinho & Xororó", URL: "https://www.youtube.com/watch?v=o", Duration: 282 * time.Second},
	}
	idx, _, ok := pickSearchResult("chitãozinho e xororó evidências", tracks)
	if !ok || idx != 2 {
		t.Errorf("pick = %d ok=%v, want 2 (oficial, sem karaokê/ao vivo)", idx, ok)
	}

	// Quem pede ao vivo recebe ao vivo: penalidade não se aplica.
	idx, _, ok = pickSearchResult("evidências ao vivo", tracks)
	if !ok || idx != 1 {
		t.Errorf("pick ao vivo = %d ok=%v, want 1", idx, ok)
	}

	// Compilação de 1h perde pra faixa normal de mesmo título.
	long := []FallenTrack{
		{Title: "Evidências", Artist: "Chitãozinho & Xororó", URL: "https://www.youtube.com/watch?v=long", Duration: time.Hour},
		{Title: "Evidências", Artist: "Chitãozinho & Xororó", URL: "https://www.youtube.com/watch?v=ok", Duration: 282 * time.Second},
	}
	idx, _, ok = pickSearchResult("evidências chitãozinho xororó", long)
	if !ok || idx != 1 {
		t.Errorf("pick duração = %d ok=%v, want 1", idx, ok)
	}
}

func TestResolveTextSearchFallsBackToReserve(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fakeFallen)
	}{
		{"quota 429", func(f *fakeFallen) { f.searchStatus = 429 }},
		{"erro 500", func(f *fakeFallen) { f.searchStatus = 500 }},
		{"sem resultados", func(f *fakeFallen) { f.searchRes = nil }},
		{"nada a ver com a busca", func(f *fakeFallen) {
			f.searchRes = []map[string]any{{
				"title": "Outra Música Qualquer", "channel": "Outro Cantor",
				"id": "x1", "url": "https://www.youtube.com/watch?v=x1", "duration": 200,
			}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeFallen(t)
			tc.setup(f)
			svc, reserveResolves, _ := newTestService(t, f, true)

			entries, err := svc.Resolve(context.Background(), "henrique e juliano liberdade provisoria", "@alice", 42)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Source != SourceTypeTube {
				t.Errorf("entries = %+v, want reserva TypeTube", entries)
			}
			if *reserveResolves != 1 {
				t.Errorf("reserva chamada %d vezes, want 1", *reserveResolves)
			}
		})
	}
}

func TestResolveTextSearchKeyRefusedDoesNotSpendReserve(t *testing.T) {
	f := newFakeFallen(t)
	f.searchStatus = 401
	svc, reserveResolves, _ := newTestService(t, f, true)

	_, err := svc.Resolve(context.Background(), "alguma musica", "@alice", 42)
	if err == nil {
		t.Fatal("esperava erro de chave recusada")
	}
	if strings.Contains(err.Error(), testFallenKey) {
		t.Errorf("erro vazou a chave: %v", err)
	}
	if *reserveResolves != 0 {
		t.Errorf("reserva chamada %d vezes, want 0 (401 não gasta reserva)", *reserveResolves)
	}
}

func TestResolveTextSearchWithoutKeyKeepsTypeTube(t *testing.T) {
	f := newFakeFallen(t)
	svc, reserveResolves, _ := newTestService(t, f, false)

	entries, err := svc.Resolve(context.Background(), "alguma musica", "@alice", 42)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Source != SourceTypeTube {
		t.Errorf("entries = %+v, want só TypeTube sem chave", entries)
	}
	if f.searchCalls != 0 {
		t.Errorf("busca Fallen chamada %d vezes sem chave, want 0", f.searchCalls)
	}
	if *reserveResolves != 1 {
		t.Errorf("reserva chamada %d vezes, want 1", *reserveResolves)
	}
}

func TestNormalizeSearchText(t *testing.T) {
	got := normalizeSearchText("Karaokê — Liberdade Provisória (Ao Vivo!)")
	want := "karaoke liberdade provisoria ao vivo"
	if got != want {
		t.Errorf("normalize = %q, want %q", got, want)
	}
}
