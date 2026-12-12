package app

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"time"
)

const (
	automaticResetLead  = 5 * time.Minute
	resetCheckInterval  = time.Minute
	resetRequestTimeout = 30 * time.Second
)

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

func (a *Account) automaticResetDue(now time.Time) time.Time {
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
	return due
}

func (a *Account) delayAutomaticResetUntil(until time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if until.After(a.automaticResetAfter) {
		a.automaticResetAfter = until
	}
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
			due := account.automaticResetDue(now)
			if due.IsZero() || !due.Before(wake) {
				continue
			}
			if due.After(now) {
				wake = due
				continue
			}
			account.delayAutomaticResetUntil(now.Add(resetCheckInterval))
			go s.autoRedeemReset(account)
		}
		timer.Reset(time.Until(wake))
	}
}

func (s *server) autoRedeemReset(account *Account) {
	account.resetMu.Lock()
	defer account.resetMu.Unlock()
	ctx, registered := s.resets.start()
	if !registered {
		return
	}
	defer s.resets.finish(nil)
	outcome, err := s.redeemExpiringReset(ctx, account)
	if err != nil {
		s.log.Warn("automatic reset failed", "account", account.id(), "error", err)
		s.stats.note("automatic reset failed", account.id(), err.Error())
		return
	}
	if outcome.result == "" {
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

func (s *server) freshResetGrants(ctx context.Context, account *Account) ([]resetCredit, error) {
	if err := s.pollResetCredits(ctx, account); err != nil {
		return nil, err
	}
	_, credits, _ := account.bankedResets()
	return credits, nil
}

func (s *server) redeemExpiringReset(ctx context.Context, account *Account) (resetOutcome, error) {
	check, cancel := context.WithTimeout(ctx, resetRequestTimeout)
	defer cancel()
	credits, err := s.freshResetGrants(check, account)
	if err != nil {
		account.notePollResult(time.Now(), err)
		return resetOutcome{}, err
	}
	now := time.Now()
	credit := nextAutomaticReset(credits, now)
	if credit.ExpiresAt == nil || credit.ExpiresAt.After(now.Add(automaticResetLead)) || s.pool.find(account.id()) != account {
		return resetOutcome{}, nil
	}
	until, reserved, err := s.pool.store.raw.ReserveAutomaticReset(check, account.id(), now, now.Add(automaticResetLead))
	if err != nil {
		return resetOutcome{}, err
	}
	account.delayAutomaticResetUntil(until)
	if !reserved {
		return resetOutcome{}, nil
	}
	return s.submitReset(ctx, account, credit.ID)
}

func (s *server) redeemManualReset(ctx context.Context, account *Account, creditID string) (resetOutcome, error) {
	account.resetMu.Lock()
	defer account.resetMu.Unlock()
	check, cancel := context.WithTimeout(ctx, resetRequestTimeout)
	defer cancel()
	credits, err := s.freshResetGrants(check, account)
	if err != nil {
		return resetOutcome{}, err
	}
	now := time.Now()
	if !slices.ContainsFunc(credits, func(credit resetCredit) bool {
		return credit.ID == creditID && credit.usable(now)
	}) {
		return resetOutcome{}, nil
	}
	until := now.Add(automaticResetLead)
	if err := s.pool.store.raw.HoldAutomaticResets(check, account.id(), until); err != nil {
		return resetOutcome{}, err
	}
	account.delayAutomaticResetUntil(until)
	return s.submitReset(ctx, account, creditID)
}

func (s *server) submitReset(ctx context.Context, account *Account, creditID string) (resetOutcome, error) {
	now := time.Now()
	ctx, cancel := context.WithTimeout(ctx, resetRequestTimeout)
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
	return resetOutcome{
		result:     result.Result,
		refreshErr: errors.Join(s.pollUsage(ctx, account), s.pollResetCredits(ctx, account)),
	}, nil
}
