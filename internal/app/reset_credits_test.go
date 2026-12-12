package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type resetCreditUpstream struct {
	t          *testing.T
	grants     string
	result     string
	claims     []map[string]string
	claimTimes []time.Time
	polling    []string
}

func (u *resetCreditUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer access-token" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" || !strings.HasPrefix(r.UserAgent(), "claude-cli/") || !strings.HasSuffix(r.UserAgent(), " (external, cli)") {
		u.t.Errorf("unexpected credentials on %s %s", r.Method, r.URL)
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/oauth/usage" && r.URL.Query().Has(resetCreditProgram):
		u.polling = append(u.polling, r.URL.RawQuery)
		io.WriteString(w, u.grants)
	case r.Method == http.MethodGet:
		io.WriteString(w, `{}`)
	case r.Method == http.MethodPost && r.URL.Path == "/api/organizations/org-1/reset_rate_limits":
		var claim map[string]string
		if err := json.NewDecoder(r.Body).Decode(&claim); err != nil {
			u.t.Error(err)
		}
		u.claims = append(u.claims, claim)
		u.claimTimes = append(u.claimTimes, time.Now())
		if strings.Contains(u.result, `"reset"`) {
			u.grants = strings.Replace(u.grants, `"id":"weekly_b","label":"Weekly reset","resets_left":1`, `"id":"weekly_b","label":"Weekly reset","resets_left":0`, 1)
		}
		io.WriteString(w, u.result)
	default:
		u.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

func newResetAccount() *Account {
	return accountFromState(accountState{
		IDToken:     claudeIdentityToken(claudeCredentials{AccountID: "account", OrganizationID: "org-1", Email: "a@example.com"}),
		AccessToken: "access-token",
		LastRefresh: time.Now(),
	})
}

func newResetCreditServer(t *testing.T, upstream *resetCreditUpstream) (*server, *Account) {
	t.Helper()
	upstream.t = t
	api := httptest.NewServer(upstream)
	t.Cleanup(api.Close)
	previousAccount, previousOrganization, previousProfile := accountAPIBaseURL, organizationAPIBaseURL, claudeOAuthProfileURL
	accountAPIBaseURL = api.URL + "/api/oauth"
	organizationAPIBaseURL = api.URL + "/api/organizations"
	claudeOAuthProfileURL = api.URL + "/api/oauth/profile"
	t.Cleanup(func() {
		accountAPIBaseURL, organizationAPIBaseURL, claudeOAuthProfileURL = previousAccount, previousOrganization, previousProfile
	})
	account := newResetAccount()
	return newTestServer(t, []*Account{account}), account
}

func useBankedReset(srv *server, account *Account, credit string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/admin/accounts/reset", nil)
	request.PostForm = url.Values{"account": {account.id()}, "credit": {credit}}
	recorder := httptest.NewRecorder()
	srv.adminBankedReset(recorder, request, adminSession{}, account)
	return recorder
}

const testResetGrants = `{"cedar_ember":{"eligible":true,"next_grant_id":"weekly_b","grants":[
	{"id":"session_a","label":"5-hour reset","resets_left":2,"ends_at":"2099-01-02T00:00:00Z","usable_now":false,"type":"session"},
	{"id":"weekly_b","label":"Weekly reset","resets_left":1,"ends_at":"2099-01-01T00:00:00+00:00","usable_now":true,"type":"full"},
	{"id":"fable_d","label":"Fable reset","resets_left":1,"type":"full","gives_back_weekly":true},
	{"id":"fable_e","label":"Second Fable reset","resets_left":1,"type":"full","gives_back_weekly":true},
	{"id":"paused_c","label":"Paused reset","resets_left":4,"paused":true}
]}}`

func TestPollResetCreditsOffersTheNextUsableGrant(t *testing.T) {
	upstream := &resetCreditUpstream{grants: testResetGrants}
	srv, account := newResetCreditServer(t, upstream)
	for _, userAgent := range []string{"claude-cli/9.9.9 (external, sdk-ts)", "claude-cli/9.9.9 (external, cli)"} {
		request := httptest.NewRequest(http.MethodGet, "/v1/messages", nil)
		request.Header.Set("User-Agent", userAgent)
		srv.claudeMessagesHTTP(httptest.NewRecorder(), request)
		if err := srv.pollResetCredits(t.Context(), account); err != nil {
			t.Fatal(err)
		}
	}
	upstream.polling = upstream.polling[1:]
	if len(upstream.polling) != 1 || upstream.polling[0] != "cedar_ember=1&skip_spend=1" {
		t.Fatalf("poll queries = %q", upstream.polling)
	}
	now := time.Now()
	stats := srv.currentStats(now).Accounts[0]
	if stats.BankedResets == nil || *stats.BankedResets != 5 {
		t.Fatalf("banked resets = %v, want 5", stats.BankedResets)
	}
	page := httptest.NewRecorder()
	srv.renderAdmin(page, httptest.NewRequest(http.MethodGet, "/admin", nil), adminSession{}, "", "", http.StatusOK)
	body := page.Body.String()
	weekly, session := strings.Index(body, `name="credit" value="weekly_b"`), strings.Index(body, `name="credit" value="session_a"`)
	if weekly < 0 || session < weekly || strings.Contains(body, `value="paused_c"`) || !strings.Contains(body, `title="1 × Weekly reset. Expires in`) ||
		!strings.Contains(body, `>reset all <span class="reset-count">×1</span></button>`) ||
		!strings.Contains(body, `>reset 5h <span class="reset-count">×2</span></button>`) ||
		strings.Count(body, `>reset Fable <span class="reset-count">×2</span></button>`) != 1 || strings.Contains(body, `value="fable_e"`) {
		t.Fatalf("admin page reset buttons are wrong: %s", body)
	}
	public := httptest.NewRecorder()
	srv.dashboardPage(public, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	body = public.Body.String()
	if !strings.Contains(body, `>all <span class="reset-count">×1</span></span><span class="dot">·</span>`) ||
		!strings.Contains(body, `>5h <span class="reset-count">×2</span>`) || !strings.Contains(body, `>Fable <span class="reset-count">×2</span>`) ||
		!strings.Contains(body, "data-tooltip=\"1 × Fable reset. Does not expire\n1 × Second Fable reset. Does not expire\"") ||
		strings.Contains(body, "weekly_b") || strings.Contains(body, "Paused") {
		t.Fatalf("public dashboard reset credits are wrong: %s", body)
	}
}

func TestPollResetCreditsHidesIneligibleAccounts(t *testing.T) {
	for _, body := range []string{`{}`, `{"cedar_ember":{"eligible":false,"ineligible_reason":"tier"}}`} {
		srv, account := newResetCreditServer(t, &resetCreditUpstream{grants: body})
		if err := srv.pollResetCredits(t.Context(), account); err != nil {
			t.Fatal(err)
		}
		if stats := srv.currentStats(time.Now()).Accounts[0]; stats.BankedResets != nil {
			t.Fatalf("banked resets for %s = %d, want unknown", body, *stats.BankedResets)
		}
	}
}

func TestAdminBankedResetRedeemsTheChosenGrant(t *testing.T) {
	upstream := &resetCreditUpstream{grants: testResetGrants, result: `{"result":"reset","resets_left":0}`}
	srv, account := newResetCreditServer(t, upstream)
	account.extendCooldown(time.Now().Add(time.Hour))
	account.coolModel("claude-opus-5-5", http.Header{})
	recorder := useBankedReset(srv, account, "weekly_b")
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "Banked reset applied.") {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if len(upstream.claims) != 1 {
		t.Fatalf("claims = %d, want 1", len(upstream.claims))
	}
	claim := upstream.claims[0]
	if len(claim) != 3 || claim["program"] != "cedar_ember" || claim["grant_id"] != "weekly_b" || claim["request_id"] == "" {
		t.Fatalf("claim = %v", claim)
	}
	if stats := srv.currentStats(time.Now()).Accounts[0]; stats.BankedResets == nil || *stats.BankedResets != 4 {
		t.Fatalf("banked resets after use = %v, want 4", stats.BankedResets)
	}
	if cooldown, model := account.routingCandidate().cooldown, account.modelCooldownUntil("claude-opus-5-5"); !cooldown.IsZero() || !model.IsZero() {
		t.Fatalf("cooldowns survived the reset: %v %v", cooldown, model)
	}
}

func TestAdminBankedResetRetriesAnUnconfirmedClaimWithTheSameRequest(t *testing.T) {
	upstream := &resetCreditUpstream{grants: testResetGrants, result: `{"result":"unavailable"}`}
	srv, account := newResetCreditServer(t, upstream)
	if recorder := useBankedReset(srv, account, "session_a"); recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d", recorder.Code)
	}
	upstream.result = `{"result":"reset"}`
	useBankedReset(srv, account, "session_a")
	useBankedReset(srv, account, "session_a")
	if len(upstream.claims) != 3 {
		t.Fatalf("claims = %d, want 3", len(upstream.claims))
	}
	if upstream.claims[0]["request_id"] != upstream.claims[1]["request_id"] {
		t.Fatal("retry of an unconfirmed claim used a new request id")
	}
	if upstream.claims[1]["request_id"] == upstream.claims[2]["request_id"] {
		t.Fatal("a new claim reused a settled request id")
	}
}

func TestAdminBankedResetReportsRefusals(t *testing.T) {
	for _, test := range []struct {
		name, credit, result, notice string
		status, claims               int
	}{
		{name: "stale grant", credit: "gone", notice: "no longer available", status: http.StatusConflict},
		{name: "paused grant", credit: "paused_c", notice: "no longer available", status: http.StatusConflict},
		{name: "not limited", credit: "weekly_b", result: `{"result":"not_limited"}`, notice: "has not reached a limit", status: http.StatusConflict, claims: 1},
		{name: "cooldown", credit: "weekly_b", result: `{"result":"cooldown"}`, notice: "cooling down", status: http.StatusConflict, claims: 1},
		{name: "unavailable", credit: "weekly_b", result: `{"result":"unavailable"}`, notice: "Could not confirm", status: http.StatusBadGateway, claims: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &resetCreditUpstream{grants: testResetGrants, result: test.result}
			srv, account := newResetCreditServer(t, upstream)
			recorder := useBankedReset(srv, account, test.credit)
			if recorder.Code != test.status || !strings.Contains(recorder.Body.String(), test.notice) {
				t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
			}
			if len(upstream.claims) != test.claims {
				t.Fatalf("claims = %d, want %d", len(upstream.claims), test.claims)
			}
		})
	}
}

func TestRateLimitedUsageBacksOffAndStillLearnsPlan(t *testing.T) {
	var requests int
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/oauth/profile" {
			io.WriteString(w, `{"organization":{"organization_type":"claude_free","rate_limit_tier":"default_claude_ai"}}`)
			return
		}
		requests++
		w.Header().Set("Retry-After", "240")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(api.Close)
	previousAccount, previousProfile := accountAPIBaseURL, claudeOAuthProfileURL
	accountAPIBaseURL = api.URL + "/api/oauth"
	claudeOAuthProfileURL = api.URL + "/api/oauth/profile"
	t.Cleanup(func() { accountAPIBaseURL, claudeOAuthProfileURL = previousAccount, previousProfile })
	account := newResetAccount()
	srv := newTestServer(t, []*Account{account})

	start := time.Now()
	srv.pollDueUsage(t.Context(), time.Hour)
	srv.pollDueUsage(t.Context(), time.Hour)
	if requests != 1 {
		t.Fatalf("upstream requests = %d, want 1 while backing off", requests)
	}
	if got := account.plan(); got != "free" {
		t.Fatalf("plan = %q, want free from the profile while usage is rate limited", got)
	}
	if usage, credits := account.pollsDue(start.Add(3*time.Minute), time.Hour); usage || credits {
		t.Fatal("polls are due before Retry-After elapsed")
	}
	if usage, credits := account.pollsDue(start.Add(5*time.Minute), time.Hour); !usage || !credits {
		t.Fatal("polls are not due after Retry-After elapsed")
	}

	account.notePollResult(start, errors.New("still failing"))
	account.notePollResult(start, errors.New("still failing"))
	if usage, _ := account.pollsDue(start.Add(7*time.Minute), time.Hour); usage {
		t.Fatal("repeated failures did not back off exponentially")
	}
	account.notePollResult(start, nil)
	if usage, _ := account.pollsDue(start, time.Hour); !usage {
		t.Fatal("a successful poll did not clear the backoff")
	}
}

