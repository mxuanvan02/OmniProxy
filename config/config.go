// Package config provides configuration management for Kiro API Proxy.
//
// This package handles persistent storage and retrieval of:
//   - Account credentials and authentication tokens
//   - Server settings (port, host, API keys)
//   - Usage statistics and metrics
//   - Thinking mode configuration for AI responses
//
// All configuration is stored in a JSON file with thread-safe access
// via read-write mutex protection.
package config

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// GenerateMachineId generates a UUID v4 format machine identifier.
// This ID is used to uniquely identify the proxy instance in Kiro API requests,
// helping with request tracking and rate limiting on the server side.
func GenerateMachineId() string {
	bytes := make([]byte, 16)
	rand.Read(bytes)
	bytes[6] = (bytes[6] & 0x0f) | 0x40 // version 4
	bytes[8] = (bytes[8] & 0x3f) | 0x80 // variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		bytes[0:4], bytes[4:6], bytes[6:8], bytes[8:10], bytes[10:16])
}

// CapabilityProbeResult records what happened when a capability endpoint was
// actually called against a provider. It exists because a provider catalog is
// aspirational: /v1/models may advertise an embedding model that has no channel
// behind it, and the endpoint path itself may return 404. "Advertised" and
// "verified" are therefore different claims and are stored separately.
type CapabilityProbeResult struct {
	// OK is true only when the upstream returned a 2xx response.
	OK bool `json:"ok"`
	// Status is the upstream HTTP status. Zero means the request never
	// produced a response (network/transport failure).
	Status int `json:"status,omitempty"`
	// Model is the catalog model ID used for the probe, when the endpoint
	// requires one.
	Model string `json:"model,omitempty"`
	// Detail is a truncated upstream error message, kept for diagnosis. It is
	// never populated with credentials.
	Detail string `json:"detail,omitempty"`
	// CheckedAt is the Unix second timestamp of the probe.
	CheckedAt int64 `json:"checkedAt,omitempty"`
	// LatencyMs is the observed round-trip time.
	LatencyMs int64 `json:"latencyMs,omitempty"`
	// Skipped is true when no request was ever sent upstream. This is a
	// distinct outcome from OK=false: a skipped probe carries no evidence
	// about the endpoint, while a failed probe does. Collapsing the two makes
	// a missing catalog look identical to a dead endpoint.
	Skipped bool `json:"skipped,omitempty"`
	// SkippedReason explains why no request was sent (no catalog, no matching
	// model, capability not probeable with a synthetic body, ...).
	SkippedReason string `json:"skippedReason,omitempty"`
}

// ExternalSubscription is one plan window on a new-api style gateway, as read
// from GET /api/subscription/self. The gateway returns every subscription the
// account has ever held, including long-expired ones, so the consumer filters
// on Status and NextResetTime before trusting a row.
//
// WindowMinutes is derived, not returned by upstream: it is the gap between
// LastResetTime and NextResetTime. Deriving it is what lets the UI label a
// window correctly ("5h" vs "7d") instead of assuming every plan is the 5-hour
// one — the same account was observed running a 18000s and a 604800s window at
// once. It is zero when either timestamp is missing, which marks the row as
// unusable for display rather than silently rendering a wrong label.
type ExternalSubscription struct {
	ID            int64   `json:"id"`
	PlanID        int     `json:"planId,omitempty"`
	Status        string  `json:"status,omitempty"` // active | expired | ...
	Source        string  `json:"source,omitempty"` // wallet | redemption | checkin
	UsedPercent   float64 `json:"usedPercent"`
	Unlimited     bool    `json:"unlimited,omitempty"`
	StartTime     int64   `json:"startTime,omitempty"`
	EndTime       int64   `json:"endTime,omitempty"` // when the plan itself expires
	LastResetTime int64   `json:"lastResetTime,omitempty"`
	NextResetTime int64   `json:"nextResetTime,omitempty"`
	WindowMinutes int     `json:"windowMinutes,omitempty"` // derived: (next-last)/60

	// Credit figures, joined from the gateway's plan catalog
	// (/api/subscription/plans) and its quota-per-USD rate (/api/status). The
	// subscription row itself only carries used_percent; the ceiling lives on the
	// plan, keyed by PlanID. CreditCeiling is the plan's total credit for one
	// window and CreditUsed is that ceiling scaled by used_percent, so the UI can
	// show "780 / 1000 credit" instead of a bare percentage.
	//
	// Both are zero when the plan is not in the catalog (an unlisted or expired
	// plan id), which the renderer reads as "ceiling unknown" and falls back to
	// the percentage bar rather than printing a fabricated total.
	CreditCeiling float64 `json:"creditCeiling,omitempty"`
	CreditUsed    float64 `json:"creditUsed,omitempty"`
	PlanTitle     string  `json:"planTitle,omitempty"`
	PlanPriceUSD  float64 `json:"planPriceUsd,omitempty"`
}

