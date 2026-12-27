package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-gateway/internal/config"
	"llm-gateway/internal/store"
)

// UserKeyPrefix marks gateway-issued end-user keys so they are recognizable
// in logs/configs and can be told apart from the global GATEWAY_API_KEY.
const UserKeyPrefix = "sk-gw-"

// GenerateUserKey returns a fresh plaintext key: prefix + 32 random bytes hex.
// The plaintext is shown to the admin exactly once; only HashUserKey(plain)
// is persisted.
func GenerateUserKey() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate key: %w", err)
	}
	return UserKeyPrefix + hex.EncodeToString(b[:]), nil
}

// HashUserKey is the stored form of a user key. SHA-256 is sufficient here:
// keys are 256-bit random values, not human passwords, so there is nothing
// to brute-force and no need for a slow KDF on the request hot path.
func HashUserKey(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(sum[:])
}

// Identity is the authenticated end user behind a request. The zero value
// (empty KeyID) means the request used the global GATEWAY_API_KEY.
type Identity struct {
	UserID   string
	UserName string
	KeyID    string
	KeyName  string
}

type identityCtxKey struct{}

// IdentityFromContext returns the identity the auth middleware attached, or
// the zero Identity for global-key requests.
func IdentityFromContext(ctx context.Context) Identity {
	if id, ok := ctx.Value(identityCtxKey{}).(Identity); ok {
		return id
	}
	return Identity{}
}

// rateLimiter is an in-memory sliding-window limiter keyed by API key ID.
// State is process-local: a restart clears all windows (acceptable — RPM
// limits are a pacing guard, not accounting; quotas in SQLite are the hard
// cap and survive restarts).
type rateLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	now  func() time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{hits: map[string][]time.Time{}, now: time.Now}
}

// allow records one hit for keyID if it is within rpm over the trailing
// minute. When rejected, retryAfter is how long until the oldest hit in the
// window ages out.
func (rl *rateLimiter) allow(keyID string, rpm int) (bool, time.Duration) {
	if rpm <= 0 {
		return true, 0
	}
	now := rl.now()
	cutoff := now.Add(-time.Minute)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	window := rl.hits[keyID][:0]
	for _, t := range rl.hits[keyID] {
		if t.After(cutoff) {
			window = append(window, t)
		}
	}
	if len(window) >= rpm {
		retry := window[0].Add(time.Minute).Sub(now)
		rl.hits[keyID] = window
		if retry < time.Second {
			retry = time.Second
		}
		return false, retry
	}
	rl.hits[keyID] = append(window, now)
	return true, 0
}

// UserKeyAuth returns middleware for the OpenAI-compatible API surface.
// A presented key is first matched against the end-user keys in the store;
// if it is not one of those, it falls back to the global GATEWAY_API_KEY so
// existing single-key deployments keep working unchanged.
//
// Rejection semantics:
//   - unknown/deleted key, malformed header: 401 invalid_api_key
//   - key disabled, user disabled, key expired: 403 with a specific code
//   - quota exhausted (tokens or requests): 403 quota_exceeded
//   - per-minute rate limit: 429 rate_limit_exceeded + Retry-After
func UserKeyAuth(globalKey string, st *store.Store) func(http.Handler) http.Handler {
	rl := newRateLimiter()
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got := r.Header.Get("Authorization")
			if !strings.HasPrefix(got, "Bearer ") {
				writeOpenAIError(w, http.StatusUnauthorized, "missing or malformed Authorization header", "invalid_request_error")
				return
			}
			token := strings.TrimSpace(strings.TrimPrefix(got, "Bearer "))

			// 1. End-user key?
			if strings.HasPrefix(token, UserKeyPrefix) {
				rec, err := st.LookupKeyByHash(HashUserKey(token))
				if err != nil {
					slog.Error("user key lookup failed", "err", err)
					writeOpenAIError(w, http.StatusInternalServerError, "authentication unavailable", "gateway_error")
					return
				}
				if rec != nil {
					serveUserKey(w, r, next, st, rec, rl)
					return
				}
				// Unknown user key: fall through to the global-key check so a
				// global key that happens to carry the prefix still works.
			}

			// 2. Global key fallback (legacy single-key behavior).
			if subtle.ConstantTimeCompare([]byte(token), []byte(globalKey)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
			writeOpenAIError(w, http.StatusUnauthorized, "invalid API key", "invalid_api_key")
		})
	}
}

func serveUserKey(w http.ResponseWriter, r *http.Request, next http.Handler, st *store.Store, rec *store.KeyAuthRecord, rl *rateLimiter) {
	key := rec.Key
	switch {
	case !rec.UserEnabled:
		writeOpenAIError(w, http.StatusForbidden, "user is disabled", "user_disabled")
		return
	case !key.Enabled:
		writeOpenAIError(w, http.StatusForbidden, "API key is disabled", "key_disabled")
		return
	case key.ExpiresAt != nil && time.Now().Unix() >= *key.ExpiresAt:
		writeOpenAIError(w, http.StatusForbidden, "API key has expired", "key_expired")
		return
	}

	// Quota: checked against accumulated usage BEFORE dispatch. A token
	// quota can therefore be overshot by the single request that crosses it
	// (its cost is only known after the upstream replies); the next request
	// is rejected. Request quotas are exact.
	if key.QuotaType != config.QuotaNone && key.QuotaLimit > 0 {
		requests, totalTokens, err := st.KeyUsageTotals(key.ID)
		if err != nil {
			slog.Error("quota lookup failed", "err", err, "key_id", key.ID)
			writeOpenAIError(w, http.StatusInternalServerError, "authentication unavailable", "gateway_error")
			return
		}
		used := totalTokens
		unit := "tokens"
		if key.QuotaType == config.QuotaRequests {
			used = requests
			unit = "requests"
		}
		if used >= key.QuotaLimit {
			writeOpenAIError(w, http.StatusForbidden,
				fmt.Sprintf("quota exceeded: %d of %d %s used", used, key.QuotaLimit, unit),
				"quota_exceeded")
			return
		}
	}

	if ok, retry := rl.allow(key.ID, key.RateLimitRPM); !ok {
		secs := int(retry.Round(time.Second).Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeOpenAIError(w, http.StatusTooManyRequests,
			fmt.Sprintf("rate limit exceeded: %d requests per minute", key.RateLimitRPM),
			"rate_limit_exceeded")
		return
	}

	id := Identity{UserID: key.UserID, UserName: rec.UserName, KeyID: key.ID, KeyName: key.Name}
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityCtxKey{}, id)))
}
