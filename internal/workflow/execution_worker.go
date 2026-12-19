package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/sweep"
)

const (
	maxExecutionWorkerSlots = 64
	maxExecutionWorkerBatch = 64
	workerCleanupTimeout    = 2 * time.Second
)

// ClaimHandler executes one claimed workflow step and returns only after its
// fenced transition (or transaction-bound local effect) has committed.
type ClaimHandler interface {
	HandleClaim(context.Context, Claim) error
}

type ClaimHandlerFunc func(context.Context, Claim) error

func (f ClaimHandlerFunc) HandleClaim(ctx context.Context, claim Claim) error {
	return f(ctx, claim)
}

// DueStore reports when a tenant's claimable work next becomes due: a scheduled
// wake or a lease expiry still in the future. Without it a worker waits for its
// wake or sweep alone.
type DueStore interface {
	NextDue(context.Context, contract.TenantID) (time.Time, bool, error)
}

// ExecutionWorkerConfig configures one tenant's claim loop. PollInterval is the
// safety sweep; Wake runs a pass once committed work is available.
type ExecutionWorkerConfig struct {
	Tenant        contract.TenantID
	Owner         string
	Concurrency   uint16
	Batch         uint16
	Lease         time.Duration
	PollInterval  time.Duration
	Wake          <-chan struct{}
	WorkAdmission interface {
		Acquire(context.Context) (func(), error)
	}
}

// ExecutionWorker owns a bounded tenant claim loop. It is not itself a
// business executor; the handler must perform exactly one step and commit it
// through the fenced transaction boundary before returning nil.
type ExecutionWorker struct {
	store   ExecutionStore
	handler ClaimHandler
	config  ExecutionWorkerConfig
	onError func(error)
}

func NewExecutionWorker(store ExecutionStore, handler ClaimHandler, config ExecutionWorkerConfig, onError func(error)) (*ExecutionWorker, error) {
	if store == nil || handler == nil {
		return nil, fmt.Errorf("workflow execution worker requires a store and claim handler")
	}
	if _, err := contract.ParseTenantID(string(config.Tenant)); err != nil {
		return nil, fmt.Errorf("workflow execution worker tenant: %w", err)
	}
	if config.Owner == "" || len(config.Owner) > 160 {
		return nil, fmt.Errorf("workflow execution worker owner must be 1 to 160 bytes")
	}
	if config.Concurrency == 0 || config.Concurrency > maxExecutionWorkerSlots {
		return nil, fmt.Errorf("workflow execution worker concurrency must be between 1 and %d", maxExecutionWorkerSlots)
	}
	if config.Batch == 0 || config.Batch > maxExecutionWorkerBatch || config.Batch > config.Concurrency {
		return nil, fmt.Errorf("workflow execution worker batch must be between 1 and concurrency (maximum %d)", maxExecutionWorkerBatch)
	}
	if config.Lease < time.Second || config.Lease > 5*time.Minute {
		return nil, fmt.Errorf("workflow execution worker lease must be between 1 second and 5 minutes")
	}
	if config.PollInterval < 100*time.Millisecond || config.PollInterval > time.Hour {
		return nil, fmt.Errorf("workflow execution worker poll interval must be from 100ms to 1h")
	}
	return &ExecutionWorker{store: store, handler: handler, config: config, onError: onError}, nil
}

// Run claims due work until ctx ends. It passes at once, drains while passes
// claim work, and otherwise sleeps until the earliest of the next due time, a
// wake, or the safety sweep. Cancellation waits for the active batch and each
// claim's lease-renewal loop to exit.
func (w *ExecutionWorker) Run(ctx context.Context) error {
	if w == nil || ctx == nil {
		return fmt.Errorf("workflow execution worker requires a context")
	}
	timer := sweep.New(w.config.PollInterval, w.config.Wake)
	var due time.Time
	for ctx.Err() == nil {
		claimed, err := w.pass(ctx)
		if err != nil && ctx.Err() == nil && w.onError != nil {
			w.onError(err)
		}
		if claimed > 0 && err == nil {
			// A committed step can leave the next step ready at once.
			continue
		}
		due = w.nextDue(ctx, err)
		if !timer.WaitUntil(ctx, due) {
			return nil
		}
	}
	return nil
}

// nextDue is the deadline the next pass waits for. A failed pass retries in a
// second, as a busy admission lane clears quickly; otherwise the store's next
// due time applies, and a store without one leaves only the sweep.
func (w *ExecutionWorker) nextDue(ctx context.Context, passErr error) time.Time {
	if passErr != nil {
		return time.Now().Add(time.Second)
	}
	store, ok := w.store.(DueStore)
	if !ok {
		return time.Time{}
	}
	at, found, err := store.NextDue(ctx, w.config.Tenant)
	if err != nil || !found {
		return time.Time{}
	}
	return at
}

