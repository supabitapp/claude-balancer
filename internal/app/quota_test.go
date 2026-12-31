package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	reset := time.Date(2099, 1, 2, 3, 4, 5, 123456000, time.UTC)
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
	check := func(weekly float64) {
		t.Helper()
		req := httptest.NewRequest("GET", "/v1/quota", nil)
		req.Header.Set("Authorization", "Bearer private-key")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("status = %d, headers = %v", w.Code, w.Header())
		}
		expected := fmt.Sprintf(`{"version":1,"accounts":[
			{"id":"9e5f715eec66390609cce1cb110ab12d","label":"p***e@***.com·9e5f71","windows":[]},
			{"id":"bc50d1cd1980a408e543fc11801e02fb","label":"p***e@***.com·bc50d1","windows":[
				{"id":"five_hour","kind":"session","label":"5 hours","usedPercent":0,"resetsAt":"2099-01-02T03:04:05.123456Z"},
				{"id":"seven_day","kind":"weekly","label":"Weekly","usedPercent":%g},
				{"id":"seven_day_fable","kind":"weekly","label":"Fable weekly","usedPercent":100,"resetsAt":"2099-01-02T04:04:05.123456Z"}
			]}
		]}`, weekly)
		var got, want any
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(expected), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("quota response = %s, want %s", w.Body, expected)
		}
	}
	check(32.75)
	first.AccessToken = "rotated"
	first.secondary.usedPercent = 64
	check(64)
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

func TestQuotaAccountLabels(t *testing.T) {
	known := testAccount("alex", 0)
	unknown := testAccount("unknown", 0)
	unknown.IDToken = `{"account_id":"unknown"}`
	malformed := testAccount("malformed", 0)
	malformed.IDToken = `{"account_id":"malformed","email":"invalid"}`
	s := newTestServer(t, []*Account{known, unknown, malformed})
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/quota", nil))
	var out quotaResponse
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Accounts) != 3 {
		t.Fatalf("quota = %s, error = %v", w.Body, err)
	}
	if got := out.Accounts[2].Label; got != "a***x@***.com" {
		t.Fatalf("masked label = %q", got)
	}
	for _, entry := range out.Accounts[:2] {
		if entry.Label != "Account "+entry.ID[:8] {
			t.Fatalf("fallback label = %q", entry.Label)
		}
	}
}