// Account represents a Kiro API account with authentication credentials and usage statistics.
type Account struct {
	// Basic identification
	ID       string `json:"id"`                 // Unique account identifier (UUID)
	Email    string `json:"email,omitempty"`    // User email address
	UserId   string `json:"userId,omitempty"`   // Kiro user ID
	Nickname string `json:"nickname,omitempty"` // Display name for admin panel

	// Authentication credentials
	AccessToken  string `json:"accessToken"`            // OAuth access token for API calls
	RefreshToken string `json:"refreshToken"`           // OAuth refresh token for token renewal
	ClientID     string `json:"clientId,omitempty"`     // OIDC client ID (for IdC auth)
	ClientSecret string `json:"clientSecret,omitempty"` // OIDC client secret (for IdC auth)
	AuthMethod   string `json:"authMethod"`             // Authentication method: "idc" (AWS IdC), "social" (GitHub/Google/SSO), "external_idp" (enterprise SSO), "external_openai", "codex", "agentrouter"
	Provider     string `json:"provider,omitempty"`     // Identity provider name (e.g., "BuilderId", "GitHub", "AgentRouter")
	// SourceID identifies the originating provider connection (for example a
	// 9router connection UUID). It is stable across imports and is preferred
	// over display names for deduplication.
	SourceID     string   `json:"sourceId,omitempty"`
	ProviderKind string   `json:"providerKind,omitempty"` // chat, search, image, unsupported
	Capabilities []string `json:"capabilities,omitempty"` // explicit service capabilities
	// DiscoveredCapabilities is derived from the provider's own /v1/models
	// catalog instead of a hard-coded provider name table. It is kept separate
	// from Capabilities on purpose: Capabilities participates in chat/service
	// pool partitioning, so writing discovered values into it would silently
	// move an OpenAI-compatible chat account into the service pool. Endpoint
	// routing consults both fields; pool partitioning still consults only
	// Capabilities.
	DiscoveredCapabilities []string `json:"discoveredCapabilities,omitempty"`
	// CapabilitiesDiscoveredAt records when the catalog classification last
	// ran (Unix seconds). Zero means never discovered.
	CapabilitiesDiscoveredAt int64 `json:"capabilitiesDiscoveredAt,omitempty"`
	// CapabilityProbes records the outcome of actually calling each capability
	// endpoint, keyed by capability ID. A provider catalog is an aspirational
	// list: a model can be listed with no channel behind it, and an endpoint
	// path may not be implemented at all. Discovery alone therefore cannot tell
	// "advertised" from "works", so probe results are stored separately.
	CapabilityProbes map[string]CapabilityProbeResult `json:"capabilityProbes,omitempty"`
	Region           string                           `json:"region"`               // AWS region for OIDC endpoints
	StartUrl         string                           `json:"startUrl,omitempty"`   // AWS SSO start URL
	ExpiresAt        int64                            `json:"expiresAt,omitempty"`  // Token expiration timestamp (Unix seconds)
	MachineId        string                           `json:"machineId,omitempty"`  // UUID machine identifier for request tracking
	ProfileArn       string                           `json:"profileArn,omitempty"` // CodeWhisperer/Kiro profile ARN for generation requests

	// TokenRefreshedAt records the last time the access token was refreshed
	// (via OAuth refresh-token flow). Used by the admin UI to show "last
	// refreshed" alongside token expiry. Zero when never refreshed.
	TokenRefreshedAt int64 `json:"tokenRefreshedAt,omitempty"`

	// Enterprise external IdP metadata (used when AuthMethod == "external_idp")
	TokenEndpoint string `json:"tokenEndpoint,omitempty"` // IdP token endpoint URL for refresh
	IssuerURL     string `json:"issuerUrl,omitempty"`     // IdP issuer URL (from OIDC discovery)
	Scopes        string `json:"scopes,omitempty"`        // OAuth scopes for IdP token requests

	// Per-account outbound proxy (falls back to global ProxyURL if empty)
	ProxyURL string `json:"proxyURL,omitempty"`

	// BaseURL is the upstream endpoint for external OpenAI-compatible providers
	// (AuthMethod == "external_openai"). The proxy forwards chat-completion
	// requests to {BaseURL}/v1/chat/completions using AccessToken as the
	// Bearer key. Empty for native Kiro/AWS accounts.
	BaseURL string `json:"baseUrl,omitempty"`

	// ChatPath overrides the upstream chat-completion path for this account.
	// Empty means the OpenAI default "/v1/chat/completions".
	//
	// It exists because some gateways serve a working OpenAI-shaped chat route
	// at a non-standard path while the canonical one is unreachable. Measured
	// on api.justwoker.icu (2026-09-06): POST /v1/chat/completions is answered
	// by a Cloudflare HTML 403 for every client fingerprint tried (Go, curl
	// h1/h2, openai-python headers), while POST /v1/completions returns a
	// normal chat.completion — same request body, same auth, same models,
	// including SSE streaming and OpenAI-style tool calls. The block is on the
	// path, not the credential, so a per-account path override recovers the
	// provider without weakening anything for the accounts that don't set it.
	ChatPath string `json:"chatPath,omitempty"`

	// ExternalHeaderProfile selects the HTTP identity used for this external
	// OpenAI-compatible provider. Empty keeps the SDK fingerprint; "curl" uses
	// minimal curl-shaped headers for providers that block that fingerprint.
	ExternalHeaderProfile string `json:"externalHeaderProfile,omitempty"`

	// ExternalAPIDialect selects the outbound OpenAI dialect for this external
	// account. Empty and "chat" both mean Chat Completions
	// ({BaseURL}/v1/chat/completions), which is what every external account used
	// before this field existed. "responses" routes the same payload through the
	// Responses API shape instead, which is required by gateways whose backend
	// only speaks Responses — for example a reseller of ChatGPT Codex
	// subscription capacity.
	//
	// It is opt-in per account because the external pool is heterogeneous: most
	// resale gateways serve chat only, so a global default would break accounts
	// the operator never touched.
	ExternalAPIDialect string `json:"externalApiDialect,omitempty"`

	// ResponsesPath overrides the upstream Responses path for this account.
	// Empty means the OpenAI default "/v1/responses".
	//
	// It exists for the same reason ChatPath does: a gateway whose Responses
	// route sits behind a prefix (Codex-style resellers commonly serve
	// ".../codex/responses" rather than "/v1/responses") would otherwise be
	// unreachable even though the dialect is correct.
	ResponsesPath string `json:"responsesPath,omitempty"`

	// AnthropicPath overrides the upstream Messages path for this account.
	// Empty means the Anthropic default "/v1/messages".
	//
	// It exists for the same reason ChatPath and ResponsesPath do: resale
	// gateways commonly nest the route ("/anthropic/v1/messages"), and the
	// dialect alone would leave those accounts unreachable.
	AnthropicPath string `json:"anthropicPath,omitempty"`

	// ModelMappings translates public model IDs to provider-specific IDs for
	// this account. Routing and usage continue to use the public ID; only the
	// outbound external-provider request is rewritten.
	ModelMappings map[string]string `json:"modelMappings,omitempty"`

	// AntigravityCodingFilter controls scrubbing of non-Antigravity coding-tool
	// names from the system prompt before it reaches Cloud Code Assist. Only the
	// Antigravity provider consults it. Empty or "off" disables it (the default);
	// "rewrite" replaces matched names with "Antigravity"; "block" rejects the
	// request when a name is found. Ignored for every other AuthMethod.
	AntigravityCodingFilter string `json:"antigravityCodingFilter,omitempty"`

	// AllowedModels restricts this account to an explicit set of public model
	// IDs. Empty preserves the legacy unrestricted behavior. The routing pool
	// enforces this before consulting the discovered upstream catalog, so a
	// cold-start or stale catalog cannot bypass an operator restriction.
	AllowedModels []string `json:"allowedModels"`
	// RestrictModels allows an empty allowlist to explicitly deny all models.
	RestrictModels bool `json:"restrictModels,omitempty"`

	// CacheControlPassthrough overrides the global
	// Settings.CacheControlPassthrough switch for this account only.
	// Tri-state: nil = inherit the global setting, true = always attach
	// Anthropic-style cache_control breakpoints, false = never attach them.
	//
	// Per-account granularity exists because the external pool spans many
	// unrelated gateways (gorouter, tabitoken, sotamodel, ...). Some honour
	// cache_control and reward it with real cache hits; others ignore it, and
	// a strict one may reject the unknown field outright. A single global flag
	// forces an all-or-nothing bet across every gateway at once, so this
	// override allows enabling one account, measuring real cachedTokens, and
	// only then widening the rollout.
	CacheControlPassthrough *bool `json:"cacheControlPassthrough,omitempty"`

	// ExternalUpstreamStream turns off the outbound stream request for one
	// external account. Empty (the default) keeps asking the upstream for a
	// stream, exactly as before this field existed; false sends stream:false
	// with Accept: application/json and lets the existing non-streaming
	// parsers replay the answer to the client as SSE.
	//
	// It exists because some resale gateways advertise a model, accept the
	// request, and then answer a streamed call with an SSE body that carries
	// only metadata — role/finish_reason/usage chunks and no text at all —
	// while the very same body without stream returns the completion
	// normally. Measured on api.justwoker.icu for claude-opus-4-8
	// (2026-10-03): stream:true → HTTP 200 with four chunks and an empty
	// content delta; stream:false → HTTP 200 with the text. Every retry
	// through the pool hit the same blank stream, so the account looked
	// unusable rather than merely degraded.
	//
	// Per-account rather than global for the same blast-radius reason as
	// CacheControlPassthrough: the external pool spans many independent
	// gateways, most of which stream correctly, and forcing all of them
	// through a buffered non-streaming path would remove incremental output
	// from accounts that never had the bug.
	ExternalUpstreamStream *bool `json:"externalUpstreamStream,omitempty"`

	// ChatGPTAccountID is the chatgpt_account_id extracted from the Codex
	// OAuth access token's JWT payload. Required for AuthMethod == "codex":
	// OpenAI's /v1/responses endpoint routes by this header
	// (chatgpt-account-id) when using a ChatGPT subscription login.
	ChatGPTAccountID string `json:"chatgptAccountId,omitempty"`

	// CodexBrowserProfileVerified records that OmniProxy has completed an
	// interactive OAuth login in the account-scoped Chrome profile and that
	// the resulting JWT belongs to this ChatGPT account. The profile itself is
	// stored beside config.json rather than inside this credential record.
	CodexBrowserProfileVerified  bool   `json:"codexBrowserProfileVerified,omitempty"`
	CodexBrowserProfileAccountID string `json:"codexBrowserProfileAccountId,omitempty"`

	// ---- Antigravity (Google Cloud Code Assist) ----
	// AuthMethod == "antigravity" only.
	//
	// GoogleProjectID is the cloudaicompanion project the Antigravity backend
	// bills a request against. It is resolved per account via
	// loadCodeAssist/onboardUser and must never be shared between accounts: a
	// project id belonging to another account is exactly the pattern Google's
	// enforcement treats as abuse.
	GoogleProjectID string `json:"googleProjectId,omitempty"`
	// GoogleSubject is the "sub" claim of the Google ID token. It is the only
	// stable per-account identifier (email can change) and is used to dedupe
	// repeated logins of the same Google account.
	GoogleSubject string `json:"googleSubject,omitempty"`
	// AntigravityTier is the Code Assist tier id reported by loadCodeAssist
	// (for example "FREE"), shown in the admin UI.
	AntigravityTier string `json:"antigravityTier,omitempty"`
	// AntigravityProjectCheckedAt records the last successful project
	// resolution (Unix seconds), so a restart does not re-run onboarding.
	AntigravityProjectCheckedAt int64 `json:"antigravityProjectCheckedAt,omitempty"`
	// AntigravityVerifyURL is the Google page this account's owner must open
	// before the backend will serve it. Set when a request is answered with
	// VALIDATION_REQUIRED and cleared on the next success. The API returns the
	// link inside the 403 body, so without storing it the admin UI could only
	// offer the operator a raw error dump: the URL is the sole action that
	// clears the state.
	AntigravityVerifyURL string `json:"antigravityVerifyUrl,omitempty"`

	// ---- Gommo AutoAI (media generation) ----
	// AuthMethod == "gommo" only.
	//
	// GommoDomain is the registered site the API keys a request to. Gommo sends
	// it as a body field on every call alongside access_token, and rejects the
	// request when it is missing, so it is part of the credential rather than an
	// optional setting.
	GommoDomain string `json:"gommoDomain,omitempty"`
	// GommoProjectID scopes generated media to a Gommo project. Empty means the
	// account's "default" project.
	GommoProjectID string `json:"gommoProjectId,omitempty"`
	// GommoCreditsAI mirrors balancesInfo.credits_ai from the account endpoint,
	// which is the balance the generative endpoints actually draw down.
	GommoCreditsAI float64 `json:"gommoCreditsAi,omitempty"`
	// GommoBalance and GommoCurrency mirror the cash balance shown in the UI.
	GommoBalance  float64 `json:"gommoBalance,omitempty"`
	GommoCurrency string  `json:"gommoCurrency,omitempty"`
	// GommoTTSModel and GommoVoiceID are the defaults used when an OpenAI-style
	// speech request names no Gommo equivalent. A voice id is mandatory upstream
	// and has no universal default, so a request without either is refused
	// rather than sent with a guessed value.
	GommoTTSModel string `json:"gommoTtsModel,omitempty"`
	GommoVoiceID  string `json:"gommoVoiceId,omitempty"`
	// GommoCreditsCheckedAt records the last successful balance read (Unix
	// seconds).
	GommoCreditsCheckedAt int64 `json:"gommoCreditsCheckedAt,omitempty"`

	// Priority weight for load balancing (higher = more requests)
	Weight int `json:"weight,omitempty"` // 0 or 1 = normal, 2+ = higher priority

	// Upstream Overages state (mirrored from AWS Q `setUserPreference` / `getUsageLimits`).
	// OverageStatus is the only switch that decides whether to keep dispatching once UsageLimit is reached.
	// Allowed values: "ENABLED", "DISABLED", "UNKNOWN" (or empty when not yet fetched).
	OverageStatus     string  `json:"overageStatus,omitempty"`
	OverageCapability string  `json:"overageCapability,omitempty"` // "OVERAGE_CAPABLE" / "NOT_OVERAGE_CAPABLE"
	OverageCap        float64 `json:"overageCap,omitempty"`        // Hard upper bound (USD)
	OverageRate       float64 `json:"overageRate,omitempty"`       // Per-invocation rate (USD)
	CurrentOverages   float64 `json:"currentOverages,omitempty"`   // Cumulative overage charges (USD)
	OverageCheckedAt  int64   `json:"overageCheckedAt,omitempty"`  // Last successful upstream sync (Unix seconds)

	// LegacyAllowOverage is kept for backward-compatible JSON loading only.
	// Pre-Overages-switch deployments persisted `allowOverage: true` to mean
	// "keep dispatching when quota is exhausted". On first load we migrate it
	// into OverageStatus="ENABLED" and zero this field so it does not get
	// re-emitted on future saves. Do not read this field elsewhere.
	LegacyAllowOverage bool `json:"allowOverage,omitempty"`

	// Account status
	Enabled   bool   `json:"enabled"`             // Whether account is active in the pool
	BanStatus string `json:"banStatus,omitempty"` // Status: "ACTIVE", "BANNED", "SUSPENDED", "DISABLED", "REAUTH_REQUIRED"
	BanReason string `json:"banReason,omitempty"` // Reason for ban/suspension
	BanTime   int64  `json:"banTime,omitempty"`   // Timestamp when ban was detected
	AddedAt   int64  `json:"addedAt,omitempty"`   // Timestamp when this account was added to OmniProxy
	// LegacyAddedAt accepts the former createdAt key, which was also used for
	// the OmniProxy add/import timestamp. loadLocked moves it to AddedAt.
	LegacyAddedAt int64 `json:"createdAt,omitempty"`

	// Subscription information
	SubscriptionType  string `json:"subscriptionType,omitempty"`  // Tier: FREE, PRO, PRO_PLUS, or POWER
	SubscriptionTitle string `json:"subscriptionTitle,omitempty"` // Human-readable subscription name
	DaysRemaining     int    `json:"daysRemaining,omitempty"`     // Days until subscription expires

	// Usage tracking
	UsageCurrent  float64 `json:"usageCurrent,omitempty"`  // Current period usage (credits)
	UsageLimit    float64 `json:"usageLimit,omitempty"`    // Maximum allowed usage per period
	UsagePercent  float64 `json:"usagePercent,omitempty"`  // Usage percentage (0.0-1.0)
	NextResetDate string  `json:"nextResetDate,omitempty"` // Date when usage resets (YYYY-MM-DD)
	LastRefresh   int64   `json:"lastRefresh,omitempty"`   // Last info refresh timestamp

	// Trial usage tracking
	TrialUsageCurrent float64 `json:"trialUsageCurrent,omitempty"` // Trial quota current usage
	TrialUsageLimit   float64 `json:"trialUsageLimit,omitempty"`   // Trial quota total limit
	TrialUsagePercent float64 `json:"trialUsagePercent,omitempty"` // Trial quota usage percentage (0.0-1.0)
	TrialStatus       string  `json:"trialStatus,omitempty"`       // Trial status: ACTIVE, EXPIRED, NONE
	TrialExpiresAt    int64   `json:"trialExpiresAt,omitempty"`    // Trial expiration timestamp (Unix seconds)

	// Runtime statistics (updated during operation)
	RequestCount                 int     `json:"requestCount,omitempty"`                 // Total requests processed
	ErrorCount                   int     `json:"errorCount,omitempty"`                   // Total errors encountered
	LastUsed                     int64   `json:"lastUsed,omitempty"`                     // Last request timestamp
	TotalTokens                  int     `json:"totalTokens,omitempty"`                  // Cumulative tokens processed
	CodexTokensSincePrimaryReset int     `json:"codexTokensSincePrimaryReset,omitempty"` // Tokens processed since the current Codex primary quota window began
	TotalCredits                 float64 `json:"totalCredits,omitempty"`                 // Cumulative credits consumed

	// Web Search service statistics. These counters are separate from the
	// model-request counters above because search providers expose different
	// quota/rate-limit semantics and do not consume model tokens.
	ServiceRequestCount       int    `json:"serviceRequestCount,omitempty"`
	ServiceErrorCount         int    `json:"serviceErrorCount,omitempty"`
	ServiceQuotaErrorCount    int    `json:"serviceQuotaErrorCount,omitempty"`
	ServiceLastUsed           int64  `json:"serviceLastUsed,omitempty"`
	ServiceLastStatus         int    `json:"serviceLastStatus,omitempty"`
	ServiceRateLimit          string `json:"serviceRateLimit,omitempty"`
	ServiceRateLimitRemaining string `json:"serviceRateLimitRemaining,omitempty"`
	ServiceRateLimitReset     string `json:"serviceRateLimitReset,omitempty"`
	ServiceRetryAfter         string `json:"serviceRetryAfter,omitempty"`
	ServiceUsageCheckedAt     int64  `json:"serviceUsageCheckedAt,omitempty"`

	// External provider credit balance (external_openai / agentrouter).
	// Populated by probing the provider's billing API with the account's
	// AccessToken (/api/me, /v1/me, or /v1/dashboard/billing/*), normalised to
	// USD so the admin UI can show remaining credits, usage, and request count
	// alongside native Kiro usage bars.
	ExtCreditLimit      float64 `json:"extCreditLimit,omitempty"`
	ExtCreditsRemaining float64 `json:"extCreditsRemaining,omitempty"`
	ExtCreditsUsed      float64 `json:"extCreditsUsed,omitempty"`
	ExtRequestsCount    int64   `json:"extRequestsCount,omitempty"`
	ExtTokensUsed       int64   `json:"extTokensUsed,omitempty"`
	ExtStatus           string  `json:"extStatus,omitempty"`
	ExtKeyMasked        string  `json:"extKeyMasked,omitempty"`
	ExtLastUsedAt       int64   `json:"extLastUsedAt,omitempty"`
	ExtCreditsCheckedAt int64   `json:"extCreditsCheckedAt,omitempty"`

	// ExtBillingLimitIsTotal records that this provider's
	// /v1/dashboard/billing/subscription reports hard_limit_usd as the key's
	// TOTAL quota, not its remaining balance.
	//
	// one-api/new-api answer that field with remain_quota/500000 — a balance
	// that shrinks as the key is spent — and the limit is derived as
	// remaining+used. Some forks instead answer a fixed ceiling. Reading a
	// ceiling as a balance doubles the derived limit (a spent 60/60 key renders
	// as 60/120, 50% used), which also keeps the pool routing to an account
	// that has no money left.
	//
	// Set automatically once a refresh observes hard_limit_usd standing still
	// while consumption rises, and settable by an operator who already knows
	// the dialect. Off by default so one-api semantics stay intact.
	ExtBillingLimitIsTotal bool `json:"extBillingLimitIsTotal,omitempty"`

	// Admin-API credentials for new-api style gateways (VSLLM among them). The
	// inference AccessToken (sk-…) cannot read account-level data; the console's
	// "System Access Token" plus the numeric user id can, via
	// GET /api/subscription/self and /api/user/rate_limit. Both are required:
	// new-api rejects a request whose New-Api-User header does not match the
	// logged-in user. Stored here (config.json is gitignored) so the background
	// refresh can poll plan windows without a separate credential store.
	ExtAdminToken  string `json:"extAdminToken,omitempty"`
	ExtAdminUserID int    `json:"extAdminUserId,omitempty"`

	// ExtSubscriptions caches the plan windows read from /api/subscription/self
	// so the admin UI can render each active subscription's used% and reset
	// time. One account legitimately runs several windows in parallel (a 5h
	// plan and a 7d plan), so this is a list, not a single number. Refreshed by
	// the background loop; a failed refresh keeps the previous snapshot rather
	// than blanking it.
	ExtSubscriptions   []ExternalSubscription `json:"extSubscriptions,omitempty"`
	ExtSubsCheckedAt   int64                  `json:"extSubsCheckedAt,omitempty"`
	ExtRateLimitWindow int                    `json:"extRateLimitWindowMinutes,omitempty"` // per-minute frequency cap level
	ExtRateLimitLevel  string                 `json:"extRateLimitLevel,omitempty"`         // e.g. "lv1"

	// ExtQuotaPerUnit caches the gateway's quota-per-USD rate from /api/status,
	// which is what converts a plan's total_amount (quota) into the "credit" the
	// console shows (1 credit = 1 US cent = quota/quota_per_unit*100). Cached so a
	// subscription refresh does not have to re-fetch /api/status every cycle, and
	// so a transient status failure still leaves the last known rate to size the
	// credit ceilings. Zero means "never read" and the renderer then falls back to
	// percentage-only bars.
	ExtQuotaPerUnit float64 `json:"extQuotaPerUnit,omitempty"`

	// Codex (ChatGPT subscription) usage tracking.
	// Populated from JWT claims at login/import and from x-codex-*
	// response headers on each request. AuthMethod == "codex" only.
	CodexPlanType             string `json:"codexPlanType,omitempty"`             // "free", "plus", "team", "pro"
	CodexActiveLimit          string `json:"codexActiveLimit,omitempty"`          // "premium", "standard"
	CodexEmail                string `json:"codexEmail,omitempty"`                // email from JWT profile
	CodexName                 string `json:"codexName,omitempty"`                 // display name from JWT
	CodexPrimaryUsedPercent   int    `json:"codexPrimaryUsedPercent,omitempty"`   // 0-100
	CodexSecondaryUsedPercent int    `json:"codexSecondaryUsedPercent,omitempty"` // 0-100
	CodexPrimaryWindowMinutes int    `json:"codexPrimaryWindowMinutes,omitempty"` // rolling window (e.g. 10080 = 7d)
	CodexPrimaryResetAt       int64  `json:"codexPrimaryResetAt,omitempty"`       // Unix seconds
	// CodexPrimaryWindowTokensInitialized prevents a migration backfill from
	// treating a later primary reset as if all historical tokens were current.
	CodexPrimaryWindowTokensInitialized bool  `json:"codexPrimaryWindowTokensInitialized,omitempty"`
	CodexSecondaryResetAt               int64 `json:"codexSecondaryResetAt,omitempty"`      // Unix seconds
	CodexCreditsBalance                 int   `json:"codexCreditsBalance,omitempty"`        // purchased credits remaining
	CodexCreditsUnlimited               bool  `json:"codexCreditsUnlimited,omitempty"`      // unlimited credits flag
	CodexCreditsKnown                   bool  `json:"codexCreditsKnown,omitempty"`          // true when upstream sent x-codex-credits-* headers (pay-as-you-go); false for ChatGPT Plus subscription (no credit balance)
	CodexResetCreditsAvailable          int   `json:"codexResetCreditsAvailable,omitempty"` // bank-reset credits available (from wham/usage rate_limit_reset_credits.available_count)
	// CodexResetRedeemID holds the redeem_request_id of a bank-reset consume
	// attempt that did not return a conclusive answer (network error, timeout,
	// non-200). The upstream dedupes on this id, so reusing it on retry makes
	// the operation idempotent instead of burning a second credit. Cleared on
	// any conclusive outcome (reset / no_credit / explicit upstream failure).
	CodexResetRedeemID  string `json:"codexResetRedeemId,omitempty"`
	CodexUsageCheckedAt int64  `json:"codexUsageCheckedAt,omitempty"` // last header capture timestamp
	ImageModel          string `json:"imageModel,omitempty"`          // model used by image-generation tests/requests
	CodexImageModel     string `json:"codexImageModel,omitempty"`     // model used with the Codex image_generation tool

	// ContentBlockEvasion records legacy opt-in state for a payload that the
	// upstream rejected with a content/sensitive-words verdict, with the
	// offending term split by a zero-width character so the provider's raw
	// substring scan no longer matches while the text still reads identically
	// to the model.
	//
	// Content-block recovery is currently restricted to AgentRouter accounts by
	// the proxy policy; this field is retained for config compatibility.
	ContentBlockEvasion bool `json:"contentBlockEvasion,omitempty"`
}

