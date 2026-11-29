package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/facts"
	"github.com/asenawritescode/kora/internal/natsprovider"
	knet "github.com/asenawritescode/kora/internal/net"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/asenawritescode/kora/internal/tenantruntime"
)

// durableWakeTransport is the NATS message-scheduling surface the durable work
// scanner uses. A nil transport means schedules are unavailable and the scanner
// polls cold tenants at its 15 s fallback interval.
type durableWakeTransport interface {
	ScheduleWake(context.Context, contract.TenantID, time.Time) error
	CancelWake(context.Context, contract.TenantID) error
	ConsumeWakes(context.Context, string, func(context.Context, contract.TenantID) error) (<-chan struct{}, error)
}

// durableWakeReconcileInterval is the cold scanner sweep when schedules work.
// Schedules deliver future work on time; the sweep rebuilds any lost schedule
// from SQL, which remains the source of truth.
const durableWakeReconcileInterval = 30 * time.Minute

// durableWakeTransportFor enables schedules only when the wake stream is ready.
// Any failure logs one warning and leaves the scanner on its fallback interval.
func durableWakeTransportFor(ctx context.Context, provider *natsprovider.Provider) durableWakeTransport {
	if provider == nil {
		return nil
	}
	if err := provider.EnsureWakeStream(ctx); err != nil {
		slog.Warn("NATS message scheduling unavailable; cold tenant durable work is scanned every 15s", "error", err)
		return nil
	}
	return provider
}

// durableWakeLedger publishes a tenant's next durable due time only when it
// changed, so reconciliation does not re-send unchanged schedules.
type durableWakeLedger struct {
	transport durableWakeTransport
	mu        sync.Mutex
	published map[contract.TenantID]time.Time
}

func newDurableWakeLedger(transport durableWakeTransport) *durableWakeLedger {
	if transport == nil {
		return nil
	}
	return &durableWakeLedger{transport: transport, published: make(map[contract.TenantID]time.Time)}
}

// record schedules the tenant at its next due time, or cancels its schedule
// when no durable work remains. A zero time in published means cancelled.
func (l *durableWakeLedger) record(ctx context.Context, tenant contract.TenantID, next time.Time, found bool) error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	want := time.Time{}
	if found {
		want = next
	}
	if prev, known := l.published[tenant]; known && prev.Equal(want) {
		return nil
	}
	var err error
	if found {
		err = l.transport.ScheduleWake(ctx, tenant, next)
	} else {
		err = l.transport.CancelWake(ctx, tenant)
	}
	if err != nil {
		return err
	}
	l.published[tenant] = want
	return nil
}

// durableDueProbe is one time-based column of durable work. The expression is
// evaluated with {now} replaced by the database clock; NULL in an expression
// with COALESCE means due immediately. offset is added to the earliest value
// in Go, for a column that stores a lease start and not its expiry.
type durableDueProbe struct {
	table  string
	expr   string
	where  string
	offset time.Duration
}

var durableDueProbes = []durableDueProbe{
	{"_kora_schedule_definition", "next_run_at", "next_run_at IS NOT NULL", 0},
	{"_kora_schedule_occurrence", "scheduled_at", "state='pending'", 0},
	{"_kora_schedule_occurrence", "lease_until", "state='running'", 0},
	{"_kora_outbox", "COALESCE(next_attempt_at,{now})", "status IN ('pending','blocked')", 0},
	{"_kora_outbox", "lease_until", "status='publishing'", 0},
	{"_kora_workflow_instance", "COALESCE(next_wake_at,{now})", "status IN ('ready','retrying','running')", 0},
	{"_kora_workflow_instance", "next_wake_at", "status='waiting' AND next_wake_at IS NOT NULL", 0},
	{"_kora_workflow_instance", "lease_until", "status IN ('ready','retrying','running')", 0},
	{"_kora_script_invocation", "COALESCE(next_attempt_at,{now})", "status='pending'", 0},
	{"_kora_script_invocation", "lease_until", "status='running'", 0},
	{"_kora_workflow_process_timer", "due_at", "due_at IS NOT NULL", 0},
	{"_kora_request", "due_at", "status='pending'", 0},
	{"_kora_notification_delivery", "COALESCE(available_at,{now})", "status='pending'", 0},
	{"_kora_notification_delivery", "lease_until", "status='sending'", 0},
	{"_kora_fact_rebuild_job", "COALESCE(lease_until,{now})", "status='queued'", 0},
	{"_kora_fact_rebuild_job", "lease_until", "status='running'", 0},
	// lease_at is the lease start. Unleased markers are due now, which
	// hasDueTenantWork reports; this probe covers the leased ones.
	{"_kora_fact_dirty", "lease_at", "lease_at IS NOT NULL", facts.RefreshLease},
}

