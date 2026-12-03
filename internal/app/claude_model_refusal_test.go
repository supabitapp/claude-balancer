package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

const (
	fableBody             = `{"model":"claude-fable-5-2","max_tokens":1,"messages":[]}`
	modelNotFoundBody     = `{"type":"error","error":{"type":"not_found_error","message":"model: claude-fable-5-2"},"request_id":"req_redacted"}`
	modelForbiddenBody    = `{"type":"error","error":{"type":"permission_error","message":"Your organization does not have access to model: claude-fable-5-2"}}`
	modelCreditsRequired  = `{"type":"error","error":{"type":"rate_limit_error","message":"Claude Fable requires usage credits.","details":{"error_code":"credits_required"}}}`
	invalidRequestMessage = `{"type":"error","error":{"type":"invalid_request_error","message":"messages: at least one message is required"}}`
)

func writeClaudeError(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func callsTo(calls []claudeUpstreamCall, token string) int {
	count := 0
	for _, call := range calls {
		if call.token == token {
			count++
		}
	}
	return count
}

func TestAccountWithoutModelAccessHandsTheModelToTheRestOfThePool(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "not found", status: http.StatusNotFound, body: modelNotFoundBody},
		{name: "permission", status: http.StatusForbidden, body: modelForbiddenBody},
		{name: "credits required", status: http.StatusTooManyRequests, body: modelCreditsRequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			pro, max := testAccount("account-a", 10), testAccount("account-b", 10)
			srv, fake := newFastTestServer(t, []*Account{pro, max}, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
				if call.token == "token-account-a" && claudeRequestFromBody([]byte(call.body)).Model == "claude-fable-5-2" {
					writeClaudeError(w, test.status, test.body)
					return
				}
				writeClaudeOK(w)
			})

			for i := range 4 {
				if response := sendClaudeMessage(t, srv, "fable-"+strconv.Itoa(i), fableBody, nil); response.Code != http.StatusOK {
					t.Fatalf("fable status = %d: %s", response.Code, response.Body.String())
				}
			}
			if got := callsTo(fake.snapshot(), "token-account-a"); got != 1 {
				t.Fatalf("refusing account received %d Fable requests, want 1", got)
			}

			before := len(fake.snapshot())
			for i := range 4 {
				sendClaudeMessage(t, srv, "opus-"+strconv.Itoa(i), standardBody, nil)
			}
			if callsTo(fake.snapshot()[before:], "token-account-a") == 0 {
				t.Fatal("other models stopped reaching the account that refused Fable")
			}
		})
	}
}

func TestModelRefusalsDoNotSpendTheFailoverBudget(t *testing.T) {
	accounts := []*Account{testAccount("account-a", 10), testAccount("account-b", 10), testAccount("account-c", 10), testAccount("account-d", 10)}
	srv, fake := newFastTestServer(t, accounts, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
		if call.token == "token-account-d" {
			writeClaudeOK(w)
			return
		}
		writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
	})

	if response := sendClaudeMessage(t, srv, "session", fableBody, nil); response.Code != http.StatusOK {
		t.Fatalf("status = %d after %v, want the one capable account to serve", response.Code, tokensOf(fake.snapshot()))
	}
}

func TestRefusedModelWaitsForCapableAccountsInsteadOfReportingItMissing(t *testing.T) {
	pro, max := testAccount("account-a", 10), testAccount("account-b", 10)
	max.fable = window{usedPercent: 100, minutes: 7 * 24 * 60, resetsAt: time.Now().Add(time.Hour), seenAt: time.Now()}
	srv, _ := newFastTestServer(t, []*Account{pro, max}, func(_ claudeUpstreamCall, _ int, w http.ResponseWriter) {
		writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
	})

	for i := range 2 {
		response := sendClaudeMessage(t, srv, "fable-"+strconv.Itoa(i), fableBody, nil)
		if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" {
			t.Fatalf("request %d status = %d retry-after = %q, want 429 until the capable account resets", i, response.Code, response.Header().Get("Retry-After"))
		}
	}
}

func TestModelNoAccountServesReturnsTheUpstreamRefusal(t *testing.T) {
	accounts := []*Account{testAccount("account-a", 10), testAccount("account-b", 10)}
	srv, fake := newFastTestServer(t, accounts, func(_ claudeUpstreamCall, _ int, w http.ResponseWriter) {
		writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
	})

	first := sendClaudeMessage(t, srv, "first", fableBody, nil)
	if first.Code != http.StatusNotFound || first.Body.String() != modelNotFoundBody {
		t.Fatalf("first status = %d body = %s, want the upstream refusal", first.Code, first.Body.String())
	}
	if calls := len(fake.snapshot()); calls != len(accounts) {
		t.Fatalf("first request made %d upstream calls, want one per account", calls)
	}

	before := len(fake.snapshot())
	second := sendClaudeMessage(t, srv, "second", fableBody, nil)
	if second.Code != http.StatusNotFound || second.Body.String() != modelNotFoundBody {
		t.Fatalf("second status = %d body = %s, want the upstream refusal", second.Code, second.Body.String())
	}
	if calls := len(fake.snapshot()) - before; calls != 1 {
		t.Fatalf("second request made %d upstream calls, want 1", calls)
	}
}

