package engine

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/asenawritescode/kora/contract"
	"github.com/asenawritescode/kora/internal/dbaccess"
	"github.com/asenawritescode/kora/internal/doctype"
	knet "github.com/asenawritescode/kora/internal/net"
	"github.com/asenawritescode/kora/internal/orm"
	"github.com/asenawritescode/kora/internal/policy"
	"github.com/asenawritescode/kora/internal/script"
)

type retryAsyncHookAdmission struct {
	calls    int
	releases int
	failures int
}

func (a *retryAsyncHookAdmission) Acquire(context.Context) (func(), error) {
	a.calls++
	if a.failures > 0 {
		a.failures--
		return nil, dbaccess.ErrExhausted
	}
	return func() { a.releases++ }, nil
}

// TestAsyncHookQueueFullWaitsInsteadOfDropping fills the queue by count or by
// bytes, then checks how a waiting Enqueue ends.
func TestAsyncHookQueueFullWaitsInsteadOfDropping(t *testing.T) {
	req := orm.AsyncHookRequest{}
	size, err := estimateHookPayloadBytes(reflect.ValueOf(req), 4096, 0)
	if err != nil {
		t.Fatal("estimate empty request:", err)
	}
	tests := []struct {
		name    string
		sink    *asyncHookQueueSink
		resolve func(*asyncHookQueueSink, context.CancelFunc)
		wantErr error
	}{
		{name: "count limit, consumer frees a slot", sink: testAsyncHookSink(1, 1<<20, 1<<20), resolve: consumeOne},
		{name: "byte limit, consumer frees bytes", sink: testAsyncHookSink(8, size*2-1, size), resolve: consumeOne},
		{name: "queue closes for shutdown", sink: testAsyncHookSink(1, 1<<20, 1<<20),
			resolve: func(q *asyncHookQueueSink, _ context.CancelFunc) { q.Close() }, wantErr: errAsyncHookQueueClosed},
		{name: "caller gives up", sink: testAsyncHookSink(1, 1<<20, 1<<20),
			resolve: func(_ *asyncHookQueueSink, cancel context.CancelFunc) { cancel() }, wantErr: context.Canceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.sink.Enqueue(context.Background(), req); err != nil {
				t.Fatal("first enqueue:", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- tt.sink.Enqueue(ctx, req) }()
			select {
			case err := <-result:
				t.Fatalf("enqueue on a full queue returned %v instead of waiting", err)
			case <-time.After(50 * time.Millisecond):
			}
			tt.resolve(tt.sink, cancel)
			select {
			case err := <-result:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("waiting enqueue error = %v, want %v", err, tt.wantErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("waiting enqueue did not finish")
			}
			if got := tt.sink.Snapshot().RejectedItems; (got != 0) != (tt.wantErr != nil) {
				t.Fatalf("rejected items = %d, want rejection %t", got, tt.wantErr != nil)
			}
		})
	}
}

func consumeOne(q *asyncHookQueueSink, _ context.CancelFunc) {
	item := <-q.queue
	q.releaseBytes(item.bytes)
}

// TestAsyncHookQueueBurstKeepsEveryHookInOrder sends a burst ten times larger
// than the queue for one record and expects every hook, in order.
func TestAsyncHookQueueBurstKeepsEveryHookInOrder(t *testing.T) {
	const burst = 50
	sink := testAsyncHookSink(burst/10, 1<<20, 1<<20)
	received := make(chan int, burst)
	go func() {
		for item := range sink.queue {
			time.Sleep(time.Millisecond)
			sink.releaseBytes(item.bytes)
			received <- item.request.Doc["seq"].(int)
		}
		close(received)
	}()
	for seq := range burst {
		req := orm.AsyncHookRequest{Doctype: "Task", Doc: map[string]any{"name": "TASK-1", "seq": seq}}
		if err := sink.Enqueue(context.Background(), req); err != nil {
			t.Fatalf("enqueue %d: %v", seq, err)
		}
	}
	sink.Close()
	next := 0
	for seq := range received {
		if seq != next {
			t.Fatalf("hook %d ran in position %d", seq, next)
		}
		next++
	}
	if next != burst {
		t.Fatalf("ran %d hooks, want %d", next, burst)
	}
}

func TestAsyncHookQueueCloseSerializesWithConcurrentEnqueue(t *testing.T) {
	sink := testAsyncHookSink(8, 1<<20, 1<<20)
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = sink.Enqueue(context.Background(), orm.AsyncHookRequest{})
		}()
	}
	sink.Close()
	wg.Wait()
	if err := sink.Enqueue(context.Background(), orm.AsyncHookRequest{}); !errors.Is(err, errAsyncHookQueueClosed) {
		t.Fatalf("enqueue after concurrent close error = %v", err)
	}
}

