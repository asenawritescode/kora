package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/outbox"
)

// maxDispatchRetryDelay caps the backoff between failed dispatch passes.
const maxDispatchRetryDelay = time.Minute

// dispatchPass runs outbox dispatcher passes for one worker loop. A failed pass
// is logged at error level and retried after a bounded exponential backoff, so
// a persistent dispatch error is visible and does not park the consumers until
// the next write or sweep.
type dispatchPass struct {
	dispatcher *outbox.Dispatcher
	// wait sleeps for the backoff and reports false when ctx ends first. Nil
	// waits on a timer.
	wait func(context.Context, time.Duration) bool
}

// run runs passes until one succeeds, the background lane is busy, the
// dispatcher stops at its causal bound, or ctx ends. It returns the events
// processed across the attempts and the last error.
func (p dispatchPass) run(ctx context.Context) (int, error) {
	total := 0
	for failures := 0; ; failures++ {
		workCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		processed, err := p.dispatcher.Run(workCtx, dispatcherBatch)
		cancel()
		total += processed
		if err == nil || ctx.Err() != nil || dbaccess.IsBackgroundBusy(err) {
			return total, err
		}
		consumers := dispatchConsumers(p.dispatcher)
		var domainErr *contract.Error
		if errors.As(err, &domainErr) && domainErr.Type == contract.CodeResourceExhausted {
			slog.Warn("outbox dispatch stopped at its causal bound", "consumers", consumers, "error_code", domainErr.Type)
			return total, err
		}
		delay := min(time.Second<<min(failures, 6), maxDispatchRetryDelay)
		// A consumer effect error may carry record contents; only selection
		// errors, which name no record data, are logged with their message.
		message := ""
		if errors.Is(err, outbox.ErrDispatchSelection) {
			message = err.Error()
		}
		slog.Error("outbox dispatch failed; retrying", "consumers", consumers, "attempt", failures+1,
			"retry_in", delay, "error_type", fmt.Sprintf("%T", err), "error", message)
		if !p.sleep(ctx, delay) {
			return total, err
		}
	}
}

func (p dispatchPass) sleep(ctx context.Context, delay time.Duration) bool {
	if p.wait != nil {
		return p.wait(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// dispatchConsumers names the consumers a dispatcher serves, for logs.
func dispatchConsumers(d *outbox.Dispatcher) []string {
	names := make([]string, 0, len(d.Workers)+len(d.TransactionalWorkers))
	for name := range d.Workers {
		names = append(names, name)
	}
	for name := range d.TransactionalWorkers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
