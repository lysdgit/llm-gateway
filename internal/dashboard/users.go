package dashboard

import (
	"encoding/json"
	"net/http"
	"strings"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/config"
	"llm-gateway/internal/store"
)

// End-user management: each user has exactly ONE API key, generated when the
// user is created and resettable (reset invalidates the old plaintext).
// The plaintext key is returned exactly once, in the create/reset response;
// only its SHA-256 hash is stored.

type userView struct {
	User  config.EndUser       `json:"user"`
	Key   *config.UserAPIKey   `json:"key,omitempty"`
	Usage config.KeyUsageStats `json:"usage"`
	// Today and Daily (last 30 local days, zero-filled, oldest first) come
	// from request_log; Usage is the cumulative key_usage counters.
	Today config.DailyUsage   `json:"today"`
	Daily []config.DailyUsage `json:"daily"`
}

func (api *apiHandlers) userView(u config.EndUser) (userView, error) {
	v := userView{User: u, Usage: config.KeyUsageStats{ByModel: []config.ModelUsage{}}, Daily: []config.DailyUsage{}}
	key, err := api.d.Store.GetKeyByUserID(u.ID)
	if err != nil {
		return v, err
	}
	v.Key = key
	if key != nil {
		stats, err := api.d.Store.GetKeyUsageStats(key.ID)
		if err != nil {
			return v, err
		}
		v.Usage = stats
		daily, err := api.d.Store.KeyDailyUsage(key.ID, 30)
		if err != nil {
			return v, err
		}
		v.Daily = daily
		if len(daily) > 0 {
			v.Today = daily[len(daily)-1]
		}
	}
	return v, nil
}

func (api *apiHandlers) listUsers(w http.ResponseWriter, r *http.Request) {
	users, err := api.d.Store.ListEndUsers()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := make([]userView, 0, len(users))
	for _, u := range users {
		v, err := api.userView(u)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		out = append(out, v)
	}
	summary, err := api.d.Store.UsersUsageSummary()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"summary": summary, "users": out})
}

// keySettingsPayload is the editable key configuration shared by create and
// update. Pointer fields distinguish "absent" from an explicit zero/null.
type keySettingsPayload struct {
	ExpiresAt    *int64  `json:"expires_at"` // unix epoch; null/absent on create = never
	QuotaType    *string `json:"quota_type"` // none | tokens | requests
	QuotaLimit   *int64  `json:"quota_limit"`
	RateLimitRPM *int    `json:"rate_limit_rpm"`
}

// validateKeySettings checks a fully-resolved (type, limit, rpm) triple.
func validateKeySettings(quotaType string, quotaLimit int64, rpm int) string {
	switch quotaType {
	case config.QuotaNone, config.QuotaTokens, config.QuotaRequests:
	default:
		return "quota_type must be one of: none, tokens, requests"
	}
	if quotaLimit < 0 {
		return "quota_limit must be >= 0"
	}
	if quotaType != config.QuotaNone && quotaLimit == 0 {
		return "quota_limit must be > 0 when quota_type is tokens or requests"
	}
	if rpm < 0 {
		return "rate_limit_rpm must be >= 0"
	}
	return ""
}

type createUserPayload struct {
	Name string `json:"name"`
	keySettingsPayload
}

func (api *apiHandlers) createUser(w http.ResponseWriter, r *http.Request) {
	var p createUserPayload
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	p.Name = strings.TrimSpace(p.Name)
	if p.Name == "" {
		writeErr(w, 400, "name is required")
		return
	}
	quotaType := config.QuotaNone
	if p.QuotaType != nil {
		quotaType = *p.QuotaType
	}
	var quotaLimit int64
	if p.QuotaLimit != nil {
		quotaLimit = *p.QuotaLimit
	}
	rpm := 0
	if p.RateLimitRPM != nil {
		rpm = *p.RateLimitRPM
	}
	if msg := validateKeySettings(quotaType, quotaLimit, rpm); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	plain, err := auth.GenerateUserKey()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	user := config.EndUser{ID: "user-" + shortID(), Name: p.Name, Enabled: true}
	key := config.UserAPIKey{
		ID:           "key-" + shortID(),
		UserID:       user.ID,
		Name:         p.Name,
		KeyPrefix:    plain[:len(auth.UserKeyPrefix)+8],
		Enabled:      true,
		ExpiresAt:    p.ExpiresAt,
		QuotaType:    quotaType,
		QuotaLimit:   quotaLimit,
		RateLimitRPM: rpm,
	}
	if err := api.d.Store.CreateUserWithKey(user, key, auth.HashUserKey(plain)); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	v, err := api.userView(user)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// api_key is the plaintext, shown this once only.
	writeJSON(w, 201, map[string]any{"user": v.User, "key": v.Key, "usage": v.Usage, "today": v.Today, "daily": v.Daily, "api_key": plain})
}