func TestAsyncHookQueueBoundsPayloadAndAggregateBytes(t *testing.T) {
	large := orm.AsyncHookRequest{Doc: map[string]any{"body": string(make([]byte, 256))}}
	sink := testAsyncHookSink(8, 4096, 512)
	if err := sink.Enqueue(context.Background(), large); !errors.Is(err, ErrAsyncHookPayloadSize) {
		t.Fatalf("oversized payload error = %v", err)
	}

	req := orm.AsyncHookRequest{}
	size, err := estimateHookPayloadBytes(reflect.ValueOf(req), 4096, 0)
	if err != nil {
		t.Fatal("estimate empty request:", err)
	}
	sink = testAsyncHookSink(8, size*2-1, size)
	if err := sink.Enqueue(context.Background(), req); err != nil {
		t.Fatal("first bounded enqueue:", err)
	}
	if err := sink.Enqueue(context.Background(), large); !errors.Is(err, ErrAsyncHookPayloadSize) {
		t.Fatalf("oversized payload error = %v", err)
	}
	if got := sink.Snapshot(); got.QueuedBytes != size || got.QueuedItems != 1 || got.RejectedItems == 0 {
		t.Fatalf("snapshot after oversized rejection = %+v", got)
	}
}

func testAsyncHookSink(count int, queuedBytes, eventBytes uint64) *asyncHookQueueSink {
	return newAsyncHookQueueSink(count, queuedBytes, eventBytes)
}

func TestStartAsyncHookWorkerRejectsUnboundedConfiguration(t *testing.T) {
	if worker, err := StartAsyncHookWorker(AsyncHookOptions{}); !errors.Is(err, ErrAsyncHookQueueSize) || worker != nil {
		t.Fatalf("StartAsyncHookWorker = (%v, %v), want queue-size error", worker, err)
	}
}

func TestNewAsyncHookWorkerLimitDefaults(t *testing.T) {
	tests := []struct {
		name    string
		opts    AsyncHookOptions
		want    AsyncHookQueueSnapshot
		wantErr bool
	}{
		{name: "zero limits use defaults", opts: AsyncHookOptions{QueueSize: 3},
			want: AsyncHookQueueSnapshot{MaxQueuedBytes: DefaultAsyncHookMaxQueuedBytes, MaxEventBytes: DefaultAsyncHookMaxEventBytes, MaxQueuedItems: 3}},
		{name: "explicit limits are kept", opts: AsyncHookOptions{QueueSize: 2, MaxQueuedBytes: 4096, MaxEventBytes: 1024},
			want: AsyncHookQueueSnapshot{MaxQueuedBytes: 4096, MaxEventBytes: 1024, MaxQueuedItems: 2}},
		{name: "event limit above queue limit", opts: AsyncHookOptions{QueueSize: 2, MaxQueuedBytes: 1024, MaxEventBytes: 2048}, wantErr: true},
		{name: "event limit above default queue limit", opts: AsyncHookOptions{QueueSize: 2, MaxEventBytes: DefaultAsyncHookMaxQueuedBytes + 1}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			worker, err := NewAsyncHookWorker(tt.opts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("NewAsyncHookWorker error = %v, wantErr %t", err, tt.wantErr)
			}
			if err == nil && worker.QueueSnapshot() != tt.want {
				t.Fatalf("QueueSnapshot = %+v, want %+v", worker.QueueSnapshot(), tt.want)
			}
		})
	}
}

func TestAsyncHookAdmissionRetriesWithoutDroppingActiveItem(t *testing.T) {
	admission := &retryAsyncHookAdmission{failures: 2}
	release, err := acquireAsyncHookWork(context.Background(), admission)
	if err != nil {
		t.Fatal("acquire after temporary saturation:", err)
	}
	release()
	if admission.calls != 3 || admission.releases != 1 {
		t.Fatalf("admission attempts/releases = %d/%d, want 3/1", admission.calls, admission.releases)
	}
}

