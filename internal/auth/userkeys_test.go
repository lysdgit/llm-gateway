package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/config"
	"llm-gateway/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// makeUser creates a user with its single key and returns the plaintext.
func makeUser(t *testing.T, st *store.Store, mutate func(*config.UserAPIKey)) (config.EndUser, config.UserAPIKey, string) {
	t.Helper()
	plain, err := GenerateUserKey()
	if err != nil {
		t.Fatal(err)
	}
	user := config.EndUser{ID: "user-1", Name: "Alice", Enabled: true}
	key := config.UserAPIKey{
		ID: "key-1", UserID: user.ID, Name: "Alice",
		KeyPrefix: plain[:len(UserKeyPrefix)+8], Enabled: true,
		QuotaType: config.QuotaNone,
	}
	if mutate != nil {
		mutate(&key)
	}
	if err := st.CreateUserWithKey(user, key, HashUserKey(plain)); err != nil {
		t.Fatalf("create user: %v", err)
	}
	return user, key, plain
}

func serve(t *testing.T, st *store.Store, token string) (*httptest.ResponseRecorder, *Identity) {
	t.Helper()
	var got *Identity
	h := UserKeyAuth("global-secret", st)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := IdentityFromContext(r.Context())
		got = &id
		w.WriteHeader(200)
	}))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	h.ServeHTTP(rec, req)
	return rec, got
}

func TestUserKeyAuthValidAndGlobalFallback(t *testing.T) {
	st := openStore(t)
	user, key, plain := makeUser(t, st, nil)

	rec, id := serve(t, st, plain)
	if rec.Code != 200 {
		t.Fatalf("valid user key: status %d body %s", rec.Code, rec.Body)
	}
	if id == nil || id.UserID != user.ID || id.KeyID != key.ID {
		t.Fatalf("identity not injected: %+v", id)
	}

	// Global key still works, with empty identity.
	rec, id = serve(t, st, "global-secret")
	if rec.Code != 200 || id == nil || id.KeyID != "" {
		t.Fatalf("global key: status %d identity %+v", rec.Code, id)
	}

	// Unknown user-style key and garbage both 401.
	if rec, _ := serve(t, st, UserKeyPrefix+strings.Repeat("0", 64)); rec.Code != 401 {
		t.Fatalf("unknown user key: status %d", rec.Code)
	}
	if rec, _ := serve(t, st, "nope"); rec.Code != 401 {
		t.Fatalf("garbage key: status %d", rec.Code)
	}
	if rec, _ := serve(t, st, ""); rec.Code != 401 {
		t.Fatalf("missing key: status %d", rec.Code)
	}
}

func TestUserKeyAuthDisabledExpiredDeleted(t *testing.T) {
	// Key disabled.
	st := openStore(t)
	_, _, plain := makeUser(t, st, func(k *config.UserAPIKey) { k.Enabled = false })
	if rec, _ := serve(t, st, plain); rec.Code != 403 || !strings.Contains(rec.Body.String(), "key_disabled") {
		t.Fatalf("disabled key: %d %s", rec.Code, rec.Body)
	}

	// User disabled.
	st = openStore(t)
	user, _, plain := makeUser(t, st, nil)
	off := false
	if _, err := st.UpdateEndUser(user.ID, nil, &off); err != nil {
		t.Fatal(err)
	}
	if rec, _ := serve(t, st, plain); rec.Code != 403 || !strings.Contains(rec.Body.String(), "user_disabled") {
		t.Fatalf("disabled user: %d %s", rec.Code, rec.Body)
	}

	// Expired.
	st = openStore(t)
	past := time.Now().Add(-time.Hour).Unix()
	_, _, plain = makeUser(t, st, func(k *config.UserAPIKey) { k.ExpiresAt = &past })
	if rec, _ := serve(t, st, plain); rec.Code != 403 || !strings.Contains(rec.Body.String(), "key_expired") {
		t.Fatalf("expired key: %d %s", rec.Code, rec.Body)
	}

	// Deleted user (key cascades) -> 401.
	st = openStore(t)
	user, _, plain = makeUser(t, st, nil)
	if _, err := st.DeleteEndUser(user.ID); err != nil {
		t.Fatal(err)
	}
	if rec, _ := serve(t, st, plain); rec.Code != 401 {
		t.Fatalf("deleted user key: %d %s", rec.Code, rec.Body)
	}
}

func TestUserKeyResetInvalidatesOld(t *testing.T) {
	st := openStore(t)
	user, _, plain := makeUser(t, st, nil)
	newPlain, err := GenerateUserKey()
	if err != nil {
		t.Fatal(err)
	}
	found, err := st.ResetUserKey(user.ID, newPlain[:len(UserKeyPrefix)+8], HashUserKey(newPlain))
	if err != nil || !found {
		t.Fatalf("reset: found=%v err=%v", found, err)
	}
	if rec, _ := serve(t, st, plain); rec.Code != 401 {
		t.Fatalf("old key after reset: %d", rec.Code)
	}
	if rec, _ := serve(t, st, newPlain); rec.Code != 200 {
		t.Fatalf("new key after reset: %d %s", rec.Code, rec.Body)
	}
}

func TestUserKeyQuotaTokensAndRequests(t *testing.T) {
	// Token quota.
	st := openStore(t)
	_, key, plain := makeUser(t, st, func(k *config.UserAPIKey) {
		k.QuotaType = config.QuotaTokens
		k.QuotaLimit = 100
	})
	if rec, _ := serve(t, st, plain); rec.Code != 200 {
		t.Fatalf("under token quota: %d", rec.Code)
	}
	pt, ct := 60, 50
	if err := st.RecordKeyUsage(key.ID, "m1", &pt, &ct); err != nil {
		t.Fatal(err)
	}
	if rec, _ := serve(t, st, plain); rec.Code != 403 || !strings.Contains(rec.Body.String(), "quota_exceeded") {
		t.Fatalf("over token quota: %d %s", rec.Code, rec.Body)
	}

	// Request quota.
	st = openStore(t)
	_, key, plain = makeUser(t, st, func(k *config.UserAPIKey) {
		k.QuotaType = config.QuotaRequests
		k.QuotaLimit = 2
	})
	for i := 0; i < 2; i++ {
		if err := st.RecordKeyUsage(key.ID, "m1", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if rec, _ := serve(t, st, plain); rec.Code != 403 || !strings.Contains(rec.Body.String(), "quota_exceeded") {
		t.Fatalf("over request quota: %d %s", rec.Code, rec.Body)
	}
}

func TestUserKeyRateLimit(t *testing.T) {
	st := openStore(t)
	_, _, plain := makeUser(t, st, func(k *config.UserAPIKey) { k.RateLimitRPM = 2 })
	// One middleware instance so the limiter state is shared across calls.
	h := UserKeyAuth("global-secret", st)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
		req.Header.Set("Authorization", "Bearer "+plain)
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("request %d within limit: %d", i+1, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer "+plain)
	h.ServeHTTP(rec, req)
	if rec.Code != 429 {
		t.Fatalf("over rate limit: %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 must carry Retry-After")
	}
	if !strings.Contains(rec.Body.String(), "rate_limit_exceeded") {
		t.Fatalf("429 body: %s", rec.Body)
	}
}
