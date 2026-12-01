package ai

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	kdb "github.com/asenawritescode/kora/internal/db"
	"github.com/asenawritescode/kora/internal/envcompat"
	"github.com/asenawritescode/kora/internal/secret"
)

// ProviderProfile is the normalized provider/model selection used by the chat
// pipeline before any network I/O occurs.
type ProviderProfile struct {
	ProviderKey    string
	BaseURL        string
	Model          string
	HTTPTimeoutSec int
}

// ValidateProviderProfile rejects incomplete or mismatched provider settings
// before the first provider request is made.
func ValidateProviderProfile(p ProviderProfile) error {
	if p.ProviderKey == "" || p.BaseURL == "" || p.Model == "" {
		return fmt.Errorf("provider profile is incomplete")
	}
	if p.HTTPTimeoutSec <= 0 {
		return fmt.Errorf("provider profile http timeout must be positive")
	}
	switch p.ProviderKey {
	case "kora_cloud":
		gatewayURL, err := url.Parse(p.BaseURL)
		if err != nil || (gatewayURL.Scheme != "http" && gatewayURL.Scheme != "https") || gatewayURL.Host == "" {
			return fmt.Errorf("provider profile has an invalid Kigae Cloud gateway URL")
		}
	case "openai_api_key":
		if !strings.Contains(p.BaseURL, "openai.com") {
			return fmt.Errorf("provider profile base url mismatch for openai")
		}
	case "deepseek_api_key":
		if !strings.Contains(p.BaseURL, "deepseek.com") {
			return fmt.Errorf("provider profile base url mismatch for deepseek")
		}
	case "anthropic_api_key":
		if !strings.Contains(p.BaseURL, "anthropic.com") {
			return fmt.Errorf("provider profile base url mismatch for anthropic")
		}
	default:
		return fmt.Errorf("unsupported provider key %q", p.ProviderKey)
	}
	return nil
}

// AIConfig holds all configurable thresholds for the AI chat pipeline.
// Every value has a sensible default; site-level overrides are loaded
// from the secret store with an "ai." key prefix.
type AIConfig struct {
	MaxRounds           int     // Max tool-calling rounds (safety cap)
	TokenBudget         int     // Context window budget in tokens
	CompactionThreshold float64 // 0.0-1.0, when to start compacting history
	MaxToolResultChars  int     // Cap on a single tool result string
	StallThreshold      int     // Identical tool-call rounds in a row that stop the turn (default 2: the second repeat)
	MaxToolErrors       int     // Total tool errors before circuit breaker
	MaxTokensPerCall    int     // max_tokens per AI API call
	HTTPTimeoutSec      int     // Timeout in seconds for AI provider HTTP calls
	MaxRetries          int     // Retries on transient AI errors (429, 503)
	RetryBackoffMs      int     // Base backoff in milliseconds
	HistoryLimit        int     // Max incoming history messages from client
}

// DefaultAIConfig returns sane defaults that work for most models.
func DefaultAIConfig() AIConfig {
	return AIConfig{
		MaxRounds:           10,
		TokenBudget:         80000,
		CompactionThreshold: 0.80,
		MaxToolResultChars:  4000,
		StallThreshold:      2,
		MaxToolErrors:       5,
		MaxTokensPerCall:    4096,
		HTTPTimeoutSec:      60,
		MaxRetries:          2,
		RetryBackoffMs:      500,
		HistoryLimit:        20,
	}
}

// deepseekFlashConfig is the tuned config of deepseek-flash, the model DeepSeek serves for deepseek-chat too.
var deepseekFlashConfig = AIConfig{
	MaxRounds: 6, TokenBudget: 60000, CompactionThreshold: 0.80,
	MaxToolResultChars: 3000, StallThreshold: 2, MaxToolErrors: 5,
	MaxTokensPerCall: 1024, HTTPTimeoutSec: 90, MaxRetries: 2,
	RetryBackoffMs: 1000, HistoryLimit: 12,
}

