package auth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

type limitStep struct {
	ip, email string
	correct   bool
	repeat    int
	admitted  bool
}

func runLimitSteps(t *testing.T, site string, steps []limitStep) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	for i, step := range steps {
		for n := 0; n < max(step.repeat, 1); n++ {
			email := step.email
			if strings.Contains(email, "%d") {
				email = fmt.Sprintf(email, n)
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			limits := newPasswordLoginLimits(site, step.ip, email)
			if got := limits.admit(c); got != step.admitted {
				t.Fatalf("step %d attempt %d (%s %s): admitted = %v, want %v", i, n+1, step.ip, email, got, step.admitted)
			}
			if !step.admitted {
				if recorder.Code != http.StatusTooManyRequests || recorder.Header().Get("Retry-After") == "" {
					t.Fatalf("step %d: refusal = %d, Retry-After %q", i, recorder.Code, recorder.Header().Get("Retry-After"))
				}
				continue
			}
			if step.correct {
				limits.succeeded()
			}
		}
	}
}

func TestPasswordLoginLimits(t *testing.T) {
	const ipA, ipB = "192.0.2.1", "192.0.2.2"
	for _, tc := range []struct {
		name  string
		steps []limitStep
	}{
		{"repeated correct sign-ins never lock the account", []limitStep{
			{ip: ipA, email: "owner@example.com", correct: true, repeat: 3 * authRateLimitMax, admitted: true},
		}},
		{"failed attempts lock the account from every address", []limitStep{
			{ip: ipA, email: "owner@example.com", repeat: authRateLimitMax, admitted: true},
			{ip: ipA, email: "owner@example.com", admitted: false},
			{ip: ipB, email: "owner@example.com", admitted: false},
			{ip: ipB, email: "owner@example.com", correct: true, admitted: false},
		}},
		{"a correct password clears the account's failures", []limitStep{
			{ip: ipA, email: "owner@example.com", repeat: authRateLimitMax - 1, admitted: true},
			{ip: ipA, email: "owner@example.com", correct: true, admitted: true},
			{ip: ipB, email: "owner@example.com", repeat: authRateLimitMax, admitted: true},
			{ip: ipB, email: "owner@example.com", admitted: false},
		}},
		{"one address cannot spread guesses across accounts", []limitStep{
			{ip: ipA, email: "user%d@example.com", repeat: authRateLimitMax, admitted: true},
			{ip: ipA, email: "fresh@example.com", admitted: false},
			{ip: ipB, email: "fresh@example.com", admitted: true},
		}},
		{"signing in to a known account buys no extra guesses", []limitStep{
			{ip: ipA, email: "user%d@example.com", repeat: authRateLimitMax - 1, admitted: true},
			{ip: ipA, email: "mine@example.com", correct: true, repeat: 5, admitted: true},
			{ip: ipA, email: "victim@example.com", admitted: true},
			{ip: ipA, email: "victim2@example.com", admitted: false},
		}},
		{"refused attempts use up no other limit", []limitStep{
			{ip: ipB, email: "owner@example.com", repeat: authRateLimitMax, admitted: true},
			{ip: ipA, email: "owner@example.com", repeat: 20, admitted: false},
			{ip: ipA, email: "user%d@example.com", repeat: authRateLimitMax, admitted: true},
		}},
		{"total attempts per address have a ceiling", []limitStep{
			{ip: ipA, email: "user%d@example.com", correct: true, repeat: passwordLoginAttemptCeiling, admitted: true},
			{ip: ipA, email: "other@example.com", correct: true, admitted: false},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runLimitSteps(t, "limits-"+t.Name(), tc.steps)
		})
	}
}
