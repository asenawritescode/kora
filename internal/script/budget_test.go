package script

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

type budgetTestRunner struct {
	started  chan string
	release  chan struct{}
	timeouts chan time.Duration
	mu       sync.Mutex
	closed   bool
}

func (r *budgetTestRunner) Execute(ctx context.Context, req ExecuteRequest) (*ExecuteResult, error) {
	r.started <- req.Site
	if r.timeouts != nil {
		r.timeouts <- req.Timeout
	}
	select {
	case <-r.release:
		return &ExecuteResult{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (*budgetTestRunner) Validate(string) error { return nil }
func (r *budgetTestRunner) Close() error        { r.mu.Lock(); r.closed = true; r.mu.Unlock(); return nil }

func TestBudgetedRunnerBoundsPerTenantAndWaiters(t *testing.T) {
	base := &budgetTestRunner{started: make(chan string, 8), release: make(chan struct{}, 8)}
	budget, err := NewBudgetedRunner(base, BudgetConfig{PerTenant: 1, MaxWaiters: 1, MaxTenants: 4, Wait: time.Second, DefaultTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer budget.Close()
	first := make(chan error, 1)
	go func() { _, err := budget.Execute(context.Background(), ExecuteRequest{Site: "alpha"}); first <- err }()
	if got := <-base.started; got != "alpha" {
		t.Fatalf("first tenant = %q", got)
	}
	second := make(chan error, 1)
	go func() { _, err := budget.Execute(context.Background(), ExecuteRequest{Site: "alpha"}); second <- err }()
	waitForScriptWaiter(t, budget, "alpha", 1)
	if _, err := budget.Execute(context.Background(), ExecuteRequest{Site: "alpha"}); !errors.Is(err, ErrTenantCapacity) {
		t.Fatalf("excess same-tenant execution = %v", err)
	}
	base.release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal("first execution:", err)
	}
	if got := <-base.started; got != "alpha" {
		t.Fatalf("second tenant = %q", got)
	}
	base.release <- struct{}{}
	if err := <-second; err != nil {
		t.Fatal("second execution:", err)
	}
}

func TestBudgetedRunnerAllowsDifferentTenantsAndClosesActiveExecution(t *testing.T) {
	base := &budgetTestRunner{started: make(chan string, 8), release: make(chan struct{}, 8)}
	budget, err := NewBudgetedRunner(base, BudgetConfig{PerTenant: 1, MaxWaiters: 1, MaxTenants: 2, Wait: time.Second, DefaultTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for _, site := range []string{"alpha", "beta"} {
		go func(site string) {
			_, err := budget.Execute(context.Background(), ExecuteRequest{Site: site})
			results <- err
		}(site)
	}
	seen := map[string]bool{<-base.started: true, <-base.started: true}
	if !seen["alpha"] || !seen["beta"] {
		t.Fatalf("concurrent tenants started: %v", seen)
	}
	if err := budget.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("execution after close = %v", err)
		}
	}
	base.mu.Lock()
	closed := base.closed
	base.mu.Unlock()
	if !closed {
		t.Fatal("underlying runner was not closed")
	}
}

func TestBudgetedRunnerClampsExecutionTimeout(t *testing.T) {
	base := &budgetTestRunner{started: make(chan string, 1), release: make(chan struct{}, 1), timeouts: make(chan time.Duration, 1)}
	budget, err := NewBudgetedRunner(base, BudgetConfig{PerTenant: 1, MaxWaiters: 0, MaxTenants: 1, Wait: time.Second, DefaultTimeout: 25 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := budget.Execute(context.Background(), ExecuteRequest{Site: "alpha", Timeout: time.Hour})
		done <- err
	}()
	if got := <-base.timeouts; got != 25*time.Millisecond {
		t.Fatalf("script timeout = %s, want 25ms", got)
	}
	base.release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := budget.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetedRunnerEnforcesExecutionDeadline(t *testing.T) {
	base := &budgetTestRunner{started: make(chan string, 1), release: make(chan struct{}, 1)}
	budget, err := NewBudgetedRunner(base, BudgetConfig{PerTenant: 1, MaxWaiters: 0, MaxTenants: 1, Wait: time.Second, DefaultTimeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, err = budget.Execute(context.Background(), ExecuteRequest{Site: "alpha"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("script result error = %v, want deadline exceeded", err)
	}
	if err := budget.Close(); err != nil {
		t.Fatal(err)
	}
}

func waitForScriptWaiter(t *testing.T, runner *BudgetedRunner, tenant string, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		runner.mu.Lock()
		gate := runner.gates[tenant]
		got := 0
		if gate != nil {
			got = gate.waiters
		}
		runner.mu.Unlock()
		if got == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("tenant %s did not reach %d waiters", tenant, want)
}

// nestingRunner starts the nested request from inside the running one, as a
// hook does when it saves a record that has its own hook.
type nestingRunner struct {
	budget *BudgetedRunner
	nested func(depth int) (ExecuteRequest, bool)
	depth  int
	runs   int
}

func (r *nestingRunner) Execute(ctx context.Context, _ ExecuteRequest) (*ExecuteResult, error) {
	r.runs++
	r.depth++
	defer func() { r.depth-- }()
	if next, ok := r.nested(r.depth); ok {
		return r.budget.Execute(ctx, next)
	}
	return &ExecuteResult{}, nil
}
func (*nestingRunner) Validate(string) error { return nil }
func (*nestingRunner) Close() error          { return nil }

func TestBudgetedRunnerNestedScriptsShareTheCallersSlot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		nested   func(depth int) (ExecuteRequest, bool)
		wantErr  error
		wantRuns int
	}{
		{"nested save runs in the caller's slot", func(depth int) (ExecuteRequest, bool) {
			return ExecuteRequest{Site: "alpha", ScriptName: "child-hook"}, depth == 1
		}, nil, 2},
		{"chain is bounded", func(int) (ExecuteRequest, bool) {
			return ExecuteRequest{Site: "alpha", ScriptName: "recursive-hook"}, true
		}, ErrNestedTooDeep, MaxNestedScripts},
		{"another tenant takes its own slot", func(depth int) (ExecuteRequest, bool) {
			return ExecuteRequest{Site: "beta"}, depth == 1
		}, nil, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := &nestingRunner{nested: tc.nested}
			// One slot and no waiters: a nested script that asked for a second
			// slot would fail with ErrTenantCapacity instead of running.
			budget, err := NewBudgetedRunner(base, BudgetConfig{PerTenant: 1, MaxWaiters: 0, MaxTenants: 2, Wait: time.Second, DefaultTimeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = budget.Close() }()
			base.budget = budget
			_, err = budget.Execute(context.Background(), ExecuteRequest{Site: "alpha", ScriptName: "parent-hook"})
			if !errors.Is(err, tc.wantErr) || base.runs != tc.wantRuns {
				t.Fatalf("err = %v, runs = %d; want %v, %d", err, base.runs, tc.wantErr, tc.wantRuns)
			}
			if snapshot := budget.Snapshot(); snapshot.Active != 0 || snapshot.ActiveTenants != 0 {
				t.Fatalf("slots still held after the operation: %+v", snapshot)
			}
		})
	}
}

func TestBudgetedRunnerSlotIsNotSharedAfterTheScriptEnds(t *testing.T) {
	var held context.Context
	base := &nestingRunner{nested: func(int) (ExecuteRequest, bool) { return ExecuteRequest{}, false }}
	budget, err := NewBudgetedRunner(capturingRunner{base: base, ctx: &held}, BudgetConfig{PerTenant: 1, MaxWaiters: 0, MaxTenants: 1, Wait: time.Second, DefaultTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = budget.Close() }()
	if _, err := budget.Execute(context.Background(), ExecuteRequest{Site: "alpha"}); err != nil {
		t.Fatal(err)
	}
	// A context kept past its script's end names a released slot; it must not
	// run a script outside admission.
	if _, err := budget.Execute(held, ExecuteRequest{Site: "alpha"}); !errors.Is(err, context.Canceled) || base.runs != 1 {
		t.Fatalf("script on an ended execution's context: err = %v, runs = %d", err, base.runs)
	}
}

type capturingRunner struct {
	base Runner
	ctx  *context.Context
}

func (r capturingRunner) Execute(ctx context.Context, req ExecuteRequest) (*ExecuteResult, error) {
	*r.ctx = ctx
	return r.base.Execute(ctx, req)
}
func (r capturingRunner) Validate(s string) error { return r.base.Validate(s) }
func (r capturingRunner) Close() error            { return r.base.Close() }
