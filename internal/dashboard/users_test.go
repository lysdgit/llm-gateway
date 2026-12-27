package dashboard

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/config"
	"llm-gateway/internal/registry"
	"llm-gateway/internal/store"
)

func TestUsersCRUDHandlers(t *testing.T) {
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	reg := registry.New()
	if err := reg.Reload(st); err != nil {
		t.Fatal(err)
	}
	api := &apiHandlers{d: &Deps{Store: st, Reg: reg}}

	call := func(handler http.HandlerFunc, method, target, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, target, bytes.NewReader([]byte(body)))
		// PathValue needs the mux pattern values; set them manually.
		if strings.Contains(target, "/users/") {
			id := strings.Split(strings.TrimPrefix(target, "/dashboard/api/users/"), "/")[0]
			req.SetPathValue("id", id)
		}
		handler(rec, req)
		return rec
	}

	// Create: returns the plaintext key exactly once, with the prefix.
	rec := call(api.createUser, "POST", "/dashboard/api/users",
		`{"name":"Alice","quota_type":"tokens","quota_limit":1000,"rate_limit_rpm":30}`)
	if rec.Code != 201 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created struct {
		User struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"user"`
		Key struct {
			KeyPrefix string `json:"key_prefix"`
			QuotaType string `json:"quota_type"`
		} `json:"key"`
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(created.APIKey, auth.UserKeyPrefix) {
		t.Fatalf("plaintext key missing prefix: %q", created.APIKey)
	}
	if !strings.HasPrefix(created.APIKey, created.Key.KeyPrefix) {
		t.Fatalf("key_prefix %q is not a prefix of the plaintext", created.Key.KeyPrefix)
	}
	// Only the hash is stored: lookup by hash works, plaintext is not in DB.
	if rec2, err := st.LookupKeyByHash(auth.HashUserKey(created.APIKey)); err != nil || rec2 == nil {
		t.Fatalf("hash lookup: %+v err=%v", rec2, err)
	}

	// List: no plaintext anywhere.
	rec = call(api.listUsers, "GET", "/dashboard/api/users", "")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), created.APIKey) {
		t.Fatalf("list leaks plaintext or failed: %d %s", rec.Code, rec.Body)
	}

	// List carries summary + per-user today/daily usage stats.
	key0, err := st.GetKeyByUserID(created.User.ID)
	if err != nil || key0 == nil {
		t.Fatalf("get created key: %+v err=%v", key0, err)
	}
	pt, ct := 10, 5
	if err := st.RecordKeyUsage(key0.ID, "model-a", &pt, &ct); err != nil {
		t.Fatal(err)
	}
	if err := st.LogRequest(config.LogEntry{
		Timestamp: time.Now().Unix(), ModelIn: "model-a", ProviderUsed: "p1",
		Endpoint: "chat.completions", Status: 200,
		PromptTokens: &pt, CompletionTokens: &ct,
		UserID: created.User.ID, APIKeyID: key0.ID,
	}); err != nil {
		t.Fatal(err)
	}
	rec = call(api.listUsers, "GET", "/dashboard/api/users", "")
	if rec.Code != 200 {
		t.Fatalf("list with stats: %d %s", rec.Code, rec.Body)
	}
	var listed struct {
		Summary config.UsersUsageSummary `json:"summary"`
		Users   []struct {
			Usage config.KeyUsageStats `json:"usage"`
			Today config.DailyUsage    `json:"today"`
			Daily []config.DailyUsage  `json:"daily"`
		} `json:"users"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if listed.Summary.TotalUsers != 1 || listed.Summary.TotalRequests != 1 ||
		listed.Summary.TotalTokens != 15 || listed.Summary.TodayRequests != 1 ||
		listed.Summary.TodayTokens != 15 {
		t.Fatalf("summary: %+v", listed.Summary)
	}
	if len(listed.Users) != 1 || len(listed.Users[0].Daily) != 30 ||
		listed.Users[0].Today.Requests != 1 || listed.Users[0].Today.TotalTokens != 15 ||
		len(listed.Users[0].Usage.ByModel) != 1 {
		t.Fatalf("user stats: %+v", listed.Users)
	}

	// Invalid quota combos are 400.
	rec = call(api.createUser, "POST", "/dashboard/api/users", `{"name":"Bob","quota_type":"tokens","quota_limit":0}`)
	if rec.Code != 400 {
		t.Fatalf("tokens quota with 0 limit: %d %s", rec.Code, rec.Body)
	}
	rec = call(api.createUser, "POST", "/dashboard/api/users", `{"name":"Bob","quota_type":"bogus","quota_limit":5}`)
	if rec.Code != 400 {
		t.Fatalf("bogus quota type: %d %s", rec.Code, rec.Body)
	}

	// Update: switch quota to requests, set expiry, disable key.
	uid := created.User.ID
	rec = call(api.updateUser, "PUT", "/dashboard/api/users/"+uid,
		`{"quota_type":"requests","quota_limit":10,"expires_at":1893456000,"key_enabled":false}`)
	if rec.Code != 200 {
		t.Fatalf("update: %d %s", rec.Code, rec.Body)
	}
	key, err := st.GetKeyByUserID(uid)
	if err != nil || key == nil || key.QuotaType != "requests" || key.QuotaLimit != 10 || key.Enabled ||
		key.ExpiresAt == nil || *key.ExpiresAt != 1893456000 {
		t.Fatalf("updated key: %+v err=%v", key, err)
	}
	// Explicit null clears expiry.
	rec = call(api.updateUser, "PUT", "/dashboard/api/users/"+uid, `{"expires_at":null,"key_enabled":true}`)
	if rec.Code != 200 {
		t.Fatalf("clear expiry: %d %s", rec.Code, rec.Body)
	}
	key, _ = st.GetKeyByUserID(uid)
	if key.ExpiresAt != nil || !key.Enabled {
		t.Fatalf("expiry not cleared: %+v", key)
	}

	// Reset: new plaintext, old hash gone.
	rec = call(api.resetUserKey, "POST", "/dashboard/api/users/"+uid+"/reset-key", `{}`)
	if rec.Code != 200 {
		t.Fatalf("reset: %d %s", rec.Code, rec.Body)
	}
	var reset struct {
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reset); err != nil {
		t.Fatal(err)
	}
	if reset.APIKey == "" || reset.APIKey == created.APIKey {
		t.Fatalf("reset did not issue a new key: %q", reset.APIKey)
	}
	if rec2, _ := st.LookupKeyByHash(auth.HashUserKey(created.APIKey)); rec2 != nil {
		t.Fatal("old key still resolves after reset")
	}

	// Delete.
	rec = call(api.deleteUser, "DELETE", "/dashboard/api/users/"+uid, "")
	if rec.Code != 200 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if u, _ := st.GetEndUser(uid); u != nil {
		t.Fatal("user survived delete")
	}
	rec = call(api.deleteUser, "DELETE", "/dashboard/api/users/"+uid, "")
	if rec.Code != 404 {
		t.Fatalf("delete missing user: %d", rec.Code)
	}
}
