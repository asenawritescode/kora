package workflow

import (
	"context"
	"fmt"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/sweep"
)

const maxHumanWaitRecoveryBatch uint16 = 500

// HumanWaitRecoveryWorker polls durable request state for one loaded tenant.
// Run returns after cancellation and owns no goroutine other than its caller's
// loop; runtime composition is responsible for launching and joining it.
type HumanWaitRecoveryWorker struct {
	store     HumanWaitRecoveryStore
	tenant    contract.TenantID
	batch     uint16
	interval  time.Duration
	onError   func(error)
	admission interface {
		Acquire(context.Context) (func(), error)
	}
	// Wake runs a pass once a request or workflow change has committed. It is
	// set by the composition root before Run starts; nil leaves the sweep only.
	Wake <-chan struct{}
}

// NewHumanWaitRecoveryWorker builds a recovery worker. At most one admission
// controller may be passed; it guards each recovery pass.
func NewHumanWaitRecoveryWorker(store HumanWaitRecoveryStore, tenant contract.TenantID, batch uint16, interval time.Duration, onError func(error), admission ...interface {
	Acquire(context.Context) (func(), error)
}) (*HumanWaitRecoveryWorker, error) {
	if store == nil {
		return nil, fmt.Errorf("human wait recovery requires a store")
	}
	if _, err := contract.ParseTenantID(string(tenant)); err != nil {
		return nil, fmt.Errorf("human wait recovery tenant: %w", err)
	}
	if batch == 0 || batch > maxHumanWaitRecoveryBatch {
		return nil, fmt.Errorf("human wait recovery batch must be from 1 to %d", maxHumanWaitRecoveryBatch)
	}
	if interval < 100*time.Millisecond || interval > time.Hour {
		return nil, fmt.Errorf("human wait recovery interval must be from 100ms to 1h")
	}
	if len(admission) > 1 {
		return nil, fmt.Errorf("human wait recovery accepts at most one admission controller")
	}
	w := &HumanWaitRecoveryWorker{store: store, tenant: tenant, batch: batch, interval: interval, onError: onError}
	if len(admission) == 1 {
		w.admission = admission[0]
	}
	return w, nil
}

// Run recovers the tenant's human waits. It passes at once, drains again while a
// pass fills its batch, then sleeps until the earliest of the store's next due
// time, a wake, or the safety sweep. A failed pass retries in a second.
// Cancellation interrupts the store call.
func (w *HumanWaitRecoveryWorker) Run(ctx context.Context) {
	if w == nil || ctx == nil {
		return
	}
	timer := sweep.New(w.interval, w.Wake)
	for ctx.Err() == nil {
		full, failed := w.runPass(ctx)
		if full && !failed {
			continue
		}
		due := w.nextDue(ctx, failed)
		if !timer.WaitUntil(ctx, due) {
			return
		}
	}
}

// nextDue is the deadline the next pass waits for. A failed pass retries in a
// second. A store without a due query, or one that reports nothing pending,
// leaves only the wake and the sweep.
func (w *HumanWaitRecoveryWorker) nextDue(ctx context.Context, failed bool) time.Time {
	if failed {
		return time.Now().Add(time.Second)
	}
	store, ok := w.store.(DueStore)
	if !ok {
		return time.Time{}
	}
	at, found, err := store.NextDue(ctx, w.tenant)
	if err != nil {
		if ctx.Err() == nil && w.onError != nil {
			w.onError(err)
		}
		return time.Now().Add(time.Second)
	}
	if !found {
		return time.Time{}
	}
	return at
}

// runPass runs one bounded recovery pass. It reports whether any step filled its
// batch and whether any step failed.
func (w *HumanWaitRecoveryWorker) runPass(ctx context.Context) (full, failed bool) {
	if w.admission != nil {
		release, err := w.admission.Acquire(ctx)
		if err != nil {
			if ctx.Err() == nil && w.onError != nil {
				w.onError(err)
			}
			return false, true
		}
		defer release()
	}
	expired, err := w.store.ExpireDue(ctx, w.tenant, w.batch)
	failed = w.fail(ctx, err) || failed
	full = full || expired == w.batch
	if timed, ok := w.store.(TimedWaitRecoveryStore); ok && ctx.Err() == nil {
		resumed, err := timed.ResumeDueTimedWaits(ctx, w.tenant, w.batch)
		failed = w.fail(ctx, err) || failed
		full = full || resumed == w.batch
	}
	if signals, ok := w.store.(EventWaitRecoveryStore); ok && ctx.Err() == nil {
		resumed, err := signals.ResumeEventSignals(ctx, w.tenant, w.batch)
		failed = w.fail(ctx, err) || failed
		full = full || resumed == w.batch
	}
	if ctx.Err() == nil {
		resumed, err := w.store.ResumeTerminalHumanWaits(ctx, w.tenant, w.batch)
		failed = w.fail(ctx, err) || failed
		full = full || resumed == w.batch
	}
	return full, failed
}

// fail reports err unless the pass was cancelled, and reports whether it failed.
func (w *HumanWaitRecoveryWorker) fail(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if w.onError != nil {
		w.onError(err)
	}
	return true
}