func TestAsyncHookAdmissionTreatsTypedNilAsUnconfigured(t *testing.T) {
	var admission *dbaccess.Admission
	release, err := acquireAsyncHookWork(context.Background(), admission)
	if err != nil {
		t.Fatalf("typed nil admission returned error: %v", err)
	}
	release()
}

func TestAsyncHookAdmissionWaitStopsOnCancellation(t *testing.T) {
	admission := &retryAsyncHookAdmission{failures: 100}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := acquireAsyncHookWork(ctx, admission); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire canceled hook work error = %v, want context.Canceled", err)
	}
}

type captureAsyncScriptRunner struct {
	requests chan script.ExecuteRequest
}

func (r *captureAsyncScriptRunner) Execute(_ context.Context, request script.ExecuteRequest) (*script.ExecuteResult, error) {
	r.requests <- request
	return &script.ExecuteResult{}, nil
}

func (*captureAsyncScriptRunner) Validate(string) error { return nil }
func (*captureAsyncScriptRunner) Close() error          { return nil }

func TestAsyncLifecycleHookCanKeepProviderDisabled(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal("create SQL mock:", err)
	}
	mock.ExpectClose()

	runner := &captureAsyncScriptRunner{requests: make(chan script.ExecuteRequest, 2)}
	runtime := &knet.LoadedSite{
		SiteID: "async-workflow-tenant", Name: "async-workflow-tenant", DBType: "mysql",
		DB: database, Registry: doctype.NewRegistry(),
	}
	runtime.Registry.Register(&doctype.DocType{Name: "Task"})
	router := knet.NewSiteRouter([]*knet.LoadedSite{runtime})
	worker, err := NewAsyncHookWorker(AsyncHookOptions{
		QueueSize: 2, MaxQueuedBytes: 1 << 20, MaxEventBytes: 1 << 20, Runner: runner, Sites: router, DBType: "mysql",
	})
	if err != nil {
		t.Fatal("create async hook worker:", err)
	}
	if err := worker.Start(); err != nil {
		t.Fatal("start async hook worker:", err)
	}
	execution, err := policy.NewVerifiedExecution(contract.TenantID(runtime.Name), contract.ActorContext{
		PrincipalID: "operator@example.test", PrincipalType: contract.PrincipalHuman,
		SubjectUserID: "operator@example.test", Site: runtime.Name, Roles: []string{"Reader", "Auditor"},
	})
	if err != nil {
		t.Fatal("create verified async workflow actor:", err)
	}
	if err := worker.Sink().Enqueue(context.Background(), orm.AsyncHookRequest{
		Site: runtime.Name, Doctype: "Task", Doc: map[string]any{"name": "TASK-1"},
		Rec:       script.Record{Name: "notify", ScriptType: script.TypeDocEvent, Script: "return 1", TimeoutMs: 650},
		Execution: execution, UserRoles: []string{"Reader", "Auditor"}, DisableProvider: true,
	}); err != nil {
		t.Fatal("enqueue async workflow action:", err)
	}
	if err := worker.Sink().Enqueue(context.Background(), orm.AsyncHookRequest{
		Site: runtime.Name, Doctype: "Task", Doc: map[string]any{"name": "TASK-2"},
		Rec: script.Record{Name: "lifecycle", ScriptType: script.TypeDocEvent, Script: "return 1"},
	}); err != nil {
		t.Fatal("enqueue lifecycle hook:", err)
	}
	for index, wantProvider := range []bool{false, true} {
		select {
		case request := <-runner.requests:
			if (request.Provider != nil) != wantProvider {
				t.Fatalf("async request %d provider present = %t, want %t", index, request.Provider != nil, wantProvider)
			}
			if index == 0 && request.ScriptType != script.TypeDocEvent {
				t.Fatalf("async workflow request changed script type: %#v", request)
			}
			if index == 0 && request.Timeout != 650*time.Millisecond {
				t.Fatalf("async workflow timeout = %s, want %s", request.Timeout, 650*time.Millisecond)
			}
			if index == 0 && !reflect.DeepEqual(request.UserRoles, []string{"Reader", "Auditor"}) {
				t.Fatalf("async workflow roles = %#v, want full verified role set", request.UserRoles)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("async hook request %d did not reach the worker", index)
		}
	}
	worker.StopAccepting()
	select {
	case <-worker.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("async hook worker did not stop")
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := router.RuntimeManager().Close(closeCtx); err != nil {
		t.Fatalf("close tenant runtime router: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("SQL mock expectations: %v", err)
	}
}
