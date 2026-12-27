package config

// Account is one API credential under a provider. Accounts share the provider's
// base URL but may carry different keys — the gateway rotates across them so
// rate-limited keys don't take the whole provider offline.
type Account struct {
	ID         string `json:"id"`
	ProviderID string `json:"provider_id"`
	Label      string `json:"label"`
	AuthKey    string `json:"auth_key"`
	Enabled    bool   `json:"enabled"`
	Position   int    `json:"position"`
	Weight     int    `json:"weight"` // >1 favored by weight-aware account rotation
	// Model optionally pins this key to one upstream model (aggregator endpoints
	// like Vercel AI Gateway / OpenRouter where every key can call many models).
	// Empty = fall back to the combo member model, then the provider default.
	Model string `json:"model,omitempty"`
	// TokenParamMode optionally forces "max_tokens" or "max_completion_tokens"
	// for this key's requests, overriding the provider default and skipping
	// smart-mode auto-detection entirely. Empty = inherit (see Provider.TokenParamMode).
	TokenParamMode string `json:"token_param_mode,omitempty"`
	// ProxyID pins this key's egress to ONE pool entry from the proxies table —
	// every request dispatched with this key leaves through that exact proxy,
	// deterministically. Empty (default) = direct dial from the gateway's own
	// address. A pin whose pool entry was deleted, disabled, or is cooling down
	// makes the key unusable for that request (the rotation skips it) — the
	// gateway never silently substitutes its own IP for a pinned one.
	ProxyID string `json:"proxy_id,omitempty"`
}

// Provider is an upstream endpoint plus the pool of accounts and known models the
// dashboard has fetched for it. AuthKey/Model are kept for legacy import/backup
// compatibility but at runtime real credentials live in Accounts and the model
// the caller uses is whatever the combo/consumer picks from Models (or the
// caller's own `model` field, which gets rewritten).
type Provider struct {
	ID              string    `json:"id"`
	Display         string    `json:"display"`
	BaseURL         string    `json:"base_url"`
	AuthKey         string    `json:"auth_key"` // legacy single-key fallback
	Model           string    `json:"model"`    // fallback + used when combos leave member model empty
	Weight          int       `json:"weight"`
	Tags            []string  `json:"tags"`
	Enabled         bool      `json:"enabled"`
	ResponsesNative bool      `json:"responses_native"`
	Accounts        []Account `json:"accounts,omitempty"`
	Models          []string  `json:"models,omitempty"`
	// TokenParamMode manually pins this provider to always send "max_tokens" or
	// "max_completion_tokens", skipping the smart-mode auto-detect-and-heal
	// round trip entirely (see internal/proxy/token_param.go). Empty (default)
	// means "auto": pass through whatever the client sent, and self-heal via
	// detection + a learned per-account cache if the model rejects it.
	TokenParamMode string `json:"token_param_mode,omitempty"`
}

// ProxyEntry is one egress proxy in the rotation pool. URL carries the scheme,
// host, port and (optionally) credentials in userinfo, e.g.
// "socks5://user:pass@1.2.3.4:1080" or "http://user:pass@host:8080".
type ProxyEntry struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	URL      string `json:"url"`
	Enabled  bool   `json:"enabled"`
	Position int    `json:"position"`
}

type RotationPolicy string

const (
	RoundRobin         RotationPolicy = "round-robin"
	WeightedRoundRobin RotationPolicy = "weighted-round-robin"
	Priority           RotationPolicy = "priority"
	Random             RotationPolicy = "random"
)

// ComboMember binds routing to one specific upstream shape: provider + key + model.
// AccountID pins the member to one account of the provider (empty = rotate across
// all keys of that provider). Model overrides the account's own model pin; an empty
// Model means "use the pinned/rotated account's model, else the provider default".
type ComboMember struct {
	ProviderID string `json:"provider_id"`
	AccountID  string `json:"account_id"`
	Model      string `json:"model"`
	// TokenParamMode overrides both the account's and the provider's setting for
	// this member only. Empty = inherit (see Provider.TokenParamMode).
	TokenParamMode string `json:"token_param_mode,omitempty"`
}

// Combo is a virtual model ID that routes across provider members.
type Combo struct {
	ID          string         `json:"id"`
	DisplayName string         `json:"display_name"`
	Rotation    RotationPolicy `json:"rotation"`
	Members     []ComboMember  `json:"members"` // provider+model in position order
	Enabled     bool           `json:"enabled"`
}

