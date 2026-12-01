package ai

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/oklog/ulid/v2"

	kdb "github.com/asenawritescode/kora/internal/db"
)

// runIDError refuses a client-supplied run id. Status and Code are the HTTP answer.
type runIDError struct {
	Status  int
	Code    string
	Message string
}

func (e runIDError) Error() string { return e.Code + ": " + e.Message }

// chooseRunID returns the id of a new run. An empty requested id gets a fresh ULID, so older clients keep working.
// A requested id must be a strict ULID that no run uses yet; the check runs before any write of the turn.
func chooseRunID(ctx context.Context, db *sql.DB, requested string) (string, error) {
	if requested == "" {
		return ulid.Make().String(), nil
	}
	if _, err := ulid.ParseStrict(requested); err != nil {
		return "", runIDError{Status: http.StatusBadRequest, Code: "ai_run.invalid_id", Message: "run_id must be a ULID."}
	}
	exists, err := runExists(ctx, db, requested)
	if err != nil {
		return "", err
	}
	if exists {
		return "", runIDError{Status: http.StatusConflict, Code: "ai_run.duplicate_id", Message: "A run with this run_id already exists."}
	}
	return requested, nil
}

// runIDFailure maps an error of chooseRunID or of the run insert to the chat failure the person sees.
func runIDFailure(err error) ChatOutcome {
	var refusal runIDError
	if errors.As(err, &refusal) {
		return failOutcome(refusal.Status, gin.H{"error": gin.H{"code": refusal.Code, "message": refusal.Message}})
	}
	if kdb.IsUniqueViolation(err) {
		return failOutcome(http.StatusConflict, gin.H{"error": gin.H{"code": "ai_run.duplicate_id", "message": "A run with this run_id already exists."}})
	}
	return failOutcome(http.StatusInternalServerError, gin.H{"error": gin.H{"message": "Unable to persist AI run."}})
}
