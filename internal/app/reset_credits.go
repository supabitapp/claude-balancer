package app

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"time"
)

const automaticResetLead = 5 * time.Minute

func nextAutomaticReset(credits []resetCredit, now time.Time) resetCredit {
	var next resetCredit
	for _, credit := range credits {
		if credit.ID == "" || credit.ExpiresAt == nil || !credit.usable(now) {
			continue
		}
		if next.ExpiresAt == nil || credit.ExpiresAt.Before(*next.ExpiresAt) ||
			(credit.ExpiresAt.Equal(*next.ExpiresAt) && credit.UsableNow && !next.UsableNow) {
			next = credit
		}
	}
	return next
}

func (a *Account) scheduleAutomaticReset(now time.Time) time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Paused || a.Reauth != "" {
		return time.Time{}
	}
	credit := nextAutomaticReset(a.resetCredits.details, now)
	if credit.ExpiresAt == nil {
		return time.Time{}
	}
	due := credit.ExpiresAt.Add(-automaticResetLead)
	if a.pollRetryAt.After(due) {
		due = a.pollRetryAt
	}
	if a.automaticResetAfter.After(due) {
		due = a.automaticResetAfter
	}
	if !due.After(now) {
		a.automaticResetAfter = now.Add(time.Minute)
	}
	return due
}

func (s *server) watchExpiringResets(ctx context.Context) {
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
		wake := now.Add(urgentUsageRefreshInterval)
		for _, account := range s.pool.all() {
			due := account.scheduleAutomaticReset(now)
			if due.IsZero() || !due.Before(wake) {
				continue
			}
			if due.After(now) {
				wake = due
				continue
			}
			go s.autoRedeemReset(ctx, account)
		}
		timer.Reset(time.Until(wake))
	}
}

func (s *server) autoRedeemReset(ctx context.Context, account *Account) {
	outcome, err := s.redeemBankedReset(ctx, account, "")
	if err != nil {
		s.log.Warn("automatic reset failed", "account", account.id(), "error", err)
		s.stats.note("automatic reset failed", account.id(), err.Error())
		return
	}
	if outcome.result == "" || outcome.result == "already_used" {
		return
	}
	s.log.Info("automatic reset", "account", account.id(), "result", outcome.result)
	s.stats.note("automatic reset", account.id(), outcome.result)
	if outcome.refreshErr != nil {
		s.log.Warn("refresh after automatic reset failed", "account", account.id(), "error", outcome.refreshErr)
	}
}

type resetOutcome struct {
	result     string
	refreshErr error
}

func (s *server) redeemBankedReset(ctx context.Context, account *Account, creditID string) (resetOutcome, error) {
	account.resetMu.Lock()
	defer account.resetMu.Unlock()
	automatic := creditID == ""
	checkCtx, cancelCheck := context.WithTimeout(ctx, 30*time.Second)
	err := s.pollResetCredits(checkCtx, account)
	cancelCheck()
	if err != nil {
		if automatic {
			account.notePollResult(time.Now(), err)
		}
		return resetOutcome{}, err
	}
	_, credits, _ := account.bankedResets()
	now := time.Now()
	if automatic {
		credit := nextAutomaticReset(credits, now)
		if credit.ExpiresAt == nil || credit.ExpiresAt.After(now.Add(automaticResetLead)) ||
			account.paused() || account.needsReauth() || s.pool.find(account.id()) != account {
			return resetOutcome{}, nil
		}
		creditID = credit.ID
	} else if !slices.ContainsFunc(credits, func(credit resetCredit) bool {
		return credit.ID == creditID && credit.usable(now)
	}) {
		return resetOutcome{result: "already_used"}, nil
	}

	until, claimed, err := s.pool.store.raw.ClaimReset(ctx, account.id(), now, now.Add(automaticResetLead), automatic)
	if err != nil {
		return resetOutcome{}, err
	}
	account.mu.Lock()
	if until.After(account.automaticResetAfter) {
		account.automaticResetAfter = until
	}
	account.mu.Unlock()
	if !claimed {
		return resetOutcome{result: "already_used"}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if account.resetClaim.creditID != creditID || now.Sub(account.resetClaim.startedAt) >= resetCreditClaimRetryWindow {
		account.resetClaim = resetCreditClaim{creditID: creditID, requestID: rand.Text(), startedAt: now}
	}
	result, err := s.consumeResetCredit(ctx, account, creditID, account.resetClaim.requestID)
	if err != nil {
		return resetOutcome{}, err
	}
	account.resetClaim = resetCreditClaim{}
	if result.Result == "reset" {
		account.clearLimitCooldowns()
	}
	outcome := resetOutcome{result: result.Result}
	if !automatic || result.Result == "reset" {
		outcome.refreshErr = errors.Join(s.pollUsage(ctx, account), s.pollResetCredits(ctx, account))
	}
	return outcome, nil
}
