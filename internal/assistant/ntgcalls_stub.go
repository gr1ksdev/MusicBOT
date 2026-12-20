//go:build !ntgcalls

package assistant

import (
	"fmt"
	"log/slog"
)

// Without the ntgcalls build tag the binary stays pure Go (static, no
// CGO). Selecting VOICE_ENGINE=ntgcalls in such a build is a hard
// error with instructions — never a silent fallback to gotd, so the
// operator knows which engine is actually running.
func newNTGEngine(*slog.Logger) (ntgEngine, error) {
	return nil, fmt.Errorf("VOICE_ENGINE=ntgcalls exige build com a tag ntgcalls e a lib nativa: rode scripts/fetch-ntgcalls.sh e depois CGO_ENABLED=1 go run -tags ntgcalls ./cmd/bot (ou volte para VOICE_ENGINE=gotd)")
}