// durableNextDue reports the earliest time-based durable work of one tenant,
// including work already due (which reports a time in the past).
func durableNextDue(ctx context.Context, database *sql.DB, dialect db.Dialect) (time.Time, bool, error) {
	tables := make(map[string]struct{}, len(durableDueProbes))
	for _, probe := range durableDueProbes {
		tables[probe.table] = struct{}{}
	}
	present, err := durableTablesPresent(ctx, database, dialect.DriverName(), tables)
	if err != nil {
		return time.Time{}, false, err
	}
	now := dialect.NowTimestamp()
	var next time.Time
	found := false
	for _, probe := range durableDueProbes {
		if !present[probe.table] {
			continue
		}
		query := "SELECT MIN(" + strings.ReplaceAll(probe.expr, "{now}", now) + ") FROM " + probe.table + " WHERE " + probe.where
		var raw any
		if err := database.QueryRowContext(ctx, query).Scan(&raw); err != nil {
			return time.Time{}, false, fmt.Errorf("probe next due in %s: %w", probe.table, err)
		}
		if raw == nil {
			continue
		}
		var stamp db.Timestamp
		if err := stamp.Scan(raw); err != nil {
			return time.Time{}, false, fmt.Errorf("parse next due in %s: %w", probe.table, err)
		}
		due := stamp.Time.Add(probe.offset)
		if !found || due.Before(next) {
			next, found = due, true
		}
	}
	return next, found, nil
}

// scheduleDurableWake records the tenant's next durable due time. Work already
// due is scheduled one second out so a woken tenant does not race its own commit.
func (l *durableWakeLedger) scheduleFrom(ctx context.Context, database *sql.DB, dialect db.Dialect, tenant contract.TenantID, now time.Time) error {
	if l == nil {
		return nil
	}
	// Due-now work with no time column (unreceipted events, pending signals)
	// has no schedule time of its own, so it is scheduled one second out.
	due, err := hasDueTenantWork(ctx, database, dialect, 0)
	if err != nil {
		return err
	}
	if due {
		return l.record(ctx, tenant, now.Add(time.Second), true)
	}
	next, found, err := durableNextDue(ctx, database, dialect)
	if err != nil {
		return err
	}
	if found && next.Before(now.Add(time.Second)) {
		next = now.Add(time.Second)
	}
	return l.record(ctx, tenant, next, found)
}

// scheduleEvicted publishes the schedule of a runtime that capacity eviction is
// about to close, so its future work still wakes it after it leaves residence.
func (s *DurableWorkScanner) scheduleEvicted(ctx context.Context, runtime *knet.LoadedSite) {
	if s.wakes == nil || runtime == nil || runtime.DB == nil {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.probeWait)
	defer cancel()
	if err := s.wakes.scheduleFrom(probeCtx, runtime.DB, db.Resolve(runtime.DBType), contract.TenantID(runtime.SiteID), time.Now().UTC()); err != nil {
		slog.Warn("durable wake schedule on eviction failed", "scan_key", s.scanKey, "error_type", fmt.Sprintf("%T", err))
	}
}

// activateWokenTenant makes a woken tenant resident through the same
// activation path the cold scanner uses, then wakes its workers. Unknown,
// inactive or foreign tenants are dropped; capacity and transient failures
// are redelivered.
func (s *DurableWorkScanner) activateWokenTenant(ctx context.Context, tenant contract.TenantID) error {
	info, err := s.directory.GetByIDContext(ctx, string(tenant))
	if err != nil {
		return fmt.Errorf("%w: read woken tenant: %w", natsprovider.ErrWakeRetry, err)
	}
	if (info.Status != "active" && info.Status != "degraded") || !site.BelongsToDeployment(info.RuntimeCellID, s.cellID) {
		return nil
	}
	activateCtx, cancel := context.WithTimeout(ctx, s.probeWait)
	defer cancel()
	if err := s.activate(activateCtx, string(tenant)); err != nil {
		if errors.Is(err, tenantruntime.ErrResidentCapacity) {
			// A full resident set would refuse again within seconds. Schedule the
			// retry a minute out and acknowledge this delivery.
			if scheduleErr := s.wakes.record(ctx, tenant, time.Now().Add(time.Minute), true); scheduleErr != nil {
				return fmt.Errorf("%w: reschedule capacity-refused wake: %w", natsprovider.ErrWakeRetry, scheduleErr)
			}
			return nil
		}
		return fmt.Errorf("%w: activate woken tenant: %w", natsprovider.ErrWakeRetry, err)
	}
	if snapshot := s.tenants.SnapshotByID(string(tenant)); snapshot != nil {
		snapshot.Services.Wakes.SignalAll()
	}
	return nil
}
