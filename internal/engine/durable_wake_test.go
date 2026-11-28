package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/natsprovider"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/tenantruntime"
)

// recordingWakeTransport keeps the schedules a scanner publishes.
type recordingWakeTransport struct {
	scheduled []time.Time
	cancels   int
}

func (r *recordingWakeTransport) ScheduleWake(_ context.Context, _ contract.TenantID, at time.Time) error {
	r.scheduled = append(r.scheduled, at)
	return nil
}

func (r *recordingWakeTransport) CancelWake(context.Context, contract.TenantID) error {
	r.cancels++
	return nil
}

func (r *recordingWakeTransport) ConsumeWakes(context.Context, string, func(context.Context, contract.TenantID) error) (<-chan struct{}, error) {
	return nil, errors.New("not used")
}

// A woken tenant refused for capacity is rescheduled a minute out and
// acknowledged; any other activation failure is redelivered.
func TestWokenTenantActivationFailuresReschedulePerCause(t *testing.T) {
	cases := []struct {
		name         string
		activateErr  error
		wantRetry    bool
		wantSchedule bool
	}{
		{name: "capacity refusal reschedules a minute out", activateErr: errors.Join(tenantruntime.ErrResidentCapacity, errors.New("resident set full")), wantSchedule: true},
		{name: "transient failure redelivers", activateErr: errors.New("database unavailable"), wantRetry: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			transport := &recordingWakeTransport{}
			scanner := &DurableWorkScanner{
				directory: durableScannerDirectory{info: site.DBSiteInfo{SiteID: "tenant-x", Status: "active"}},
				wakes:     newDurableWakeLedger(transport),
				activate:  func(context.Context, string) error { return tc.activateErr },
			}
			before := time.Now()
			err := scanner.activateWokenTenant(context.Background(), "tenant-x")
			if tc.wantRetry != errors.Is(err, natsprovider.ErrWakeRetry) {
				t.Fatalf("redelivery = %v, want retry %t", err, tc.wantRetry)
			}
			if !tc.wantSchedule {
				if len(transport.scheduled) != 0 {
					t.Fatalf("scheduled %d wakes on a transient failure, want none", len(transport.scheduled))
				}
				return
			}
			if err != nil || len(transport.scheduled) != 1 {
				t.Fatalf("capacity refusal = (%v, %d schedules), want (nil, 1)", err, len(transport.scheduled))
			}
			if delay := transport.scheduled[0].Sub(before); delay < 55*time.Second || delay > 65*time.Second {
				t.Fatalf("retry scheduled %s out, want about one minute", delay)
			}
		})
	}
}

// Without a NATS transport no schedule is published or consumed; the cold
// scanner keeps its default 15 s poll (assembly passes no interval then).
func TestDurableWakeFallsBackToScanIntervalWithoutSchedules(t *testing.T) {
	if transport := durableWakeTransportFor(context.Background(), nil); transport != nil {
		t.Fatalf("transport without NATS = %T, want nil", transport)
	}
	if ledger := newDurableWakeLedger(nil); ledger != nil {
		t.Fatal("ledger without transport must be nil so probes skip scheduling")
	}
	if durableWakeReconcileInterval != 30*time.Minute {
		t.Fatalf("reconcile interval = %s, want 30m", durableWakeReconcileInterval)
	}
}
