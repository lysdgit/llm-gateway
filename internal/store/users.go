package store

import (
	"database/sql"
	"errors"
	"time"

	"llm-gateway/internal/config"
)

// --- End users ---

func scanEndUser(row interface{ Scan(...any) error }) (config.EndUser, error) {
	var u config.EndUser
	var enabled int
	err := row.Scan(&u.ID, &u.Name, &enabled, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return config.EndUser{}, err
	}
	u.Enabled = enabled != 0
	return u, nil
}

const endUserCols = "id, name, enabled, created_at, updated_at"

func (s *Store) ListEndUsers() ([]config.EndUser, error) {
	return s.listEndUsers(s.db)
}

func (s *Store) listEndUsers(r reader) ([]config.EndUser, error) {
	rows, err := r.Query("SELECT " + endUserCols + " FROM end_users ORDER BY created_at, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []config.EndUser{}
	for rows.Next() {
		u, err := scanEndUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) GetEndUser(id string) (*config.EndUser, error) {
	u, err := scanEndUser(s.db.QueryRow("SELECT "+endUserCols+" FROM end_users WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) CreateEndUser(u config.EndUser) error {
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO end_users (id, name, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`, u.ID, u.Name, boolToInt(u.Enabled), now, now)
	return err
}

// UpdateEndUser patches name/enabled in place. Nil pointers leave the column
// untouched. found reports whether the user exists.
func (s *Store) UpdateEndUser(id string, name *string, enabled *bool) (found bool, err error) {
	var set []string
	var args []any
	if name != nil {
		set = append(set, "name = ?")
		args = append(args, *name)
	}
	if enabled != nil {
		set = append(set, "enabled = ?")
		args = append(args, boolToInt(*enabled))
	}
	if len(set) == 0 {
		// Nothing to change; still report existence so callers can 404.
		u, err := s.GetEndUser(id)
		return u != nil, err
	}
	set = append(set, "updated_at = ?")
	args = append(args, time.Now().Unix(), id)
	res, err := s.db.Exec("UPDATE end_users SET "+joinComma(set)+" WHERE id = ?", args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteEndUser removes the user; its keys and their usage rows cascade.
// request_log rows keep the historical user_id/api_key_id strings.
func (s *Store) DeleteEndUser(id string) (found bool, err error) {
	res, err := s.db.Exec("DELETE FROM end_users WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- User API keys ---

const userKeyCols = "id, user_id, name, key_prefix, enabled, expires_at, quota_type, quota_limit, rate_limit_rpm, created_at, last_used_at"

func scanUserKey(row interface{ Scan(...any) error }) (config.UserAPIKey, error) {
	var k config.UserAPIKey
	var enabled int
	var expires, lastUsed sql.NullInt64
	err := row.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &enabled, &expires,
		&k.QuotaType, &k.QuotaLimit, &k.RateLimitRPM, &k.CreatedAt, &lastUsed)
	if err != nil {
		return config.UserAPIKey{}, err
	}
	k.Enabled = enabled != 0
	if expires.Valid {
		v := expires.Int64
		k.ExpiresAt = &v
	}
	if lastUsed.Valid {
		v := lastUsed.Int64
		k.LastUsedAt = &v
	}
	return k, nil
}

func (s *Store) ListUserKeys(userID string) ([]config.UserAPIKey, error) {
	rows, err := s.db.Query("SELECT "+userKeyCols+" FROM user_api_keys WHERE user_id = ? ORDER BY created_at, id", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []config.UserAPIKey{}
	for rows.Next() {
		k, err := scanUserKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// listAllUserKeysWithHash is for export only: the dump must carry key_hash so
// restored keys keep working. The hash never leaves through the dashboard API.
func (s *Store) listAllUserKeysWithHash(r reader) ([]config.UserAPIKey, []string, error) {
	rows, err := r.Query("SELECT " + userKeyCols + ", key_hash FROM user_api_keys ORDER BY created_at, id")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var keys []config.UserAPIKey
	var hashes []string
	for rows.Next() {
		// Scan manually: scanUserKey does not read the trailing hash column.
		var k config.UserAPIKey
		var enabled int
		var expires, lastUsed sql.NullInt64
		var hash string
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &k.KeyPrefix, &enabled, &expires,
			&k.QuotaType, &k.QuotaLimit, &k.RateLimitRPM, &k.CreatedAt, &lastUsed, &hash); err != nil {
			return nil, nil, err
		}
		k.Enabled = enabled != 0
		if expires.Valid {
			v := expires.Int64
			k.ExpiresAt = &v
		}
		if lastUsed.Valid {
			v := lastUsed.Int64
			k.LastUsedAt = &v
		}
		keys = append(keys, k)
		hashes = append(hashes, hash)
	}
	return keys, hashes, rows.Err()
}

func (s *Store) GetUserKey(id string) (*config.UserAPIKey, error) {
	k, err := scanUserKey(s.db.QueryRow("SELECT "+userKeyCols+" FROM user_api_keys WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// KeyAuthRecord is what the auth middleware needs to validate one presented
// key: the key row plus whether its owning user is enabled.
type KeyAuthRecord struct {
	Key         config.UserAPIKey
	UserName    string
	UserEnabled bool
}

// LookupKeyByHash resolves a presented key by its SHA-256 hash. Returns
// (nil, nil) when no such key exists (unknown or deleted).
func (s *Store) LookupKeyByHash(hash string) (*KeyAuthRecord, error) {
	row := s.db.QueryRow(`SELECT k.id, k.user_id, k.name, k.key_prefix, k.enabled, k.expires_at,
		k.quota_type, k.quota_limit, k.rate_limit_rpm, k.created_at, k.last_used_at,
		u.name, u.enabled
		FROM user_api_keys k JOIN end_users u ON u.id = k.user_id
		WHERE k.key_hash = ?`, hash)
	var rec KeyAuthRecord
	var kEnabled, uEnabled int
	var expires, lastUsed sql.NullInt64
	err := row.Scan(&rec.Key.ID, &rec.Key.UserID, &rec.Key.Name, &rec.Key.KeyPrefix, &kEnabled,
		&expires, &rec.Key.QuotaType, &rec.Key.QuotaLimit, &rec.Key.RateLimitRPM,
		&rec.Key.CreatedAt, &lastUsed, &rec.UserName, &uEnabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec.Key.Enabled = kEnabled != 0
	rec.UserEnabled = uEnabled != 0
	if expires.Valid {
		v := expires.Int64
		rec.Key.ExpiresAt = &v
	}
	if lastUsed.Valid {
		v := lastUsed.Int64
		rec.Key.LastUsedAt = &v
	}
	return &rec, nil
}

// CreateUserKey inserts a key row. keyHash is the SHA-256 hex of the
// plaintext; the plaintext itself is never stored.
func (s *Store) CreateUserKey(k config.UserAPIKey, keyHash string) error {
	_, err := s.db.Exec(`INSERT INTO user_api_keys
		(id, user_id, name, key_prefix, key_hash, enabled, expires_at, quota_type, quota_limit, rate_limit_rpm, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.ID, k.UserID, k.Name, k.KeyPrefix, keyHash, boolToInt(k.Enabled),
		nullableInt64(k.ExpiresAt), k.QuotaType, k.QuotaLimit, k.RateLimitRPM, time.Now().Unix())
	return err
}

// UserKeyPatch carries optional field updates for UpdateUserKey. ExpiresAt is
// tri-state via ExpiresSet: false = leave untouched, true = set to ExpiresAt
// (nil clears the expiry).
type UserKeyPatch struct {
	Name         *string
	Enabled      *bool
	ExpiresSet   bool
	ExpiresAt    *int64
	QuotaType    *string
	QuotaLimit   *int64
	RateLimitRPM *int
}

func (s *Store) UpdateUserKey(id string, p UserKeyPatch) (found bool, err error) {
	var set []string
	var args []any
	if p.Name != nil {
		set = append(set, "name = ?")
		args = append(args, *p.Name)
	}
	if p.Enabled != nil {
		set = append(set, "enabled = ?")
		args = append(args, boolToInt(*p.Enabled))
	}
	if p.ExpiresSet {
		set = append(set, "expires_at = ?")
		args = append(args, nullableInt64(p.ExpiresAt))
	}
	if p.QuotaType != nil {
		set = append(set, "quota_type = ?")
		args = append(args, *p.QuotaType)
	}
	if p.QuotaLimit != nil {
		set = append(set, "quota_limit = ?")
		args = append(args, *p.QuotaLimit)
	}
	if p.RateLimitRPM != nil {
		set = append(set, "rate_limit_rpm = ?")
		args = append(args, *p.RateLimitRPM)
	}
	if len(set) == 0 {
		k, err := s.GetUserKey(id)
		return k != nil, err
	}
	args = append(args, id)
	res, err := s.db.Exec("UPDATE user_api_keys SET "+joinComma(set)+" WHERE id = ?", args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) DeleteUserKey(id string) (found bool, err error) {
	res, err := s.db.Exec("DELETE FROM user_api_keys WHERE id = ?", id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- Usage accounting ---

// RecordKeyUsage adds one served request to the key's per-model counters and
// stamps last_used_at. prompt/completion may be nil when the upstream
// reported no usage (counted as 0 tokens; the request still counts).
func (s *Store) RecordKeyUsage(keyID, model string, prompt, completion *int) error {
	var pt, ct int64
	if prompt != nil {
		pt = int64(*prompt)
	}
	if completion != nil {
		ct = int64(*completion)
	}
	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO key_usage (key_id, model, requests, prompt_tokens, completion_tokens, total_tokens, updated_at)
		VALUES (?, ?, 1, ?, ?, ?, ?)
		ON CONFLICT(key_id, model) DO UPDATE SET
			requests = requests + 1,
			prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			completion_tokens = completion_tokens + excluded.completion_tokens,
			total_tokens = total_tokens + excluded.total_tokens,
			updated_at = excluded.updated_at`,
		keyID, model, pt, ct, pt+ct, now); err != nil {
		return err
	}
	if _, err := tx.Exec("UPDATE user_api_keys SET last_used_at = ? WHERE id = ?", now, keyID); err != nil {
		return err
	}
	return tx.Commit()
}

// KeyUsageTotals returns the key's accumulated (requests, totalTokens) — the
// two numbers quota enforcement compares against.
func (s *Store) KeyUsageTotals(keyID string) (requests, totalTokens int64, err error) {
	err = s.db.QueryRow(`SELECT COALESCE(SUM(requests),0), COALESCE(SUM(total_tokens),0)
		FROM key_usage WHERE key_id = ?`, keyID).Scan(&requests, &totalTokens)
	return requests, totalTokens, err
}

// GetKeyUsageStats returns totals plus the per-model breakdown for one key.
func (s *Store) GetKeyUsageStats(keyID string) (config.KeyUsageStats, error) {
	stats := config.KeyUsageStats{KeyID: keyID, ByModel: []config.ModelUsage{}}
	rows, err := s.db.Query(`SELECT model, requests, prompt_tokens, completion_tokens, total_tokens
		FROM key_usage WHERE key_id = ? ORDER BY requests DESC, model`, keyID)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var m config.ModelUsage
		if err := rows.Scan(&m.Model, &m.Requests, &m.PromptTokens, &m.CompletionTokens, &m.TotalTokens); err != nil {
			return stats, err
		}
		stats.ByModel = append(stats.ByModel, m)
		stats.Requests += m.Requests
		stats.PromptTokens += m.PromptTokens
		stats.CompletionTokens += m.CompletionTokens
		stats.TotalTokens += m.TotalTokens
	}
	return stats, rows.Err()
}

func nullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func joinComma(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += ", "
		}
		out += p
	}
	return out
}

// CreateUserWithKey inserts the user and its single API key atomically, so a
// user never exists without a key (or vice versa).
func (s *Store) CreateUserWithKey(u config.EndUser, k config.UserAPIKey, keyHash string) error {
	now := time.Now().Unix()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO end_users (id, name, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`, u.ID, u.Name, boolToInt(u.Enabled), now, now); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO user_api_keys
		(id, user_id, name, key_prefix, key_hash, enabled, expires_at, quota_type, quota_limit, rate_limit_rpm, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.ID, u.ID, k.Name, k.KeyPrefix, keyHash, boolToInt(k.Enabled),
		nullableInt64(k.ExpiresAt), k.QuotaType, k.QuotaLimit, k.RateLimitRPM, now); err != nil {
		return err
	}
	return tx.Commit()
}

// GetKeyByUserID returns the user's single key, or (nil, nil) if the user
// does not exist.
func (s *Store) GetKeyByUserID(userID string) (*config.UserAPIKey, error) {
	k, err := scanUserKey(s.db.QueryRow("SELECT "+userKeyCols+" FROM user_api_keys WHERE user_id = ?", userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &k, nil
}

// ResetUserKey replaces the user's key material in place: the old plaintext
// stops authenticating immediately, while the key row (and therefore its
// usage counters, quota, rate limit and expiry) carries over.
func (s *Store) ResetUserKey(userID, keyPrefix, keyHash string) (found bool, err error) {
	res, err := s.db.Exec("UPDATE user_api_keys SET key_prefix = ?, key_hash = ? WHERE user_id = ?",
		keyPrefix, keyHash, userID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// localMidnight returns the start of the server-local day containing t,
// matching CountLogsToday's day boundary.
func localMidnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// KeyDailyUsage returns the key's per-day usage for the last `days` local
// calendar days (today included), oldest first, zero-filled for days with
// no requests. Derived from request_log; NULL token columns count as 0.
func (s *Store) KeyDailyUsage(keyID string, days int) ([]config.DailyUsage, error) {
	if days <= 0 {
		days = 30
	}
	today := localMidnight(time.Now())
	start := today.AddDate(0, 0, -(days - 1))
	out := make([]config.DailyUsage, days)
	byDate := make(map[string]int, days)
	for i := range out {
		out[i].Date = start.AddDate(0, 0, i).Format("2006-01-02")
		byDate[out[i].Date] = i
	}
	rows, err := s.db.Query(`SELECT date(ts, 'unixepoch', 'localtime') AS day,
			COUNT(*),
			COALESCE(SUM(COALESCE(prompt_tokens,0)),0),
			COALESCE(SUM(COALESCE(completion_tokens,0)),0)
		FROM request_log
		WHERE api_key_id = ? AND ts >= ?
		GROUP BY day`, keyID, start.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day string
		var req, prompt, completion int64
		if err := rows.Scan(&day, &req, &prompt, &completion); err != nil {
			return nil, err
		}
		if i, ok := byDate[day]; ok {
			out[i].Requests = req
			out[i].PromptTokens = prompt
			out[i].CompletionTokens = completion
			out[i].TotalTokens = prompt + completion
		}
	}
	return out, rows.Err()
}

// UsersUsageSummary aggregates every end user: user count, cumulative
// requests/tokens from key_usage, and today's requests/tokens from
// request_log rows with a user api_key_id (global-key traffic excluded),
// using the server-local day boundary.
func (s *Store) UsersUsageSummary() (config.UsersUsageSummary, error) {
	var sum config.UsersUsageSummary
	if err := s.db.QueryRow("SELECT COUNT(*) FROM end_users").Scan(&sum.TotalUsers); err != nil {
		return sum, err
	}
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(requests),0), COALESCE(SUM(total_tokens),0)
		FROM key_usage`).Scan(&sum.TotalRequests, &sum.TotalTokens); err != nil {
		return sum, err
	}
	midnight := localMidnight(time.Now()).Unix()
	err := s.db.QueryRow(`SELECT COUNT(*),
			COALESCE(SUM(COALESCE(prompt_tokens,0) + COALESCE(completion_tokens,0)),0)
		FROM request_log
		WHERE COALESCE(api_key_id,'') != '' AND ts >= ?`, midnight).
		Scan(&sum.TodayRequests, &sum.TodayTokens)
	return sum, err
}