const codexPrimaryWindowTolerance = 5 * time.Minute

// CodexUsageUpdate describes a primary quota-window transition observed in
// Codex response headers. A primary reset is only real when its deadline
// advances to a new valid window, not when different upstream nodes disagree
// on the reset timestamp by a few seconds.
type CodexUsageUpdate struct {
	PrimaryWindowChanged         bool
	PrimaryWindowReset           bool
	BootstrapCurrentWindowTokens bool
	PrimaryResetAt               int64
}

// PromptFilterRule defines a single custom prompt sanitization rule.
// Type can be: "regex" (regexp find/replace within prompt) or
// "lines-containing" (remove lines containing the match substring).
type PromptFilterRule struct {
	ID      string `json:"id"`                // Unique rule identifier
	Name    string `json:"name"`              // Human-readable rule name
	Type    string `json:"type"`              // "regex" or "lines-containing"
	Match   string `json:"match"`             // Pattern to match (regex pattern or substring)
	Replace string `json:"replace,omitempty"` // Replacement string (only for regex; empty = delete match)
	Enabled bool   `json:"enabled"`           // Whether this rule is active
}

// AdaptiveModelProfile supplies operator measurements used by omni-auto.
// Omitted values fall back to conservative model-family estimates.
type AdaptiveModelProfile struct {
	Quality   float64 `json:"quality,omitempty"`   // 0-100 relative quality score
	LatencyMs int     `json:"latencyMs,omitempty"` // expected time to first useful output
}

// AdaptiveRoutingConfig defines the deterministic omni-auto policy. Route keys
// are category.tier (for example coding.strong); values are ordered candidate
// model or combo names. The objective ranks viable candidates without another
// LLM call, so routing itself adds no network cost.
type AdaptiveRoutingConfig struct {
	Enabled      bool                            `json:"enabled,omitempty"`
	ShadowMode   bool                            `json:"shadowMode,omitempty"`
	VirtualModel string                          `json:"virtualModel,omitempty"`
	Objective    string                          `json:"objective,omitempty"` // balanced | cost | performance | quality
	DefaultRoute []string                        `json:"defaultRoute,omitempty"`
	Routes       map[string][]string             `json:"routes,omitempty"`
	Profiles     map[string]AdaptiveModelProfile `json:"profiles,omitempty"`
}

// ApiKeyEntry represents a single API key with optional usage limits and counters.
// Limits with value 0 are treated as "no limit". Counters are cumulative and never reset
// automatically; operators can use the admin endpoint to manually reset them.
type ApiKeyEntry struct {
	ID         string `json:"id"`                 // Unique identifier (UUID)
	Name       string `json:"name,omitempty"`     // Human-readable label
	Key        string `json:"key"`                // The actual key value clients send
	Enabled    bool   `json:"enabled"`            // Whether this key may authenticate
	Migrated   bool   `json:"migrated,omitempty"` // True if migrated from legacy single ApiKey field
	CreatedAt  int64  `json:"createdAt"`          // Creation timestamp (Unix seconds)
	LastUsedAt int64  `json:"lastUsedAt,omitempty"`

	// Limits (0 = unlimited)
	TokenLimit  int64   `json:"tokenLimit,omitempty"`
	CreditLimit float64 `json:"creditLimit,omitempty"`

	// Cumulative usage (never auto-reset)
	TokensUsed    int64   `json:"tokensUsed,omitempty"`
	CreditsUsed   float64 `json:"creditsUsed,omitempty"`
	RequestsCount int64   `json:"requestsCount,omitempty"`

	// LastError records the most recent request failure attributed to this key.
	// It is cleared after a successful request and is intentionally limited to a
	// short, sanitized message by RecordApiKeyError.
	LastErrorAt int64  `json:"lastErrorAt,omitempty"`
	LastError   string `json:"lastError,omitempty"`
	ErrorCount  int64  `json:"errorCount,omitempty"`
}

// CustomModelEntry defines a custom model injected into the IDE UI model catalog (e.g. Antigravity).
type CustomModelEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Target      string `json:"target,omitempty"`
	Enabled     bool   `json:"enabled"`
	Index       int    `json:"index,omitempty"`
}

