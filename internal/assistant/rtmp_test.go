package assistant

import (
	"strings"
	"testing"
	"time"
)

func TestJoinRTMPURL(t *testing.T) {
	cases := []struct{ url, key, want string }{
		{"rtmps://dc1.rtmp.t.me/s/", "123:abc", "rtmps://dc1.rtmp.t.me/s/123:abc"},
		{"rtmps://dc1.rtmp.t.me/s", "123:abc", "rtmps://dc1.rtmp.t.me/s/123:abc"},
		{"rtmps://dc1.rtmp.t.me/s/123:abc", "123:abc", "rtmps://dc1.rtmp.t.me/s/123:abc"},
		{"rtmps://dc1.rtmp.t.me/s/", "", "rtmps://dc1.rtmp.t.me/s/"},
	}
	for _, c := range cases {
		if got := joinRTMPURL(c.url, c.key); got != c.want {
			t.Errorf("joinRTMPURL(%q,%q) = %q, want %q", c.url, c.key, got, c.want)
		}
	}
}

func TestBuildRTMPFileArgs(t *testing.T) {
	out := "rtmps://ingest.invalid/s/KEY"
	args := buildRTMPFileArgs("/music/song.m4a", 1500*time.Millisecond, out)
	joined := strings.Join(args, " ")
	for _, want := range []string{"-re", "-ss", "1.500", "/music/song.m4a", "color=c=black", "libx264", "aac", "256k", "-f", "flv", "-shortest", out} {
		if !strings.Contains(joined, want) {
			t.Errorf("file args missing %q in: %s", want, joined)
		}
	}
	if args[len(args)-1] != out {
		t.Errorf("output should be last arg, got %q", args[len(args)-1])
	}
}

func TestBuildRTMPHoldArgs(t *testing.T) {
	out := "rtmps://ingest.invalid/s/KEY"
	args := buildRTMPHoldArgs(out)
	joined := strings.Join(args, " ")
	for _, want := range []string{"anullsrc", "color=c=black", "libx264", "aac"} {
		if !strings.Contains(joined, want) {
			t.Errorf("hold args missing %q in: %s", want, joined)
		}
	}
	if strings.Contains(joined, "-shortest") {
		t.Error("hold args must not contain -shortest (loop must be infinite)")
	}
}
