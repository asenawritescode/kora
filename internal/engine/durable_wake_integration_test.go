//go:build integration

package engine

import (
	"context"
	"database/sql"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/natsprovider"
	knet "github.com/asenawritescode/kora/internal/net"
	"github.com/asenawritescode/kora/internal/site"
	"github.com/go-sql-driver/mysql"
	natsserver "github.com/nats-io/nats-server/v2/server"
)

type wakeTestDirectory struct {
	TenantRuntimeDirectory
	info     site.DBSiteInfo
	pageless bool
}

func (d wakeTestDirectory) GetByIDContext(_ context.Context, id string) (site.DBSiteInfo, error) {
	info := d.info
	info.SiteID, info.Name = id, id
	return info, nil
}

func (d wakeTestDirectory) GetDescriptorByIDContext(_ context.Context, id string) (site.Descriptor, error) {
	return site.Descriptor{SiteID: id, RuntimeCellID: d.info.RuntimeCellID, Status: "active"}, nil
}

func (d wakeTestDirectory) CurrentDirectoryRevisionContext(context.Context) (uint64, error) {
	return 1, nil
}

func (d wakeTestDirectory) GetDirectoryDescriptorPageContext(_ context.Context, _ string, cursor string, _ uint16) ([]site.Descriptor, error) {
	if cursor != "" || d.pageless {
		return nil, nil
	}
	return []site.Descriptor{{SiteID: d.info.SiteID, RuntimeCellID: d.info.RuntimeCellID, Status: "active"}}, nil
}

// wakeTestTenant opens a fresh tenant database from a disposable DSN and
// returns the directory coordinates the engine would read for it.
func wakeTestTenant(t *testing.T, driver, dsn, tenant string) (*sql.DB, site.DBSiteInfo) {
	t.Helper()
	info := site.DBSiteInfo{SiteID: tenant, Name: tenant, Status: "active", DBType: driver}
	switch driver {
	case "mysql":
		config, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatal("parse MySQL DSN:", err)
		}
		config.ParseTime = true
		host, port, err := net.SplitHostPort(config.Addr)
		if err != nil {
			t.Fatal("split MySQL address:", err)
		}
		info.DBPort, _ = strconv.Atoi(port)
		info.DBHost, info.DBUser, info.DBPassword, info.DBName = host, config.User, config.Passwd, config.DBName
		dsn = config.FormatDSN()
	case "postgres":
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatal("parse PostgreSQL DSN:", err)
		}
		password, _ := parsed.User.Password()
		info.DBHost, info.DBPort, info.DBUser, info.DBPassword = parsed.Hostname(), mustAtoi(t, parsed.Port()), parsed.User.Username(), password
		info.DBName = strings.TrimPrefix(parsed.Path, "/")
	default:
		t.Fatalf("unsupported driver %q", driver)
	}
	database, err := dbaccess.Open(driver, dsn)
	if err != nil {
		t.Fatal("open tenant database:", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if _, err := database.ExecContext(t.Context(), `CREATE TABLE IF NOT EXISTS _kora_request (id VARCHAR(64) PRIMARY KEY, status VARCHAR(32) NOT NULL, due_at `+wakeTimestampType(driver)+` NULL)`); err != nil {
		t.Fatal("create request fixture table:", err)
	}
	return database, info
}

func wakeTimestampType(driver string) string {
	if driver == "mysql" {
		return "DATETIME(6)"
	}
	return "TIMESTAMPTZ"
}

func mustAtoi(t *testing.T, raw string) int {
	t.Helper()
	value, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatal("parse port:", err)
	}
	return value
}

func startWakeNATS(t *testing.T) string {
	t.Helper()
	server, err := natsserver.NewServer(&natsserver.Options{JetStream: true, StoreDir: t.TempDir(), Port: -1, MaxPayload: 4 << 20})
	if err != nil {
		t.Fatal("new NATS server:", err)
	}
	go server.Start()
	if !server.ReadyForConnections(10 * time.Second) {
		t.Fatal("NATS server not ready")
	}
	t.Cleanup(func() { server.Shutdown(); server.WaitForShutdown() })
	return server.ClientURL()
}

