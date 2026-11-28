package natsprovider

import (
	"context"
	"testing"
	"time"

	"github.com/asenawritescode/kora/contract"
)

func TestWakeSubjectsStayOutsideEventConsumerFilter(t *testing.T) {
	p := &Provider{cfg: Config{SubjectPrefix: "kora"}.withDefaults()}
	filter := p.cfg.EffectiveConsumerSubject()
	for _, subject := range []string{p.wakeSubject("due", "tenant-a"), p.wakeSubject("sched", "tenant-a")} {
		if subjectMatchesFilter(filter, subject) {
			t.Fatalf("event consumer filter %q matches wake subject %q", filter, subject)
		}
	}
	for _, subject := range p.eventStreamSubjects() {
		if subjectMatchesFilter(p.wakeTree(), subject) || subjectMatchesFilter(subject, p.wakeTree()) {
			t.Fatalf("event stream subject %q overlaps wake tree %q", subject, p.wakeTree())
		}
	}
}

func TestWakeTenantTokenRoundTripsOpaqueIDs(t *testing.T) {
	p := &Provider{cfg: Config{SubjectPrefix: "kora"}.withDefaults()}
	for _, tenant := range []contract.TenantID{"tenant-a", "tenant.with spaces*>", "ulid-01HZX"} {
		got, ok := p.wakeTenant(p.wakeSubject("due", tenant))
		if !ok || got != tenant {
			t.Fatalf("wakeTenant(%q) = (%q, %t), want (%q, true)", tenant, got, ok, tenant)
		}
	}
	if _, ok := p.wakeTenant("kora_wake.due.zz"); ok {
		t.Fatal("malformed wake token decoded")
	}
}

func startWakeProvider(t *testing.T, url string) *Provider {
	t.Helper()
	p, err := New(context.Background(), Config{Name: "kora-wake-test", ServerURLs: []string{url}, StreamName: "KORA_WAKE_EVENTS", SubjectPrefix: "kora", MaxDeliver: 5})
	if err != nil {
		t.Fatal("create wake provider:", err)
	}
	t.Cleanup(p.Close)
	if err := p.EnsureWakeStream(context.Background()); err != nil {
		t.Fatal("ensure wake stream:", err)
	}
	return p
}

func consumeWakesInto(t *testing.T, p *Provider, consumerID string) <-chan contract.TenantID {
	t.Helper()
	woken := make(chan contract.TenantID, 8)
	ctx, cancel := context.WithCancel(context.Background())
	done, err := p.ConsumeWakes(ctx, consumerID, func(_ context.Context, tenant contract.TenantID) error {
		woken <- tenant
		return nil
	})
	if err != nil {
		t.Fatal("consume wakes:", err)
	}
	t.Cleanup(func() { cancel(); <-done })
	return woken
}

func awaitWake(t *testing.T, woken <-chan contract.TenantID, want contract.TenantID, within time.Duration) {
	t.Helper()
	select {
	case got := <-woken:
		if got != want {
			t.Fatalf("woke %q, want %q", got, want)
		}
	case <-time.After(within):
		t.Fatalf("no wake for %q within %s", want, within)
	}
}

func TestScheduledWakeFiresReschedulesAndCancels(t *testing.T) {
	_, url := runEmbeddedServer(t)
	p := startWakeProvider(t, url)
	woken := consumeWakesInto(t, p, "engine-a")
	ctx := context.Background()

	// Due in one second: delivered on its own, not on a sweep.
	if err := p.ScheduleWake(ctx, "tenant-a", time.Now().Add(time.Second)); err != nil {
		t.Fatal("schedule tenant-a:", err)
	}
	awaitWake(t, woken, "tenant-a", 6*time.Second)

	// Replacing a far schedule with a near one fires the near one only.
	if err := p.ScheduleWake(ctx, "tenant-b", time.Now().Add(time.Hour)); err != nil {
		t.Fatal("schedule far tenant-b:", err)
	}
	if err := p.ScheduleWake(ctx, "tenant-b", time.Now().Add(time.Second)); err != nil {
		t.Fatal("reschedule tenant-b:", err)
	}
	awaitWake(t, woken, "tenant-b", 6*time.Second)

	// Cancelling before the due time delivers nothing.
	if err := p.ScheduleWake(ctx, "tenant-c", time.Now().Add(time.Second)); err != nil {
		t.Fatal("schedule tenant-c:", err)
	}
	if err := p.CancelWake(ctx, "tenant-c"); err != nil {
		t.Fatal("cancel tenant-c:", err)
	}
	select {
	case got := <-woken:
		t.Fatalf("cancelled wake delivered for %q", got)
	case <-time.After(2500 * time.Millisecond):
	}
}

func TestScheduledWakeSurvivesServerRestart(t *testing.T) {
	storeDir := jetStreamStoreDir(t)
	server1, url1 := runEmbeddedServerWithStoreDir(t, storeDir)
	p1 := startWakeProvider(t, url1)
	if err := p1.ScheduleWake(context.Background(), "tenant-a", time.Now().Add(3*time.Second)); err != nil {
		t.Fatal("schedule before restart:", err)
	}
	p1.Close()
	server1.Shutdown()
	server1.WaitForShutdown()

	_, url2 := runEmbeddedServerWithStoreDir(t, storeDir)
	woken := consumeWakesInto(t, startWakeProvider(t, url2), "engine-a")
	awaitWake(t, woken, "tenant-a", 10*time.Second)
}
