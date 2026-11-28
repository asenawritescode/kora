package workflow

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
)

// dueStoreFake records each expiry pass and reports one due time, consumed when
// a pass reaches it. It exercises the worker's scheduling only, not SQL.
type dueStoreFake struct {
	mu      sync.Mutex
	due     time.Time
	calls   chan time.Time
	expired chan time.Time
}

func (f *dueStoreFake) ExpireDue(_ context.Context, _ contract.TenantID, _ uint16) (uint16, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls <- time.Now()
	if !f.due.IsZero() && !time.Now().Before(f.due) {
		f.due = time.Time{}
		f.expired <- time.Now()
		return 1, nil
	}
	return 0, nil
}

func (f *dueStoreFake) ResumeTerminalHumanWaits(context.Context, contract.TenantID, uint16) (uint16, error) {
	return 0, nil
}

func (f *dueStoreFake) NextDue(context.Context, contract.TenantID) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.due, !f.due.IsZero(), nil
}

// TestHumanWaitWorkerRunsAtDueTimeAndWakes uses a one-hour sweep. A pending
// deadline must run the pass at that time, not before; a committed change
// signalled through the wake must run it within a second.
func TestHumanWaitWorkerRunsAtDueTimeAndWakes(t *testing.T) {
	store := &dueStoreFake{calls: make(chan time.Time, 16), expired: make(chan time.Time, 4)}
	wake := make(chan struct{}, 1)
	worker, err := NewHumanWaitRecoveryWorker(store, contract.TenantID("tenant-hw"), 25, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	worker.Wake = wake
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); worker.Run(ctx) }()
	<-store.calls // the startup pass finds nothing due yet

	due := time.Now().Add(2 * time.Second)
	store.mu.Lock()
	store.due = due
	store.mu.Unlock()
	wake <- struct{}{} // a committed request reaches the worker; its pass sees the deadline still ahead
	select {
	case at := <-store.expired:
		if at.Before(due.Add(-50 * time.Millisecond)) {
			t.Fatalf("expiry ran at %v, before due %v", at, due)
		}
		if at.After(due.Add(1500 * time.Millisecond)) {
			t.Fatalf("expiry ran at %v, more than 1.5s after due %v", at, due)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("expiry did not run at its due time")
	}

	time.Sleep(300 * time.Millisecond) // the worker settles on its one-hour sweep
	for len(store.calls) > 0 {         // drop passes queued before the settle
		<-store.calls
	}
	start := time.Now()
	wake <- struct{}{}
	select {
	case at := <-store.calls:
		if lat := at.Sub(start); lat > time.Second {
			t.Fatalf("woken pass ran after %v, want < 1s", lat)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("wake did not run a pass")
	}
	cancel()
	<-done
}
