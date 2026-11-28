package natsprovider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/asenawritescode/kora/contract"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// ErrWakeRetry marks a wake handler failure that must be redelivered after a
// short delay. Any other handler result acknowledges the wake: the SQL sweep
// remains the recovery authority for work the wake was only a hint for.
var ErrWakeRetry = errors.New("natsprovider: tenant wake should be redelivered")

const (
	wakeRedeliveryDelay = 2 * time.Second
	wakeMaxDeliver      = 10
)

// The wake stream holds one schedule per tenant on "<prefix>_wake.sched.<hex>".
// NATS replaces a schedule when its subject is published again and fires it
// onto "<prefix>_wake.due.<hex>" at its time; purging the schedule subject
// cancels it. Its subject tree lies outside the event tree "<prefix>.>".
// Tenant IDs are opaque strings, so they are hex encoded into one token.

// EnsureWakeStream creates or updates the wake stream and fails unless the
// server reports message scheduling enabled. Servers older than 2.12 cannot
// schedule, so callers must fall back to polling on error.
func (p *Provider) EnsureWakeStream(ctx context.Context) error {
	if p == nil || p.nc == nil {
		return errors.New("natsprovider: wake stream requires a connected provider")
	}
	js, err := jetstream.New(p.nc)
	if err != nil {
		return fmt.Errorf("natsprovider: wake jetstream context: %w", err)
	}
	name := p.wakeStreamName()
	stream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: name, Subjects: []string{p.wakeTree()}, Storage: jetstream.FileStorage,
		MaxMsgsPerSubject: 1, AllowMsgSchedules: true,
	})
	if err != nil {
		return fmt.Errorf("natsprovider: create wake stream %q: %w", name, err)
	}
	info, err := stream.Info(ctx)
	if err != nil {
		return fmt.Errorf("natsprovider: inspect wake stream %q: %w", name, err)
	}
	if !info.Config.AllowMsgSchedules {
		return fmt.Errorf("natsprovider: wake stream %q does not support message scheduling", name)
	}
	p.wakes = js
	return nil
}

// ScheduleWake replaces the tenant's pending wake with one due at the instant.
func (p *Provider) ScheduleWake(ctx context.Context, tenant contract.TenantID, at time.Time) error {
	if p.wakes == nil {
		return errors.New("natsprovider: wake stream is not ensured")
	}
	msg := &nats.Msg{Subject: p.wakeSubject("sched", tenant), Header: nats.Header{}}
	msg.Header.Set("Nats-Schedule", "@at "+at.UTC().Format(time.RFC3339Nano))
	msg.Header.Set("Nats-Schedule-Target", p.wakeSubject("due", tenant))
	if _, err := p.wakes.PublishMsg(ctx, msg); err != nil {
		return fmt.Errorf("natsprovider: schedule tenant wake: %w", err)
	}
	return nil
}

// CancelWake removes the tenant's pending wake, if any.
func (p *Provider) CancelWake(ctx context.Context, tenant contract.TenantID) error {
	if p.wakes == nil {
		return errors.New("natsprovider: wake stream is not ensured")
	}
	stream, err := p.wakes.Stream(ctx, p.wakeStreamName())
	if err != nil {
		return fmt.Errorf("natsprovider: open wake stream: %w", err)
	}
	if err := stream.Purge(ctx, jetstream.WithPurgeSubject(p.wakeSubject("sched", tenant))); err != nil {
		return fmt.Errorf("natsprovider: cancel tenant wake: %w", err)
	}
	return nil
}

// ConsumeWakes runs a durable pull consumer that calls handle once per due
// wake, sequentially. The returned channel closes after ctx ends and the
// consumer loop has exited.
func (p *Provider) ConsumeWakes(ctx context.Context, consumerID string, handle func(context.Context, contract.TenantID) error) (<-chan struct{}, error) {
	if p.wakes == nil || strings.TrimSpace(consumerID) == "" || handle == nil {
		return nil, errors.New("natsprovider: wake consumer requires an ensured stream, identity and handler")
	}
	stream, err := p.wakes.Stream(ctx, p.wakeStreamName())
	if err != nil {
		return nil, fmt.Errorf("natsprovider: open wake stream: %w", err)
	}
	digest := sha256.Sum256([]byte(consumerID))
	consumer, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable: "wake_" + hex.EncodeToString(digest[:12]), FilterSubject: p.wakeTreeOf("due"),
		AckPolicy: jetstream.AckExplicitPolicy, MaxDeliver: wakeMaxDeliver,
	})
	if err != nil {
		return nil, fmt.Errorf("natsprovider: create wake consumer: %w", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			msg, err := consumer.Next(jetstream.FetchMaxWait(500 * time.Millisecond))
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, jetstream.ErrNoMessages) && !errors.Is(err, nats.ErrTimeout) {
					time.Sleep(200 * time.Millisecond)
				}
				continue
			}
			p.deliverWake(ctx, msg, handle)
		}
	}()
	return done, nil
}

func (p *Provider) deliverWake(ctx context.Context, msg jetstream.Msg, handle func(context.Context, contract.TenantID) error) {
	tenant, ok := p.wakeTenant(msg.Subject())
	if !ok {
		_ = msg.Term() // malformed wake: no retry can make it valid
		return
	}
	if err := handle(ctx, tenant); errors.Is(err, ErrWakeRetry) {
		_ = msg.NakWithDelay(wakeRedeliveryDelay)
		return
	}
	_ = msg.Ack() // a failed ack only redelivers; the handler is idempotent
}

func (p *Provider) wakeStreamName() string { return strings.ToUpper(p.cfg.SubjectPrefix) + "_WAKES" }

func (p *Provider) wakeTree() string { return p.cfg.SubjectPrefix + "_wake.>" }

func (p *Provider) wakeTreeOf(kind string) string {
	return p.cfg.SubjectPrefix + "_wake." + kind + ".>"
}

func (p *Provider) wakeSubject(kind string, tenant contract.TenantID) string {
	return p.cfg.SubjectPrefix + "_wake." + kind + "." + hex.EncodeToString([]byte(tenant))
}

func (p *Provider) wakeTenant(subject string) (contract.TenantID, bool) {
	raw, ok := strings.CutPrefix(subject, p.cfg.SubjectPrefix+"_wake.due.")
	if !ok {
		return "", false
	}
	decoded, err := hex.DecodeString(raw)
	if err != nil {
		return "", false
	}
	tenant, err := contract.ParseTenantID(string(decoded))
	return tenant, err == nil
}
