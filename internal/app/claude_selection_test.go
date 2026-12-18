package app

import (
	"fmt"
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