type LogEntry struct {
	ID               int64  `json:"id"`
	Timestamp        int64  `json:"ts"`
	ModelIn          string `json:"model_in"`      // what caller sent (combo id or provider id)
	ProviderUsed     string `json:"provider_used"` // actual upstream provider id
	Endpoint         string `json:"endpoint"`      // chat.completions | completions | responses | embeddings
	Status           int    `json:"status"`
	LatencyMs        int64  `json:"latency_ms"`
	PromptTokens     *int   `json:"prompt_tokens,omitempty"`
	CompletionTokens *int   `json:"completion_tokens,omitempty"`
	CachedTokens     *int   `json:"cached_tokens,omitempty"` // prompt tokens served from upstream KV cache
	Error            string `json:"error,omitempty"`
	UpstreamURL      string `json:"upstream_url,omitempty"`
	RequestPayload   string `json:"request_payload,omitempty"`
	ResponseSnippet  string `json:"response_snippet,omitempty"`
	HealNote         string `json:"heal_note,omitempty"` // which smart-heal rewrote this request (empty = untouched)
	// Attempts is the per-attempt rotation journal for this request (skips,
	// transport errors, statuses) — kept OUT of Error so a served-2xx row with
	// rotated attempts isn't rendered/filtered as an error.
	Attempts string `json:"attempts,omitempty"`
	// UserID/APIKeyID identify the end-user key that made the request;
	// empty for requests authenticated with the global GATEWAY_API_KEY.
	UserID   string `json:"user_id,omitempty"`
	APIKeyID string `json:"api_key_id,omitempty"`
}

type LogFilter struct {
	ProviderID string
	Endpoint   string
	ErrorsOnly bool
	Since      int64 // unix epoch, inclusive
	Until      int64 // unix epoch, exclusive
	Limit      int
	Offset     int
}

// HealthSnapshot is a read-only view of per-provider health for admin/status.
type HealthSnapshot struct {
	ProviderID            string `json:"provider_id"`
	Failures              int    `json:"failures"`
	Available             bool   `json:"available"`
	CooldownRemainingMs   int64  `json:"cooldown_remaining_ms"`
	UnsupportedCompletion bool   `json:"unsupported_completions"`
}

// --- End users & per-user API keys ---

// Quota types for a user API key. QuotaNone = unlimited.
const (
	QuotaNone     = "none"
	QuotaTokens   = "tokens"   // total tokens (prompt+completion) cap
	QuotaRequests = "requests" // request count cap
)

// EndUser is a terminal consumer of the gateway, managed from the dashboard.
// Each end user has exactly one API key (created with the user, resettable).
type EndUser struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Enabled   bool   `json:"enabled"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

// UserAPIKey is the single credential belonging to an EndUser. Only the
// SHA-256 hash of the key is stored; the plaintext is shown once at creation.
// KeyPrefix is the first characters of the plaintext, kept for identification
// in the dashboard (it cannot be used to authenticate).
type UserAPIKey struct {
	ID           string `json:"id"`
	UserID       string `json:"user_id"`
	Name         string `json:"name"`
	KeyPrefix    string `json:"key_prefix"`
	Enabled      bool   `json:"enabled"`
	ExpiresAt    *int64 `json:"expires_at,omitempty"` // unix epoch; nil = never expires
	QuotaType    string `json:"quota_type"`           // none | tokens | requests
	QuotaLimit   int64  `json:"quota_limit"`          // 0 = unlimited (when QuotaType != none, must be > 0)
	RateLimitRPM int    `json:"rate_limit_rpm"`       // requests per minute; 0 = unlimited
	CreatedAt    int64  `json:"created_at"`
	LastUsedAt   *int64 `json:"last_used_at,omitempty"`
}

// ModelUsage is the accumulated usage of one key against one caller-facing
// model name (combo id or provider id, as sent by the client).
type ModelUsage struct {
	Model            string `json:"model"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
}

// KeyUsageStats aggregates a key's usage across models, with the per-model
// breakdown. Token counts are 0 for requests whose upstream reported no usage.
// DailyUsage is one local calendar day of usage for a key, derived from
// request_log. Date is YYYY-MM-DD in server-local time.
type DailyUsage struct {
	Date             string `json:"date"`
	Requests         int64  `json:"requests"`
	PromptTokens     int64  `json:"prompt_tokens"`
	CompletionTokens int64  `json:"completion_tokens"`
	TotalTokens      int64  `json:"total_tokens"`
}

// UsersUsageSummary aggregates all end users for the dashboard Users page:
// cumulative counters from key_usage, today from request_log rows carrying a
// user api_key_id (global-key traffic excluded), server-local day boundary.
type UsersUsageSummary struct {
	TotalUsers    int64 `json:"total_users"`
	TotalRequests int64 `json:"total_requests"`
	TotalTokens   int64 `json:"total_tokens"`
	TodayRequests int64 `json:"today_requests"`
	TodayTokens   int64 `json:"today_tokens"`
}

type KeyUsageStats struct {
	KeyID            string       `json:"key_id"`
	Requests         int64        `json:"requests"`
	PromptTokens     int64        `json:"prompt_tokens"`
	CompletionTokens int64        `json:"completion_tokens"`
	TotalTokens      int64        `json:"total_tokens"`
	ByModel          []ModelUsage `json:"by_model"`
}