// RunOnce claims no more work than the worker can execute concurrently. It
// returns only after all handlers and lease-renewal goroutines have joined.
func (w *ExecutionWorker) RunOnce(ctx context.Context) error {
	_, err := w.pass(ctx)
	return err
}

// pass claims and runs one batch and reports how many claims it ran.
func (w *ExecutionWorker) pass(ctx context.Context) (int, error) {
	if w == nil || w.store == nil || w.handler == nil || ctx == nil {
		return 0, fmt.Errorf("workflow execution worker is not configured")
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	claimCtx, releaseClaim, err := w.acquire(ctx)
	if err != nil {
		return 0, fmt.Errorf("admit workflow claim batch: %w", err)
	}
	claims, err := w.store.ClaimDue(claimCtx, w.config.Tenant, w.config.Owner, w.config.Batch, w.config.Lease)
	releaseClaim()
	if err != nil {
		return 0, fmt.Errorf("claim due workflow steps: %w", err)
	}
	if len(claims) > int(w.config.Concurrency) {
		return 0, fmt.Errorf("workflow store returned %d claims above configured concurrency %d", len(claims), w.config.Concurrency)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, len(claims))
	for _, claim := range claims {
		claim := claim
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.runClaim(ctx, claim); err != nil && ctx.Err() == nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	var joined []error
	for err := range errCh {
		joined = append(joined, err)
	}
	return len(claims), errors.Join(joined...)
}

func (w *ExecutionWorker) runClaim(ctx context.Context, claim Claim) error {
	workCtx, releaseWork, err := w.acquire(ctx)
	if err != nil {
		return fmt.Errorf("admit workflow step %s/%s: %w", claim.InstanceID, claim.StepID, err)
	}
	defer releaseWork()
	stepCtx, cancel := context.WithCancel(workCtx)
	renewDone := make(chan error, 1)
	go w.renewUntilDone(stepCtx, cancel, claim, renewDone)

	handlerErr := w.handler.HandleClaim(stepCtx, claim)
	cancel()
	renewErr := <-renewDone
	if ctx.Err() != nil {
		handlerErr = errors.Join(handlerErr, ctx.Err())
	}
	if handlerErr != nil || renewErr != nil {
		if renewErr != nil {
			handlerErr = errors.Join(handlerErr, fmt.Errorf("workflow lease renewal: %w", renewErr))
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), workerCleanupTimeout)
		cleanupAdmittedCtx, cleanupRelease := dbaccess.AttachWorkAdmission(cleanupCtx, nil)
		var releaseErr error
		if failed, ok := w.store.(FailedClaimReleaser); ok {
			releaseErr = failed.ReleaseFailed(cleanupAdmittedCtx, claim, workflowFailureHistoryDetail(handlerErr))
		} else {
			releaseErr = w.store.Release(cleanupAdmittedCtx, claim)
		}
		cleanupRelease()
		cleanupCancel()
		if releaseErr != nil {
			handlerErr = errors.Join(handlerErr, fmt.Errorf("release workflow claim: %w", releaseErr))
		}
		return fmt.Errorf("execute workflow claim %s/%s: %w", claim.InstanceID, claim.StepID, handlerErr)
	}
	return nil
}

func workflowFailureHistoryDetail(err error) string {
	var failure *contract.Error
	if errors.As(err, &failure) && failure != nil {
		message := failure.Message
		if message == "" {
			return fmt.Sprintf("%s; retry scheduled after backoff", failure.Type)
		}
		return fmt.Sprintf("%s: %s; retry scheduled after backoff", failure.Type, message)
	}
	return "Workflow step could not commit; retry scheduled after backoff"
}

func (w *ExecutionWorker) acquire(ctx context.Context) (context.Context, func(), error) {
	if w.config.WorkAdmission == nil {
		return ctx, func() {}, nil
	}
	return dbaccess.AcquireWorkAdmission(ctx, w.config.WorkAdmission)
}

func (w *ExecutionWorker) renewUntilDone(ctx context.Context, cancel context.CancelFunc, claim Claim, done chan<- error) {
	interval := w.config.Lease / 3
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			done <- nil
			return
		case <-ticker.C:
			renewCtx, renewCancel := context.WithTimeout(ctx, interval)
			_, err := w.store.Renew(renewCtx, claim, w.config.Lease)
			renewCancel()
			if err != nil {
				cancel()
				done <- err
				return
			}
		}
	}
}
