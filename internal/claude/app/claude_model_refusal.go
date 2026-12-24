package app

import (
	"encoding/json"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const claudeModelRefusalBlock = time.Hour

type claudeModelRefusal struct {
	status int
	header http.Header
	body   []byte
}

func (r claudeModelRefusal) write(w http.ResponseWriter) {
	copyClaudeResponseHeaders(w.Header(), r.header)
	w.WriteHeader(r.status)
	_, _ = w.Write(r.body)
}

func claudeModelRefused(status int, headers http.Header, body []byte) bool {
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Details struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	switch status {
	case http.StatusNotFound:
		return payload.Error.Type == "not_found_error" && strings.Contains(payload.Error.Message, "model:")
	case http.StatusForbidden:
		return payload.Error.Type == "permission_error" && strings.Contains(payload.Error.Message, "model:")
	case http.StatusTooManyRequests:
		return payload.Error.Details.ErrorCode == "credits_required" && claude429ScopeFor(headers, body) != claude429Credential
	default:
		return false
	}
}

func (a *Account) refuseModel(model string, now, until time.Time) {
	model = canonicalClaudeModel(model)
	if model == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.modelRefusedUntil == nil {
		a.modelRefusedUntil = make(map[string]time.Time)
	}
	maps.DeleteFunc(a.modelRefusedUntil, func(_ string, refusedUntil time.Time) bool {
		return !now.Before(refusedUntil)
	})
	a.modelRefusedUntil[model] = until
}

func (a *Account) modelRefused(model string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.modelRefusedUntil[canonicalClaudeModel(model)])
}

func (s *server) claudeModelRefusedEverywhere(model string, now time.Time) bool {
	refused := false
	for _, account := range s.pool.all() {
		candidate := account.routingCandidate()
		if !strings.EqualFold(candidate.provider, "claude") || candidate.id == "" || !candidate.routingEnabled() || candidate.paused || candidate.reauth != "" {
			continue
		}
		if !account.modelRefused(model, now) {
			return false
		}
		refused = true
	}
	return refused
}

func (s *server) refuseClaudeModel(account *Account, model string, status int) {
	now := time.Now()
	until := now.Add(claudeModelRefusalBlock)
	account.refuseModel(model, now, until)
	s.log.Info("account refused model",
		"account", claudeAccountID(account),
		"model", model,
		"upstream_status", status,
		"until", until,
	)
	if s.stats != nil {
		s.stats.note("model unavailable", claudeAccountID(account), strconv.Itoa(status)+" "+model)
	}
}
