//go:build ntgcalls

package assistant

import (
	"encoding/json"
	"log/slog"
	"testing"
)

// Smoke test against the real native lib (no network, no call):
// init, version, CreateCall payload shape, external source, stop.
func TestNTGEngineSmoke(t *testing.T) {
	eng, err := newNTGEngine(slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()
	if v := eng.Version(); v == "" || v == "unknown" {
		t.Fatalf("version=%q", v)
	} else {
		t.Logf("ntgcalls version %s", v)
	}
	payload, err := eng.CreateCall(-1001234567890)
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(payload), &p); err != nil {
		t.Fatalf("join payload is not JSON: %v (%s)", err, payload)
	}
	if parseJoinSSRC(payload) == 0 {
		t.Fatalf("join payload without ssrc: %s", payload)
	}
	if err := eng.SetExternalSource(-1001234567890, ntgSampleRate, ntgChannels, ntgAudioBitrate); err != nil {
		t.Fatal(err)
	}
	if err := eng.Stop(-1001234567890); err != nil {
		t.Fatal(err)
	}
}