// updateUserPayload uses json.RawMessage for expires_at so an explicit null
// (clear expiry) is distinguishable from an absent field (leave untouched).
type updateUserPayload struct {
	Name         *string         `json:"name"`
	Enabled      *bool           `json:"enabled"`     // user enabled
	KeyEnabled   *bool           `json:"key_enabled"` // key enabled
	ExpiresAt    json.RawMessage `json:"expires_at"`
	QuotaType    *string         `json:"quota_type"`
	QuotaLimit   *int64          `json:"quota_limit"`
	RateLimitRPM *int            `json:"rate_limit_rpm"`
}

func (api *apiHandlers) updateUser(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	user, err := api.d.Store.GetEndUser(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if user == nil {
		writeErr(w, 404, "user not found")
		return
	}
	var p updateUserPayload
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, 400, "invalid JSON: "+err.Error())
		return
	}
	if p.Name != nil {
		trimmed := strings.TrimSpace(*p.Name)
		if trimmed == "" {
			writeErr(w, 400, "name must not be empty")
			return
		}
		p.Name = &trimmed
	}
	key, err := api.d.Store.GetKeyByUserID(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if key == nil {
		writeErr(w, 500, "user has no API key")
		return
	}
	// Validate the resolved quota triple, not just the patched fields.
	quotaType, quotaLimit, rpm := key.QuotaType, key.QuotaLimit, key.RateLimitRPM
	if p.QuotaType != nil {
		quotaType = *p.QuotaType
	}
	if p.QuotaLimit != nil {
		quotaLimit = *p.QuotaLimit
	}
	if p.RateLimitRPM != nil {
		rpm = *p.RateLimitRPM
	}
	if msg := validateKeySettings(quotaType, quotaLimit, rpm); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if _, err := api.d.Store.UpdateEndUser(id, p.Name, p.Enabled); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	patch := store.UserKeyPatch{
		Enabled:      p.KeyEnabled,
		QuotaType:    p.QuotaType,
		QuotaLimit:   p.QuotaLimit,
		RateLimitRPM: p.RateLimitRPM,
	}
	if len(p.ExpiresAt) > 0 {
		patch.ExpiresSet = true
		if string(p.ExpiresAt) != "null" {
			var ts int64
			if err := json.Unmarshal(p.ExpiresAt, &ts); err != nil {
				writeErr(w, 400, "expires_at must be a unix timestamp or null")
				return
			}
			patch.ExpiresAt = &ts
		}
	}
	if _, err := api.d.Store.UpdateUserKey(key.ID, patch); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	updated, err := api.d.Store.GetEndUser(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	v, err := api.userView(*updated)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, v)
}

func (api *apiHandlers) deleteUser(w http.ResponseWriter, r *http.Request) {
	found, err := api.d.Store.DeleteEndUser(r.PathValue("id"))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "user not found")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// resetUserKey regenerates the user's single key. The old plaintext stops
// working immediately; usage/quota/limits carry over. The new plaintext is
// returned exactly once.
func (api *apiHandlers) resetUserKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	user, err := api.d.Store.GetEndUser(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if user == nil {
		writeErr(w, 404, "user not found")
		return
	}
	plain, err := auth.GenerateUserKey()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	found, err := api.d.Store.ResetUserKey(id, plain[:len(auth.UserKeyPrefix)+8], auth.HashUserKey(plain))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 500, "user has no API key")
		return
	}
	v, err := api.userView(*user)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"user": v.User, "key": v.Key, "usage": v.Usage, "today": v.Today, "daily": v.Daily, "api_key": plain})
}
