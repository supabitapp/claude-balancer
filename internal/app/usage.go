package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	accountAPIBaseURL      = "https://api.anthropic.com/api/oauth"
	organizationAPIBaseURL = "https://api.anthropic.com/api/organizations"
)

const (
	resetCreditProgram           = "cedar_ember"
	resetCreditClaimRetryWindow  = 10 * time.Minute
	claudeOAuthBeta              = "oauth-2025-04-20"
	claudeCLIUserAgentPrefix     = "claude-cli/"
	claudeCLIUserAgentSuffix     = " (external, cli)"
	claudeCLIUserAgentFallback   = claudeCLIUserAgentPrefix + "2.1.322" + claudeCLIUserAgentSuffix
	urgentUsageRefreshInterval   = 2 * time.Minute
	accountDetailRefreshInterval = time.Hour
)

type usagePayload struct {
	PlanType      string             `json:"plan_type"`
	FiveHour      claudeUsageWindow  `json:"five_hour"`
	SevenDay      claudeUsageWindow  `json:"seven_day"`
	SevenDayFable claudeUsageWindow  `json:"seven_day_fable"`
	Limits        []claudeUsageLimit `json:"limits"`
	RateLimit     struct {
		LimitReached    *bool       `json:"limit_reached"`
		PrimaryWindow   usageWindow `json:"primary_window"`
		SecondaryWindow usageWindow `json:"secondary_window"`
	} `json:"rate_limit"`
	RateLimitResetCredits *struct {
		AvailableCount int64 `json:"available_count"`
	} `json:"rate_limit_reset_credits"`
	SpendControl *spendControlPayload `json:"spend_control"`
	Credits      *creditsPayload      `json:"credits"`
	ExtraUsage   *extraUsagePayload   `json:"extra_usage"`
}