func TestRefusingAccountTakesTheModelBackOnceItServesIt(t *testing.T) {
	recovered, standby := testAccount("account-a", 10), testAccount("account-b", 10)
	recovered.RoutingMode = routingModePriority
	standby.Paused = true
	var refuse atomic.Bool
	refuse.Store(true)
	srv, fake := newFastTestServer(t, []*Account{recovered, standby}, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
		if call.token == "token-account-a" && refuse.Load() {
			writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
			return
		}
		writeClaudeOK(w)
	})

	if response := sendClaudeMessage(t, srv, "refused", fableBody, nil); response.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want the upstream refusal while no account serves the model", response.Code)
	}
	refuse.Store(false)
	if response := sendClaudeMessage(t, srv, "probe", fableBody, nil); response.Code != http.StatusOK {
		t.Fatalf("probe status = %d, want the account to serve once Claude accepts the model", response.Code)
	}
	if err := srv.pool.setPaused(standby, false); err != nil {
		t.Fatal(err)
	}

	before := len(fake.snapshot())
	sendClaudeMessage(t, srv, "after", fableBody, nil)
	if calls := fake.snapshot()[before:]; len(calls) != 1 || calls[0].token != "token-account-a" {
		t.Fatalf("new session reached %v, want the recovered priority account", tokensOf(calls))
	}
}

func TestRefusalDoesNotHideAnAccountWaitingOnACredentialLimit(t *testing.T) {
	pro, max := testAccount("account-a", 10), testAccount("account-b", 10)
	srv, _ := newFastTestServer(t, []*Account{pro, max}, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
		if call.token == "token-account-a" {
			writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
			return
		}
		w.Header().Set("Anthropic-Ratelimit-Unified-5h-Status", "rejected")
		w.Header().Set("Retry-After", "600")
		writeClaudeError(w, http.StatusTooManyRequests, `{"type":"error","error":{"type":"rate_limit_error","message":"limit reached"}}`)
	})

	for i := range 2 {
		if response := sendClaudeMessage(t, srv, "fable-"+strconv.Itoa(i), fableBody, nil); response.Code == http.StatusNotFound {
			t.Fatalf("request %d returned the model refusal while a capable account waits on its limit", i)
		}
	}
}

func TestFastRequestAfterRefusalStillGetsClaudesAnswer(t *testing.T) {
	srv, fake := newFastTestServer(t, []*Account{testAccount("account-a", 10)}, func(_ claudeUpstreamCall, _ int, w http.ResponseWriter) {
		writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
	})
	fastFable := `{"model":"claude-fable-5-2","speed":"fast","messages":[]}`

	for i := range 2 {
		before := len(fake.snapshot())
		response := sendClaudeMessage(t, srv, "fast-"+strconv.Itoa(i), fastFable, nil)
		if response.Code != http.StatusNotFound || len(fake.snapshot())-before != 1 {
			t.Fatalf("request %d status = %d with %d upstream calls, want the upstream refusal from one call", i, response.Code, len(fake.snapshot())-before)
		}
	}
}

func TestIncompleteErrorBodyIsReturnedWithoutFailover(t *testing.T) {
	srv, fake := newFastTestServer(t, []*Account{testAccount("account-a", 10), testAccount("account-b", 10)}, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
		if call.token == "token-account-a" {
			w.Header().Set("Content-Length", strconv.Itoa(len(modelForbiddenBody)+100))
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, modelForbiddenBody[:20])
			return
		}
		writeClaudeOK(w)
	})

	response := sendClaudeMessage(t, srv, "session", fableBody, nil)
	if response.Code != http.StatusForbidden || callsTo(fake.snapshot(), "token-account-b") != 0 {
		t.Fatalf("status = %d after %v, want the incomplete 403 returned without failover", response.Code, tokensOf(fake.snapshot()))
	}
}

func TestMalformedModelRefusalLeavesModelListingAvailable(t *testing.T) {
	srv, _ := newFastTestServer(t, []*Account{testAccount("account-a", 10)}, func(call claudeUpstreamCall, _ int, w http.ResponseWriter) {
		if call.body != "" {
			writeClaudeError(w, http.StatusNotFound, modelNotFoundBody)
			return
		}
		writeClaudeOK(w)
	})
	sendClaudeMessage(t, srv, "session", `{"model":"(fable)","messages":[]}`, nil)

	request := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	request.Header.Set("Authorization", "Bearer test")
	response := httptest.NewRecorder()
	srv.claudeModels(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("models status = %d, want 200", response.Code)
	}
}

func TestRequestErrorsAreNotModelRefusals(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		headers http.Header
		body    string
	}{
		{name: "invalid request", status: http.StatusBadRequest, body: invalidRequestMessage},
		{name: "not found without model", status: http.StatusNotFound, body: `{"type":"error","error":{"type":"not_found_error","message":"Not found"}}`},
		{name: "permission without model", status: http.StatusForbidden, body: `{"type":"error","error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization."}}`},
		{name: "weekly limit", status: http.StatusTooManyRequests, headers: http.Header{"Anthropic-Ratelimit-Unified-7d-Status": {"rejected"}}, body: modelCreditsRequired},
		{name: "fast mode credits", status: http.StatusTooManyRequests, body: capturedFastRejectionBody},
	} {
		t.Run(test.name, func(t *testing.T) {
			if claudeModelRefused(test.status, test.headers, []byte(test.body)) {
				t.Fatal("treated as an account that cannot use the model")
			}
		})
	}
}