// Config represents the global application configuration.
type Config struct {
	// Server settings
	Password      string        `json:"password"`          // Admin panel password
	Port          int           `json:"port"`              // HTTP server port (default: 8080)
	Host          string        `json:"host"`              // HTTP server bind address (default: 0.0.0.0)
	ApiKey        string        `json:"apiKey,omitempty"`  // [Deprecated] Legacy single API key, migrated into ApiKeys on first load
	RequireApiKey bool          `json:"requireApiKey"`     // [Deprecated] Whether to enforce API key validation; with multi-key support, len(ApiKeys)>0 implicitly enforces auth
	ApiKeys       []ApiKeyEntry `json:"apiKeys,omitempty"` // Multiple API keys, each with independent quota
	KiroVersion   string        `json:"kiroVersion,omitempty"`
	SystemVersion string        `json:"systemVersion,omitempty"`
	NodeVersion   string        `json:"nodeVersion,omitempty"`
	Accounts      []Account     `json:"accounts"` // Registered Kiro accounts
	CustomModels  []CustomModelEntry `json:"customModels,omitempty"` // Injected custom models for IDE UI dropdown

	// Thinking mode configuration for extended reasoning output
	ThinkingSuffix       string `json:"thinkingSuffix,omitempty"`       // Model suffix to trigger thinking mode (default: "-thinking")
	OpenAIThinkingFormat string `json:"openaiThinkingFormat,omitempty"` // OpenAI output format: "reasoning_content", "thinking", or "think"
	ClaudeThinkingFormat string `json:"claudeThinkingFormat,omitempty"` // Claude output format: "reasoning_content", "thinking", or "think"

	// Endpoint configuration: "auto", "kiro", "codewhisperer", or "amazonq"
	PreferredEndpoint string `json:"preferredEndpoint,omitempty"`

	// EndpointFallback controls whether to try other endpoints when the preferred one fails.
	// Defaults to true. Set to false to only use the preferred endpoint.
	EndpointFallback *bool `json:"endpointFallback,omitempty"`

	// ClaudeSolFallback is retained for config-file compatibility. Model
	// fallback is owned by the downstream agent; OmniProxy never changes a
	// normal request's model implicitly.
	ClaudeSolFallback *bool `json:"claudeSolFallback,omitempty"`

	// AllowOverUsage allows accounts to continue serving requests even when their
	// usage quota has been exhausted. When enabled, the pool will not skip accounts
	// solely because usageCurrent >= usageLimit.
	AllowOverUsage bool `json:"allowOverUsage,omitempty"`

	// CacheControlPassthrough forwards Anthropic-style cache_control breakpoints
	// to external OpenAI-compatible providers that support prompt caching
	// (e.g. Anthropic via OpenAI-compatible gateways). Default false — only
	// enable after confirming the upstream provider honours cache_control,
	// otherwise the field is ignored or rejected. Native Kiro/Codex paths
	// are unaffected (Kiro does not accept cache_control).
	CacheControlPassthrough bool `json:"cacheControlPassthrough,omitempty"`

	// CacheDiagnostics emits one structured log line per request describing the
	// prompt-cache routing decision: the cache key, the conversation id, whether
	// the sticky account was reused, and the upstream-reported cached-token
	// count. Off by default because it logs on the hot path of every request.
	//
	// It exists because prompt-cache misses are otherwise invisible: the usage
	// store records the resulting cachedTokens but not *why* a turn missed, so
	// there is no way to distinguish "upstream does not cache" from "the routing
	// key changed between turns and the affinity was lost". Only hashes and
	// counters are logged, never prompt content.
	CacheDiagnostics bool `json:"cacheDiagnostics,omitempty"`

	// PromptCacheFamilyAware switches prompt caching from the historical
	// family-blind behaviour to one that picks the protocol from the model's
	// family: cache_control blocks for Anthropic, a prompt_cache_key on the
	// body for OpenAI, nothing at all for the families that anchor their own
	// static prefix.
	//
	// Default false on purpose. The old behaviour is not wrong — it just sends
	// an Anthropic-only field to every family, which every non-Anthropic
	// upstream silently ignores. Turning this on changes what goes on the wire
	// for every external account at once, so it stays opt-in until an operator
	// has confirmed the change on one account.
	PromptCacheFamilyAware bool `json:"promptCacheFamilyAware,omitempty"`

	// Proxy configuration: optional outbound proxy for Kiro API requests
	// Format: "socks5://host:port", "socks5://user:pass@host:port",
	//         "http://host:port",  "http://user:pass@host:port"
	// Leave empty to connect directly.
	ProxyURL string `json:"proxyURL,omitempty"`

	// Kiro API HTTP timeout. Can be overridden by API_TIMEOUT_MS env var.
	// Default: 900000 (15 minutes). Matches the CLI's API_TIMEOUT_MS convention.
	KiroApiTimeoutMs int `json:"apiTimeoutMs"`

	// Stream idle timeout: max seconds without any data from upstream after
	// the HTTP 200 response headers arrive. When exceeded, the connection is
	// killed and the request rotates to another account (TTFB + per-chunk idle
	// deadline). Default: 900s. Env override: STREAM_IDLE_TIMEOUT_SECONDS.
	// Set to 0 to disable (falls back to the overall KiroApiTimeoutMs).
	StreamIdleTimeoutSeconds int `json:"streamIdleTimeoutSeconds"`

	// Response header timeout: max seconds to wait for the upstream's HTTP
	// response headers. Gateways that buffer the whole completion before
	// answering (measured on apikey.click 2026-09-10: headers at 63-66s for a
	// reasoning model) exceed a short deadline even though the request is
	// healthy, so this must stay above single-request inference latency.
	// Default: 300s. Env override: RESPONSE_HEADER_TIMEOUT_SECONDS.
	// Set to 0 to disable (the overall KiroApiTimeoutMs and the stream idle
	// reader still bound the request).
	ResponseHeaderTimeoutSeconds int `json:"responseHeaderTimeoutSeconds"`

	// SanitizeClaudeCodePrompt is kept for backward-compatible JSON loading only.
	// Migrated to FilterClaudeCode on first load. Do not use directly.
	SanitizeClaudeCodePrompt bool `json:"sanitizeClaudeCodePrompt,omitempty"`

	// FilterClaudeCode detects the Claude Code CLI built-in system prompt and replaces it
	// with a compact backend-only prompt, reducing token usage significantly.
	FilterClaudeCode bool `json:"filterClaudeCode,omitempty"`

	// FilterEnvNoise strips environment metadata lines from system prompts:
	// git status, recent commits, environment sections, fast_mode_info tags, etc.
	FilterEnvNoise bool `json:"filterEnvNoise,omitempty"`

	// FilterStripBoundaries removes --- SYSTEM PROMPT --- / --- END SYSTEM PROMPT --- markers.
	FilterStripBoundaries bool `json:"filterStripBoundaries,omitempty"`

	// PromptFilterRules is a list of user-defined prompt sanitization rules (regex or line-filter).
	PromptFilterRules []PromptFilterRule `json:"promptFilterRules,omitempty"`

	// LogLevel controls verbosity of application logs.

	// Combos is the list of user-defined sequential model fallback chains.
	Combos []ComboEntry `json:"combos,omitempty"`

	// AdaptiveRouting powers the opt-in virtual model (default: omni-auto).
	// It is inert unless Enabled is true and never rewrites explicitly named
	// models, preserving historical routing for every existing client.
	AdaptiveRouting AdaptiveRoutingConfig `json:"adaptiveRouting,omitempty"`

	// ExtraModels are model IDs advertised in /v1/models even when the
	// upstream Kiro account doesn't list them. The proxy's chat-completions
	// path passes any "claude-*" name through to upstream, so models like
	// "claude-sonnet-5" or "claude-opus-4.8" may be routable without
	// appearing in the upstream model cache. Listing them here keeps
	// /v1/models consistent with what the proxy actually accepts, so
	// downstream agents (e.g. Hermes) don't auto-correct them away.
	ExtraModels []string `json:"extraModels,omitempty"`

	// ModelFallbacks is an ordered list of models to serve when the requested
	// model has no healthy account AND no same-family deploy variant either —
	// the cross-family rescue for a request the pool never served (e.g. a
	// Claude name advertised via ExtraModels on a Qwen-only pool). The first
	// entry an eligible account can answer with wins; an empty list disables
	// the rescue and preserves the historical "No available accounts" 503.
	// Typically the pool's main model, so a mis-pinned sub-agent still runs.
	ModelFallbacks []string `json:"modelFallbacks,omitempty"`

	// PublishDiscoveredModels advertises the account-discovered model cache in
	// the default /v1/models response — the same set ?catalog=all exposes.
	// Off by default so conservative clients keep the canonical catalog;
	// enable it when a downstream picker (e.g. Hermes) validates every model
	// against the live listing and must see what the pool actually serves.
	PublishDiscoveredModels bool `json:"publishDiscoveredModels,omitempty"`

	// ComboStrategy is the global default strategy: "fallback" or "round-robin".
	ComboStrategy string `json:"comboStrategy,omitempty"`

	// ComboStickyRoundRobinLimit controls how many requests use the same model
	// before rotating in round-robin mode. Default 1 (rotate every request).
	ComboStickyRoundRobinLimit int `json:"comboStickyRoundRobinLimit,omitempty"`

	// Accepted values: "debug", "info", "warn", "error". Defaults to "info".
	// Can be overridden by the LOG_LEVEL environment variable.
	LogLevel string `json:"logLevel,omitempty"`

	// Global statistics (persisted across restarts)
	TotalRequests   int     `json:"totalRequests,omitempty"`   // Total API requests received
	SuccessRequests int     `json:"successRequests,omitempty"` // Successful requests count
	FailedRequests  int     `json:"failedRequests,omitempty"`  // Failed requests count
	TotalTokens     int     `json:"totalTokens,omitempty"`     // Total tokens processed
	TotalCredits    float64 `json:"totalCredits,omitempty"`    // Total credits consumed

	// KVSettings stores arbitrary key-value settings (compression, headroom, caveman, etc.)
	// Keys use camelCase. Bool values are stored as bool, strings as string.
	KVSettings map[string]interface{} `json:"kvSettings,omitempty"`
}

// AccountInfo contains account metadata retrieved from Kiro API.
// Used for updating subscription and usage information.
type AccountInfo struct {
	Email             string
	UserId            string
	SubscriptionType  string
	SubscriptionTitle string
	DaysRemaining     int
	UsageCurrent      float64
	UsageLimit        float64
	UsagePercent      float64
	NextResetDate     string
	LastRefresh       int64
	TrialUsageCurrent float64
	TrialUsageLimit   float64
	TrialUsagePercent float64
	TrialStatus       string
	TrialExpiresAt    int64
}

// Version current version. Loaded from version.json at startup via init().
var Version string

var (
	cfg     *Config
	cfgLock sync.RWMutex
	cfgPath string

	// saveBaseline tracks the runtime fields as they were last loaded or
	// successfully saved. It lets a stats/token save from a stale in-memory
	// snapshot preserve a newer value written to disk by another process.
	saveBaseline        configSaveBaseline
	extraModelsExplicit bool
)

type configSaveBaseline struct {
	apiTimeoutMs                 int
	streamIdleTimeoutSeconds     int
	responseHeaderTimeoutSeconds int
	extraModels                  []string
	initialized                  bool
}

const (
	// Claude Code tasks can legitimately spend several minutes between stream
	// chunks while the upstream model is reasoning or executing tools.
	defaultKiroApiTimeoutMs      = 900_000
	defaultStreamIdleTimeoutSecs = 900
	// Buffering gateways answer with headers only after the whole completion
	// is ready, so the header wait must exceed single-request inference
	// latency rather than typical TTFB.
	defaultResponseHeaderTimeoutSecs = 300
)

// Init initializes the configuration system with the specified file path.
// If the file doesn't exist, a default configuration is created.
func Init(path string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	// Cancel any coalesced save still queued against the PREVIOUS path before
	// repointing. saveLoop is a process-global goroutine that sleeps
	// coalescedSaveDelay between the schedule and the write; without this, an
	// orphaned save from one test (or one config lifetime) fires after the next
	// Init and writes into the new directory — in tests, a t.TempDir() being
	// removed, which fails cleanup with "directory not empty". Removing the
	// queued token and clearing the flag makes the sleeper's FlushPendingSave a
	// no-op when it wakes; persist the outstanding counters to the old path
	// first so a legitimate re-Init does not drop them.
	select {
	case <-saveRequests:
	default:
	}
	if pendingSave.Swap(false) && cfgPath != "" {
		_ = saveLocked()
	}
	cfgPath = path
	return loadLocked()
}

// init auto-loads version from version.json in the working directory.
func init() {
	data, err := os.ReadFile("version.json")
	if err != nil {
		return
	}
	var v struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return
	}
	if v.Version != "" {
		Version = v.Version
	}
}

func Load() error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	return loadLocked()
}

// generatedPassword holds a first-run/replacement admin password so the caller
// can print it exactly once. Read it with TakeGeneratedPassword.
var generatedPassword string

// randomPassword returns 24 bytes of crypto/rand as URL-safe base64.
func randomPassword() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failing is fatal for an auth secret; refuse to fall back
		// to anything guessable.
		panic("config: crypto/rand unavailable: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// isWeakPassword reports whether p may not be used as an admin password. A
// blank password authorises every admin request (the comparison is against ""),
// and "changeme" is the published default. Trimmed first, so " " is blank and
// not a one-space secret that ensurePasswordLocked would then refuse to repair.
func isWeakPassword(p string) bool {
	p = strings.TrimSpace(p)
	return p == "" || strings.EqualFold(p, "changeme")
}

// TakeGeneratedPassword returns a freshly generated admin password once and
// clears it, so it is printed to the operator exactly one time and never
// logged again.
func TakeGeneratedPassword() string {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	p := generatedPassword
	generatedPassword = ""
	return p
}

// ensurePasswordLocked replaces an absent or well-known default admin password
// with a random one. An empty password authorises every admin request (the
// comparison is against ""), and "changeme" is published in the README, so
// neither may survive a load. Caller must hold cfgLock.
func ensurePasswordLocked() bool {
	if !isWeakPassword(cfg.Password) {
		return false
	}
	cfg.Password = randomPassword()
	generatedPassword = cfg.Password
	return true
}

// loadLocked loads cfg from cfgPath. Caller must hold cfgLock.
func loadLocked() error {
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			// Create default configuration. Binds to loopback: the admin API
			// exposes every stored upstream OAuth token, so a fresh install must
			// not be reachable from the LAN. Containers opt back in by setting
			// host to 0.0.0.0 (docker-compose ships that).
			cfg = &Config{
				Password:                     "",
				Port:                         8080,
				Host:                         "127.0.0.1",
				RequireApiKey:                false,
				Accounts:                     []Account{},
				KiroApiTimeoutMs:             defaultKiroApiTimeoutMs,
				StreamIdleTimeoutSeconds:     defaultStreamIdleTimeoutSecs,
				ResponseHeaderTimeoutSeconds: defaultResponseHeaderTimeoutSecs,
				ExtraModels:                  []string{},
			}
			saveBaseline = configSaveBaseline{
				apiTimeoutMs:                 cfg.KiroApiTimeoutMs,
				streamIdleTimeoutSeconds:     cfg.StreamIdleTimeoutSeconds,
				responseHeaderTimeoutSeconds: cfg.ResponseHeaderTimeoutSeconds,
				extraModels:                  append([]string(nil), cfg.ExtraModels...),
				initialized:                  true,
			}
			extraModelsExplicit = false
			ensurePasswordLocked()
			return saveLocked()
		}
		return err
	}

	var c Config
	if err := json.Unmarshal(data, &c); err != nil {
		return err
	}
	cfg = &c
	// Restore plaintext credentials in memory. Legacy plaintext values pass
	// through unchanged and are encrypted on the next save.
	decryptAccountCredentials()
	saveBaseline = configSaveBaseline{
		apiTimeoutMs:                 c.KiroApiTimeoutMs,
		streamIdleTimeoutSeconds:     c.StreamIdleTimeoutSeconds,
		responseHeaderTimeoutSeconds: c.ResponseHeaderTimeoutSeconds,
		extraModels:                  append([]string(nil), c.ExtraModels...),
		initialized:                  true,
	}
	extraModelsExplicit = false
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawFields); err != nil {
		return err
	}
	configMigrated := false
	// Validate and normalize adaptive routing on startup as well as through the
	// admin API. Only touch the policy when the field exists in the source file,
	// so legacy configs do not gain an inert adaptiveRouting block merely by
	// being loaded.
	if _, present := rawFields["adaptiveRouting"]; present {
		normalized, changed, normalizeErr := normalizeAdaptiveRouting(cfg.AdaptiveRouting)
		if normalizeErr != nil {
			return fmt.Errorf("invalid adaptiveRouting: %w", normalizeErr)
		}
		cfg.AdaptiveRouting = normalized
		if changed {
			configMigrated = true
		}
	}
	// Older running configurations omitted these fields because they were
	// introduced after the original 5-minute/60-second defaults. Populate only
	// missing fields so an explicit stream timeout of 0 remains meaningful.
	if _, present := rawFields["apiTimeoutMs"]; !present || cfg.KiroApiTimeoutMs <= 0 {
		cfg.KiroApiTimeoutMs = defaultKiroApiTimeoutMs
		configMigrated = true
	}
	if _, present := rawFields["streamIdleTimeoutSeconds"]; !present {
		cfg.StreamIdleTimeoutSeconds = defaultStreamIdleTimeoutSecs
		configMigrated = true
	}
	if _, present := rawFields["responseHeaderTimeoutSeconds"]; !present {
		cfg.ResponseHeaderTimeoutSeconds = defaultResponseHeaderTimeoutSecs
		configMigrated = true
	}
	// Migration: if a legacy single ApiKey is present and the new ApiKeys list is empty,
	// promote it into the new structure. The migrated entry inherits the legacy
	// RequireApiKey state — if the legacy deployment was public (RequireApiKey=false),
	// we mark the entry disabled so it doesn't accidentally start enforcing auth.
	// Operators can flip it on later from the admin UI. The legacy field is kept
	// for backward compatibility when reading older config files.
	if cfg.ApiKey != "" && len(cfg.ApiKeys) == 0 {
		cfg.ApiKeys = append(cfg.ApiKeys, ApiKeyEntry{
			ID:        newUUID(),
			Name:      "legacy",
			Key:       cfg.ApiKey,
			Enabled:   cfg.RequireApiKey,
			Migrated:  true,
			CreatedAt: time.Now().Unix(),
		})
		configMigrated = true
	}

	// Migration: per-account AllowOverage → OverageStatus.
	// Pre-Overages-switch deployments stored `allowOverage: true` to mean "keep
	// dispatching when quota is exhausted". The new model reads OverageStatus
	// from the upstream AWS Q switch instead. To avoid silently disabling
	// previously-allowed accounts on first launch, treat allowOverage=true as
	// OverageStatus="ENABLED" (operators can refresh from AWS later). The
	// legacy field is then cleared so future saves don't re-emit it.
	overageMigrated := false
	addedAtMigrated := false
	for i := range cfg.Accounts {
		if cfg.Accounts[i].AddedAt == 0 && cfg.Accounts[i].LegacyAddedAt > 0 {
			cfg.Accounts[i].AddedAt = cfg.Accounts[i].LegacyAddedAt
			addedAtMigrated = true
		}
		if cfg.Accounts[i].LegacyAddedAt != 0 {
			cfg.Accounts[i].LegacyAddedAt = 0
			addedAtMigrated = true
		}
		if cfg.Accounts[i].LegacyAllowOverage {
			if cfg.Accounts[i].OverageStatus == "" {
				cfg.Accounts[i].OverageStatus = "ENABLED"
			}
			cfg.Accounts[i].LegacyAllowOverage = false
			overageMigrated = true
		}
		// Antigravity is an OAuth provider, not an external API key; its accounts
		// were once created with region "external" and carried that stale label.
		// Normalize on load so the dashboard groups them under Antigravity. The
		// field is only a display label — routing keys off AuthMethod.
		if cfg.Accounts[i].AuthMethod == "antigravity" && cfg.Accounts[i].Region != "antigravity" {
			cfg.Accounts[i].Region = "antigravity"
			addedAtMigrated = true
		}
	}
	if overageMigrated || addedAtMigrated {
		configMigrated = true
	}
	if ensurePasswordLocked() {
		configMigrated = true
	}
	if configMigrated {
		if err := saveLocked(); err != nil {
			return err
		}
	}
	return nil
}

