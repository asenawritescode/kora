package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/asenawritescode/kora/internal/db"
)

// dispatchWindow bounds the outbox rows one dispatch pass examines past the
// lowest consumer position, so a pass costs the same however many delivered
// rows the outbox keeps until the archiver removes them.
const dispatchWindow = 10_000

// windowFrom keeps rows x at or after the key (created_at, id) bound by its
// three arguments; the leading created_at bound is the index range.
const windowFrom = `x.created_at >= ? AND (x.created_at > ? OR x.id >= ?)`

// A dispatch position (_kora_outbox_dispatch_position) is per consumer the key
// (created_at, event_id) of the first event not known to be settled, and the
// tenant source sequence up to which it was checked: every event ordered before
// the key whose source_sequence is at most checked_sequence has a receipt for
// the consumer, is not one of its event types, or is quarantined for it.
//
// Quarantined events count as settled because dispatch already skips them
// until ReplayQuarantined, which lowers the position to the replayed event.
// Pending and failed events hold the position, so delivery stays at least once.
//
// An event can commit after the position passed its created_at (a writer that
// takes created_at from an older event, or a long transaction). Sequences are
// allocated under the tenant sequence row lock held to commit, so every event
// numbered at or below the committed last_sequence is visible; each pass checks
// the events numbered after checked_sequence and lowers the position to the
// first one that is due below it. No time window is involved.

// consumerPosition is one consumer's position as the driver returned it; the
// key is passed back to SQL unchanged, so no time zone conversion applies.
type consumerPosition struct {
	name, clause string
	args         []any
	createdAt    any
	eventID      string
	checked      int64
}

// execer is a database or a transaction.
type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// passPlan is what a dispatch pass reads before selecting events.
type passPlan struct {
	sequence  int64 // committed tenant last_sequence when the pass started
	consumers []consumerPosition
	low       []any  // windowFrom arguments of the lowest position
	windowEnd string // id of the last row in the window, "" when empty
	limit     int
}

// args binds consumerQuery's placeholders.
func (p passPlan) args() []any {
	args := append([]any{}, p.low...)
	for _, c := range p.consumers {
		args = append(args, c.args...)
		args = append(args, c.createdAt, c.createdAt, c.eventID)
	}
	return append(args, p.limit)
}

const positionColumns = `SELECT consumer_name, created_at, event_id, checked_sequence FROM _kora_outbox_dispatch_position WHERE consumer_name IN `