type claudeUsageWindow struct {
	Utilization *float64   `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
}

type claudeUsageLimit struct {
	Kind     string     `json:"kind"`
	Percent  *float64   `json:"percent"`
	ResetsAt *time.Time `json:"resets_at"`
	Scope    *struct {
		Model *struct {
			DisplayName string `json:"display_name"`
		} `json:"model"`
	} `json:"scope"`
}

func (u claudeUsageWindow) window(fetchedAt time.Time, minutes int) window {
	if u.Utilization == nil {
		return window{}
	}
	result := window{
		usedPercent: *u.Utilization,
		minutes:     minutes,
		seenAt:      fetchedAt,
	}
	if u.ResetsAt != nil {
		result.resetsAt = *u.ResetsAt
	}
	return result
}

type creditsPayload struct {
	HasCredits          bool   `json:"has_credits"`
	Unlimited           bool   `json:"unlimited"`
	OverageLimitReached bool   `json:"overage_limit_reached"`
	Balance             string `json:"balance"`
}

func (c *creditsPayload) spendable() bool {
	if c == nil || c.OverageLimitReached {
		return false
	}
	if c.Unlimited {
		return true
	}
	if !c.HasCredits {
		return false
	}
	balance, err := strconv.ParseFloat(strings.TrimSpace(c.Balance), 64)
	return err == nil && balance > 0 && !math.IsInf(balance, 0)
}

func cloneCredits(value *creditsPayload) *creditsPayload {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

type spendControlPayload struct {
	Reached         bool               `json:"reached"`
	IndividualLimit *spendControlLimit `json:"individual_limit"`
}

type spendControlLimit struct {
	Source            string   `json:"source"`
	Limit             string   `json:"limit"`
	Used              string   `json:"used"`
	Remaining         string   `json:"remaining"`
	UsedPercent       *float64 `json:"used_percent"`
	RemainingPercent  *float64 `json:"remaining_percent"`
	ResetAfterSeconds int64    `json:"reset_after_seconds"`
	ResetAt           int64    `json:"reset_at"`
}

func spendLimitReached(control *spendControlPayload) bool {
	return control != nil && control.Reached
}

func cloneSpendControl(value *spendControlPayload) *spendControlPayload {
	if value == nil {
		return nil
	}
	cloned := *value
	if value.IndividualLimit != nil {
		limit := *value.IndividualLimit
		if value.IndividualLimit.UsedPercent != nil {
			used := *value.IndividualLimit.UsedPercent
			limit.UsedPercent = &used
		}
		if value.IndividualLimit.RemainingPercent != nil {
			remaining := *value.IndividualLimit.RemainingPercent
			limit.RemainingPercent = &remaining
		}
		cloned.IndividualLimit = &limit
	}
	return &cloned
}

func (p usagePayload) bankedResets() *int64 {
	if p.RateLimitResetCredits == nil {
		return nil
	}
	return &p.RateLimitResetCredits.AvailableCount
}

func (p usagePayload) windows(fetchedAt time.Time) (primary, secondary, fable window) {
	primary = p.RateLimit.PrimaryWindow.window(fetchedAt)
	secondary = p.RateLimit.SecondaryWindow.window(fetchedAt)
	fable = p.SevenDayFable.window(fetchedAt, 7*24*60)
	if direct := p.FiveHour.window(fetchedAt, 5*60); direct.known() {
		primary = direct
	}
	if direct := p.SevenDay.window(fetchedAt, 7*24*60); direct.known() {
		secondary = direct
	}
	for _, limit := range p.Limits {
		minutes := 0
		switch limit.Kind {
		case "session":
			minutes = 5 * 60
		case "weekly_all", "weekly_scoped":
			minutes = 7 * 24 * 60
		default:
			continue
		}
		if limit.Percent == nil {
			continue
		}
		fallback := claudeUsageWindow{Utilization: limit.Percent, ResetsAt: limit.ResetsAt}.window(fetchedAt, minutes)
		if limit.Kind == "session" && !primary.known() {
			primary = fallback
		}
		if limit.Kind == "weekly_all" && !secondary.known() {
			secondary = fallback
		}
		if limit.Kind == "weekly_scoped" && isFableLimit(limit) && !fable.known() {
			fable = fallback
		}
	}
	return primary, secondary, fable
}

func isFableLimit(limit claudeUsageLimit) bool {
	return limit.Scope != nil && limit.Scope.Model != nil && strings.EqualFold(strings.TrimSpace(limit.Scope.Model.DisplayName), "fable")
}

type usageWindow struct {
	UsedPercent        *float64 `json:"used_percent"`
	ResetAt            int64    `json:"reset_at"`
	LimitWindowSeconds int      `json:"limit_window_seconds"`
}

type resetCreditsPayload struct {
	Program *struct {
		Eligible         bool          `json:"eligible"`
		IneligibleReason string        `json:"ineligible_reason"`
		Grants           []resetCredit `json:"grants"`
		NextGrantID      string        `json:"next_grant_id"`
	} `json:"cedar_ember"`
}

type resetCredit struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	ResetsLeft int64      `json:"resets_left"`
	ExpiresAt  *time.Time `json:"ends_at"`
	Paused     bool       `json:"paused"`
	UsableNow  bool       `json:"usable_now"`
	Type       string     `json:"type"`
	FableOnly  bool       `json:"gives_back_weekly"`
}

func (c resetCredit) kind() string {
	switch {
	case c.FableOnly:
		return "Fable"
	case c.Type == "session":
		return "5h"
	case c.Type == "weekly":
		return "weekly"
	default:
		return "all"
	}
}

func (c resetCredit) available() bool {
	return !c.Paused && (c.ResetsLeft > 0 || c.UsableNow)
}

func (c resetCredit) usable(now time.Time) bool {
	return c.available() && (c.ExpiresAt == nil || c.ExpiresAt.After(now))
}

type consumeResetCreditRequest struct {
	Program   string `json:"program"`
	GrantID   string `json:"grant_id"`
	RequestID string `json:"request_id"`
}

type consumeResetCreditResponse struct {
	Result string `json:"result"`
	Reason string `json:"reason"`
}

func (u usageWindow) window(fetchedAt time.Time) window {
	if u.UsedPercent == nil {
		return window{}
	}
	w := window{
		usedPercent: *u.UsedPercent,
		minutes:     u.LimitWindowSeconds / 60,
		seenAt:      fetchedAt,
	}
	if u.ResetAt > 0 {
		w.resetsAt = time.Unix(u.ResetAt, 0)
	}
	return w
}

func (s *server) pollUsage(ctx context.Context, account *Account) error {
	resp, err := s.doAccountRequest(ctx, account, http.MethodGet, accountAPIBaseURL+"/usage", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode/100 != 2 {
		return accountResponseError("usage", resp)
	}

	var payload usagePayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	fetchedAt := time.Now()
	primary, secondary, fable := payload.windows(fetchedAt)
	account.adopt(
		fetchedAt,
		payload.PlanType,
		primary,
		secondary,
		fable,
		payload.bankedResets(),
		payload.SpendControl,
		payload.Credits,
	)
	account.adoptExtraUsage(payload.ExtraUsage)
	if err := s.persistClaudePlan(ctx, account, payload.PlanType); err != nil && ctx.Err() == nil {
		s.log.Debug("plan metadata persistence failed", "account", account.id(), "error", err)
	}
	var limitReached any
	if payload.RateLimit.LimitReached != nil {
		limitReached = *payload.RateLimit.LimitReached
		if *payload.RateLimit.LimitReached && account.markSpent() {
			s.log.Info("account stopped accepting new websockets",
				"account", account.id(),
				"source", "usage_poll",
			)
		}
	}
	attrs := []any{"reported_limit_reached", limitReached}
	attrs = append(attrs, routingLogAttrs(account.routingCandidate(), time.Now())...)
	s.log.Debug("usage polled", attrs...)
	return nil
}

func (s *server) pollClaudePlan(ctx context.Context, account *Account) error {
	if !strings.EqualFold(account.claims().Provider, "claude") || !account.planMetadataDue(time.Now()) {
		return nil
	}
	account.markPlanMetadataFetched(time.Now())
	resp, err := s.doAccountRequest(ctx, account, http.MethodGet, claudeOAuthProfileURL, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("profile returned %s", resp.Status)
	}
	var profile claudeOAuthProfile
	if err := json.NewDecoder(resp.Body).Decode(&profile); err != nil {
		return err
	}
	plan := claudeProfilePlan(&profile)
	if plan == "" {
		return nil
	}
	if err := s.persistClaudePlan(ctx, account, plan); err != nil {
		return err
	}
	if s.pool != nil {
		for _, current := range s.pool.all() {
			if current.id() == account.id() {
				current.markPlanMetadataFetched(time.Now())
				break
			}
		}
	}
	return nil
}

func (s *server) persistClaudePlan(ctx context.Context, account *Account, plan string) error {
	if !account.setPlanType(plan) {
		return nil
	}
	if s.pool == nil {
		return nil
	}
	if _, err := s.pool.persistAccountStateContext(ctx, account.persisted()); err != nil {
		return fmt.Errorf("persist plan metadata: %w", err)
	}
	return nil
}

func (s *server) pollResetCredits(ctx context.Context, account *Account) error {
	resp, err := s.doAccountRequest(ctx, account, http.MethodGet, accountAPIBaseURL+"/usage?"+resetCreditProgram+"=1&skip_spend=1", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return accountResponseError("reset credits", resp)
	}
	var payload resetCreditsPayload
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return err
	}
	fetchedAt := time.Now()
	program := payload.Program
	if program == nil || !program.Eligible {
		account.markResetCreditsUnavailable(fetchedAt)
		reason := "absent"
		if program != nil {
			reason = program.IneligibleReason
		}
		s.log.Debug("reset credits unavailable", "account", account.id(), "reason", reason)
		return nil
	}
	if next := slices.IndexFunc(program.Grants, func(grant resetCredit) bool { return grant.ID == program.NextGrantID }); next > 0 {
		program.Grants[0], program.Grants[next] = program.Grants[next], program.Grants[0]
	}
	var count int64
	for _, grant := range program.Grants {
		if grant.usable(fetchedAt) {
			count += grant.ResetsLeft
		}
	}
	account.adoptResetCredits(fetchedAt, count, program.Grants)
	select {
	case s.resetUpdates <- struct{}{}:
	default:
	}
	s.log.Debug("reset credits polled", "account", account.id(), "grants", len(program.Grants), "banked_resets", count)
	return nil
}

func (s *server) doAccountRequest(ctx context.Context, account *Account, method, endpoint string, body []byte) (*http.Response, error) {
	canReauth := true
	if account.refreshDue(time.Now()) {
		if err := s.reauthorize(ctx, account); err != nil {
			return nil, err
		}
		canReauth = false
	}
	for ; ; canReauth = false {
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		account.mu.Lock()
		token := account.AccessToken
		account.mu.Unlock()
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("anthropic-account-id", account.claims().Auth.AccountID)
		req.Header.Set("anthropic-beta", claudeOAuthBeta)
		userAgent := claudeCLIUserAgentFallback
		if seen := s.clientUserAgent.Load(); seen != nil {
			userAgent = *seen
		}
		req.Header.Set("User-Agent", userAgent)
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized || !canReauth {
			return resp, nil
		}
		resp.Body.Close()
		if err := s.reauthorize(ctx, account); err != nil {
			return nil, err
		}
	}
}

type accountHTTPError struct {
	endpoint   string
	status     string
	retryAfter time.Duration
}

func (e *accountHTTPError) Error() string {
	return e.endpoint + " returned " + e.status
}

func accountResponseError(endpoint string, resp *http.Response) error {
	return &accountHTTPError{endpoint: endpoint, status: resp.Status, retryAfter: parseClaudeRetryAfter(resp)}
}

func expiringResetCredit(credits []resetCredit, now time.Time) (resetCredit, bool) {
	deadline := now.Add(resetPriorityLead)
	var next resetCredit
	found := false
	for _, credit := range credits {
		if !credit.usable(now) || credit.ExpiresAt == nil || credit.ExpiresAt.After(deadline) {
			continue
		}
		if !found || credit.ExpiresAt.Before(*next.ExpiresAt) {
			next = credit
			found = true
		}
	}
	return next, found
}

func (s *server) consumeResetCredit(ctx context.Context, account *Account, creditID, requestID string) (consumeResetCreditResponse, error) {
	organization := account.claims().OrganizationID
	if organization == "" {
		return consumeResetCreditResponse{}, fmt.Errorf("account %s has no organization", account.id())
	}
	body, err := json.Marshal(consumeResetCreditRequest{
		Program:   resetCreditProgram,
		GrantID:   creditID,
		RequestID: requestID,
	})
	if err != nil {
		return consumeResetCreditResponse{}, err
	}
	endpoint := organizationAPIBaseURL + "/" + url.PathEscape(organization) + "/reset_rate_limits"
	resp, err := s.doAccountRequest(ctx, account, http.MethodPost, endpoint, body)
	if err != nil {
		return consumeResetCreditResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return consumeResetCreditResponse{}, fmt.Errorf("reset credit consume returned %s", resp.Status)
	}
	var result consumeResetCreditResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return consumeResetCreditResponse{}, err
	}
	switch result.Result {
	case "reset", "already_used", "not_limited", "cooldown", "ineligible":
		return result, nil
	default:
		return consumeResetCreditResponse{}, fmt.Errorf("reset credit consume returned result %q reason %q", result.Result, result.Reason)
	}
}

func (s *server) reauthorize(ctx context.Context, account *Account) error {
	if !s.refreshedContext(ctx, account, account.id()) {
		return fmt.Errorf("account %s needs reauth", account.id())
	}
	return nil
}

func (a *Account) adopt(fetchedAt time.Time, planType string, primary, secondary, fable window, banked *int64, spendControl *spendControlPayload, credits *creditsPayload) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.usageFetchedAt = fetchedAt
	a.spendControl = cloneSpendControl(spendControl)
	a.credits = cloneCredits(credits)
	a.creditsRejected = false
	if planType != "" {
		a.planType = planType
	}
	if primary.known() {
		a.primary = primary
	}
	if secondary.known() {
		a.secondary = secondary
	}
	if fable.known() {
		a.fable = fable
	}
	if banked != nil && (!a.resetCredits.known || a.resetCredits.count != *banked) {
		a.resetCredits = resetCreditState{known: true, count: *banked}
	}
	if a.primary.exhausted(fetchedAt) || a.secondary.exhausted(fetchedAt) || spendLimitReached(a.spendControl) {
		a.spent = true
	} else if (a.primary.known() || a.secondary.known()) && a.pressure() < 100 {
		a.spent = false
	}
}

func (a *Account) adoptResetCredits(fetchedAt time.Time, count int64, credits []resetCredit) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resetCredits = resetCreditState{
		fetchedAt: fetchedAt,
		known:     true,
		count:     count,
		details:   append([]resetCredit(nil), credits...),
	}
}

func (a *Account) clearLimitCooldowns() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cooldown = time.Time{}
	a.modelCooldown = nil
	a.modelCooldownAttempts = nil
}

func (a *Account) markResetCreditsUnavailable(fetchedAt time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resetCredits = resetCreditState{fetchedAt: fetchedAt}
}

func (a *Account) pollsDue(now time.Time, every time.Duration) (usage, resetCredits bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if now.Before(a.pollRetryAt) {
		return false, false
	}
	usageEvery := every
	if a.spent || spendLimitReached(a.spendControl) || now.Before(a.cooldown) || a.pressure() >= 95 {
		usageEvery = min(usageEvery, urgentUsageRefreshInterval)
	}
	usage = a.usageFetchedAt.IsZero() || now.Sub(a.usageFetchedAt) >= usageEvery
	resetCredits = a.resetCredits.fetchedAt.IsZero() || now.Sub(a.resetCredits.fetchedAt) >= accountDetailRefreshInterval
	return usage, resetCredits
}

func (a *Account) notePollResult(now time.Time, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		a.pollRetryAt, a.pollFailures = time.Time{}, 0
		return
	}
	delay := min(urgentUsageRefreshInterval<<min(a.pollFailures, 5), accountDetailRefreshInterval)
	if httpErr, ok := errors.AsType[*accountHTTPError](err); ok {
		delay = max(delay, httpErr.retryAfter)
	}
	a.pollRetryAt = now.Add(delay)
	a.pollFailures++
}

func (s *server) pollAllUsage(ctx context.Context) {
	s.pollAccountData(ctx, 0, true)
}

func (s *server) pollDueUsage(ctx context.Context, every time.Duration) {
	if every <= 0 {
		return
	}
	s.pollAccountData(ctx, every, false)
}

func (s *server) pollAccountData(ctx context.Context, every time.Duration, force bool) {
	for _, account := range s.pool.all() {
		if account.needsReauth() {
			continue
		}
		poll := func(due bool, kind string, run func() error) bool {
			if due {
				err := run()
				if ctx.Err() != nil {
					return false
				}
				account.notePollResult(time.Now(), err)
				if err != nil {
					message := kind + " poll failed"
					s.log.Warn(message, "account", account.id(), "error", err)
					s.stats.note(message, account.id(), err.Error())
				}
			}
			return ctx.Err() == nil
		}
		usageDue, resetCreditsDue := true, true
		if !force {
			usageDue, resetCreditsDue = account.pollsDue(time.Now(), every)
		}
		if !poll(usageDue, "usage", func() error { return s.pollUsage(ctx, account) }) {
			return
		}
		if account.needsReauth() {
			continue
		}
		if err := s.pollClaudePlan(ctx, account); err != nil && ctx.Err() == nil {
			s.log.Warn("plan poll failed", "account", account.id(), "error", err)
			s.stats.note("plan poll failed", account.id(), err.Error())
		}
		if !force {
			_, resetCreditsDue = account.pollsDue(time.Now(), every)
		}
		if !poll(resetCreditsDue, "reset credits", func() error {
			return s.pollResetCredits(ctx, account)
		}) {
			return
		}
	}
}

func (s *server) watchUsage(ctx context.Context, every time.Duration) {
	if every <= 0 {
		return
	}

	go s.watchExpiringResets(ctx)
	ticker := time.NewTicker(min(every, urgentUsageRefreshInterval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.pollDueUsage(ctx, every)
		}
	}
}