func hasModelID(models []string, wanted string) bool {
	for _, model := range models {
		if strings.EqualFold(strings.TrimSpace(model), wanted) {
			return true
		}
	}
	return false
}

// saveLocked persists cfg to disk. Caller MUST already hold cfgLock.
// This is identical to Save() (which does not take the lock either) but is named
// distinctly so call sites that already hold cfgLock are explicit about it.
func saveLocked() error {
	return Save()
}

// newUUID returns a UUID v4 string. Defined here to avoid pulling extra deps in this file.
func newUUID() string {
	return GenerateMachineId()
}

// coalescedSaveDelay is how long a scheduled save waits for further mutations
// before writing. Every Save serializes the whole config, re-reads the file to
// merge newer runtime fields, then writes+fsyncs a temp file and renames it —
// cost proportional to the config size, not to the change. Per-request counters
// mutate on every chat turn, so writing each one individually made that cost a
// per-request tax under the config write lock. Batching them means one write per
// window regardless of request rate; the window is short enough that an
// unexpected process death loses at most a couple of seconds of counters, which
// are cumulative statistics rather than credentials.
const coalescedSaveDelay = 2 * time.Second

var (
	pendingSave  atomic.Bool
	saveRequests = make(chan struct{}, 1)
	saveLoopOnce sync.Once
)

// scheduleSave marks cfg dirty and asks the background writer to persist it
// within coalescedSaveDelay. Use it only for high-frequency, non-credential
// state (per-account usage counters). Anything a restart must not lose —
// tokens, account records, settings — must keep calling Save directly.
//
// Callers must hold cfgLock: the in-memory mutation and the dirty flag have to
// become visible together, otherwise a flush racing between them writes the old
// value and clears the flag.
func scheduleSave() {
	pendingSave.Store(true)
	saveLoopOnce.Do(func() { go saveLoop() })
	select {
	case saveRequests <- struct{}{}:
	default:
		// A save is already queued; it will pick up this mutation too.
	}
}

func saveLoop() {
	for range saveRequests {
		time.Sleep(coalescedSaveDelay)
		_ = FlushPendingSave()
	}
}

// FlushPendingSave writes cfg to disk when a coalesced save is outstanding, and
// is a no-op otherwise. Call it on shutdown so the final counters are not lost,
// and from tests that need to observe scheduled writes on disk.
func FlushPendingSave() error {
	if !pendingSave.Swap(false) {
		return nil
	}
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if err := Save(); err != nil {
		// Keep the config marked dirty so the next window retries instead of
		// silently dropping the counters this write was carrying.
		pendingSave.Store(true)
		return err
	}
	return nil
}

// DataDir returns the directory holding config.json, which is also where
// derived runtime state belongs (logs, captures, learned-term stores).
//
// Callers outside this package cannot reach cfgPath, and hardcoding "data/"
// elsewhere would break as soon as CONFIG_PATH points somewhere else — which
// it does under launchd, where the working directory is not the repo.
// Returns "" before Init, so callers must treat an empty result as
// "persistence unavailable" rather than writing to the process CWD.
func DataDir() string {
	if cfgPath == "" {
		return ""
	}
	return filepath.Dir(cfgPath)
}

// Save persists the current configuration to the JSON file.
// Uses indented formatting for human readability.
func Save() error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data, err = preserveNewerRuntimeFields(data)
	if err != nil {
		return err
	}
	// Encrypt credentials last, after every merge, so no plaintext value can
	// reach the temp file. In-memory cfg stays plaintext by design.
	data, err = encryptSensitiveFields(data, filepath.Dir(cfgPath))
	if err != nil {
		return err
	}

	dir := filepath.Dir(cfgPath)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(cfgPath)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, cfgPath); err != nil {
		return err
	}
	saveBaseline = configSaveBaseline{
		apiTimeoutMs:                 cfg.KiroApiTimeoutMs,
		streamIdleTimeoutSeconds:     cfg.StreamIdleTimeoutSeconds,
		responseHeaderTimeoutSeconds: cfg.ResponseHeaderTimeoutSeconds,
		extraModels:                  append([]string(nil), cfg.ExtraModels...),
		initialized:                  true,
	}
	extraModelsExplicit = false
	// Rename is atomic on the same filesystem. Sync the directory as well so
	// a completed token rotation survives an abrupt host/process failure.
	if runtime.GOOS != "windows" {
		dirFile, err := os.Open(dir)
		if err == nil {
			err = dirFile.Sync()
			closeErr := dirFile.Close()
			// macOS does not support fsync on directory descriptors. The rename
			// remains atomic there; do not turn a successful save into an error.
			if err != nil && !errors.Is(err, syscall.EINVAL) {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
	return nil
}

// preserveNewerRuntimeFields protects settings that are commonly overwritten
// by background stats writers holding an old config snapshot. Only fields
// unchanged locally since the last load/save are eligible for this merge; an
// explicit local update therefore keeps its normal last-write-wins behavior.
func preserveNewerRuntimeFields(data []byte) ([]byte, error) {
	if cfg == nil || cfgPath == "" || !saveBaseline.initialized {
		return data, nil
	}

	diskData, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return data, nil
		}
		return nil, err
	}
	var diskFields map[string]json.RawMessage
	if err := json.Unmarshal(diskData, &diskFields); err != nil {
		return data, nil
	}
	var outputFields map[string]json.RawMessage
	if err := json.Unmarshal(data, &outputFields); err != nil {
		return nil, err
	}

	if cfg.KiroApiTimeoutMs == saveBaseline.apiTimeoutMs {
		if value, ok := validPersistedInt(diskFields["apiTimeoutMs"], false); ok && value != cfg.KiroApiTimeoutMs {
			outputFields["apiTimeoutMs"] = diskFields["apiTimeoutMs"]
		}
	}
	if cfg.StreamIdleTimeoutSeconds == saveBaseline.streamIdleTimeoutSeconds {
		if value, ok := validPersistedInt(diskFields["streamIdleTimeoutSeconds"], true); ok && value != cfg.StreamIdleTimeoutSeconds {
			outputFields["streamIdleTimeoutSeconds"] = diskFields["streamIdleTimeoutSeconds"]
		}
	}
	if cfg.ResponseHeaderTimeoutSeconds == saveBaseline.responseHeaderTimeoutSeconds {
		if value, ok := validPersistedInt(diskFields["responseHeaderTimeoutSeconds"], true); ok && value != cfg.ResponseHeaderTimeoutSeconds {
			outputFields["responseHeaderTimeoutSeconds"] = diskFields["responseHeaderTimeoutSeconds"]
		}
	}
	if !extraModelsExplicit && stringSlicesEqual(cfg.ExtraModels, saveBaseline.extraModels) {
		if models, ok := validPersistedModels(diskFields["extraModels"]); ok && !stringSlicesEqual(models, cfg.ExtraModels) {
			outputFields["extraModels"] = diskFields["extraModels"]
		}
	}

	return json.MarshalIndent(outputFields, "", "  ")
}

func validPersistedInt(raw json.RawMessage, allowZero bool) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil || (!allowZero && value <= 0) || (allowZero && value < 0) {
		return 0, false
	}
	return value, true
}

func validPersistedModels(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	var models []string
	if err := json.Unmarshal(raw, &models); err != nil {
		return nil, false
	}
	return models, true
}

func stringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// SetPassword updates the admin password.
// Primarily used for environment variable override in containerized deployments.
// A blank or published-default value is refused: it would re-open the
// authorise-everything hole that ensurePasswordLocked closes at load.
func SetPassword(password string) error {
	if isWeakPassword(password) {
		return ErrWeakPassword
	}
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.Password = password
	return nil
}

// GetConfigDir returns the directory containing the config JSON file.
// Useful for sibling state (e.g. stored Responses, caches) that should live
// alongside the configuration file.
func GetConfigDir() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfgPath == "" {
		return "."
	}
	dir := cfgPath
	for i := len(dir) - 1; i >= 0; i-- {
		if dir[i] == '/' || dir[i] == '\\' {
			return dir[:i]
		}
	}
	return "."
}

func Get() *Config {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg
}

// ─── KVSettings helpers (compression, headroom, caveman, etc.) ──────────────

// GetBoolSetting reads a bool from KVSettings, returning fallback if missing.
func GetBoolSetting(key string, fallback bool) bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil || cfg.KVSettings == nil {
		return fallback
	}
	v, ok := cfg.KVSettings[key]
	if !ok {
		return fallback
	}
	switch b := v.(type) {
	case bool:
		return b
	default:
		return fallback
	}
}

// GetStringSetting reads a string from KVSettings, returning fallback if missing.
func GetStringSetting(key, fallback string) string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil || cfg.KVSettings == nil {
		return fallback
	}
	v, ok := cfg.KVSettings[key]
	if !ok {
		return fallback
	}
	switch s := v.(type) {
	case string:
		return s
	default:
		return fallback
	}
}

// SetBoolSetting stores a bool in KVSettings and persists.
// No-op when config is not initialised (e.g. unit tests that bypass Init).
func SetBoolSetting(key string, val bool) {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if cfg == nil {
		return
	}
	if cfg.KVSettings == nil {
		cfg.KVSettings = make(map[string]interface{})
	}
	cfg.KVSettings[key] = val
	_ = saveLocked()
}

