package application_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/skill/exchange/internal/derivatives/application"
	"github.com/skill/exchange/internal/derivatives/domain"
	"github.com/skill/exchange/internal/derivatives/ports"
)

// reviewed runs the review of the contracts under reduce-only and checks
// how many it found with a fresh mark price, and the contract's gauge.
func (r *rig) reviewed(t *testing.T, want int) {
	t.Helper()
	n, err := r.svc.ReviewReduceOnly(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var m dto.Metric
	if err := r.svc.Metrics.ReduceOnlyFresh.WithLabelValues(perp.Symbol).Write(&m); err != nil {
		t.Fatal(err)
	}
	if gauge := m.GetGauge().GetValue(); n != want || gauge != float64(want) {
		t.Fatalf("under reduce-only with a fresh mark: %d, the gauge %v; want %d", n, gauge, want)
	}
}

// reduceOnly is the contract's reduce-only state; the zero state before
// its first degradation.
func (r *rig) reduceOnly(t *testing.T) ports.ContractState {
	t.Helper()
	st, err := r.store.Read().Contracts().Get(context.Background(), perp.Symbol)
	if err != nil {
		t.Fatal(err)
	}
	if st == nil {
		return ports.ContractState{}
	}
	return *st
}

// A contract under reduce-only while its mark price is fresh is observed
// (review C70): without AutoResume reduce-only is lifted by hand, and the
// alert DerivativesReduceOnlyWithFreshMark says when one has waited 10
// minutes. A stale mark, or reduce-only lifted, is not.
func TestReduceOnlyWithAFreshMarkIsObserved(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	r.reviewed(t, 0)
	if err := r.svc.OnDegraded(ctx, perp.Symbol, application.ReasonMarkStale); err != nil {
		t.Fatal(err)
	}
	r.reviewed(t, 1)
	r.book.Set(perp.Symbol, d("60000"), time.Now().Add(-time.Minute))
	r.reviewed(t, 0)
	r.book.Set(perp.Symbol, d("60000"), time.Now())
	r.reviewed(t, 1)
	if lifted, err := r.svc.LiftReduceOnly(ctx, perp.Symbol, "test"); err != nil || !lifted {
		t.Fatalf("lift: %v %v", lifted, err)
	}
	r.reviewed(t, 0)
}

// With AutoResume the service lifts by itself the reduce-only a contract's
// prices caused, once its mark price has been fresh at every look for that
// long: the platform coin's perpetuals lose their index whenever spot is
// quiet for a minute, several times a day, and stayed reduce-only for
// weeks waiting for a person (2026-12-19). Missing prices never count; a
// stale look, looks too far apart and the prices failing again each start
// the count again; another reason, or AutoResume off, waits for a person.
func TestReduceOnlyLiftsItselfOnceThePricesAreBack(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	clock := time.Now()
	r.svc.Now = func() time.Time { return clock }
	r.svc.AutoResume = 3 * time.Minute
	stale := func() { r.book.Set(perp.Symbol, d("60000"), time.Now().Add(-time.Minute)) }
	fresh := func() { r.book.Set(perp.Symbol, d("60000"), time.Now()) }
	degrade := func(reason string) {
		t.Helper()
		if err := r.svc.OnDegraded(ctx, perp.Symbol, reason); err != nil {
			t.Fatal(err)
		}
	}
	lift := func() {
		t.Helper()
		if lifted, err := r.svc.LiftReduceOnly(ctx, perp.Symbol, "ops@example.com"); err != nil || !lifted {
			t.Fatalf("lift: %v %v", lifted, err)
		}
	}
	under := func(want bool, by string) {
		t.Helper()
		if st := r.reduceOnly(t); st.ReduceOnly != want || (!want && st.LiftedBy != by) {
			t.Fatalf("reduce-only %v lifted by %q; want %v by %q", st.ReduceOnly, st.LiftedBy, want, by)
		}
	}
	// pass lets d go by, the review looking every 20 seconds (in the
	// service every five) and finding want each time.
	pass := func(d time.Duration, want int) {
		t.Helper()
		for step := 20 * time.Second; d > 0; d -= step {
			clock = clock.Add(min(d, step))
			r.reviewed(t, want)
		}
	}
	// counted is how many times the contract went under reduce-only for a
	// reason, or was lifted by the service or a person.
	counted := func(c *prometheus.CounterVec, label string) float64 {
		t.Helper()
		var m dto.Metric
		if err := c.WithLabelValues(perp.Symbol, label).Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}

	// market-data-service cannot compute the prices: however long, missing
	// prices lift nothing.
	stale()
	degrade(application.ReasonIndexSources)
	r.reviewed(t, 0)
	pass(10*time.Minute, 0)
	under(true, "")

	// The prices are back: fresh at every look for three minutes, a stale
	// look starting the count again.
	fresh()
	r.reviewed(t, 1)
	pass(2*time.Minute, 1)
	stale()
	r.reviewed(t, 0)
	fresh()
	r.reviewed(t, 1)
	pass(3*time.Minute-time.Second, 1)
	under(true, "")
	clock = clock.Add(time.Second)
	r.reviewed(t, 0)
	under(false, application.AutoResumeBy)
	if n, by := counted(r.svc.Metrics.Degraded, application.ReasonIndexSources), counted(r.svc.Metrics.Resumed, "service"); n != 1 || by != 1 {
		t.Fatalf("counted %v degradations and %v lifts by the service; want 1 and 1", n, by)
	}

	// Looks further apart than the review allows saw nothing in between:
	// three minutes later the count has only begun.
	degrade(application.ReasonMarkStale)
	r.reviewed(t, 1)
	clock = clock.Add(3 * time.Minute)
	r.reviewed(t, 1)
	pass(3*time.Minute-time.Second, 1)
	under(true, "")
	clock = clock.Add(time.Second)
	r.reviewed(t, 0)
	under(false, application.AutoResumeBy)

	// The prices fail again while the contract is under reduce-only,
	// between two looks that both find them fresh: the count starts again.
	degrade(application.ReasonMarkStale)
	r.reviewed(t, 1)
	pass(2*time.Minute, 1)
	degrade(application.ReasonIndexSources)
	pass(3*time.Minute, 1)
	under(true, "")
	pass(20*time.Second, 0)
	under(false, application.AutoResumeBy)

	// So it does when a person lifts it and it degrades again.
	degrade(application.ReasonMarkStale)
	r.reviewed(t, 1)
	pass(2*time.Minute, 1)
	lift()
	degrade(application.ReasonMarkStale)
	pass(3*time.Minute, 1)
	under(true, "")
	pass(20*time.Second, 0)
	under(false, application.AutoResumeBy)

	// Another reason is a person's to lift.
	degrade("RISK_SERVICE_DOWN")
	r.reviewed(t, 1)
	pass(10*time.Minute, 1)
	under(true, "")
	lift()
	if by := counted(r.svc.Metrics.Resumed, "person"); by != 2 {
		t.Fatalf("counted %v lifts by a person; want 2", by)
	}

	// And so is every one with AutoResume off.
	r.svc.AutoResume = 0
	degrade(application.ReasonIndexSources)
	r.reviewed(t, 1)
	pass(10*time.Minute, 1)
	under(true, "")
}

// The service puts a contract with open positions under reduce-only itself
// only when its mark prices have stopped for a minute: one 10 seconds
// late - every candle closing at 00:00 UTC holds them back - skips the
// margin checks and is no outage. Nor is a contract nobody holds, or a
// service that has just started.
func TestALateMarkPriceIsNotAnOutage(t *testing.T) {
	r := setup(t)
	ctx := context.Background()
	monitor := func(want bool) {
		t.Helper()
		if err := r.svc.Monitor(ctx); err != nil {
			t.Fatal(err)
		}
		if st := r.reduceOnly(t); st.ReduceOnly != want || (want && st.Reason != application.ReasonMarkStale) {
			t.Fatalf("reduce-only %v for %q; want %v", st.ReduceOnly, st.Reason, want)
		}
	}
	aged := func(age time.Duration) { r.book.Set(perp.Symbol, d("60000"), time.Now().Add(-age)) }

	aged(time.Hour)
	monitor(false) // nobody holds it

	aged(0)
	alice, bob := uuid.NewString(), uuid.NewString()
	r.fund(alice, "10000")
	r.fund(bob, "10000")
	bid := r.place(t, alice, domain.Buy, "60000", "0.1", false)
	ask := r.place(t, bob, domain.Sell, "60000", "0.1", false)
	r.trade(t, bid, ask, "60000")

	aged(30 * time.Second)
	monitor(false) // late: its checks are skipped, it trades on

	r.svc.Started = time.Now()
	aged(time.Hour)
	monitor(false) // the service has just started: none has come yet

	r.svc.Started = time.Now().Add(-2 * time.Minute)
	monitor(true) // nor in the two minutes since

	if lifted, err := r.svc.LiftReduceOnly(ctx, perp.Symbol, "test"); err != nil || !lifted {
		t.Fatalf("lift: %v %v", lifted, err)
	}
	r.svc.Started = time.Time{}
	aged(61 * time.Second)
	monitor(true) // stopped for over a minute
}
