package store

import (
	"testing"
	"time"

	"llm-gateway/internal/config"
)

func TestEndUserKeyLifecycleAndUsage(t *testing.T) {
	st := open(t)
	user := config.EndUser{ID: "user-1", Name: "Alice", Enabled: true}
	key := config.UserAPIKey{
		ID: "key-1", UserID: user.ID, Name: "Alice", KeyPrefix: "sk-gw-abcd1234",
		Enabled: true, QuotaType: config.QuotaTokens, QuotaLimit: 1000, RateLimitRPM: 60,
	}
	if err := st.CreateUserWithKey(user, key, "hash-1"); err != nil {
		t.Fatal(err)
	}

	// One key per user: a second key row for the same user is rejected.
	dup := key
	dup.ID = "key-2"
	if err := st.CreateUserKey(dup, "hash-2"); err == nil {
		t.Fatal("second key for same user should violate UNIQUE(user_id)")
	}

	got, err := st.GetKeyByUserID(user.ID)
	if err != nil || got == nil || got.ID != key.ID || got.QuotaType != config.QuotaTokens {
		t.Fatalf("get key by user: %+v err=%v", got, err)
	}

	// Lookup by hash joins the user.
	rec, err := st.LookupKeyByHash("hash-1")
	if err != nil || rec == nil || rec.UserName != "Alice" || !rec.UserEnabled {
		t.Fatalf("lookup by hash: %+v err=%v", rec, err)
	}
	if rec, err := st.LookupKeyByHash("nope"); err != nil || rec != nil {
		t.Fatalf("lookup unknown hash: %+v err=%v", rec, err)
	}

	// Usage accounting: per-model rows, totals, nil usage counts request only.
	pt, ct := 10, 5
	if err := st.RecordKeyUsage(key.ID, "model-a", &pt, &ct); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordKeyUsage(key.ID, "model-a", &pt, &ct); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordKeyUsage(key.ID, "model-b", nil, nil); err != nil {
		t.Fatal(err)
	}
	stats, err := st.GetKeyUsageStats(key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Requests != 3 || stats.PromptTokens != 20 || stats.CompletionTokens != 10 || stats.TotalTokens != 30 {
		t.Fatalf("stats totals: %+v", stats)
	}
	if len(stats.ByModel) != 2 || stats.ByModel[0].Model != "model-a" || stats.ByModel[0].Requests != 2 {
		t.Fatalf("stats by model: %+v", stats.ByModel)
	}
	reqs, toks, err := st.KeyUsageTotals(key.ID)
	if err != nil || reqs != 3 || toks != 30 {
		t.Fatalf("totals: reqs=%d toks=%d err=%v", reqs, toks, err)
	}
	// last_used_at stamped.
	got, _ = st.GetKeyByUserID(user.ID)
	if got.LastUsedAt == nil {
		t.Fatal("last_used_at not stamped")
	}

	// Reset replaces hash, keeps usage.
	found, err := st.ResetUserKey(user.ID, "sk-gw-ffff0000", "hash-new")
	if err != nil || !found {
		t.Fatalf("reset: found=%v err=%v", found, err)
	}
	if rec, _ := st.LookupKeyByHash("hash-1"); rec != nil {
		t.Fatal("old hash still resolves after reset")
	}
	if rec, _ := st.LookupKeyByHash("hash-new"); rec == nil {
		t.Fatal("new hash does not resolve after reset")
	}
	if reqs, _, _ := st.KeyUsageTotals(key.ID); reqs != 3 {
		t.Fatalf("usage lost on reset: %d", reqs)
	}

	// Update patch: quota type switch + expiry clear.
	qt := config.QuotaRequests
	ql := int64(10)
	if _, err := st.UpdateUserKey(key.ID, UserKeyPatch{QuotaType: &qt, QuotaLimit: &ql}); err != nil {
		t.Fatal(err)
	}
	got, _ = st.GetKeyByUserID(user.ID)
	if got.QuotaType != config.QuotaRequests || got.QuotaLimit != 10 {
		t.Fatalf("patch not applied: %+v", got)
	}

	// Delete user cascades key + usage.
	found, err = st.DeleteEndUser(user.ID)
	if err != nil || !found {
		t.Fatalf("delete user: found=%v err=%v", found, err)
	}
	if k, _ := st.GetKeyByUserID(user.ID); k != nil {
		t.Fatal("key survived user delete")
	}
	if reqs, _, _ := st.KeyUsageTotals(key.ID); reqs != 0 {
		t.Fatalf("usage survived user delete: %d", reqs)
	}
}

func TestExportImportUsers(t *testing.T) {
	st := open(t)
	user := config.EndUser{ID: "user-1", Name: "Bob", Enabled: true}
	key := config.UserAPIKey{
		ID: "key-1", UserID: user.ID, Name: "Bob", KeyPrefix: "sk-gw-1234abcd",
		Enabled: true, QuotaType: config.QuotaRequests, QuotaLimit: 5,
	}
	if err := st.CreateUserWithKey(user, key, "deadbeefhash"); err != nil {
		t.Fatal(err)
	}
	pt, ct := 3, 4
	if err := st.RecordKeyUsage(key.ID, "m", &pt, &ct); err != nil {
		t.Fatal(err)
	}
	// Export requires at least one INSERT overall; add a provider too.
	if err := st.UpsertProvider(config.Provider{ID: "p1", BaseURL: "https://x", AuthKey: "k", Model: "m", Weight: 1, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	dump, err := st.ExportSQL()
	if err != nil {
		t.Fatal(err)
	}

	st2 := open(t)
	if err := st2.ImportSQL(dump); err != nil {
		t.Fatalf("import: %v\ndump:\n%s", err, dump)
	}
	rec, err := st2.LookupKeyByHash("deadbeefhash")
	if err != nil || rec == nil || rec.UserName != "Bob" {
		t.Fatalf("restored key lookup: %+v err=%v", rec, err)
	}
	if reqs, toks, _ := st2.KeyUsageTotals(key.ID); reqs != 1 || toks != 7 {
		t.Fatalf("restored usage: reqs=%d toks=%d", reqs, toks)
	}
}

func TestKeyDailyUsageAndUsersSummary(t *testing.T) {
	st := open(t)
	user := config.EndUser{ID: "user-1", Name: "Alice", Enabled: true}
	key := config.UserAPIKey{ID: "key-1", UserID: user.ID, Name: "Alice",
		KeyPrefix: "sk-gw-abcd1234", Enabled: true, QuotaType: config.QuotaNone}
	if err := st.CreateUserWithKey(user, key, "hash-1"); err != nil {
		t.Fatal(err)
	}
	pt, ct := 10, 5
	if err := st.RecordKeyUsage(key.ID, "model-a", &pt, &ct); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	log := func(ts int64, keyID string, prompt, completion *int) {
		t.Helper()
		if err := st.LogRequest(config.LogEntry{
			Timestamp: ts, ModelIn: "model-a", ProviderUsed: "p1",
			Endpoint: "chat.completions", Status: 200,
			PromptTokens: prompt, CompletionTokens: completion,
			UserID: user.ID, APIKeyID: keyID,
		}); err != nil {
			t.Fatal(err)
		}
	}
	p1, c1 := 10, 5
	p2, c2 := 3, 2
	log(midnight.Add(time.Hour).Unix(), key.ID, &p1, &c1)                   // today
	log(midnight.Add(2*time.Hour).Unix(), key.ID, nil, nil)                 // today, NULL tokens
	log(midnight.AddDate(0, 0, -1).Add(time.Hour).Unix(), key.ID, &p2, &c2) // yesterday
	log(midnight.AddDate(0, 0, -40).Unix(), key.ID, &p1, &c1)               // outside 30d window
	log(midnight.Add(time.Hour).Unix(), "", &p1, &c1)                       // global key: excluded

	daily, err := st.KeyDailyUsage(key.ID, 30)
	if err != nil {
		t.Fatal(err)
	}
	if len(daily) != 30 {
		t.Fatalf("daily len = %d, want 30 zero-filled days", len(daily))
	}
	today := daily[29]
	if today.Date != midnight.Format("2006-01-02") || today.Requests != 2 ||
		today.PromptTokens != 10 || today.CompletionTokens != 5 || today.TotalTokens != 15 {
		t.Fatalf("today: %+v", today)
	}
	yesterday := daily[28]
	if yesterday.Requests != 1 || yesterday.TotalTokens != 5 {
		t.Fatalf("yesterday: %+v", yesterday)
	}
	if daily[0].Requests != 0 {
		t.Fatalf("oldest day should be zero-filled: %+v", daily[0])
	}

	sum, err := st.UsersUsageSummary()
	if err != nil {
		t.Fatal(err)
	}
	if sum.TotalUsers != 1 || sum.TotalRequests != 1 || sum.TotalTokens != 15 {
		t.Fatalf("summary cumulative: %+v", sum)
	}
	if sum.TodayRequests != 2 || sum.TodayTokens != 15 {
		t.Fatalf("summary today (global key must be excluded): %+v", sum)
	}
}
