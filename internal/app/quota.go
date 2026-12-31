package app

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"net/http"
	"time"
)

type quotaResponse struct {
	Version  int            `json:"version"`
	Accounts []quotaAccount `json:"accounts"`
}

type quotaAccount struct {
	ID      string        `json:"id"`
	Label   string        `json:"label"`
	Windows []quotaWindow `json:"windows"`
}

type quotaWindow struct {
	ID          string    `json:"id"`
	Kind        string    `json:"kind"`
	Label       string    `json:"label"`
	UsedPercent float64   `json:"usedPercent"`
	ResetsAt    time.Time `json:"resetsAt,omitzero"`
}

func (s *server) quotaJSON(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := s.authorizeAPIKey(r); !ok {
		writeError(w, http.StatusUnauthorized, "missing or invalid bearer key")
		return
	}

	now := time.Now()
	accounts := s.pool.sorted()
	out := quotaResponse{Version: 1, Accounts: make([]quotaAccount, 0, len(accounts))}
	labelCounts := make(map[string]int, len(accounts))
	for _, account := range accounts {
		entry := account.routingCandidate().quota(now)
		if label := maskEmail(account.email()); label != "" && label != "***" {
			entry.Label = label
			labelCounts[label]++
		}
		out.Accounts = append(out.Accounts, entry)
	}
	for i := range out.Accounts {
		entry := &out.Accounts[i]
		if labelCounts[entry.Label] > 1 {
			entry.Label += "·" + entry.ID[:6]
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (c routingCandidate) quota(now time.Time) quotaAccount {
	digest := sha256.Sum256([]byte(c.id))
	accountID := hex.EncodeToString(digest[:16])
	account := quotaAccount{ID: accountID, Label: "Account " + accountID[:8], Windows: make([]quotaWindow, 0, 3)}
	add := func(id, kind, label string, reading window) {
		if !reading.known() || math.IsNaN(reading.usedPercent) || math.IsInf(reading.usedPercent, 0) {
			return
		}
		reset := reading.resetsAt.UTC()
		if !reset.IsZero() && (!reset.After(now) || reset.Year() > 9999) {
			return
		}
		account.Windows = append(account.Windows, quotaWindow{
			ID: id, Kind: kind, Label: label,
			UsedPercent: min(100, max(0, reading.usedPercent)),
			ResetsAt:    reset,
		})
	}
	add("five_hour", "session", "5 hours", c.primary)
	add("seven_day", "weekly", "Weekly", c.secondary)
	add("seven_day_fable", "weekly", "Fable weekly", c.fable)
	return account
}