func wakeTestProvider(t *testing.T, url string) *natsprovider.Provider {
	t.Helper()
	provider, err := natsprovider.New(t.Context(), natsprovider.Config{Name: "engine-wake-test", ServerURLs: []string{url}, StreamName: "KORA_WAKE_TEST", SubjectPrefix: "kora", MaxDeliver: 5})
	if err != nil {
		t.Fatal("connect NATS:", err)
	}
	t.Cleanup(provider.Close)
	if err := provider.EnsureWakeStream(t.Context()); err != nil {
		t.Fatal("ensure wake stream:", err)
	}
	return provider
}

func setWakeRequest(t *testing.T, database *sql.DB, dialect db.Dialect, id, status string, due time.Time) {
	t.Helper()
	if _, err := database.ExecContext(t.Context(), db.Rebind(dialect, `INSERT INTO _kora_request (id,status,due_at) VALUES (?,?,?)`), id, status, due.UTC()); err != nil {
		t.Fatal("insert request fixture:", err)
	}
}

func TestColdTenantWakesAtScheduledDueTimeNotScanInterval(t *testing.T) {
	ran := false
	for _, tc := range []struct{ driver, key string }{{"mysql", "KORA_DURABLE_WAKE_DISPOSABLE_MYSQL_DSN"}, {"postgres", "KORA_DURABLE_WAKE_DISPOSABLE_POSTGRES_DSN"}} {
		dsn := os.Getenv(tc.key)
		if dsn == "" {
			continue
		}
		ran = true
		t.Run(tc.driver, func(t *testing.T) {
			database, info := wakeTestTenant(t, tc.driver, dsn, "tenant-cold-wake")
			dialect := db.Resolve(tc.driver)
			setWakeRequest(t, database, dialect, "req-cold", "pending", time.Now().Add(3*time.Second))
			// Both tests share one disposable database: retire this fixture for the next.
			t.Cleanup(func() {
				_, _ = database.ExecContext(context.Background(), `DELETE FROM _kora_request WHERE id='req-cold'`)
			})
			provider := wakeTestProvider(t, startWakeNATS(t))
			router, err := knet.NewSiteRouterWithRetirementLimit(nil, 4, 16)
			if err != nil {
				t.Fatal(err)
			}
			load := func(_ context.Context, info site.DBSiteInfo, _ *site.CommonConfig, _ *knet.LoadedSite, _ string) (*knet.LoadedSite, error) {
				return &knet.LoadedSite{SiteID: info.SiteID, Name: info.Name, DBType: info.DBType, DB: database, Status: "active"}, nil
			}
			directory := wakeTestDirectory{info: info}
			coordinator, err := newTenantRuntimeCoordinator(TenantRuntimeCoordinatorConfig{
				Tenants: router, Directory: directory, Common: &site.CommonConfig{},
				Installer:     func(site.DBSiteInfo, *knet.LoadedSite) error { return nil },
				RetainRuntime: func(*knet.LoadedSite) {},
			}, load)
			if err != nil {
				t.Fatal(err)
			}
			scanner, err := NewDurableWorkScanner(DurableWorkScannerConfig{
				ParentContext: t.Context(), PlatformDB: database, PlatformDialect: dialect, Directory: directory,
				Tenants: router, Coordinator: coordinator, Common: &site.CommonConfig{}, DirectoryConsumerID: "engine-wake-test",
				Interval: durableWakeReconcileInterval, Wakes: provider,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := scanner.Start(); err != nil {
				t.Fatal("start scanner:", err)
			}
			t.Cleanup(func() { _ = scanner.Shutdown(t.Context()) })
			// The scanner's first sweep cannot read this bare fixture's config tables, so
			// the reconciliation step that schedules the wake is driven directly.
			if err := scanner.wakes.scheduleFrom(t.Context(), database, dialect, contract.TenantID(info.SiteID), time.Now().UTC()); err != nil {
				t.Fatal("schedule cold tenant wake:", err)
			}
			started := time.Now()
			deadline := started.Add(15 * time.Second)
			for router.SnapshotByID(info.SiteID) == nil {
				if time.Now().After(deadline) {
					t.Fatal("cold tenant was not activated by its scheduled wake")
				}
				time.Sleep(50 * time.Millisecond)
			}
			if elapsed := time.Since(started); elapsed < 2*time.Second {
				t.Fatalf("tenant activated after %s, before its request was due", elapsed)
			}
		})
	}
	if !ran {
		t.Skip("set KORA_DURABLE_WAKE_DISPOSABLE_{MYSQL,POSTGRES}_DSN to fresh disposable databases")
	}
}

func TestDurableWakeReschedulesAndCancelsFromSQL(t *testing.T) {
	ran := false
	for _, tc := range []struct{ driver, key string }{{"mysql", "KORA_DURABLE_WAKE_DISPOSABLE_MYSQL_DSN"}, {"postgres", "KORA_DURABLE_WAKE_DISPOSABLE_POSTGRES_DSN"}} {
		dsn := os.Getenv(tc.key)
		if dsn == "" {
			continue
		}
		ran = true
		t.Run(tc.driver, func(t *testing.T) {
			database, info := wakeTestTenant(t, tc.driver, dsn, "tenant-reschedule")
			dialect := db.Resolve(tc.driver)
			provider := wakeTestProvider(t, startWakeNATS(t))
			ledger := newDurableWakeLedger(provider)
			woken := make(chan contract.TenantID, 4)
			done, err := provider.ConsumeWakes(t.Context(), "engine-reschedule-test", func(_ context.Context, tenant contract.TenantID) error {
				woken <- tenant
				return nil
			})
			if err != nil {
				t.Fatal("consume wakes:", err)
			}
			t.Cleanup(func() { <-done })
			tenant := contract.TenantID(info.SiteID)
			reconcile := func() {
				t.Helper()
				if err := ledger.scheduleFrom(t.Context(), database, dialect, tenant, time.Now().UTC()); err != nil {
					t.Fatal("reconcile wake:", err)
				}
			}
			setWakeRequest(t, database, dialect, "req-moved", "pending", time.Now().Add(time.Hour))
			reconcile()
			// Moving the deadline earlier replaces the far schedule with a near one.
			if _, err := database.ExecContext(t.Context(), db.Rebind(dialect, `UPDATE _kora_request SET due_at=? WHERE id=?`), time.Now().Add(2*time.Second).UTC(), "req-moved"); err != nil {
				t.Fatal("move deadline:", err)
			}
			reconcile()
			// Completing the work while that schedule is pending purges it: no wake follows.
			if _, err := database.ExecContext(t.Context(), db.Rebind(dialect, `UPDATE _kora_request SET status='done' WHERE id=?`), "req-moved"); err != nil {
				t.Fatal("complete request:", err)
			}
			reconcile()
			select {
			case got := <-woken:
				t.Fatalf("cancelled schedule woke %q", got)
			case <-time.After(4 * time.Second):
			}
			// A new deadline reconciled while the tenant is cold wakes it on time.
			setWakeRequest(t, database, dialect, "req-next", "pending", time.Now().Add(2*time.Second))
			reconcile()
			select {
			case got := <-woken:
				if got != tenant {
					t.Fatalf("woke %q, want %q", got, tenant)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("new deadline did not wake the tenant")
			}
		})
	}
	if !ran {
		t.Skip("set KORA_DURABLE_WAKE_DISPOSABLE_{MYSQL,POSTGRES}_DSN to fresh disposable databases")
	}
}

// seedUnreceiptedWebhookEvent leaves a published lifecycle event that the
// webhook consumer has not receipted: due-now work with no time column.
func seedUnreceiptedWebhookEvent(t *testing.T, database *sql.DB, driver string) {
	t.Helper()
	timestamp := wakeTimestampType(driver)
	statements := []string{
		`CREATE TABLE IF NOT EXISTS _kora_outbox (id VARCHAR(64) PRIMARY KEY, event_type VARCHAR(255) NOT NULL, status VARCHAR(32) NOT NULL, next_attempt_at ` + timestamp + ` NULL, lease_until ` + timestamp + ` NULL)`,
		`CREATE TABLE IF NOT EXISTS _kora_outbox_receipt (consumer_name VARCHAR(64) NOT NULL, event_id VARCHAR(64) NOT NULL)`,
		`INSERT INTO _kora_outbox (id,event_type,status) VALUES ('evt-evict-1','kora.request.after_insert','published')`,
	}
	for _, statement := range statements {
		if _, err := database.ExecContext(context.Background(), statement); err != nil {
			t.Fatal("seed unreceipted webhook event:", err)
		}
	}
}

// TestEvictedTenantWithUnreceiptedEventIsWokenWithoutScan evicts a resident
// tenant that still has an unreceipted webhook event. Its eviction schedule
// must wake it within seconds, with the cold scanner at its 30 min interval.
func TestEvictedTenantWithUnreceiptedEventIsWokenWithoutScan(t *testing.T) {
	ran := false
	for _, tc := range []struct{ driver, key string }{{"mysql", "KORA_DURABLE_WAKE_DISPOSABLE_MYSQL_DSN"}, {"postgres", "KORA_DURABLE_WAKE_DISPOSABLE_POSTGRES_DSN"}} {
		dsn := os.Getenv(tc.key)
		if dsn == "" {
			continue
		}
		ran = true
		t.Run(tc.driver, func(t *testing.T) {
			database, info := wakeTestTenant(t, tc.driver, dsn, "tenant-evict-a")
			dialect := db.Resolve(tc.driver)
			seedUnreceiptedWebhookEvent(t, database, tc.driver)
			provider := wakeTestProvider(t, startWakeNATS(t))
			router, err := knet.NewSiteRouterWithRetirementLimit(nil, 4, 1)
			if err != nil {
				t.Fatal(err)
			}
			// Each runtime owns its handle: eviction closes it.
			load := func(_ context.Context, info site.DBSiteInfo, _ *site.CommonConfig, _ *knet.LoadedSite, _ string) (*knet.LoadedSite, error) {
				handle, openErr := dbaccess.Open(tc.driver, dsn)
				if openErr != nil {
					return nil, openErr
				}
				return &knet.LoadedSite{SiteID: info.SiteID, Name: info.Name, DBType: info.DBType, DB: handle, Status: "active"}, nil
			}
			directory := wakeTestDirectory{info: info, pageless: true}
			coordinator, err := newTenantRuntimeCoordinator(TenantRuntimeCoordinatorConfig{
				Tenants: router, Directory: directory, Common: &site.CommonConfig{}, MaxResidentTenants: 1,
				Installer: func(site.DBSiteInfo, *knet.LoadedSite) error { return nil }, RetainRuntime: func(*knet.LoadedSite) {},
			}, load)
			if err != nil {
				t.Fatal(err)
			}
			scanner, err := NewDurableWorkScanner(DurableWorkScannerConfig{
				ParentContext: t.Context(), PlatformDB: database, PlatformDialect: dialect, Directory: directory,
				Tenants: router, Coordinator: coordinator, Common: &site.CommonConfig{}, DirectoryConsumerID: "engine-evict-test",
				Interval: durableWakeReconcileInterval, Wakes: provider,
			})
			if err != nil {
				t.Fatal(err)
			}
			coordinator.SetEvictionObserver(scanner.scheduleEvicted)
			if err := scanner.Start(); err != nil {
				t.Fatal("start scanner:", err)
			}
			t.Cleanup(func() { _ = scanner.Shutdown(t.Context()) })
			if err := coordinator.ActivateFromDirectory(t.Context(), "tenant-evict-a"); err != nil {
				t.Fatal("activate tenant a:", err)
			}
			if err := coordinator.ActivateFromDirectory(t.Context(), "tenant-evict-b"); err != nil {
				t.Fatal("activate tenant b (evicts a):", err)
			}
			if router.SnapshotByID("tenant-evict-a") != nil {
				t.Fatal("tenant a still resident after capacity eviction")
			}
			evicted := time.Now()
			for router.SnapshotByID("tenant-evict-a") == nil {
				if time.Since(evicted) > 10*time.Second {
					t.Fatal("evicted tenant with unreceipted event was not woken")
				}
				time.Sleep(50 * time.Millisecond)
			}
			// Receipt the event so the lifecycle work stops re-waking tenants.
			if _, err := database.ExecContext(t.Context(), `INSERT INTO _kora_outbox_receipt (consumer_name,event_id) VALUES ('engine-webhooks-v1','evt-evict-1')`); err != nil {
				t.Fatal("receipt webhook event:", err)
			}
		})
	}
	if !ran {
		t.Skip("set KORA_DURABLE_WAKE_DISPOSABLE_{MYSQL,POSTGRES}_DSN to fresh disposable databases")
	}
}
