package app

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestQuotaClientKey(t *testing.T) {
	s := newTestServer(t, nil)
	store := s.pool.store
	s.lookupAPIKey = store.apiKeyName
	key := storedAPIKey{Name: "usage", Secret: "synthetic-secret", CreatedAt: time.Now()}
	if err := store.addAPIKey(key); err != nil {
		t.Fatal(err)
	}
	handler := s.routes()
	check := func(method, header, value string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, "/v1/quota", nil)
		if header != "" {
			req.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s with %q returned %d, want %d", method, header, w.Code, want)
		}
		if want == http.StatusOK && strings.TrimSpace(w.Body.String()) != `{"version":1,"accounts":[]}` {
			t.Fatalf("empty pool response = %s", w.Body)
		}
	}
	check("GET", "", "", http.StatusUnauthorized)
	check("GET", "Authorization", "Bearer invalid", http.StatusUnauthorized)
	check("GET", "Authorization", "Bearer "+key.Secret, http.StatusOK)
	check("GET", "x-api-key", key.Secret, http.StatusOK)
	check("POST", "Authorization", "Bearer "+key.Secret, http.StatusMethodNotAllowed)
	if revoked, err := store.revokeAPIKey(key.Name, time.Now()); err != nil || !revoked {
		t.Fatalf("revoked = %t, error = %v", revoked, err)
	}
	check("GET", "Authorization", "Bearer "+key.Secret, http.StatusUnauthorized)
	s.lookupAPIKey = nil
	check("GET", "", "", http.StatusOK)
}

func TestQuotaCachedAccounts(t *testing.T) {
	now := time.Now()
	reset := now.Add(time.Hour).Truncate(time.Second)
	first := testAccount("private-user", 0)
	first.IDToken = `{"account_id":"private-user","organization_id":"private-org-a","email":"private@example.com"}`
	first.Paused = true
	first.primary.resetsAt = reset
	first.secondary.usedPercent = 32.75
	first.fable = window{usedPercent: 102, seenAt: now, resetsAt: reset.Add(time.Hour)}
	second := testAccount("private-user", 10)
	second.IDToken = `{"account_id":"private-user","organization_id":"private-org-b","email":"private@example.com"}`
	second.primary.resetsAt = now.Add(-time.Minute)
	second.secondary = window{}
	s := newTestServer(t, []*Account{first, second})
	s.client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("quota request contacted upstream")
		return nil, errors.New("unexpected request")
	})
	s.lookupAPIKey = func(key string) (string, bool, error) {
		return "private-client", key == "private-key", nil
	}
	handler := s.routes()
	fetch := func() (quotaAccount, quotaAccount) {
		t.Helper()
		req := httptest.NewRequest("GET", "/v1/quota", nil)
		req.Header.Set("Authorization", "Bearer private-key")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status = %d, headers = %v", w.Code, w.Header())
		}
		body := w.Body.String()
		for _, forbidden := range []string{"private", "example.com", "providerInstanceId", "token-", "refresh-"} {
			if strings.Contains(body, forbidden) {
				t.Fatalf("unexpected %q in %s", forbidden, body)
			}
		}
		var response quotaResponse
		decoder := json.NewDecoder(w.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&response); err != nil {
			t.Fatal(err)
		}
		if response.Version != 1 || len(response.Accounts) != 2 || !strings.Contains(body, `"usedPercent":0`) || strings.Count(body, `"resetsAt"`) != 2 {
			t.Fatalf("invalid quota response = %s", body)
		}
		a, b := response.Accounts[0], response.Accounts[1]
		if a.ID == "" || b.ID == "" || a.ID == b.ID || a.Label == "" || b.Label == "" || a.Label == b.Label {
			t.Fatalf("indistinguishable accounts = %s", body)
		}
		if len(a.Windows) == 0 {
			return b, a
		}
		return a, b
	}
	measured, empty := fetch()
	if empty.Windows == nil || len(empty.Windows) != 0 {
		t.Fatalf("unknown or expired windows = %#v", empty.Windows)
	}
	want := []quotaWindow{
		{ID: "five_hour", Kind: "session", Label: "5 hours", UsedPercent: 0, ResetsAt: reset.UTC()},
		{ID: "seven_day", Kind: "weekly", Label: "Weekly", UsedPercent: 32.75},
		{ID: "seven_day_fable", Kind: "weekly", Label: "Fable weekly", UsedPercent: 100, ResetsAt: reset.Add(time.Hour).UTC()},
	}
	if !slices.Equal(measured.Windows, want) {
		t.Fatalf("windows = %+v, want %+v", measured.Windows, want)
	}
	first.AccessToken = "rotated"
	first.secondary.usedPercent = 64
	updated, _ := fetch()
	want[1].UsedPercent = 64
	if updated.ID != measured.ID || updated.Label != measured.Label || !slices.Equal(updated.Windows, want) {
		t.Fatalf("updated account = %+v", updated)
	}
}

func TestQuotaInvalidReadings(t *testing.T) {
	now := time.Now()
	for _, invalid := range []window{
		{seenAt: now, usedPercent: math.NaN()},
		{seenAt: now, usedPercent: math.Inf(1)},
		{seenAt: now, resetsAt: now},
		{seenAt: now, resetsAt: time.UnixMilli(math.MaxInt64)},
		{usedPercent: 25},
	} {
		candidate := routingCandidate{
			primary:   invalid,
			secondary: window{seenAt: now, usedPercent: -1},
		}
		got := candidate.quota(now).Windows
		if len(got) != 1 || got[0].ID != "seven_day" || got[0].UsedPercent != 0 {
			t.Fatalf("windows for %+v = %+v", invalid, got)
		}
	}
}
