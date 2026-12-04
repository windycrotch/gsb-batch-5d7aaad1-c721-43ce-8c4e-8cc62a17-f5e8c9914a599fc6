package scaler

import (
	"log/slog"
	"strings"

	"github.com/bigbadbyte/runbox/internal/runtime"
)

// Identity: who the scaler is and how it names runners.
type Identity struct {
	Profile      string // config profile ("default" or aux name)
	ScaleSetName string // pool name (GitHub: scale set); part of the owner key
	NamePrefix   string
	// LegacyNamePrefix: the 0.2x default (gha-...) for leftovers; "" = none.
	LegacyNamePrefix string
	Template         runtime.RunnerSpec // Name and Env are filled per runner
	Logger           *slog.Logger
}

// ownName: n is a runner name of this profile (current or 0.2x prefix).
func (s *Scaler) ownName(n string) bool {
	return strings.HasPrefix(n, s.o.NamePrefix) || (s.o.LegacyNamePrefix != "" && strings.HasPrefix(n, s.o.LegacyNamePrefix))
}