// SetStringSetting stores a string in KVSettings and persists.
// No-op when config is not initialised (e.g. unit tests that bypass Init).
func SetStringSetting(key, val string) {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if cfg == nil {
		return
	}
	if cfg.KVSettings == nil {
		cfg.KVSettings = make(map[string]interface{})
	}
	cfg.KVSettings[key] = val
	_ = saveLocked()
}

func GetPassword() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg.Password
}

func GetPort() int {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg.Port == 0 {
		return 8080
	}
	return cfg.Port
}

func GetHost() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg.Host == "" {
		return "127.0.0.1"
	}
	return cfg.Host
}

func GetAccounts() []Account {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return nil
	}
	accounts := make([]Account, len(cfg.Accounts))
	copy(accounts, cfg.Accounts)
	return accounts
}

func DefaultCustomModels() []CustomModelEntry {
	return []CustomModelEntry{
		{Target: "qwen3.8-max", DisplayName: "Qwen 3.8 Max (OmniProxy)", Enabled: true, Index: 0},
		{Target: "qwen3.7-plus", DisplayName: "Qwen 3.7 Plus (OmniProxy)", Enabled: true, Index: 1},
		{Target: "deepseek-v4.1-flash-1017", DisplayName: "DeepSeek V3 (OmniProxy)", Enabled: true, Index: 2},
		{Target: "glm-4", DisplayName: "GLM-4 (OmniProxy)", Enabled: true, Index: 3},
		{Target: "MiniMax-M3", DisplayName: "MiniMax M3 (OmniProxy)", Enabled: true, Index: 4},
	}
}

func GetCustomModels() []CustomModelEntry {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil || len(cfg.CustomModels) == 0 {
		return DefaultCustomModels()
	}
	models := make([]CustomModelEntry, len(cfg.CustomModels))
	copy(models, cfg.CustomModels)
	return models
}

func SetCustomModels(models []CustomModelEntry) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if cfg == nil {
		return fmt.Errorf("config not loaded")
	}
	cfg.CustomModels = models
	return saveLocked()
}

func GetEnabledAccounts() []Account {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	var accounts []Account
	for _, a := range cfg.Accounts {
		if a.Enabled {
			accounts = append(accounts, a)
		}
	}
	return accounts
}

// FindAccountByProfileArn searches for an existing account with the given profile ARN.
// Returns nil when profileArn is empty or no match is found (OmniRoute dedup parity).
func FindAccountByProfileArn(profileArn string) *Account {
	if profileArn == "" {
		return nil
	}
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	for _, a := range cfg.Accounts {
		if a.ProfileArn == profileArn {
			return &a
		}
	}
	return nil
}

// FindAccountByProfileArnAndEmail searches for an account matching BOTH the
// profile ARN and email. Used for external_idp (Azure AD) accounts where every
// user in the same AWS org shares one Q Developer profile ARN, so profileArn
// alone is not a unique identity — matching the per-user email/sub as well
// prevents a new login from clobbering a different user's account.
// Returns nil when either field is empty or no match is found.
func FindAccountByProfileArnAndEmail(profileArn, email string) *Account {
	if profileArn == "" || email == "" {
		return nil
	}
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	for _, a := range cfg.Accounts {
		if a.ProfileArn == profileArn && a.Email == email {
			return &a
		}
	}
	return nil
}

// FindAccountByEmail searches for an existing account by email.
// Returns nil when email is empty or no match is found.
func FindAccountByEmail(email string) *Account {
	if email == "" {
		return nil
	}
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	for _, a := range cfg.Accounts {
		if a.Email == email {
			return &a
		}
	}
	return nil
}

func AddAccount(account Account) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if account.AddedAt == 0 {
		account.AddedAt = time.Now().Unix()
	}
	cfg.Accounts = append(cfg.Accounts, account)
	return Save()
}

func UpdateAccount(id string, account Account) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			// AddedAt is set only when the account enters OmniProxy. Runtime
			// refreshes commonly submit a partial/stale account copy, so retain
			// the recorded add timestamp when that copy has no value.
			if account.AddedAt == 0 {
				account.AddedAt = a.AddedAt
			}
			cfg.Accounts[i] = account
			return Save()
		}
	}
	return nil
}

// UpdateAccountPreservingCredentials updates runtime metadata from a possibly
// stale account snapshot without overwriting credentials refreshed by another
// goroutine. Explicit login/import and admin credential edits must continue to
// use UpdateAccount instead.
func UpdateAccountPreservingCredentials(id string, account Account) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, current := range cfg.Accounts {
		if current.ID != id {
			continue
		}
		account.AccessToken = current.AccessToken
		account.RefreshToken = current.RefreshToken
		account.ExpiresAt = current.ExpiresAt
		account.TokenRefreshedAt = current.TokenRefreshedAt
		if account.AddedAt == 0 {
			account.AddedAt = current.AddedAt
		}
		cfg.Accounts[i] = account
		return Save()
	}
	return nil
}

// UpdateAccountOverageStatus persists the cached upstream overage status fields.
// Called after a successful setUserPreference or getUsageLimits round-trip.
func UpdateAccountOverageStatus(id, status, capability string, cap, rate, current float64, checkedAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			if status != "" {
				cfg.Accounts[i].OverageStatus = status
			}
			if capability != "" {
				cfg.Accounts[i].OverageCapability = capability
			}
			cfg.Accounts[i].OverageCap = cap
			cfg.Accounts[i].OverageRate = rate
			cfg.Accounts[i].CurrentOverages = current
			if checkedAt > 0 {
				cfg.Accounts[i].OverageCheckedAt = checkedAt
			}
			return Save()
		}
	}
	return nil
}

// SetAccountExternalAPIDialect records which outbound dialect an account's
// gateway turned out to speak. Written as a single field rather than through an
// account snapshot because the value is learned at request time, under
// concurrency, and a snapshot would carry fields another goroutine is editing
// at that moment. Skips the write when the value is unchanged, so learning
// costs one config write per account rather than one per request.
func SetAccountExternalAPIDialect(id, dialect string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			if cfg.Accounts[i].ExternalAPIDialect == dialect {
				return nil
			}
			cfg.Accounts[i].ExternalAPIDialect = dialect
			return Save()
		}
	}
	return nil
}

// SetAccountExtBillingLimitIsTotal records which way this provider's
// hard_limit_usd should be read. Kept separate from UpdateAccountExternalCredits
// because the finding is a property of the provider's dialect, not of any one
// credit snapshot: it must survive refreshes that carry no new evidence.
func SetAccountExtBillingLimitIsTotal(id string, isTotal bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			if cfg.Accounts[i].ExtBillingLimitIsTotal == isTotal {
				return nil
			}
			cfg.Accounts[i].ExtBillingLimitIsTotal = isTotal
			return Save()
		}
	}
	return nil
}

// UpdateAccountExternalCredits persists the external provider's /api/me credit
// snapshot onto the account. Called after a successful fetchExternalProviderCredits.
func UpdateAccountExternalCredits(id string, creditLimit, creditsRemaining, creditsUsed float64,
	requestsCount, tokensUsed int64, status, keyMasked string, lastUsedAt, checkedAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].ExtCreditLimit = creditLimit
			cfg.Accounts[i].ExtCreditsRemaining = creditsRemaining
			cfg.Accounts[i].ExtCreditsUsed = creditsUsed
			cfg.Accounts[i].ExtRequestsCount = requestsCount
			cfg.Accounts[i].ExtTokensUsed = tokensUsed
			if status != "" {
				cfg.Accounts[i].ExtStatus = status
			}
			if keyMasked != "" {
				cfg.Accounts[i].ExtKeyMasked = keyMasked
			}
			if lastUsedAt > 0 {
				cfg.Accounts[i].ExtLastUsedAt = lastUsedAt
			}
			if checkedAt > 0 {
				cfg.Accounts[i].ExtCreditsCheckedAt = checkedAt
			}
			return Save()
		}
	}
	return nil
}

// UpdateAccountExternalSubscriptions persists the plan windows read from the
// gateway's admin API, plus the time they were read.
//
// Only called after a SUCCESSFUL fetch. A failed refresh must not reach here:
// writing an empty list would erase the last good snapshot, and the admin UI
// would then show a plan as absent rather than as stale. The caller keeps the
// old value by simply not calling this.
func UpdateAccountExternalSubscriptions(id string, subs []ExternalSubscription, quotaPerUnit float64, checkedAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].ExtSubscriptions = subs
			// Only advance the cached rate on a positive reading; a zero means
			// "could not read this cycle", and keeping the last known rate is
			// better than blanking the credit ceilings on a transient failure.
			if quotaPerUnit > 0 {
				cfg.Accounts[i].ExtQuotaPerUnit = quotaPerUnit
			}
			if checkedAt > 0 {
				cfg.Accounts[i].ExtSubsCheckedAt = checkedAt
			}
			return Save()
		}
	}
	return nil
}

// SetAccountExternalAdminCreds records the console "System Access Token" and
// the numeric user id that the gateway's admin API requires. Both are needed:
// new-api rejects a request whose New-Api-User header does not match the
// logged-in user, so a token alone is never enough.
func SetAccountExternalAdminCreds(id, adminToken string, adminUserID int) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].ExtAdminToken = adminToken
			cfg.Accounts[i].ExtAdminUserID = adminUserID
			return Save()
		}
	}
	return nil
}

// SetAccountEnabled toggles the enabled state of an account and persists the change.
// Used to disable accounts whose refresh token has been revoked (401 Bad credentials)
// so subsequent requests skip them automatically.
func SetAccountEnabled(id string, enabled bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].Enabled = enabled
			if !enabled {
				cfg.Accounts[i].BanStatus = "DISABLED"
				cfg.Accounts[i].BanTime = time.Now().Unix()
			}
			return Save()
		}
	}
	return nil
}

// SetAccountBanStatus marks an account as banned/disabled with a reason.
// Reason is recorded so operators can see why the account was auto-disabled.
func SetAccountBanStatus(id, status, reason string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].BanStatus = status
			cfg.Accounts[i].BanReason = reason
			cfg.Accounts[i].BanTime = time.Now().Unix()
			if status == "BANNED" || status == "DISABLED" || status == "REAUTH_REQUIRED" {
				cfg.Accounts[i].Enabled = false
			}
			return Save()
		}
	}
	return nil
}

// SetAntigravityVerifyURL persists the Google verification page an Antigravity
// account's owner has to open, or clears it when url is empty. It never touches
// Enabled or BanStatus: an unverified account is intact and still has valid
// credentials, so it must not be switched off the way a banned one is.
func SetAntigravityVerifyURL(id, url string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			if cfg.Accounts[i].AntigravityVerifyURL == url {
				return nil
			}
			cfg.Accounts[i].AntigravityVerifyURL = url
			return Save()
		}
	}
	return nil
}

func UpdateAccountProfileArn(id, profileArn string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].ProfileArn = profileArn
			return Save()
		}
	}
	return nil
}

// UpdateAccountChatGPTAccountID persists a refreshed chatgpt_account_id onto
// a Codex-subscription account. The account_id is extracted from each new
// access-token JWT and may rotate if OpenAI re-issues the user's account.
func UpdateAccountChatGPTAccountID(id, accountID string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].ChatGPTAccountID = accountID
			return Save()
		}
	}
	return nil
}

// UpdateAccountAntigravityProject persists the cloudaicompanion project that
// loadCodeAssist / onboardUser resolved for an Antigravity account. The project
// is per-account and must be discovered rather than assumed: sending another
// account's project id is how requests end up attributed to a project the
// caller has no access to.
func UpdateAccountAntigravityProject(id, projectID, tier string, checkedAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID != id {
			continue
		}
		if projectID != "" {
			cfg.Accounts[i].GoogleProjectID = projectID
		}
		if tier != "" {
			cfg.Accounts[i].AntigravityTier = tier
		}
		cfg.Accounts[i].AntigravityProjectCheckedAt = checkedAt
		return Save()
	}
	return nil
}

// UpdateAccountGommoBalances persists the balances reported by Gommo's account
// endpoint. credits_ai is the balance the generative endpoints draw down, so it
// is tracked separately from the cash balance shown in the UI.
func UpdateAccountGommoBalances(id string, creditsAI, balance float64, currency string, checkedAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID != id {
			continue
		}
		cfg.Accounts[i].GommoCreditsAI = creditsAI
		cfg.Accounts[i].GommoBalance = balance
		if currency != "" {
			cfg.Accounts[i].GommoCurrency = currency
		}
		cfg.Accounts[i].GommoCreditsCheckedAt = checkedAt
		return Save()
	}
	return nil
}

// UpdateAccountGommoCredits persists only the credits_ai balance, which the
// generative endpoints return alongside their own result. It is separate from
// UpdateAccountGommoBalances because those responses carry no cash balance or
// currency, and writing zeros for them would discard what the account endpoint
// already reported.
func UpdateAccountGommoCredits(id string, creditsAI float64, checkedAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID != id {
			continue
		}
		cfg.Accounts[i].GommoCreditsAI = creditsAI
		cfg.Accounts[i].GommoCreditsCheckedAt = checkedAt
		return Save()
	}
	return nil
}

