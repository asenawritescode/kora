package ai

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// RunStep is one step of a run as the run detail shows it. The raw input and output stay in the store.
type RunStep struct {
	ID           string
	StepKey      string
	Status       string
	Summary      string
	ToolName     string
	ErrorMessage string
	InputJSON    string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// RunEvent is one audit row of a run, without its details.
type RunEvent struct {
	Kind      string
	Name      string
	Status    string
	CreatedAt time.Time
}

// RunSource is one record a read step of a run looked at.
type RunSource struct {
	Tool    string
	Doctype string
	Name    string
}

// RunProgress counts the tasks of a run: how many there are and how many are done.
type RunProgress struct {
	Total int
	Done  int
}

// RunDetail is one run of the caller with what it did.
type RunDetail struct {
	Run        RunRecord
	ApprovedBy []string
	Steps      []RunStep
	Progress   RunProgress
	Events     []RunEvent
	Sources    []RunSource
	Approvals  []ApprovalRecord
}

// LoadRunDetail loads one run the caller asked in site, with its steps, progress, audit events, sources and approvals.
// A run the caller may not see answers sql.ErrNoRows.
func LoadRunDetail(ctx context.Context, db *sql.DB, site, owner, runID string) (RunDetail, error) {
	rec, err := LoadOwnedRun(ctx, db, site, owner, runID)
	if err != nil {
		return RunDetail{}, err
	}
	detail := RunDetail{Run: rec}
	approvedBy, err := ApprovedByRuns(ctx, db, site, []string{runID})
	if err != nil {
		return RunDetail{}, err
	}
	detail.ApprovedBy = approvedBy[runID]
	if detail.Steps, err = listRunSteps(ctx, db, runID); err != nil {
		return RunDetail{}, err
	}
	detail.Sources = runSources(detail.Steps)
	tasks, err := ListRunTasks(ctx, db, runID)
	if err != nil {
		return RunDetail{}, err
	}
	detail.Progress.Total = len(tasks)
	for _, task := range tasks {
		if strings.EqualFold(task.Status, "done") || strings.EqualFold(task.Status, "completed") {
			detail.Progress.Done++
		}
	}
	if detail.Events, err = listRunEvents(ctx, db, site, runID); err != nil {
		return RunDetail{}, err
	}
	if detail.Approvals, err = listRunApprovals(ctx, db, site, runID); err != nil {
		return RunDetail{}, err
	}
	return detail, nil
}

// listRunSteps returns the steps of a run in the order they started.
func listRunSteps(ctx context.Context, db *sql.DB, runID string) ([]RunStep, error) {
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT id, step_key, status, summary, tool_name, error_message, input_json, created_at, updated_at
FROM _kora_ai_step
WHERE run_id = ?
ORDER BY created_at, id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	steps := make([]RunStep, 0)
	for rows.Next() {
		var step RunStep
		var created, updated sqlTime
		if err := rows.Scan(&step.ID, &step.StepKey, &step.Status, &step.Summary, &step.ToolName, &step.ErrorMessage, &step.InputJSON, &created, &updated); err != nil {
			return nil, err
		}
		step.CreatedAt = timeFromNull(created)
		step.UpdatedAt = timeFromNull(updated)
		steps = append(steps, step)
	}
	return steps, rows.Err()
}

// listRunEvents returns the audit rows of a run in the order they were written.
func listRunEvents(ctx context.Context, db *sql.DB, site, runID string) ([]RunEvent, error) {
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT kind, name, status, created_at
FROM _kora_ai_audit
WHERE site = ? AND run_id = ?
ORDER BY created_at, id`, site, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]RunEvent, 0)
	for rows.Next() {
		var event RunEvent
		var created sqlTime
		if err := rows.Scan(&event.Kind, &event.Name, &event.Status, &created); err != nil {
			return nil, err
		}
		event.CreatedAt = timeFromNull(created)
		events = append(events, event)
	}
	return events, rows.Err()
}

// listRunApprovals returns the approvals asked within a run, oldest first.
func listRunApprovals(ctx context.Context, db *sql.DB, site, runID string) ([]ApprovalRecord, error) {
	rows, err := (aiSQL{db}).QueryContext(ctx, `
SELECT id, tool_name, state, requested_at, granted_at, granted_by
FROM _kora_ai_approval
WHERE site = ? AND operation_id = ?
ORDER BY requested_at, id`, site, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	approvals := make([]ApprovalRecord, 0)
	for rows.Next() {
		var approval ApprovalRecord
		var requested, granted sqlTime
		if err := rows.Scan(&approval.ID, &approval.ToolName, &approval.State, &requested, &granted, &approval.GrantedBy); err != nil {
			return nil, err
		}
		approval.RequestedAt = timeFromNull(requested)
		approval.GrantedAt = timeFromNull(granted)
		approvals = append(approvals, approval)
	}
	return approvals, rows.Err()
}

// runSources lists the distinct records the read steps of a run looked at. A read step is one of the read tools; the
// record type and name come from its input when it has them.
func runSources(steps []RunStep) []RunSource {
	seen := make(map[RunSource]bool)
	sources := make([]RunSource, 0)
	for _, step := range steps {
		if !runTool(step.ToolName).readOnly() {
			continue
		}
		var input map[string]any
		_ = json.Unmarshal([]byte(step.InputJSON), &input) // an input that is not an object names no record
		source := RunSource{Tool: step.ToolName, Doctype: inputString(input, "record_type"), Name: inputString(input, "name")}
		if !seen[source] {
			seen[source] = true
			sources = append(sources, source)
		}
	}
	return sources
}

// runTool is the name of a tool a run step called.
type runTool string

// readOnly reports whether the tool only reads: the catalog's safe tools, and the _find, _list and _get tools.
func (t runTool) readOnly() bool {
	name := string(t)
	return strings.HasSuffix(name, "_find") || strings.HasSuffix(name, "_list") || strings.HasSuffix(name, "_get") || classifyToolSafety(name) == "safe"
}

// inputString returns the string value of key in a step input, "" when it has none.
func inputString(input map[string]any, key string) string {
	value, _ := input[key].(string)
	return value
}
