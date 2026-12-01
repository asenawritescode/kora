package ai

import (
	"net/http"

	"context"
	"database/sql"
	"fmt"
	"github.com/gin-gonic/gin"
	"log/slog"
	"sync"
	"time"

	"github.com/asenawritescode/kora/contract"
)

// turnsInFlight maps the run of each chat turn running on this process to the cancel of the turn's context.
var turnsInFlight sync.Map

// trackTurn derives the context of the turn that runs runID, so InterruptRun can stop it. The returned func ends the
// tracking and cancels the context.
func trackTurn(ctx context.Context, runID string) (context.Context, func()) {
	turnCtx, cancel := context.WithCancel(ctx)
	turnsInFlight.Store(runID, cancel)
	return turnCtx, func() {
		turnsInFlight.Delete(runID)
		cancel()
	}
}

// InterruptRun stops the turn of runID that runs on this process, so its in-flight provider call ends at once. The
// caller marks the run cancelled in the store first, so the turn reports a cancel and not a failure. A turn on another
// replica sees the cancel at its next round.
func InterruptRun(runID string) {
	value, ok := turnsInFlight.Load(runID)
	if !ok {
		return
	}
	if cancel, ok := value.(context.CancelFunc); ok {
		cancel()
	}
}

// runCancelledNow reads whether the run is cancelled. A read error counts as not cancelled: the turn goes on, and its
// next run write is guarded anyway.
func runCancelledNow(ctx context.Context, db *sql.DB, runID string) bool {
	cancelled, err := runIsCancelled(ctx, db, runID)
	if err != nil {
		slog.Warn("AI run status not read", "run", runID, "error", err)
		return false
	}
	return cancelled
}

// roundStop reports why a turn must not start another round: its trace stops it, or its run was cancelled.
func roundStop(ctx context.Context, db *sql.DB, runID string, stops *turnStops) (stopReason, bool) {
	if reason, ok := stops.beforeRound(time.Now()); ok {
		return reason, true
	}
	if runCancelledNow(ctx, db, runID) {
		return stopCancelled, true
	}
	return "", false
}

// interruptedRun reports whether a turn whose context ended stopped because its run was cancelled.
func interruptedRun(ctx context.Context, db *sql.DB, runID string) bool {
	return ctx.Err() != nil && runCancelledNow(ctx, db, runID)
}

// cancelledOutcome answers a turn that ended because its run was cancelled: no reply, the run's id and its status.
func cancelledOutcome(runID string) ChatOutcome {
	return replyOutcome(ChatResponse{RunID: runID, Status: string(RunStatusCancelled)})
}

// startRound records the start of round stepID of the run: its step, its task and the run's current step.
func startRound(ctx context.Context, db *sql.DB, run RunRecord, stepID string, round int) {
	_ = UpsertStep(ctx, db, StepRecord{ID: stepID, Site: run.Site, RunID: run.ID, ConversationID: run.ConversationID, StepKey: fmt.Sprintf("round-%d", round), Status: "planning"})
	_ = UpsertTask(ctx, db, TaskRecord{
		ID:             stepID,
		Site:           run.Site,
		RunID:          run.ID,
		ConversationID: run.ConversationID,
		Kind:           "round",
		Title:          fmt.Sprintf("Round %d", round),
		Description:    "Track the model's progress for this round and keep a queue of follow-up work.",
		Status:         "in_progress",
		SortOrder:      round,
	})
	planning := run
	planning.Status = string(RunStatusPlanning)
	planning.CurrentStepID = stepID
	saveRunProgress(ctx, db, planning)
}

// recordProviderAttempts stores each provider attempt of a turn as usage of its run. base names the run; the attempt
// fields are filled per attempt.
func recordProviderAttempts(ctx context.Context, db *sql.DB, base contract.UsageEvent) providerAttemptRecorder {
	return func(attempt int, status string, latency time.Duration, reply providerReply, _ error) {
		tokens := reply.Usage.tokenClasses()
		if status == "failed" {
			tokens[contract.UsageClassPartial] = 0
		}
		event := base
		event.Attempt = attempt
		event.Status = status
		event.Tokens = tokens
		event.LatencyMs = latency.Milliseconds()
		event.OccurredAt = time.Now().UTC()
		event.Attribution = usageAttribution(reply.Model)
		_ = RecordUsage(ctx, db, event)
	}
}

// refusedRun is a run the turn refused after storing it, and why.
type refusedRun struct {
	ID, Site, ConversationID, Channel, Message, Reason string
}

// failRefusedRun marks a stored run failed when the turn refuses it before any round (over the token budget), so it
// does not stay in planning.
func failRefusedRun(ctx context.Context, db *sql.DB, run refusedRun) {
	saveRunProgress(ctx, db, RunRecord{ID: run.ID, Site: run.Site, ConversationID: run.ConversationID, Channel: run.Channel, Status: string(RunStatusFailed), InputMessage: run.Message, ErrorMessage: truncateScript(run.Reason, 240), CompletedAt: time.Now().UTC()})
}

// turnBudget is what a turn asks of the site's token budget: its run, model, prompt size and AI config.
type turnBudget struct {
	Run          refusedRun
	Model        string
	PromptTokens int
	Config       AIConfig
}

// reserveTurnBudget reserves the turn's tokens. A prompt over the budget, or a reservation the site's budget refuses,
// marks the run failed and answers the refusal with ok false.
func reserveTurnBudget(ctx context.Context, db *sql.DB, b turnBudget) (reservation BudgetReservation, refused ChatOutcome, ok bool) {
	if b.PromptTokens > b.Config.TokenBudget {
		return BudgetReservation{}, refuseRun(ctx, db, b.Run, "AI request exceeds the configured token budget."), false
	}
	reservation, err := ReserveBudget(ctx, db, BudgetRequest{Site: b.Run.Site, Model: b.Model, RequestedTokens: b.PromptTokens + b.Config.MaxTokensPerCall, Budget: b.Config.TokenBudget, Note: "chat request"})
	if err != nil {
		return BudgetReservation{}, refuseRun(ctx, db, b.Run, err.Error()), false
	}
	return reservation, ChatOutcome{}, true
}

// refuseRun marks the run failed with reason and returns the 400 the person sees.
func refuseRun(ctx context.Context, db *sql.DB, run refusedRun, reason string) ChatOutcome {
	run.Reason = reason
	failRefusedRun(ctx, db, run)
	return failOutcome(http.StatusBadRequest, gin.H{"error": gin.H{"message": reason}})
}