// UpdateAccountCodexUsage stores Codex rate-limit / usage headers captured
// from the upstream /v1/responses response. Called after every Codex request.
// creditsKnown reports whether the upstream actually sent x-codex-credits-*
// headers: when false (ChatGPT Plus subscription, no pay-as-you-go balance),
// the credits fields are left untouched so the UI can distinguish "no credit
// info" from "0 credits remaining".
func UpdateAccountCodexUsage(id string, planType, activeLimit string,
	primaryPct, secondaryPct, primaryWindow int,
	primaryResetAt, secondaryResetAt int64,
	creditsBalance int, creditsUnlimited bool, creditsKnown bool) (CodexUsageUpdate, error) {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			update := CodexUsageUpdate{PrimaryResetAt: a.CodexPrimaryResetAt}
			if primaryResetAt > 0 && a.CodexPrimaryResetAt == 0 {
				// First usable deadline for this account since the proxy started.
				// It establishes the canonical deadline used by async stats writes.
				cfg.Accounts[i].CodexPrimaryResetAt = primaryResetAt
				update.PrimaryWindowChanged = true
				update.PrimaryResetAt = primaryResetAt
			} else if codexPrimaryWindowReset(a.CodexPrimaryResetAt, primaryResetAt, primaryWindow, time.Now()) {
				cfg.Accounts[i].CodexTokensSincePrimaryReset = 0
				cfg.Accounts[i].CodexPrimaryResetAt = primaryResetAt
				cfg.Accounts[i].CodexPrimaryWindowTokensInitialized = true
				update.PrimaryWindowChanged = true
				update.PrimaryWindowReset = true
				update.PrimaryResetAt = primaryResetAt
			}

			// The token-window counter was introduced after existing accounts had
			// already received traffic. If the account entered OmniProxy during
			// this same primary window, every cumulative token belongs to it.
			if !update.PrimaryWindowReset &&
				!cfg.Accounts[i].CodexPrimaryWindowTokensInitialized &&
				cfg.Accounts[i].TotalTokens > 0 &&
				accountAddedAtCodexPrimaryWindowStart(
					cfg.Accounts[i].AddedAt,
					update.PrimaryResetAt,
					primaryWindow,
				) {
				cfg.Accounts[i].CodexTokensSincePrimaryReset = cfg.Accounts[i].TotalTokens
				cfg.Accounts[i].CodexPrimaryWindowTokensInitialized = true
				update.BootstrapCurrentWindowTokens = true
			}
			cfg.Accounts[i].CodexPlanType = planType
			cfg.Accounts[i].CodexActiveLimit = activeLimit
			cfg.Accounts[i].CodexPrimaryUsedPercent = primaryPct
			cfg.Accounts[i].CodexSecondaryUsedPercent = secondaryPct
			cfg.Accounts[i].CodexPrimaryWindowMinutes = primaryWindow
			// Keep the canonical deadline stable inside one window. Upstream
			// nodes can report it a few seconds apart, which must not look like
			// a new weekly reset or invalidate queued stats writes.
			cfg.Accounts[i].CodexSecondaryResetAt = secondaryResetAt
			if creditsKnown {
				cfg.Accounts[i].CodexCreditsBalance = creditsBalance
				cfg.Accounts[i].CodexCreditsUnlimited = creditsUnlimited
				cfg.Accounts[i].CodexCreditsKnown = true
			} else {
				cfg.Accounts[i].CodexCreditsKnown = false
			}
			cfg.Accounts[i].CodexUsageCheckedAt = time.Now().Unix()
			return update, Save()
		}
	}
	return CodexUsageUpdate{}, nil
}

func codexPrimaryWindowReset(previousResetAt, nextResetAt int64, windowMinutes int, now time.Time) bool {
	if previousResetAt <= 0 || nextResetAt <= 0 || windowMinutes <= 0 {
		return false
	}

	// Different upstream nodes can report the same deadline a few seconds
	// apart. Keep the canonical deadline until a meaningful new window begins.
	if nextResetAt <= previousResetAt+int64(codexPrimaryWindowTolerance/time.Second) {
		return false
	}

	window := time.Duration(windowMinutes) * time.Minute
	nextRemaining := time.Unix(nextResetAt, 0).Sub(now)
	// The first request after an upstream reset may arrive well after the
	// window opened. It still belongs to the new window as long as its reported
	// deadline remains inside one configured Primary window from now.
	return nextRemaining > 0 && nextRemaining <= window+codexPrimaryWindowTolerance
}

func accountAddedAtCodexPrimaryWindowStart(addedAt, resetAt int64, windowMinutes int) bool {
	if addedAt <= 0 || resetAt <= 0 || windowMinutes <= 0 {
		return false
	}

	windowStart := resetAt - int64(time.Duration(windowMinutes)*time.Minute/time.Second)
	return addedAt >= windowStart-int64(codexPrimaryWindowTolerance/time.Second) &&
		addedAt <= windowStart+int64(codexPrimaryWindowTolerance/time.Second)
}

// UpdateAccountCodexProfile stores JWT-extracted profile fields (email, name,
// plan_type) for a Codex account. Called at OAuth login / import time.
func UpdateAccountCodexProfile(id, email, name, planType string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].CodexEmail = email
			cfg.Accounts[i].CodexName = name
			cfg.Accounts[i].CodexPlanType = planType
			return Save()
		}
	}
	return nil
}

func DeleteAccount(id string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts = append(cfg.Accounts[:i], cfg.Accounts[i+1:]...)
			return Save()
		}
	}
	return nil
}

func UpdateAccountToken(id, accessToken, refreshToken string, expiresAt int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].AccessToken = accessToken
			if refreshToken != "" {
				cfg.Accounts[i].RefreshToken = refreshToken
			}
			cfg.Accounts[i].ExpiresAt = expiresAt
			cfg.Accounts[i].TokenRefreshedAt = time.Now().Unix()
			return Save()
		}
	}
	return nil
}

// UpdateAccountBanStatus persists only the ban/enable fields. Bulk refresh runs
// one goroutine per account over a snapshot taken before the pass started, so
// writing the whole record back would reset any counter a live request bumped
// through UpdateAccountStats in the meantime.
func UpdateAccountBanStatus(id, banStatus, banReason string, banTime int64, enabled bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].BanStatus = banStatus
			cfg.Accounts[i].BanReason = banReason
			cfg.Accounts[i].BanTime = banTime
			cfg.Accounts[i].Enabled = enabled
			return saveLocked()
		}
	}
	return nil
}

func GetApiKey() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg.ApiKey
}

func IsApiKeyRequired() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg.RequireApiKey
}

// ErrWeakPassword is returned when a caller tries to set a published default or
// blank admin password. Blank authorises every admin request; "changeme" ships
// in the README.
var ErrWeakPassword = errors.New("admin password must not be blank or \"changeme\"")

// validatePassword rejects the known-bad admin passwords, deferring the rule
// itself to isWeakPassword so there is one definition. An empty string means
// "leave unchanged" at the UpdateSettings* call sites, so it is not an error
// there — but " " is, because it would otherwise be stored as a secret that
// isWeakPassword later reads as blank and ensurePasswordLocked cannot repair.
func validatePassword(password string) error {
	if password == "" {
		return nil
	}
	if isWeakPassword(password) {
		return ErrWeakPassword
	}
	return nil
}

func UpdateSettings(apiKey string, requireApiKey bool, password string) error {
	if err := validatePassword(password); err != nil {
		return err
	}
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.ApiKey = apiKey
	cfg.RequireApiKey = requireApiKey
	if password != "" {
		cfg.Password = password
	}
	return Save()
}

func UpdateSettingsPatch(apiKey *string, requireApiKey *bool, password string) error {
	if err := validatePassword(password); err != nil {
		return err
	}
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if apiKey != nil {
		cfg.ApiKey = *apiKey
	}
	if requireApiKey != nil {
		cfg.RequireApiKey = *requireApiKey
	}
	if password != "" {
		cfg.Password = password
	}
	return Save()
}

func UpdateStats(totalReq, successReq, failedReq, totalTokens int, totalCredits float64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.TotalRequests = totalReq
	cfg.SuccessRequests = successReq
	cfg.FailedRequests = failedReq
	cfg.TotalTokens = totalTokens
	cfg.TotalCredits = totalCredits
	return Save()
}

func GetStats() (int, int, int, int, float64) {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg.TotalRequests, cfg.SuccessRequests, cfg.FailedRequests, cfg.TotalTokens, cfg.TotalCredits
}

func UpdateAccountStats(id string, requestCount, errorCount, totalTokens, codexTokensSincePrimaryReset int, codexPrimaryResetAt int64, totalCredits float64, lastUsed int64) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			cfg.Accounts[i].RequestCount = requestCount
			cfg.Accounts[i].ErrorCount = errorCount
			cfg.Accounts[i].TotalTokens = totalTokens
			// A queued stats write from a prior Codex quota window must not
			// restore its token count after the upstream has reset the window.
			if codexPrimaryResetAt == cfg.Accounts[i].CodexPrimaryResetAt {
				cfg.Accounts[i].CodexTokensSincePrimaryReset = codexTokensSincePrimaryReset
			}
			cfg.Accounts[i].TotalCredits = totalCredits
			cfg.Accounts[i].LastUsed = lastUsed
			// Coalesced: this runs once per chat turn, and these are cumulative
			// counters rather than credentials. See scheduleSave.
			scheduleSave()
			return nil
		}
	}
	return nil
}

// UpdateAccountServiceStats persists one Web Search upstream attempt and the
// rate-limit snapshot returned by that upstream. Empty headers are retained
// from the previous snapshot because many providers omit some fields.
func UpdateAccountServiceStats(id string, status int, isError, isQuotaError bool, headers map[string]string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, account := range cfg.Accounts {
		if account.ID != id {
			continue
		}
		cfg.Accounts[i].ServiceRequestCount++
		if isError {
			cfg.Accounts[i].ServiceErrorCount++
		}
		if isQuotaError {
			cfg.Accounts[i].ServiceQuotaErrorCount++
		}
		cfg.Accounts[i].ServiceLastUsed = time.Now().Unix()
		cfg.Accounts[i].ServiceLastStatus = status
		cfg.Accounts[i].ServiceUsageCheckedAt = time.Now().Unix()
		if headers != nil {
			if value := headers["limit"]; value != "" {
				cfg.Accounts[i].ServiceRateLimit = value
			}
			if value := headers["remaining"]; value != "" {
				cfg.Accounts[i].ServiceRateLimitRemaining = value
			}
			if value := headers["reset"]; value != "" {
				cfg.Accounts[i].ServiceRateLimitReset = value
			}
			if value := headers["retry-after"]; value != "" {
				cfg.Accounts[i].ServiceRetryAfter = value
			}
		}
		return Save()
	}
	return nil
}

// ResetAllAccountStats zeroes the cumulative per-account counters for every
// account. Used by the stats-reset endpoint so per-account totals restart from
// zero alongside the global counters (which UpdateStats(0,...) clears).
func ResetAllAccountStats() error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i := range cfg.Accounts {
		cfg.Accounts[i].RequestCount = 0
		cfg.Accounts[i].ErrorCount = 0
		cfg.Accounts[i].TotalTokens = 0
		cfg.Accounts[i].CodexTokensSincePrimaryReset = 0
		cfg.Accounts[i].CodexPrimaryWindowTokensInitialized = true
		cfg.Accounts[i].TotalCredits = 0
		cfg.Accounts[i].LastUsed = 0
		cfg.Accounts[i].ServiceRequestCount = 0
		cfg.Accounts[i].ServiceErrorCount = 0
		cfg.Accounts[i].ServiceQuotaErrorCount = 0
		cfg.Accounts[i].ServiceLastUsed = 0
		cfg.Accounts[i].ServiceLastStatus = 0
		cfg.Accounts[i].ServiceRateLimit = ""
		cfg.Accounts[i].ServiceRateLimitRemaining = ""
		cfg.Accounts[i].ServiceRateLimitReset = ""
		cfg.Accounts[i].ServiceRetryAfter = ""
		cfg.Accounts[i].ServiceUsageCheckedAt = 0
	}
	return Save()
}

// UpdateAccountInfo updates an account's subscription and usage information.
// Called after refreshing account data from Kiro API.
func UpdateAccountInfo(id string, info AccountInfo) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	for i, a := range cfg.Accounts {
		if a.ID == id {
			if info.Email != "" {
				cfg.Accounts[i].Email = info.Email
			}
			if info.UserId != "" {
				cfg.Accounts[i].UserId = info.UserId
			}
			cfg.Accounts[i].SubscriptionType = info.SubscriptionType
			cfg.Accounts[i].SubscriptionTitle = info.SubscriptionTitle
			cfg.Accounts[i].DaysRemaining = info.DaysRemaining
			cfg.Accounts[i].UsageCurrent = info.UsageCurrent
			cfg.Accounts[i].UsageLimit = info.UsageLimit
			cfg.Accounts[i].UsagePercent = info.UsagePercent
			cfg.Accounts[i].NextResetDate = info.NextResetDate
			cfg.Accounts[i].LastRefresh = info.LastRefresh
			cfg.Accounts[i].TrialUsageCurrent = info.TrialUsageCurrent
			cfg.Accounts[i].TrialUsageLimit = info.TrialUsageLimit
			cfg.Accounts[i].TrialUsagePercent = info.TrialUsagePercent
			cfg.Accounts[i].TrialStatus = info.TrialStatus
			cfg.Accounts[i].TrialExpiresAt = info.TrialExpiresAt
			return Save()
		}
	}
	return nil
}