func TestDashboardResetCreditsBeforeAndWithoutGrantIDs(t *testing.T) {
	srv, account := newResetCreditServer(t, &resetCreditUpstream{})
	account.resetCredits = resetCreditState{known: true, count: 4}
	public := httptest.NewRecorder()
	srv.dashboardPage(public, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	if body := public.Body.String(); !strings.Contains(body, "<td>4</td>") {
		t.Fatalf("count-only balance is not shown: %s", body)
	}
	account.adoptResetCredits(time.Now(), 4, []resetCredit{
		{Label: "Unlisted reset", ResetsLeft: 1, Type: "full"},
		{ID: "weekly_c", Label: "Weekly reset", ResetsLeft: 2, Type: "full"},
		{Label: "Unlisted Fable reset", ResetsLeft: 1, Type: "full", FableOnly: true},
	})
	admin := httptest.NewRecorder()
	srv.renderAdmin(admin, httptest.NewRequest(http.MethodGet, "/admin", nil), adminSession{}, "", "", http.StatusOK)
	if body := admin.Body.String(); !strings.Contains(body, `hx-confirm="Use “Weekly reset”`) || !strings.Contains(body, `name="credit" value="weekly_c"`) ||
		!strings.Contains(body, `>reset all <span class="reset-count">×2</span></button>`) || strings.Contains(body, "Unlisted") || strings.Contains(body, `name="credit" value=""`) {
		t.Fatalf("admin reset buttons must only offer grants with an id: %s", body)
	}
}

func testGrantsExpiringAt(expiry time.Time) string {
	return strings.Replace(testResetGrants, "2099-01-01T00:00:00+00:00", expiry.Format(time.RFC3339), 1)
}

func watchTestResets(t *testing.T, upstream *resetCreditUpstream) (*server, *Account) {
	t.Helper()
	upstream.t = t
	srv := newTestServer(t, []*Account{newResetAccount()})
	srv.resetUpdates = make(chan struct{}, 1)
	var mu sync.Mutex
	srv.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		w := httptest.NewRecorder()
		upstream.ServeHTTP(w, r)
		return w.Result(), nil
	})}
	go srv.watchUsage(t.Context(), 10*time.Minute)
	synctest.Wait()
	return srv, srv.pool.all()[0]
}

func TestAutomaticResetAtFiveMinutesBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := time.Now().Add(8*time.Minute + 17*time.Second)
		upstream := &resetCreditUpstream{
			grants: testGrantsExpiringAt(expiry),
			result: `{"result":"reset"}`,
		}
		srv, account := watchTestResets(t, upstream)
		srv.pollAllUsage(t.Context())
		account.extendCooldown(time.Now().Add(time.Hour))
		time.Sleep(3*time.Minute + 17*time.Second)
		synctest.Wait()
		if len(upstream.claims) != 1 || upstream.claims[0]["grant_id"] != "weekly_b" {
			t.Fatalf("claims at five minutes = %v", upstream.claims)
		}
		if remaining := expiry.Sub(upstream.claimTimes[0]); remaining != 5*time.Minute {
			t.Fatalf("redeemed %v before expiry", remaining)
		}
		if count, _, _ := account.bankedResets(); count != 4 || !account.routingCandidate().cooldown.IsZero() {
			t.Fatalf("after reset count = %d, cooldown = %v", count, account.routingCandidate().cooldown)
		}
		srv.pollAllUsage(t.Context())
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		if len(upstream.claims) != 1 {
			t.Fatalf("repeated claims = %v", upstream.claims)
		}
	})
}

func TestAutomaticResetOnlyClaimsExpiringAvailableGrants(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		grants := `{"cedar_ember":{"eligible":true,"grants":[
			{"id":"expired","resets_left":1,"ends_at":"NOW"},
			{"id":"paused","resets_left":1,"ends_at":"SOON","paused":true},
			{"id":"empty","resets_left":0,"ends_at":"SOON"},
			{"id":"permanent","resets_left":1},
			{"resets_left":1,"ends_at":"SOON"},
			{"id":"due","resets_left":3,"ends_at":"SOON"},
			{"id":"later","resets_left":1,"ends_at":"LATER"}
		]}}`
		upstream := &resetCreditUpstream{
			grants: strings.NewReplacer(
				"NOW", now.Format(time.RFC3339),
				"SOON", now.Add(2*time.Minute).Format(time.RFC3339),
				"LATER", now.Add(time.Hour).Format(time.RFC3339),
			).Replace(grants),
			result: `{"result":"not_limited"}`,
		}
		srv, account := watchTestResets(t, upstream)
		account.extendCooldown(now.Add(time.Hour))
		srv.pollAllUsage(t.Context())
		synctest.Wait()
		srv.pollAllUsage(t.Context())
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if len(upstream.claims) != 1 || upstream.claims[0]["grant_id"] != "due" || !upstream.claimTimes[0].Equal(now) {
			t.Fatalf("claims = %v at %v", upstream.claims, upstream.claimTimes)
		}
		if account.routingCandidate().cooldown.IsZero() {
			t.Fatal("refused reset cleared cooldown")
		}
	})
}

func TestAutomaticResetRechecksExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &resetCreditUpstream{grants: testResetGrants, result: `{"result":"reset"}`}
		_, account := watchTestResets(t, upstream)
		soon := time.Now().Add(6 * time.Minute)
		account.adoptResetCredits(time.Now(), 1, []resetCredit{{ID: "weekly_b", ResetsLeft: 1, ExpiresAt: &soon}})
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if len(upstream.polling) == 0 || len(upstream.claims) != 0 {
			t.Fatalf("polls = %v, claims = %v after expiry moved", upstream.polling, upstream.claims)
		}
	})
}

func TestAutomaticResetDoesNotRetryAnUnconfirmedClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiry := time.Now().Add(90 * time.Second)
		upstream := &resetCreditUpstream{
			grants: testGrantsExpiringAt(expiry),
			result: `{"result":"unavailable"}`,
		}
		srv, _ := watchTestResets(t, upstream)
		srv.pollAllUsage(t.Context())
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if len(upstream.claims) != 1 {
			t.Fatalf("unconfirmed automatic claim repeated: %v", upstream.claims)
		}
	})
}

func TestAutomaticResetSkipsInactiveAccounts(t *testing.T) {
	for _, status := range []accountStatus{accountPaused, accountNeedsReauth} {
		t.Run(string(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				expiry := time.Now().Add(6 * time.Minute)
				upstream := &resetCreditUpstream{
					grants: testGrantsExpiringAt(expiry),
					result: `{"result":"reset"}`,
				}
				srv, account := watchTestResets(t, upstream)
				srv.pollAllUsage(t.Context())
				synctest.Wait()
				state := account.persisted()
				if status == accountPaused {
					state.Paused = true
				} else {
					state.Reauth = "expired"
				}
				account.applyPersisted(state)
				time.Sleep(7 * time.Minute)
				synctest.Wait()
				if len(upstream.claims) != 0 {
					t.Fatalf("claims for %s account = %v", status, upstream.claims)
				}
			})
		})
	}
}

