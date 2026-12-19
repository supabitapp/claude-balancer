package app

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestClaudeFreshSessionsGoToTheAccountWithMostQuotaLeft(t *testing.T) {
	busy, middle, idle := testAccount("busy", 53), testAccount("middle", 35), testAccount("idle", 26)
	srv := newTestServer(t, []*Account{busy, middle, idle})
	for session := range 6 {
		account := srv.selectClaudeAccountForModel(nil, nil, "claude-opus-5-5", false, false)
		if account != idle {
			t.Fatalf("session %d routed to %s, want idle", session, account.id())
		}
		account.accepted(time.Now())
	}
}

func TestClaudeFableSessionsWeighTheFableWindow(t *testing.T) {
	fableHeavy, fableLight := testAccount("fable-heavy", 20), testAccount("fable-light", 30)
	fableHeavy.fable = window{usedPercent: 73, seenAt: time.Now()}
	fableLight.fable = window{usedPercent: 30, seenAt: time.Now()}
	srv := newTestServer(t, []*Account{fableHeavy, fableLight})
	if got := srv.selectClaudeAccountForModel(nil, nil, "claude-fable-5-2", false, false); got != fableLight {
		t.Fatalf("fable request routed to %s, want fable-light", got.id())
	}
	if got := srv.selectClaudeAccountForModel(nil, nil, "claude-opus-5-5", false, false); got != fableHeavy {
		t.Fatalf("opus request routed to %s, want fable-heavy", got.id())
	}
}

func TestClaudeEvenAccountsShareFreshSessions(t *testing.T) {
	a, b := testAccount("account-a", 10), testAccount("account-b", 10)
	srv := newTestServer(t, []*Account{a, b})
	seen := map[string]int{}
	for session := range 4 {
		account := srv.selectClaudeAccountForModel(nil, nil, "claude-opus-5-5", false, false)
		seen[account.id()]++
		account.accepted(time.Now().Add(time.Duration(session) * time.Millisecond))
	}
	if fmt.Sprint(seen) != fmt.Sprint(map[string]int{a.id(): 2, b.id(): 2}) {
		t.Fatalf("sessions = %v, want an even split", seen)
	}
}

func TestClaudeWeeklyQuotaAboutToResetIsUsedFirst(t *testing.T) {
	now := time.Now()
	expiring, roomy := testAccount("expiring", 50), testAccount("roomy", 20)
	expiring.secondary = window{usedPercent: 50, minutes: 7 * 24 * 60, resetsAt: now.Add(10 * time.Hour), seenAt: now}
	roomy.secondary = window{usedPercent: 20, minutes: 7 * 24 * 60, resetsAt: now.Add(5 * 24 * time.Hour), seenAt: now}
	srv := newTestServer(t, []*Account{roomy, expiring})
	if got := srv.selectClaudeAccountForModel(nil, nil, "claude-opus-5-5", false, false); got != expiring {
		t.Fatalf("routed to %s, want the account whose weekly quota resets within a day", got.id())
	}
	if got := expiring.routingCandidate().status(now); got != accountPriority {
		t.Fatalf("status = %s, want %s", got, accountPriority)
	}
}

func TestClaudeResponsesRefreshAccountUsage(t *testing.T) {
	account := testAccount("account-a", 10)
	reset := time.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	_, upstream := newClaudeFakeUpstream(t, func(_ claudeUpstreamCall, _ int, w http.ResponseWriter) {
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Utilization", "0.42")
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.61")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(reset.Unix(), 10))
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "0.83")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Reset", strconv.FormatInt(reset.Unix(), 10))
		writeClaudeOK(w)
	})
	srv := newTestServer(t, []*Account{account})
	srv.upstream = upstream
	srv.lookupAPIKey = func(string) (string, bool, error) { return "test", true, nil }

	sendClaudeMessage(t, srv, "11111111-1111-1111-1111-111111111111", `{"model":"claude-opus-5-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
	candidate := account.routingCandidate()
	if candidate.primary.usedPercent != 42 || candidate.secondary.usedPercent != 61 || !candidate.secondary.resetsAt.Equal(reset) {
		t.Fatalf("windows = %+v / %+v, want 42%% and 61%% resetting %s", candidate.primary, candidate.secondary, reset)
	}
	if candidate.fable.known() {
		t.Fatalf("fable window = %+v, want it untouched by a non-Fable response", candidate.fable)
	}

	sendClaudeMessage(t, srv, "22222222-2222-2222-2222-222222222222", `{"model":"claude-fable-5-2","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if got := account.routingCandidate().fable.usedPercent; got != 83 {
		t.Fatalf("fable used = %v, want 83", got)
	}
}
