package music

import (
	"testing"
)

func streamMap(url, mime string, bitrate int64) map[string]any {
	return map[string]any{
		"url":      url,
		"mimeType": mime,
		"bitrate":  bitrate,
	}
}

func TestSelectVoiceStreamPrefersHighestOpus(t *testing.T) {
	media := map[string]any{
		"audioStreams": []any{
			streamMap("aac256", "audio/mp4", 256_000),
			streamMap("opus272", "audio/webm; codecs=opus", 272_000),
			streamMap("opus160", "audio/webm; codecs=opus", 160_000),
			streamMap("opus128", "audio/webm; codecs=opus", 128_000),
		},
	}
	u, _, err := SelectVoiceStream(media)
	if err != nil {
		t.Fatal(err)
	}
	if u != "opus272" {
		t.Fatalf("selected %q, want opus272 (highest Opus)", u)
	}
}

func TestSelectVoiceStreamFallsBackToOpusAnyBitrate(t *testing.T) {
	media := map[string]any{
		"audioStreams": []any{
			streamMap("aac256", "audio/mp4", 256_000),
			streamMap("opus272", "audio/webm; codecs=opus", 272_000),
		},
	}
	u, _, err := SelectVoiceStream(media)
	if err != nil {
		t.Fatal(err)
	}
	if u != "opus272" {
		t.Fatalf("selected %q, want opus272", u)
	}
}

func TestSelectVoiceStreamHighestNonOpusWhenNoOpus(t *testing.T) {
	media := map[string]any{
		"audioStreams": []any{
			streamMap("aac256", "audio/mp4", 256_000),
			streamMap("aac128", "audio/mp4", 128_000),
		},
	}
	u, _, err := SelectVoiceStream(media)
	if err != nil {
		t.Fatal(err)
	}
	if u != "aac256" {
		t.Fatalf("selected %q, want aac256 (highest non-Opus)", u)
	}
}

func TestSelectVoiceStreamNoStreams(t *testing.T) {
	if _, _, err := SelectVoiceStream(map[string]any{}); err == nil {
		t.Fatal("expected error for empty media")
	}
}

func TestThumbnailArtistWebpageExtraction(t *testing.T) {
	media := map[string]any{
		"title":     "Blinding Lights",
		"artist":    "The Weeknd",
		"id":        "J7p4bzqLvCw",
		"platform":  "youtube-music",
		"duration":  float64(202),
		"thumbnail": "https://yt3.googleusercontent.com/abc=w544-h544-l90-rj",
		"thumbnails": []any{
			map[string]any{"url": "https://img/small.jpg", "width": float64(60), "height": float64(60)},
			map[string]any{"url": "https://img/big.jpg", "width": float64(544), "height": float64(544)},
		},
		"url": "https://music.youtube.com/watch?v=J7p4bzqLvCw",
	}
	if got := thumbnailURLFrom(media); got != "https://yt3.googleusercontent.com/abc=w544-h544-l90-rj" {
		t.Errorf("thumbnail = %q", got)
	}
	if got := artistFrom(media); got != "The Weeknd" {
		t.Errorf("artist = %q", got)
	}
	if got := webpageURLFrom(media, "blinding lights"); got != "https://music.youtube.com/watch?v=J7p4bzqLvCw" {
		t.Errorf("webpage = %q", got)
	}

	// Without the single "thumbnail" field, largest thumbnails[] entry wins.
	delete(media, "thumbnail")
	if got := thumbnailURLFrom(media); got != "https://img/big.jpg" {
		t.Errorf("thumbnail from list = %q, want big.jpg", got)
	}

	// Without a page URL, construct one from the YouTube Music id.
	delete(media, "url")
	if got := webpageURLFrom(media, "blinding lights"); got != "https://music.youtube.com/watch?v=J7p4bzqLvCw" {
		t.Errorf("constructed webpage = %q", got)
	}

	// Artists list fallback.
	media2 := map[string]any{"artists": []any{"A", "B"}}
	if got := artistFrom(media2); got != "A, B" {
		t.Errorf("artists list = %q", got)
	}
}

func TestNormalizeYouTubeURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://www.youtube.com/watch?v=ABC123&list=PL1&index=3", "https://music.youtube.com/watch?list=PL1&v=ABC123"},
		{"https://youtu.be/ABC123?t=42", "https://music.youtube.com/watch?v=ABC123"},
		{"https://www.youtube.com/shorts/ABC123", "https://music.youtube.com/watch?v=ABC123"},
		{"https://www.youtube.com/playlist?list=PL1", "https://music.youtube.com/playlist?list=PL1"},
		{"https://music.youtube.com/watch?v=ABC123", "https://music.youtube.com/watch?v=ABC123"},
		{"https://open.spotify.com/track/xyz", "https://open.spotify.com/track/xyz"},
		{"blinding lights", "blinding lights"},
	}
	for _, c := range cases {
		if got := normalizeYouTubeURL(c.in); got != c.want {
			t.Errorf("normalizeYouTubeURL(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPlaylistEntriesExpansion(t *testing.T) {
	data := map[string]any{
		"type": "playlist",
		"videos": []any{
			map[string]any{
				"id":        "AAA111",
				"title":     "Song One",
				"url":       "https://www.youtube.com/watch?v=AAA111&list=PL1",
				"thumbnail": "https://img/1.jpg",
				"duration":  float64(180),
				"channel":   "Channel One",
			},
			map[string]any{
				"id":    "BBB222",
				"title": "Song Two",
			},
		},
	}
	entries, ok := playlistEntries(data, "https://www.youtube.com/playlist?list=PL1", "@alice", 42)
	if !ok || len(entries) != 2 {
		t.Fatalf("ok=%v entries=%d, want 2", ok, len(entries))
	}
	first := entries[0]
	if first.Title != "Song One" || first.StreamURL != "" {
		t.Errorf("first entry = %+v", first)
	}
	if first.ThumbnailURL != "https://img/1.jpg" || first.Artist != "Channel One" {
		t.Errorf("first thumb/artist = %q/%q", first.ThumbnailURL, first.Artist)
	}
	if first.Input != "https://www.youtube.com/watch?v=AAA111&list=PL1" {
		t.Errorf("first input = %q", first.Input)
	}
	second := entries[1]
	if second.Input != "https://www.youtube.com/watch?v=BBB222" {
		t.Errorf("second input (constructed) = %q", second.Input)
	}
	if second.RequestedByName != "@alice" || second.RequestedByID != 42 {
		t.Errorf("second requester = %q/%d", second.RequestedByName, second.RequestedByID)
	}
}

func TestParseDurationValue(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{float64(213), "3m33s"},
		{"3:33", "3m33s"},
		{"1:02:03", "1h2m3s"},
		{float64(213000), "3m33s"}, // heuristic: ms
		{nil, "0s"},
	}
	for _, c := range cases {
		got := parseDurationValue(c.in)
		if got.String() != c.want {
			t.Errorf("parseDurationValue(%v) = %v, want %s", c.in, got, c.want)
		}
	}
}
