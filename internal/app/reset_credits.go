package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"
)

const automaticResetLead = 5 * time.Minute

type scheduledReset struct {
	accountID string
	creditID  string
	expiry    time.Time
}

func (s *server) watchExpiringResets(ctx context.Context) {
	var jobs sync.WaitGroup
	defer jobs.Wait()
	started := make(map[scheduledReset]bool)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.resetUpdates:
		case <-timer.C:
		}

		now := time.Now()
		maps.DeleteFunc(started, func(reset scheduledReset, _ bool) bool {
			return !reset.expiry.After(now)
		})
		wake := now.Add(urgentUsageRefreshInterval)
		for _, account := range s.pool.all() {
			account.mu.Lock()
			if account.Paused || account.Reauth != "" {
				account.mu.Unlock()
				continue
			}
			retryAt := account.pollRetryAt
			credits := slices.Clone(account.resetCredits.details)
			account.mu.Unlock()
			for _, credit := range credits {
				if credit.ID == "" || credit.ExpiresAt == nil || !credit.usable(now) {
					continue
				}
				due := credit.ExpiresAt.Add(-automaticResetLead)
				if retryAt.After(due) {
					due = retryAt
				}
				if !due.Before(wake) {
					continue
				}
				if due.After(now) {
					wake = due
					continue
				}
				reset := scheduledReset{account.id(), credit.ID, credit.ExpiresAt.UTC()}
				if !started[reset] {
					started[reset] = true
					jobs.Go(func() { s.autoRedeemReset(ctx, account, reset) })
				}
			}
		}
		timer.Reset(time.Until(wake))
	}
}

func (s *server) autoRedeemReset(ctx context.Context, account *Account, reset scheduledReset) {
	for ctx.Err() == nil && time.Now().Before(reset.expiry) {
		outcome, err := s.redeemBankedReset(ctx, account, reset.creditID, reset.expiry)
		if err == nil {
			s.log.Info("automatic reset", "account", reset.accountID, "result", outcome.result)
			s.stats.note("automatic reset", reset.accountID, outcome.result)
			if outcome.refreshErr != nil {
				s.log.Warn("refresh after automatic reset failed", "account", reset.accountID, "error", outcome.refreshErr)
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		s.log.Warn("automatic reset failed", "account", reset.accountID, "error", err)
		s.stats.note("automatic reset failed", reset.accountID, err.Error())
		delay := time.Minute
		if httpErr, ok := errors.AsType[*accountHTTPError](err); ok {
			delay = max(delay, httpErr.retryAfter)
		}
		if time.Until(reset.expiry) <= delay {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

type resetOutcome struct {
	result     string
	refreshErr error
}

func (s *server) redeemBankedReset(ctx context.Context, account *Account, creditID string, automaticExpiry time.Time) (resetOutcome, error) {
	account.resetMu.Lock()
	defer account.resetMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	automatic := !automaticExpiry.IsZero()
	if automatic && !time.Now().Before(automaticExpiry) {
		return resetOutcome{result: "already_used"}, nil
	}
	if err := s.pollResetCredits(ctx, account); err != nil {
		return resetOutcome{}, err
	}
	_, credits, _ := account.bankedResets()
	now := time.Now()
	if automatic && (account.paused() || account.needsReauth() || s.pool.find(account.id()) != account) {
		return resetOutcome{result: "ineligible"}, nil
	}
	held := slices.ContainsFunc(credits, func(credit resetCredit) bool {
		return credit.ID == creditID && credit.usable(now) &&
			(!automatic || credit.ExpiresAt != nil && automaticExpiry.Equal(*credit.ExpiresAt))
	})
	outcome := resetOutcome{result: "already_used"}
	if held {
		result, err := s.claimResetCredit(ctx, account, creditID, automaticExpiry)
		if err != nil {
			return resetOutcome{}, err
		}
		outcome.result = result
	}
	if !automatic || outcome.result == "reset" {
		outcome.refreshErr = errors.Join(s.pollUsage(ctx, account), s.pollResetCredits(ctx, account))
	}
	return outcome, nil
}

func (s *server) claimResetCredit(ctx context.Context, account *Account, creditID string, automaticExpiry time.Time) (string, error) {
	now := time.Now()
	if account.resetClaim.creditID != creditID || now.Sub(account.resetClaim.startedAt) >= resetCreditClaimRetryWindow {
		var requestID string
		if automaticExpiry.IsZero() {
			requestID = rand.Text()
		} else {
			key := sha256.Sum256([]byte(account.id() + "\x00" + creditID + "\x00" + automaticExpiry.Format(time.RFC3339Nano)))
			requestID = fmt.Sprintf("%x", key[:16])
		}
		account.resetClaim = resetCreditClaim{creditID: creditID, requestID: requestID, startedAt: now}
	}
	result, err := s.consumeResetCredit(ctx, account, creditID, account.resetClaim.requestID)
	if err != nil {
		return "", err
	}
	account.resetClaim = resetCreditClaim{}
	if result.Result == "reset" {
		account.clearLimitCooldowns()
	}
	return result.Result, nil
}