func TestAutomaticResetOncePerAccountAcrossGrantsAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		grants := strings.NewReplacer(
			"FIRST", now.Add(3*time.Minute).Format(time.RFC3339),
			"SECOND", now.Add(4*time.Minute).Format(time.RFC3339),
			"NEXT", now.Add(11*time.Minute).Format(time.RFC3339),
		).Replace(`{"cedar_ember":{"eligible":true,"grants":[
			{"id":"later","resets_left":2,"ends_at":"SECOND"},
			{"id":"same","resets_left":1,"ends_at":"FIRST","usable_now":false},
			{"id":"first","resets_left":3,"ends_at":"FIRST","usable_now":true},
			{"id":"next","resets_left":1,"ends_at":"NEXT"}
		]}}`)
		upstream := &resetCreditUpstream{grants: grants, result: `{"result":"reset"}`}
		srv, _ := watchTestResets(t, upstream)
		srv.pollAllUsage(t.Context())
		synctest.Wait()
		if len(upstream.claims) != 1 || upstream.claims[0]["grant_id"] != "first" {
			t.Fatalf("simultaneous grants triggered %v, want only first", upstream.claims)
		}
		store, err := openStateStore(srv.pool.store.path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		pool, err := loadPool(store)
		if err != nil {
			t.Fatal(err)
		}
		second := &server{pool: pool, client: srv.client, log: srv.log, stats: srv.stats, resetUpdates: make(chan struct{}, 1)}
		second.pollAllUsage(t.Context())
		go second.watchUsage(t.Context(), 10*time.Minute)
		time.Sleep(6*time.Minute + time.Second)
		synctest.Wait()
		if len(upstream.claims) != 2 || upstream.claims[1]["grant_id"] != "next" {
			t.Fatalf("claims after the next independent expiry = %v", upstream.claims)
		}
	})
}