// modelDefaults maps model names (as resolved by resolveProvider) to
// model-specific overrides. The map is keyed by the exact model string
// (e.g., "gpt-4o", "claude-sonnet-4-6").
var modelConfigs = map[string]AIConfig{
	"gpt-4o": {
		MaxRounds: 15, TokenBudget: 120000, CompactionThreshold: 0.80,
		MaxToolResultChars: 4000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 4096, HTTPTimeoutSec: 60, MaxRetries: 2,
		RetryBackoffMs: 500, HistoryLimit: 20,
	},
	"gpt-4o-mini": {
		MaxRounds: 10, TokenBudget: 120000, CompactionThreshold: 0.80,
		MaxToolResultChars: 4000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 4096, HTTPTimeoutSec: 60, MaxRetries: 2,
		RetryBackoffMs: 500, HistoryLimit: 20,
	},
	"gpt-4.1": {
		MaxRounds: 15, TokenBudget: 950000, CompactionThreshold: 0.85,
		MaxToolResultChars: 8000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 8192, HTTPTimeoutSec: 60, MaxRetries: 2,
		RetryBackoffMs: 500, HistoryLimit: 30,
	},
	"claude-sonnet-4-6": {
		MaxRounds: 20, TokenBudget: 190000, CompactionThreshold: 0.85,
		MaxToolResultChars: 8000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 8192, HTTPTimeoutSec: 90, MaxRetries: 3,
		RetryBackoffMs: 1000, HistoryLimit: 30,
	},
	"claude-opus-4-8": {
		MaxRounds: 25, TokenBudget: 190000, CompactionThreshold: 0.85,
		MaxToolResultChars: 8000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 8192, HTTPTimeoutSec: 120, MaxRetries: 3,
		RetryBackoffMs: 1000, HistoryLimit: 30,
	},
	"claude-haiku-4-5": {
		MaxRounds: 10, TokenBudget: 190000, CompactionThreshold: 0.85,
		MaxToolResultChars: 4000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 4096, HTTPTimeoutSec: 60, MaxRetries: 2,
		RetryBackoffMs: 500, HistoryLimit: 20,
	},
	"deepseek-flash": deepseekFlashConfig,
	// deepseek-chat is the former name of deepseek-flash. Sites that set it keep the same tuned values.
	"deepseek-chat": deepseekFlashConfig,
	"deepseek-v4-pro": {
		MaxRounds: 15, TokenBudget: 120000, CompactionThreshold: 0.80,
		MaxToolResultChars: 4000, StallThreshold: 2, MaxToolErrors: 5,
		MaxTokensPerCall: 4096, HTTPTimeoutSec: 90, MaxRetries: 2,
		RetryBackoffMs: 1000, HistoryLimit: 20,
	},
}

// LoadAIConfig returns the effective AIConfig for the given model and site.
// Resolution order: DefaultAIConfig → model-specific defaults → site-level
// overrides from the secret store (keys prefixed with "ai.").
func LoadAIConfig(store *secret.Store, siteName, model string) AIConfig {
	cfg := DefaultAIConfig()

	// Apply model-specific defaults.
	if mc, ok := modelConfigs[model]; ok {
		cfg = mc
	}

	// Apply site-level overrides from the secret store.
	// Keys: ai.max_rounds, ai.token_budget, ai.max_tool_result_chars, etc.
	applyInt(store, siteName, "ai.max_rounds", &cfg.MaxRounds)
	applyInt(store, siteName, "ai.token_budget", &cfg.TokenBudget)
	applyFloat(store, siteName, "ai.compaction_threshold", &cfg.CompactionThreshold)
	applyInt(store, siteName, "ai.max_tool_result_chars", &cfg.MaxToolResultChars)
	applyInt(store, siteName, "ai.stall_threshold", &cfg.StallThreshold)
	applyInt(store, siteName, "ai.max_tool_errors", &cfg.MaxToolErrors)
	applyInt(store, siteName, "ai.max_tokens_per_call", &cfg.MaxTokensPerCall)
	applyInt(store, siteName, "ai.http_timeout_sec", &cfg.HTTPTimeoutSec)
	applyInt(store, siteName, "ai.max_retries", &cfg.MaxRetries)
	applyInt(store, siteName, "ai.retry_backoff_ms", &cfg.RetryBackoffMs)
	applyInt(store, siteName, "ai.history_limit", &cfg.HistoryLimit)

	return cfg
}

func applyInt(store *secret.Store, site, key string, dst *int) {
	v, err := store.Get(site, key)
	if err != nil || v == "" {
		return
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		*dst = n
	}
}

func applyFloat(store *secret.Store, site, key string, dst *float64) {
	v, err := store.Get(site, key)
	if err != nil || v == "" {
		return
	}
	if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f <= 1.0 {
		*dst = f
	}
}

// ---------------------------------------------------------------------------
// Provider resolution
// ---------------------------------------------------------------------------

// directProviders are the providers a site can key directly, in the order they are tried, with the default model of
// each.
var directProviders = []struct{ key, base, defaultModel string }{
	{"openai_api_key", "https://api.openai.com/v1", "gpt-4o"},
	{"deepseek_api_key", "https://api.deepseek.com", "deepseek-flash"},
	{"anthropic_api_key", "https://api.anthropic.com/v1", "claude-sonnet-4-6"},
}

