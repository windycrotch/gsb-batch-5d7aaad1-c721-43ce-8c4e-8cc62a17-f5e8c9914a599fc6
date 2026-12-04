package scaler

import "github.com/bigbadbyte/runbox/internal/metrics"

// publishState exports current counts, the queue, and the shared budget to
// metrics after each event/reconcile.
func (s *Scaler) publishState() {
	if s.o.Metrics == nil {
		return
	}
	s.mu.Lock()
	idle, busy, pending := 0, 0, 0
	imgs := make([]metrics.RunnerImage, 0, len(s.runners))
	for _, r := range s.runners {
		imgs = append(imgs, metrics.RunnerImage{Ref: r.ident.image.Ref, Version: r.ident.image.Version})
		switch {
		case r.pending:
			pending++
		case r.busy:
			busy++
		default:
			idle++
		}
	}
	have := len(s.runners)
	qn, qreason := s.queueN, s.queueReason
	s.mu.Unlock()
	l := s.live()
	// Jobs assigned beyond what we can run at all (maxRunners cap) wait on
	// slots even though reconcile stopped at the cap, so count them too
	// (rfc GHA-035).
	if capped := s.capDesired() - l.MaxRunners; capped > 0 && have >= l.MaxRunners {
		qn, qreason = capped, "slots"
	}
	s.o.Metrics.State(s.target(), idle, busy)
	s.o.Metrics.PendingRemoval(pending)
	s.o.Metrics.QueueLength(qn, qreason)
	s.o.Metrics.RunnerImages(imgs)
	if s.o.BudgetMetrics != nil {
		s.o.BudgetMetrics(s.o.Budget.Used())
	}
}