func TestManualResetPreventsAutomaticResetOnAnotherGrant(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &resetCreditUpstream{
			grants: testGrantsExpiringAt(time.Now().Add(6 * time.Minute)),
			result: `{"result":"reset"}`,
		}
		srv, account := watchTestResets(t, upstream)
		srv.pollAllUsage(t.Context())
		if response := useBankedReset(srv, account, "session_a"); response.Code != http.StatusOK {
			t.Fatalf("manual reset returned %d", response.Code)
		}
		time.Sleep(4 * time.Minute)
		synctest.Wait()
		if len(upstream.claims) != 1 || upstream.claims[0]["grant_id"] != "session_a" {
			t.Fatalf("manual reset followed by an automatic reset: %v", upstream.claims)
		}
	})
}

func TestAutomaticResetReportsUpstreamAlreadyUsedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &resetCreditUpstream{
			grants: testGrantsExpiringAt(time.Now().Add(4 * time.Minute)),
			result: `{"result":"already_used"}`,
		}
		srv, account := watchTestResets(t, upstream)
		srv.pollAllUsage(t.Context())
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		var events []Event
		for _, event := range srv.stats.snapshot().Events {
			if event.Kind == "automatic reset" && event.Account == account.id() {
				events = append(events, event)
			}
		}
		if len(events) != 1 || events[0].Detail != "already_used" || len(upstream.claims) != 1 {
			t.Fatalf("events = %v, claims = %v", events, upstream.claims)
		}
	})
}

func TestShutdownWaitsForReservedReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &resetCreditUpstream{
			t:      t,
			grants: testGrantsExpiringAt(time.Now().Add(4 * time.Minute)),
			result: `{"result":"reset"}`,
		}
		srv := newTestServer(t, []*Account{newResetAccount()})
		started := make(chan struct{})
		srv.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				close(started)
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(time.Second):
				}
			}
			w := httptest.NewRecorder()
			upstream.ServeHTTP(w, r)
			return w.Result(), nil
		})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		srv.pollAllUsage(ctx)
		go srv.watchUsage(ctx, 10*time.Minute)
		waitHTTPSignal(t, started)
		if err := srv.stopRefreshes(cancel); err != nil {
			t.Fatal(err)
		}
		if len(upstream.claims) != 1 {
			t.Fatalf("completed claims at shutdown = %v", upstream.claims)
		}
	})
}

func TestShutdownAllowsTokenRefreshForReservedReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &resetCreditUpstream{
			t:      t,
			grants: testGrantsExpiringAt(time.Now().Add(4 * time.Minute)),
			result: `{"result":"reset"}`,
		}
		account := newResetAccount()
		account.LastRefresh = time.Now().Add(-tokenRefreshFallback + time.Second)
		account.RefreshToken = "reset-refresh"
		srv := newTestServer(t, []*Account{account})
		ctx, cancel := context.WithCancel(srv.ctx)
		defer cancel()
		srv.ctx = ctx
		balanceCheckStarted := make(chan struct{})
		srv.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch {
			case r.URL.String() == claudeOAuthTokenURL:
				time.Sleep(4 * time.Second)
				io.WriteString(w, `{"access_token":"access-token","expires_in":3600}`)
			case r.URL.String() == claudeOAuthProfileURL:
				io.WriteString(w, `{}`)
			default:
				if r.URL.Query().Has(resetCreditProgram) && len(upstream.polling) == 1 {
					close(balanceCheckStarted)
					time.Sleep(28 * time.Second)
				}
				upstream.ServeHTTP(w, r)
			}
			return w.Result(), nil
		})}
		srv.pollAllUsage(ctx)
		go srv.watchUsage(ctx, 10*time.Minute)
		waitHTTPSignal(t, balanceCheckStarted)
		if err := srv.stopRefreshes(cancel); err != nil {
			t.Fatal(err)
		}
		if len(upstream.claims) != 1 {
			t.Fatalf("completed claims after token refresh = %v", upstream.claims)
		}
	})
}

func TestShutdownGivesCredentialPublicationItsOwnGracePeriod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &server{}
		srv.resets.start()
		go func() {
			time.Sleep(28 * time.Second)
			completion, ok := srv.refreshes.start()
			srv.resets.finish(nil)
			if !ok {
				t.Error("credential refresh stopped before reset finished")
				return
			}
			time.Sleep(4 * time.Second)
			srv.refreshes.finish(completion.Err())
		}()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if err := srv.stopRefreshes(cancel); err != nil {
			t.Fatal(err)
		}
		if ctx.Err() == nil {
			t.Fatal("server context still active after shutdown")
		}
	})
}