// cloudGatewayPath is the Cloud route that relays AI completions, relative to the Cloud origin.
const cloudGatewayPath = "/internal/engine/ai"

// cloudGatewayURL reports whether the Engine is connected to Cloud and the gateway base URL. An explicit
// KORA_CLOUD_AI_GATEWAY_URL wins. Otherwise the gateway is the origin of KORA_ENGINE_CLOUD_IDENTITY_URL. A connected
// Engine whose identity URL is unusable has no gateway, and it still counts as connected.
func cloudGatewayURL() (gateway string, connected bool) {
	if explicit := strings.TrimRight(strings.TrimSpace(os.Getenv("KORA_CLOUD_AI_GATEWAY_URL")), "/"); explicit != "" {
		return explicit, true
	}
	identity := strings.TrimSpace(os.Getenv("KORA_ENGINE_CLOUD_IDENTITY_URL"))
	if identity == "" {
		return "", false
	}
	u, err := url.Parse(identity)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", true
	}
	return u.Scheme + "://" + u.Host + cloudGatewayPath, true
}

func resolveProvider(db *sql.DB, siteName, modelOverride string, dialect ...kdb.Dialect) (providerKey, apiKey, baseURL, model string) {
	// When the Engine is connected to Cloud, the external credential stays there. The Engine sends its completion
	// request to Cloud using a private service token. A site's own Secrets key is used only when Cloud is not
	// connected.
	if gatewayURL, connected := cloudGatewayURL(); connected {
		gatewayToken := envcompat.IntegrationToken()
		if gatewayURL == "" || gatewayToken == "" {
			return "", "", "", ""
		}
		gatewayModel := strings.TrimSpace(os.Getenv("KORA_CLOUD_AI_GATEWAY_MODEL"))
		if gatewayModel == "" {
			gatewayModel = "cloud-managed"
		}
		if modelOverride != "" {
			gatewayModel = modelOverride
		}
		return "kora_cloud", gatewayToken, gatewayURL, gatewayModel
	}

	store := secret.NewStore(db, dialect...)

	for _, p := range directProviders {
		if k, err := store.Get(siteName, p.key); err == nil && k != "" {
			m := p.defaultModel
			if modelOverride != "" {
				m = modelOverride
			}
			return p.key, k, p.base, m
		}
	}

	return "", "", "", ""
}

// ---------------------------------------------------------------------------
// AI provider HTTP call with retry
// ---------------------------------------------------------------------------

// Gateway attribution header names. Cloud reads them to record each model call against its site, channel, run and
// purpose.
const (
	headerKoraSite    = "X-Kora-Site"
	headerKoraChannel = "X-Kora-Channel"
	headerKoraRun     = "X-Kora-Run"
	headerKoraPurpose = "X-Kora-Purpose"
)

// gatewayPurposeChat is the purpose of a chat-loop model call.
const gatewayPurposeChat = "chat"

// gatewayHeadersFor returns the attribution headers for a model call. Only the Cloud gateway takes them, so a direct
// provider gets nil. An empty channel is the workspace, "web".
func gatewayHeadersFor(providerKey, site, channel, run string) map[string]string {
	if providerKey != "kora_cloud" {
		return nil
	}
	if channel == "" {
		channel = "web"
	}
	return map[string]string{
		headerKoraSite:    site,
		headerKoraChannel: channel,
		headerKoraRun:     run,
		headerKoraPurpose: gatewayPurposeChat,
	}
}

// isDeepSeekRequest reports whether a request goes to DeepSeek: to its API, or for a deepseek-* model (the Cloud
// gateway relays those to DeepSeek).
func isDeepSeekRequest(baseURL, model string) bool {
	return strings.Contains(baseURL, "deepseek.com") || strings.HasPrefix(model, "deepseek-")
}

// requestBody returns the body to send. A DeepSeek request has thinking disabled unless the body already sets it:
// deepseek-flash thinks by default, which adds reasoning tokens and latency. The caller's map is not changed.
func requestBody(body map[string]any, baseURL string) map[string]any {
	model, _ := body["model"].(string)
	if !isDeepSeekRequest(baseURL, model) {
		return body
	}
	if _, set := body["thinking"]; set {
		return body
	}
	out := maps.Clone(body)
	out["thinking"] = map[string]any{"type": "disabled"}
	return out
}

// gatewayRefusal is a Cloud gateway refusal of the request itself: the workspace is off, unknown or out of its token
// budget. The gateway answers 403 or 429 with {"error":{"code","message"}}. A refusal is never retried.
type gatewayRefusal struct {
	Status  int
	Code    string
	Message string
}