// planPass reads the tenant sequence and the consumers' positions, starts a
// missing position at the oldest event, and lowers a position below an event
// committed after it was checked. No consumers means nothing is due.
func (d *Dispatcher) planPass(ctx context.Context, limit int) (passPlan, error) {
	plan := passPlan{limit: limit}
	if err := d.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(last_sequence), 0) FROM _kora_tenant_event_sequence`).Scan(&plan.sequence); err != nil {
		return plan, fmt.Errorf("read tenant sequence: %w", err)
	}
	names, clauses := d.dueConsumers()
	if len(names) == 0 {
		return plan, nil
	}
	positions, err := d.readPositions(ctx, names)
	if err != nil {
		return plan, err
	}
	changed := false
	for _, name := range names {
		position, stored := positions[name.(string)]
		moved, repairErr := d.repairPosition(ctx, plan.sequence, clauses[name.(string)], position, stored)
		if repairErr != nil {
			return plan, repairErr
		}
		changed = changed || moved
	}
	if changed {
		if positions, err = d.readPositions(ctx, names); err != nil {
			return plan, err
		}
	}
	err = d.fillWindow(ctx, &plan, names, clauses, positions)
	return plan, err
}

// dueConsumers lists the consumers with a due clause, as IN arguments, and
// their clauses by name.
func (d *Dispatcher) dueConsumers() ([]any, map[string]consumerPosition) {
	var names []any
	clauses := map[string]consumerPosition{}
	for _, name := range d.consumerNames() {
		if clause, args, ok := d.dueClause(name); ok {
			names = append(names, name)
			clauses[name] = consumerPosition{name: name, clause: clause, args: args}
		}
	}
	return names, clauses
}

// repairPosition starts a missing position at the oldest event, or lowers a
// stored one to the first event due for the consumer that committed behind it
// after it was checked. It reports whether the position changed.
func (d *Dispatcher) repairPosition(ctx context.Context, sequence int64, consumer, position consumerPosition, stored bool) (bool, error) {
	if !stored {
		start := d.Dialect.InsertIgnoreSQL(`INSERT INTO _kora_outbox_dispatch_position (consumer_name, created_at, event_id, checked_sequence) SELECT ?, created_at, id, ? FROM _kora_outbox ORDER BY created_at, id LIMIT 1`)
		if _, err := d.DB.ExecContext(ctx, db.Rebind(d.Dialect, start), consumer.name, sequence); err != nil {
			return false, fmt.Errorf("start position of %s: %w", consumer.name, err)
		}
		return true, nil
	}
	if position.checked >= sequence {
		return false, nil
	}
	late := `SELECT o.id FROM ` + d.outboxScan("o", "idx_outbox_sequence") + ` WHERE o.source_sequence > ? AND o.source_sequence <= ? AND (o.created_at < ? OR (o.created_at = ? AND o.id < ?)) AND ` + consumer.clause + ` ORDER BY o.created_at, o.id LIMIT 1`
	args := append([]any{position.checked, sequence, position.createdAt, position.createdAt, position.eventID}, consumer.args...)
	var id string
	switch err := d.DB.QueryRowContext(ctx, db.Rebind(d.Dialect, late), args...).Scan(&id); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("find events committed behind the position of %s: %w", consumer.name, err)
	}
	return true, d.movePosition(ctx, d.DB, consumer.name, id, "<")
}

// fillWindow adds the consumers with a position to the plan, picks the lowest
// position and finds the last row of the window that starts there.
func (d *Dispatcher) fillWindow(ctx context.Context, plan *passPlan, names []any, clauses, positions map[string]consumerPosition) error {
	for _, name := range names {
		if position, ok := positions[name.(string)]; ok { // none while the outbox is empty
			position.clause, position.args = clauses[position.name].clause, clauses[position.name].args
			plan.consumers = append(plan.consumers, position)
		}
	}
	if len(plan.consumers) == 0 {
		return nil
	}
	var lowAt any
	var lowID string
	lowest := `SELECT created_at, event_id FROM _kora_outbox_dispatch_position WHERE consumer_name IN ` + placeholders(len(names)) + ` ORDER BY created_at, event_id LIMIT 1`
	if err := d.DB.QueryRowContext(ctx, db.Rebind(d.Dialect, lowest), names...).Scan(&lowAt, &lowID); err != nil {
		return fmt.Errorf("read lowest dispatch position: %w", err)
	}
	plan.low = []any{lowAt, lowAt, lowID}
	end := `SELECT x.id FROM (SELECT x.created_at, x.id FROM ` + d.outboxScan("x", "idx_outbox_created_at") + ` WHERE ` + windowFrom + ` ORDER BY x.created_at, x.id LIMIT ` + fmt.Sprint(dispatchWindow) + `) x ORDER BY x.created_at DESC, x.id DESC LIMIT 1`
	err := d.DB.QueryRowContext(ctx, db.Rebind(d.Dialect, end), plan.low...).Scan(&plan.windowEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find dispatch window end: %w", err)
	}
	return nil
}

// placeholders returns an IN list of n placeholders.
func placeholders(n int) string { return `(?` + strings.Repeat(",?", n-1) + `)` }

// outboxScan names the outbox as alias for a scan that must use index. On
// fresh statistics MySQL may otherwise pick a table scan or walk another
// index from the start, so it is held to the index there.
func (d *Dispatcher) outboxScan(alias, index string) string {
	if d.driver() == "mysql" {
		return `_kora_outbox ` + alias + ` FORCE INDEX (` + index + `)`
	}
	return `_kora_outbox ` + alias
}

func (d *Dispatcher) driver() string {
	if named, ok := d.Dialect.(interface{ DriverName() string }); ok {
		return named.DriverName()
	}
	return ""
}

func (d *Dispatcher) readPositions(ctx context.Context, names []any) (map[string]consumerPosition, error) {
	rows, err := d.DB.QueryContext(ctx, db.Rebind(d.Dialect, positionColumns+placeholders(len(names))), names...)
	if err != nil {
		return nil, fmt.Errorf("read dispatch positions: %w", err)
	}
	defer rows.Close()
	positions := map[string]consumerPosition{}
	for rows.Next() {
		var p consumerPosition
		if err := rows.Scan(&p.name, &p.createdAt, &p.eventID, &p.checked); err != nil {
			return nil, fmt.Errorf("scan dispatch position: %w", err)
		}
		positions[p.name] = p
	}
	return positions, rows.Err()
}

// advance moves each consumer's position forward to the first selected event
// it has not settled (holds maps a consumer to that index), else past the
// examined rows, and records the sequence the pass checked. selected are the
// ids the pass selected, of which the first loaded were delivered.
func (d *Dispatcher) advance(ctx context.Context, plan passPlan, selected []string, loaded int, holds map[string]int) error {
	for _, c := range plan.consumers {
		target := plan.windowEnd
		if len(selected) == plan.limit {
			target = selected[len(selected)-1] // later due events were not selected
		}
		cut := loaded
		if hold, held := holds[c.name]; held && hold < cut {
			cut = hold
		}
		if cut < len(selected) {
			target = selected[cut]
		}
		if target != "" {
			if err := d.movePosition(ctx, d.DB, c.name, target, ">"); err != nil {
				return err
			}
		}
		if _, err := d.DB.ExecContext(ctx, db.Rebind(d.Dialect, `UPDATE _kora_outbox_dispatch_position SET checked_sequence = ? WHERE consumer_name = ? AND checked_sequence < ?`), plan.sequence, c.name, plan.sequence); err != nil {
			return fmt.Errorf("record checked sequence of %s: %w", c.name, err)
		}
	}
	return nil
}

// movePosition sets a consumer's position to the event id when that moves it
// in direction ("<" lowers, ">" advances). The key is copied in SQL; an event
// the archiver already removed leaves the position unchanged.
func (d *Dispatcher) movePosition(ctx context.Context, exec execer, consumer, eventID, direction string) error {
	query := `UPDATE _kora_outbox_dispatch_position SET created_at = (SELECT o.created_at FROM _kora_outbox o WHERE o.id = ?), event_id = ?
		WHERE consumer_name = ? AND EXISTS (SELECT 1 FROM _kora_outbox o WHERE o.id = ? AND (o.created_at ` + direction + ` _kora_outbox_dispatch_position.created_at
		OR (o.created_at = _kora_outbox_dispatch_position.created_at AND o.id ` + direction + ` _kora_outbox_dispatch_position.event_id)))`
	if _, err := exec.ExecContext(ctx, db.Rebind(d.Dialect, query), eventID, eventID, consumer, eventID); err != nil {
		return fmt.Errorf("move dispatch position of %s: %w", consumer, err)
	}
	return nil
}