// GetFilterClaudeCode returns whether Claude Code system prompt detection is enabled.
// Also checks the legacy SanitizeClaudeCodePrompt flag for backward compatibility.
func GetFilterClaudeCode() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.FilterClaudeCode || cfg.SanitizeClaudeCodePrompt
}

// GetFilterEnvNoise returns whether environment noise line stripping is enabled.
func GetFilterEnvNoise() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.FilterEnvNoise
}

// GetFilterStripBoundaries returns whether boundary marker stripping is enabled.
func GetFilterStripBoundaries() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.FilterStripBoundaries
}

// PromptFilterConfig holds all prompt filter settings for API responses.
type PromptFilterConfig struct {
	FilterClaudeCode      bool               `json:"filterClaudeCode"`
	FilterEnvNoise        bool               `json:"filterEnvNoise"`
	FilterStripBoundaries bool               `json:"filterStripBoundaries"`
	Rules                 []PromptFilterRule `json:"rules"`
}

// GetPromptFilterConfig returns all prompt filter settings.
func GetPromptFilterConfig() PromptFilterConfig {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return PromptFilterConfig{Rules: []PromptFilterRule{}}
	}
	rules := make([]PromptFilterRule, len(cfg.PromptFilterRules))
	copy(rules, cfg.PromptFilterRules)
	return PromptFilterConfig{
		FilterClaudeCode:      cfg.FilterClaudeCode || cfg.SanitizeClaudeCodePrompt,
		FilterEnvNoise:        cfg.FilterEnvNoise,
		FilterStripBoundaries: cfg.FilterStripBoundaries,
		Rules:                 rules,
	}
}

// UpdatePromptFilterConfig saves all prompt filter settings atomically.
func UpdatePromptFilterConfig(filterClaudeCode, filterEnvNoise, filterStripBoundaries bool, rules []PromptFilterRule) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.FilterClaudeCode = filterClaudeCode
	cfg.FilterEnvNoise = filterEnvNoise
	cfg.FilterStripBoundaries = filterStripBoundaries
	// Clear legacy flag to avoid double-applying after first save
	cfg.SanitizeClaudeCodePrompt = false
	if rules != nil {
		cfg.PromptFilterRules = rules
	}
	return Save()
}

// GetPromptFilterRules returns the current prompt filter rules.
func GetPromptFilterRules() []PromptFilterRule {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return nil
	}
	rules := make([]PromptFilterRule, len(cfg.PromptFilterRules))
	copy(rules, cfg.PromptFilterRules)
	return rules
}

// ThinkingConfig holds settings for AI thinking/reasoning mode.
// When enabled, models output their reasoning process alongside the response.
type ThinkingConfig struct {
	Suffix       string `json:"suffix"`       // Model name suffix that triggers thinking mode
	OpenAIFormat string `json:"openaiFormat"` // Output format for OpenAI-compatible responses
	ClaudeFormat string `json:"claudeFormat"` // Output format for Claude-compatible responses
}

// GetThinkingConfig returns the thinking config
func GetThinkingConfig() ThinkingConfig {
	cfgLock.RLock()
	defer cfgLock.RUnlock()

	// Guarded like every other getter in this file. Without it a caller that
	// runs before Init (a unit test, a probe fired from a fresh process) panics
	// instead of getting the documented defaults.
	if cfg == nil {
		return ThinkingConfig{
			Suffix:       "-thinking",
			OpenAIFormat: "reasoning_content",
			ClaudeFormat: "thinking",
		}
	}

	suffix := cfg.ThinkingSuffix
	if suffix == "" {
		suffix = "-thinking"
	}
	openaiFormat := cfg.OpenAIThinkingFormat
	if openaiFormat == "" {
		openaiFormat = "reasoning_content"
	}
	claudeFormat := cfg.ClaudeThinkingFormat
	if claudeFormat == "" {
		claudeFormat = "thinking"
	}

	return ThinkingConfig{
		Suffix:       suffix,
		OpenAIFormat: openaiFormat,
		ClaudeFormat: claudeFormat,
	}
}

// UpdateThinkingConfig updates the thinking config
func UpdateThinkingConfig(suffix, openaiFormat, claudeFormat string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.ThinkingSuffix = suffix
	cfg.OpenAIThinkingFormat = openaiFormat
	cfg.ClaudeThinkingFormat = claudeFormat
	return Save()
}

// GetPreferredEndpoint returns the preferred endpoint config
func GetPreferredEndpoint() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg.PreferredEndpoint == "" {
		return "auto"
	}
	return cfg.PreferredEndpoint
}

// UpdatePreferredEndpoint updates the preferred endpoint config
func UpdatePreferredEndpoint(endpoint string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.PreferredEndpoint = endpoint
	return Save()
}

// GetEndpointFallback returns whether endpoint fallback is enabled. Defaults to true.
func GetEndpointFallback() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg.EndpointFallback == nil {
		return true
	}
	return *cfg.EndpointFallback
}

// UpdateEndpointFallback sets the endpoint fallback switch and persists the change.
func UpdateEndpointFallback(enabled bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.EndpointFallback = &enabled
	return Save()
}

// GetClaudeSolFallback is retained for API compatibility with older clients.
// It no longer controls request routing.
func GetClaudeSolFallback() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg.ClaudeSolFallback == nil {
		return true
	}
	return *cfg.ClaudeSolFallback
}

// UpdateClaudeSolFallback persists the legacy compatibility field. It does not
// change request routing; fallback decisions belong to the downstream agent.
func UpdateClaudeSolFallback(enabled bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.ClaudeSolFallback = &enabled
	return Save()
}

// GetProxyURL returns the outbound proxy URL
func GetProxyURL() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	return cfg.ProxyURL
}

// GetKiroApiTimeout returns the Kiro API HTTP client timeout.
// Priority: API_TIMEOUT_MS env var > config file > default (15 minutes).
func GetKiroApiTimeout() time.Duration {
	// Env var wins (CLI convention: API_TIMEOUT_MS in milliseconds)
	if envVal := os.Getenv("API_TIMEOUT_MS"); envVal != "" {
		if ms, err := strconv.Atoi(envVal); err == nil && ms > 0 {
			return time.Duration(ms) * time.Millisecond
		}
	}

	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg != nil && cfg.KiroApiTimeoutMs > 0 {
		return time.Duration(cfg.KiroApiTimeoutMs) * time.Millisecond
	}
	return time.Duration(defaultKiroApiTimeoutMs) * time.Millisecond
}

// GetStreamIdleTimeout returns the max duration the proxy will wait for the
// next byte from upstream after the HTTP 200 response headers arrive. When
// exceeded, the connection is killed and the request rotates to another
// account. This catches "200 OK but no data" hangs (dead-but-not-disabled
// upstream accounts) far faster than the overall KiroApiTimeout.
//
// Priority: STREAM_IDLE_TIMEOUT_SECONDS env var > config file > default (900s).
// Returns 0 to disable the idle reader (caller falls back to KiroApiTimeout).
func GetStreamIdleTimeout() time.Duration {
	if envVal := os.Getenv("STREAM_IDLE_TIMEOUT_SECONDS"); envVal != "" {
		if sec, err := strconv.Atoi(envVal); err == nil && sec > 0 {
			return time.Duration(sec) * time.Second
		}
		if sec, err := strconv.Atoi(envVal); err == nil && sec == 0 {
			return 0 // explicit disable
		}
	}
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg != nil {
		return time.Duration(cfg.StreamIdleTimeoutSeconds) * time.Second
	}
	return time.Duration(defaultStreamIdleTimeoutSecs) * time.Second
}

// GetResponseHeaderTimeout returns the max duration the proxy will wait for an
// upstream's HTTP response headers. Gateways that buffer the entire completion
// before answering (apikey.click, measured 2026-09-10: headers at 63-66s for a
// reasoning model) legitimately exceed a TTFB-shaped deadline, so this bound
// tracks inference latency rather than first-byte latency. Once the headers
// arrive, GetStreamIdleTimeout governs the body.
//
// Priority: RESPONSE_HEADER_TIMEOUT_SECONDS env var > config file > default (300s).
// Returns 0 to disable the transport deadline (KiroApiTimeout still applies).
func GetResponseHeaderTimeout() time.Duration {
	if envVal := os.Getenv("RESPONSE_HEADER_TIMEOUT_SECONDS"); envVal != "" {
		if sec, err := strconv.Atoi(envVal); err == nil && sec >= 0 {
			return time.Duration(sec) * time.Second
		}
	}
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg != nil {
		return time.Duration(cfg.ResponseHeaderTimeoutSeconds) * time.Second
	}
	return time.Duration(defaultResponseHeaderTimeoutSecs) * time.Second
}

// UpdateProxySettings updates the outbound proxy config
func UpdateProxySettings(proxyURL string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.ProxyURL = proxyURL
	return Save()
}

// GetAllowOverUsage returns whether over-usage is allowed when account quota is exhausted.
func GetAllowOverUsage() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.AllowOverUsage
}

// GetCacheControlPassthrough returns whether cache_control breakpoints should
// be forwarded to external OpenAI-compatible providers.
func GetCacheControlPassthrough() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.CacheControlPassthrough
}

// GetCacheDiagnostics returns whether per-request prompt-cache routing
// diagnostics should be logged. Off by default: this logs on the hot path.
func GetCacheDiagnostics() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.CacheDiagnostics
}

// UpdateCacheDiagnostics toggles per-request prompt-cache routing diagnostics
// and persists the change. Kept runtime-togglable on purpose: the whole point
// of the flag is to observe a live traffic pattern for a bounded window and
// then go quiet again, without a rebuild or a restart of the proxy.
func UpdateCacheDiagnostics(enabled bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if cfg == nil {
		return fmt.Errorf("config not loaded")
	}
	cfg.CacheDiagnostics = enabled
	return saveLocked()
}

// GetPromptCacheFamilyAware returns whether prompt caching picks its protocol
// from the model's family instead of sending Anthropic-style breakpoints to
// every upstream. Off by default; see the field comment for why.
func GetPromptCacheFamilyAware() bool {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil {
		return false
	}
	return cfg.PromptCacheFamilyAware
}

// UpdatePromptCacheFamilyAware switches prompt caching between the historical
// family-blind behaviour and the family-aware one, and persists the change.
//
// Runtime-togglable because the switch is meant to be canaried: an operator
// turns it on, watches the cached-token counters for one account, and turns it
// back off if that upstream rejects the new field. A restart between those two
// steps would defeat the point of a canary.
func UpdatePromptCacheFamilyAware(enabled bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	if cfg == nil {
		return fmt.Errorf("config not loaded")
	}
	cfg.PromptCacheFamilyAware = enabled
	return saveLocked()
}

// UpdateAllowOverUsage sets the over-usage setting and persists the change.
func UpdateAllowOverUsage(allow bool) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.AllowOverUsage = allow
	return Save()
}

// GetLogLevel returns the configured log level (debug/info/warn/error). Defaults to "info".
func GetLogLevel() string {
	cfgLock.RLock()
	defer cfgLock.RUnlock()
	if cfg == nil || cfg.LogLevel == "" {
		return "info"
	}
	return cfg.LogLevel
}

// UpdateLogLevel updates the log level setting and persists the change.
func UpdateLogLevel(level string) error {
	cfgLock.Lock()
	defer cfgLock.Unlock()
	cfg.LogLevel = level
	return Save()
}

type KiroClientConfig struct {
	KiroVersion   string
	SystemVersion string
	NodeVersion   string
}

func GetKiroClientConfig() KiroClientConfig {
	cfgLock.RLock()
	defer cfgLock.RUnlock()

	kiroVersion := "0.11.107"
	if cfg != nil && cfg.KiroVersion != "" {
		kiroVersion = cfg.KiroVersion
	}

	systemVersion := ""
	if cfg != nil {
		systemVersion = cfg.SystemVersion
	}
	if systemVersion == "" {
		systemVersion = defaultSystemVersion()
	}

	nodeVersion := "22.22.0"
	if cfg != nil && cfg.NodeVersion != "" {
		nodeVersion = cfg.NodeVersion
	}

	return KiroClientConfig{
		KiroVersion:   kiroVersion,
		SystemVersion: systemVersion,
		NodeVersion:   nodeVersion,
	}
}

func defaultSystemVersion() string {
	switch runtime.GOOS {
	case "windows":
		return "win32#10.0.22631"
	case "darwin":
		return "darwin#24.6.0"
	default:
		return "linux#6.6.87"
	}
}
