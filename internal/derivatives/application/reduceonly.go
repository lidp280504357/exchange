package application

import (
	"context"
	"time"

	"github.com/skill/exchange/internal/derivatives/ports"
)

// AutoResumeBy is who lifted a contract's reduce-only when the service did
// it itself (ReviewReduceOnly).
const AutoResumeBy = "auto:mark-fresh"

// reviewGap is how far apart two looks of ReviewReduceOnly may be for the
// mark price to count as fresh between them. The review looks every few
// seconds; one that failed or stalled for longer has not seen what the
// price did meanwhile.
const reviewGap = 30 * time.Second

// resumable are the degradations the service may lift by itself: the
// contract's prices were missing, and their being back is all there is to
// check. Any other reason waits for a person.
var resumable = map[string]bool{ReasonMarkStale: true, ReasonIndexSources: true}

// freshRun is a contract under reduce-only whose mark price is fresh: the
// degradation it is under (its start), since when the price has been
// fresh at every look, and the last of those looks.
type freshRun struct {
	degraded, since, last time.Time
}

// ReviewReduceOnly looks at the contracts under reduce-only, every few
// seconds.
//
// It sets, for every contract not delisted, whether it is under
// reduce-only while its mark price is fresh (the metric
// derivatives_contract_reduce_only_mark_fresh), and returns how many are:
// the alert DerivativesReduceOnlyWithFreshMark says when one has waited
// 10 minutes for its lift (review C70: the platform coin's perpetuals
// stayed reduce-only for two days after a 30-second spot closure).
//
// With AutoResume set it also lifts the ones their prices degraded
// (MARK_PRICE_STALE, INDEX_SOURCES) once the mark price has been fresh at
// every look for that long. A look that finds it stale, looks further
// apart than reviewGap, and the contract's prices failing again
// (OnDegraded) each start the count again. AutoResumeBy is who lifted
// them. Without it, and for any other reason, lifting stays a person's
// (LiftReduceOnly, §11.7).
func (s *Service) ReviewReduceOnly(ctx context.Context) (int, error) {
	contracts, err := s.Instruments.Contracts(ctx)
	if err != nil {
		return 0, err
	}
	states, err := s.Store.Read().Contracts().All(ctx)
	if err != nil {
		return 0, err
	}
	under := map[string]ports.ContractState{}
	for _, st := range states {
		if st.ReduceOnly {
			under[st.Symbol] = st
		}
	}
	now := s.Now()
	s.resumeMu.Lock()
	defer s.resumeMu.Unlock()
	if s.resuming == nil {
		s.resuming = map[string]freshRun{}
	}
	n := 0
	for _, c := range contracts {
		if c.Status == "DELISTED" {
			delete(s.resuming, c.Symbol)
			s.Metrics.ReduceOnlyFresh.DeleteLabelValues(c.Symbol)
			continue
		}
		st, reduceOnly := under[c.Symbol]
		if _, fresh := s.Marks.Mark(c.Symbol); !reduceOnly || !fresh {
			delete(s.resuming, c.Symbol)
			s.Metrics.ReduceOnlyFresh.WithLabelValues(c.Symbol).Set(0)
			continue
		}
		run, ok := s.resuming[c.Symbol]
		if !ok || !run.degraded.Equal(st.Since) || now.Sub(run.last) > reviewGap {
			run = freshRun{degraded: st.Since, since: now}
		}
		run.last = now
		s.resuming[c.Symbol] = run
		if s.AutoResume > 0 && resumable[st.Reason] && now.Sub(run.since) >= s.AutoResume {
			if _, err := s.LiftReduceOnly(ctx, c.Symbol, AutoResumeBy); err != nil {
				return n, err
			}
			delete(s.resuming, c.Symbol)
			s.Metrics.ReduceOnlyFresh.WithLabelValues(c.Symbol).Set(0)
			continue
		}
		n++
		s.Metrics.ReduceOnlyFresh.WithLabelValues(c.Symbol).Set(1)
	}
	return n, nil
}
