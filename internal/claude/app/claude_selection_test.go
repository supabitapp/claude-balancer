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

func TestClaudeEvenAccountsTakeTurnsWithoutSessions(t *testing.T) {
	a, b := testAccount("account-a", 10), testAccount("account-b", 10)
	fake, upstream := newClaudeFakeUpstream(t, func(_ claudeUpstreamCall, _ int, w http.ResponseWriter) { writeClaudeOK(w) })
	srv := newTestServer(t, []*Account{a, b})
	srv.upstream = upstream
	srv.lookupAPIKey = func(string) (string, bool, error) { return "test", true, nil }
	for range 4 {
		sendClaudeMessage(t, srv, "", `{"model":"claude-opus-5-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
		time.Sleep(time.Millisecond)
	}
	served := map[string]int{}
	for _, call := range fake.snapshot() {
		served[call.token]++
	}
	if fmt.Sprint(served) != fmt.Sprint(map[string]int{"token-account-a": 2, "token-account-b": 2}) {
		t.Fatalf("served = %v, want two requests per account", served)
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

func TestClaudeResponseUsageSteersTheNextSession(t *testing.T) {
	busy, other := testAccount("busy", 10), testAccount("other", 20)
	reset := time.Now().Add(3 * 24 * time.Hour).Truncate(time.Second)
	fake, upstream := newClaudeFakeUpstream(t, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
		if call.token == "token-busy" {
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.61")
			w.Header().Set("Anthropic-Ratelimit-Unified-7d-Reset", strconv.FormatInt(reset.Unix(), 10))
			w.Header().Set("Anthropic-Ratelimit-Unified-7d_oi-Utilization", "0.83")
		}
		writeClaudeOK(w)
	})
	srv := newTestServer(t, []*Account{busy, other})
	srv.upstream = upstream
	srv.lookupAPIKey = func(string) (string, bool, error) { return "test", true, nil }

	sendClaudeMessage(t, srv, "11111111-1111-1111-1111-111111111111", `{"model":"claude-opus-5-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
	sendClaudeMessage(t, srv, "22222222-2222-2222-2222-222222222222", `{"model":"claude-opus-5-5","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
	calls := fake.snapshot()
	if len(calls) != 2 || calls[0].token != "token-busy" || calls[1].token != "token-other" {
		t.Fatalf("calls = %+v, want busy then other once busy reports 61%% used", calls)
	}
	candidate := busy.routingCandidate()
	if !candidate.secondary.resetsAt.Equal(reset) || candidate.fable.known() {
		t.Fatalf("busy windows = %+v / fable %+v, want the reported reset and no Fable update from an Opus response", candidate.secondary, candidate.fable)
	}
}

func TestClaudeSlowPollDoesNotUndoNewerResponseUsage(t *testing.T) {
	account := testAccount("account-a", 10)
	reset := time.Now().Add(3 * 24 * time.Hour)
	pollStarted := time.Now()
	account.observeClaudeUsage(http.Header{
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"1"},
		"Anthropic-Ratelimit-Unified-7d-Reset":       {strconv.FormatInt(reset.Unix(), 10)},
	}, "claude-opus-5-5", pollStarted.Add(time.Second))
	account.adopt(pollStarted, "", window{}, window{usedPercent: 85, minutes: 7 * 24 * 60, resetsAt: reset, seenAt: pollStarted}, window{}, nil, nil, nil)
	if got := account.routingCandidate().secondary.usedPercent; got != 100 {
		t.Fatalf("weekly used = %v, want 100 from the newer response", got)
	}
}

func TestClaudeExpiredFableWindowDoesNotCountAgainstAnAccount(t *testing.T) {
	now := time.Now()
	reset, fresh := testAccount("reset", 20), testAccount("fresh", 30)
	reset.fable = window{usedPercent: 100, minutes: 7 * 24 * 60, resetsAt: now.Add(-time.Minute), seenAt: now.Add(-time.Hour)}
	srv := newTestServer(t, []*Account{reset, fresh})
	if got := srv.selectClaudeAccountForModel(nil, nil, "claude-fable-5-2", false, false); got != reset {
		t.Fatalf("routed to %s, want the account whose Fable window already reset", got.id())
	}
}
