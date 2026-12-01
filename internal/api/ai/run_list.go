package ai

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// listSummaryLimit is the longest summary the run list shows, in characters.
const listSummaryLimit = 160

// RunPage selects one page of the runs a user asked in a site.
type RunPage struct {
	Site, Owner   string
	Limit, Offset int
}

// ListOwnedRuns returns one page of the runs page.Owner asked in page.Site, newest first, and how many runs match in all.
func ListOwnedRuns(ctx context.Context, db *sql.DB, page RunPage) ([]RunRecord, int, error) {
	var total int
	if err := (aiSQL{db}).QueryRowContext(ctx, `SELECT COUNT(1) FROM _kora_ai_run WHERE site = ? AND requested_by = ?`, page.Site, page.Owner).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := (aiSQL{db}).QueryContext(ctx, "SELECT "+runColumns+` FROM _kora_ai_run
WHERE site = ? AND requested_by = ?
ORDER BY created_at DESC, id DESC
LIMIT ? OFFSET ?`, page.Site, page.Owner, page.Limit, page.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	runs := make([]RunRecord, 0, page.Limit)
	for rows.Next() {
		rec, err := scanRunRecord(rows)
		if err != nil {
			return nil, 0, err
		}
		runs = append(runs, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return runs, total, nil
}

// ApprovedByRuns returns, per run id, the distinct users who granted an approval of that run in site. It is one query
// for the whole page. Runs with no granted approval have no entry.
func ApprovedByRuns(ctx context.Context, db *sql.DB, site string, runIDs []string) (map[string][]string, error) {
	approvedBy := make(map[string][]string)
	if len(runIDs) == 0 {
		return approvedBy, nil
	}
	args := []any{site}
	for _, id := range runIDs {
		args = append(args, id)
	}
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT DISTINCT operation_id, granted_by
FROM _kora_ai_approval
WHERE site = ? AND state = 'granted' AND granted_by <> '' AND operation_id IN (`+strings.TrimSuffix(strings.Repeat("?, ", len(runIDs)), ", ")+`)
ORDER BY operation_id, granted_by`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runID, user string
		if err := rows.Scan(&runID, &user); err != nil {
			return nil, err
		}
		approvedBy[runID] = append(approvedBy[runID], user)
	}
	return approvedBy, rows.Err()
}

// RunListSummary is the one-line summary of a run in the list: its summary, else the message that asked, cut to 160
// characters.
func RunListSummary(rec RunRecord) string {
	line := strings.Join(strings.Fields(rec.Summary), " ")
	if line == "" {
		line = strings.Join(strings.Fields(rec.InputMessage), " ")
	}
	runes := []rune(line)
	if len(runes) > listSummaryLimit {
		return string(runes[:listSummaryLimit])
	}
	return line
}

// RunTimes returns the instant of a run timestamp, or nil when it is unset.
func RunTimes(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
