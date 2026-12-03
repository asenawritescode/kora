package auth

import "github.com/gin-gonic/gin"

// passwordLoginAttemptCeiling bounds all password sign-in attempts (right or
// wrong) from one client address per site and window. It only caps request
// volume and bcrypt cost; guessing is bounded by the failure limits below.
const passwordLoginAttemptCeiling = authRateLimitMax * 8

// passwordLoginLimits is the workspace password sign-in rate-limit policy for
// one attempt. Within each authRateLimitWindow (10 minutes):
//
//   - an account (site + email) accepts at most authRateLimitMax failed
//     attempts; a correct password clears its failures;
//   - a client address (site + IP) accepts at most authRateLimitMax failed
//     attempts across all accounts; a correct password only returns its own
//     slot, so signing in to a known account never buys extra guesses;
//   - a client address accepts at most passwordLoginAttemptCeiling attempts
//     in total, successful or not.
//
// Every attempt reserves its slots before the password is checked, so
// concurrent requests cannot exceed a limit; a correct password then gives
// the failure slots back. A refused attempt answers 429 with Retry-After.
type passwordLoginLimits struct {
	accountFailures string
	clientFailures  string
	clientAttempts  string
}

func newPasswordLoginLimits(site, clientIP, emailKey string) passwordLoginLimits {
	client := site + "\x00" + clientIP
	return passwordLoginLimits{
		accountFailures: "password-login:email:" + site + "\x00" + emailKey,
		clientFailures:  "password-login:ip-failures:" + client,
		clientAttempts:  "password-login:ip:" + client,
	}
}

// admit reserves the attempt's slots, or answers 429 and returns false. Slots
// taken before a refusal are returned because no password was checked.
func (l passwordLoginLimits) admit(c *gin.Context) bool {
	checks := []struct {
		key   string
		limit int
	}{
		{l.accountFailures, authRateLimitMax},
		{l.clientFailures, authRateLimitMax},
		{l.clientAttempts, passwordLoginAttemptCeiling},
	}
	for i, check := range checks {
		if enforceAuthRateLimit(c, check.key, check.limit, authRateLimitWindow) {
			continue
		}
		for _, taken := range checks[:i+1] {
			refundAuthRequest(taken.key)
		}
		return false
	}
	return true
}

// succeeded records a correct password: the account's failures are cleared
// and the client's failure slot for this attempt is returned.
func (l passwordLoginLimits) succeeded() {
	forgetAuthRequest(l.accountFailures)
	refundAuthRequest(l.clientFailures)
}