func (e *gatewayRefusal) Error() string {
	return fmt.Sprintf("AI gateway refused the request (%s): %s", e.Code, e.Message)
}

// gatewayRefusalCodes are the refusal codes the gateway sends on 403 or 429.
var gatewayRefusalCodes = map[string]bool{
	"ai.workspace_disabled": true,
	"ai.budget_exhausted":   true,
	"ai.unknown_workspace":  true,
}

// parseGatewayRefusal returns the refusal a gateway answer carries, or nil for any other answer. A plain 429 rate
// limit has no refusal code and stays retryable.
func parseGatewayRefusal(status int, body []byte) *gatewayRefusal {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return nil
	}
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil && gatewayRefusalCodes[envelope.Error.Code] {
		return &gatewayRefusal{Status: status, Code: envelope.Error.Code, Message: envelope.Error.Message}
	}
	return nil
}

func callAI(ctx context.Context, client *http.Client, call providerCall) (map[string]any, error) {
	jsonBody, _ := json.Marshal(requestBody(call.Body, call.BaseURL))
	req, err := http.NewRequestWithContext(ctx, "POST", call.BaseURL+"/chat/completions", bytes.NewReader(jsonBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+call.APIKey)
	for name, value := range call.Headers {
		req.Header.Set(name, value)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		if refusal := parseGatewayRefusal(resp.StatusCode, respBody); refusal != nil {
			return nil, refusal
		}
		return nil, fmt.Errorf("AI provider returned %d: %s", resp.StatusCode, string(respBody))
	}

	var result map[string]any
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("parsing AI response: %w", err)
	}
	return result, nil
}

// callContext is the context of a provider call: call.Ctx, or Background when none is set.
func callContext(call providerCall) context.Context {
	if call.Ctx == nil {
		return context.Background()
	}
	return call.Ctx
}

// sleepContext waits d, or returns the context's error when the context ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func newAIHTTPClient(timeoutSec int) *http.Client {
	return &http.Client{
		Timeout: time.Duration(timeoutSec) * time.Second,
	}
}

// providerReply is what a completed provider attempt reported: its usage and the model that answered. Model is
// empty when the provider did not name one.
type providerReply struct {
	Usage Usage
	Model string
}

// providerAttemptRecorder hears each provider attempt. The reply is the attempt's on a completed attempt and zero
// otherwise.
type providerAttemptRecorder func(attempt int, status string, latency time.Duration, reply providerReply, err error)

// providerCall is one provider request with its retry policy.
type providerCall struct {
	BaseURL string
	APIKey  string
	Body    map[string]any
	Config  AIConfig
	// Headers are extra request headers, the gateway attribution on a Cloud call. Nil for a direct provider.
	Headers map[string]string
	Record  providerAttemptRecorder
	// Ctx cancels the request and the retry backoff, so an interrupted turn stops at once. Nil means no cancel.
	Ctx context.Context
}

// callAIWithRetry calls the AI provider with exponential backoff on transient errors.
func callAIWithRetry(call providerCall) (map[string]any, error) {
	var lastErr error
	ctx := callContext(call)
	client := newAIHTTPClient(call.Config.HTTPTimeoutSec)
	for attempt := 0; attempt <= call.Config.MaxRetries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(call.Config.RetryBackoffMs) * time.Millisecond * time.Duration(math.Pow(2, float64(attempt-1)))
			slog.Info("Retrying AI call", "attempt", attempt, "backoff_ms", backoff.Milliseconds())
			// A cancelled turn skips the rest of the wait; its next call fails with the cancel, which is not retried.
			_ = sleepContext(ctx, backoff)
		}

		start := time.Now()
		result, err := callAI(ctx, client, call)
		if err == nil {
			if call.Record != nil {
				call.Record(attempt+1, "completed", time.Since(start), providerReply{Usage: parseUsage(result), Model: safeGetString(result, "model")}, nil)
			}
			return result, nil
		}

		if call.Record != nil {
			call.Record(attempt+1, "failed", time.Since(start), providerReply{}, err)
		}
		lastErr = err

		// Only retry on transient errors (429, 503, 502, 504).
		if !isTransientError(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("AI provider call failed after %d retries: %w", call.Config.MaxRetries, lastErr)
}

func isTransientError(err error) bool {
	if err == nil {
		return false
	}
	var refusal *gatewayRefusal
	if errors.As(err, &refusal) {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "429") ||
		strings.Contains(msg, "503") ||
		strings.Contains(msg, "502") ||
		strings.Contains(msg, "504")
}
