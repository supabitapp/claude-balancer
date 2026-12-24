package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	claudeOAuthClientID = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	claudeOAuthScope    = "user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload"
	claudeOAuthPort     = 54545
	claudeOAuthPath     = "/callback"

	claudeSharedRateLimitTier = "default_claude_ai"

	defaultLoginLifetime     = 30 * 24 * time.Hour
	maxReportedLoginLifetime = 10 * 365 * 24 * time.Hour
)

var (
	claudeOAuthAuthorizeURL = "https://claude.ai/oauth/authorize"
	claudeOAuthTokenURL     = "https://platform.claude.com/v1/oauth/token"
	claudeOAuthProfileURL   = "https://api.anthropic.com/api/oauth/profile"
	claudeOAuthRolesURL     = "https://api.anthropic.com/api/oauth/claude_cli/roles"
	claudeRefreshGroup      singleflight.Group
	claudeRefreshBlockMu    sync.Mutex
	claudeRefreshBlocked    = make(map[string]time.Time)
)

type claudeOAuthHTTPError struct {
	status     int
	body       string
	retryAfter time.Duration
}

func (e *claudeOAuthHTTPError) Error() string {
	return fmt.Sprintf("Claude OAuth endpoint returned status %d: %s", e.status, e.body)
}

type claudePKCE struct {
	verifier  string
	challenge string
}

type claudeCredentials struct {
	AccessToken      string    `json:"-"`
	RefreshToken     string    `json:"-"`
	AccountID        string    `json:"account_id"`
	Email            string    `json:"email"`
	PlanType         string    `json:"plan_type,omitempty"`
	OrganizationID   string    `json:"organization_id"`
	OrganizationName string    `json:"organization_name"`
	DeviceID         string    `json:"device_id"`
	ExpiresAt        time.Time `json:"expires_at"`
	LoginExpiresAt   time.Time `json:"login_expires_at,omitzero"`
	LastRefresh      time.Time `json:"-"`
}

type claudeOAuthTokenResponse struct {
	AccessToken           string          `json:"access_token"`
	RefreshToken          string          `json:"refresh_token"`
	TokenType             string          `json:"token_type"`
	ExpiresIn             int             `json:"expires_in"`
	RefreshTokenExpiresIn json.RawMessage `json:"refresh_token_expires_in"`
	Organization          struct {
		ID   string `json:"uuid"`
		Name string `json:"name"`
	} `json:"organization"`
	Account struct {
		ID    string `json:"uuid"`
		Email string `json:"email_address"`
	} `json:"account"`
}

type claudeOAuthProfile struct {
	Account struct {
		ID           string `json:"uuid"`
		Email        string `json:"email"`
		HasClaudeMax bool   `json:"has_claude_max"`
		HasClaudePro bool   `json:"has_claude_pro"`
	} `json:"account"`
	Organization struct {
		ID                 string `json:"uuid"`
		Name               string `json:"name"`
		OrganizationType   string `json:"organization_type"`
		BillingType        string `json:"billing_type"`
		RateLimitTier      string `json:"rate_limit_tier"`
		SubscriptionStatus string `json:"subscription_status"`
	} `json:"organization"`
}

type claudeOAuthCallback struct {
	code  string
	state string
	err   string
}

type claudeOAuthFlow struct {
	state    string
	pkce     claudePKCE
	callback chan claudeOAuthCallback
	once     sync.Once
	listener net.Listener
	server   *http.Server
	redirect string
	hc       *http.Client
}

func parseClaudeOAuthCallback(raw string) (claudeOAuthCallback, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return claudeOAuthCallback{}, errors.New("callback URL is required")
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		if strings.HasPrefix(candidate, "?") {
			candidate = "http://localhost" + candidate
		} else if strings.ContainsAny(candidate, "/?#") || strings.Contains(candidate, ":") {
			candidate = "http://" + candidate
		} else if strings.Contains(candidate, "=") {
			candidate = "http://localhost/?" + candidate
		} else {
			return claudeOAuthCallback{}, errors.New("invalid callback URL")
		}
	}
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Host == "" {
		return claudeOAuthCallback{}, errors.New("invalid callback URL")
	}
	query := parsed.Query()
	result := claudeOAuthCallback{
		code:  strings.TrimSpace(query.Get("code")),
		state: strings.TrimSpace(query.Get("state")),
		err:   strings.TrimSpace(query.Get("error")),
	}
	if result.err == "" {
		result.err = strings.TrimSpace(query.Get("error_description"))
	}
	if parsed.Fragment != "" {
		fragment, err := url.ParseQuery(parsed.Fragment)
		if err == nil {
			if result.code == "" {
				result.code = strings.TrimSpace(fragment.Get("code"))
			}
			if result.state == "" {
				result.state = strings.TrimSpace(fragment.Get("state"))
			}
			if result.err == "" {
				result.err = strings.TrimSpace(fragment.Get("error"))
			}
		}
	}
	if result.code != "" && result.state == "" && strings.Contains(result.code, "#") {
		parts := strings.SplitN(result.code, "#", 2)
		result.code = parts[0]
		result.state = parts[1]
	}
	if result.code == "" && result.err == "" {
		return claudeOAuthCallback{}, errors.New("callback URL missing code")
	}
	if result.state == "" {
		return claudeOAuthCallback{}, errors.New("callback URL missing state")
	}
	return result, nil
}

func newClaudePKCE() (claudePKCE, error) {
	verifierBytes := make([]byte, 96)
	if _, err := rand.Read(verifierBytes); err != nil {
		return claudePKCE{}, fmt.Errorf("generate Claude PKCE verifier: %w", err)
	}
	verifier := base64.RawURLEncoding.EncodeToString(verifierBytes)
	digest := sha256.Sum256([]byte(verifier))
	return claudePKCE{verifier: verifier, challenge: base64.RawURLEncoding.EncodeToString(digest[:])}, nil
}

func claudeOAuthRedirect(port int) string {
	if port <= 0 {
		port = claudeOAuthPort
	}
	return "http://localhost:" + strconv.Itoa(port) + claudeOAuthPath
}

func claudeAuthorizationURL(state string, pkce claudePKCE, redirect string) string {
	query := url.Values{
		"code":                  {"true"},
		"client_id":             {claudeOAuthClientID},
		"response_type":         {"code"},
		"redirect_uri":          {redirect},
		"scope":                 {claudeOAuthScope},
		"code_challenge":        {pkce.challenge},
		"code_challenge_method": {"S256"},
		"state":                 {state},
	}
	return claudeOAuthAuthorizeURL + "?" + query.Encode()
}

func claudeOAuthHeaders(req *http.Request) {
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "axios/1.15.2")
	req.Header.Set("Cache-Control", "no-cache")
	req.Close = true
}

func claudeLogin(ctx context.Context, hc *http.Client, port int, open bool) (*claudeCredentials, error) {
	flow, link, err := startClaudeLogin(hc, port)
	if err != nil {
		return nil, err
	}
	defer flow.stop()
	if open {
		openBrowser(link)
	}
	return flow.wait(ctx)
}

func openBrowser(target string) {
	command, args := "", []string(nil)
	switch runtime.GOOS {
	case "darwin":
		command, args = "open", []string{target}
	case "windows":
		command, args = "rundll32", []string{"url.dll,FileProtocolHandler", target}
	default:
		command, args = "xdg-open", []string{target}
	}
	if command != "" {
		_ = exec.Command(command, args...).Start()
	}
}

func startClaudeLogin(hc *http.Client, port int) (*claudeOAuthFlow, string, error) {
	if hc == nil {
		hc = http.DefaultClient
	}
	if port <= 0 {
		port = claudeOAuthPort
	}
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
	if err != nil {
		return nil, "", fmt.Errorf("Claude OAuth callback address is unavailable: %w", err)
	}
	pkce, err := newClaudePKCE()
	if err != nil {
		listener.Close()
		return nil, "", err
	}
	state, err := randomClaudeOAuthToken(32)
	if err != nil {
		listener.Close()
		return nil, "", fmt.Errorf("generate Claude OAuth state: %w", err)
	}
	flow := &claudeOAuthFlow{
		state: state, pkce: pkce,
		callback: make(chan claudeOAuthCallback, 1), listener: listener,
		redirect: claudeOAuthRedirect(port), hc: hc,
	}
	flow.server = &http.Server{Handler: flow.handler()}
	go func() { _ = flow.server.Serve(listener) }()
	return flow, claudeAuthorizationURL(state, pkce, flow.redirect), nil
}

func (f *claudeOAuthFlow) wait(ctx context.Context) (*claudeCredentials, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case result := <-f.callback:
		if result.err != "" {
			return nil, fmt.Errorf("Claude sign-in refused: %s", result.err)
		}
		if result.state != f.state {
			return nil, errors.New("Claude OAuth state mismatch")
		}
		return exchangeClaudeCode(ctx, f.hc, result.code, f.state, f.pkce, f.redirect)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *claudeOAuthFlow) submit(result claudeOAuthCallback) error {
	if f == nil {
		return errors.New("Claude OAuth flow is unavailable")
	}
	if result.state != f.state {
		return errors.New("Claude OAuth state mismatch")
	}
	accepted := false
	f.once.Do(func() {
		accepted = true
		f.callback <- result
	})
	if !accepted {
		return errors.New("Claude OAuth callback was already received")
	}
	return nil
}

func (f *claudeOAuthFlow) stop() {
	if f == nil || f.server == nil {
		return
	}
	_ = f.server.Shutdown(context.Background())
}

func (f *claudeOAuthFlow) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(claudeOAuthPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		query := r.URL.Query()
		result := claudeOAuthCallback{code: query.Get("code"), state: query.Get("state"), err: query.Get("error")}
		if result.err == "" {
			result.err = query.Get("error_description")
		}
		if err := f.submit(result); err != nil {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if result.err != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "Claude sign-in failed: "+html.EscapeString(result.err))
			return
		}
		_, _ = io.WriteString(w, "Claude sign-in complete. You can close this window.")
	})
	return mux
}

func exchangeClaudeCode(ctx context.Context, hc *http.Client, code, state string, pkce claudePKCE, redirect string) (*claudeCredentials, error) {
	if strings.Contains(code, "#") {
		parts := strings.SplitN(code, "#", 2)
		fragmentState := parts[1]
		code = parts[0]
		if fragmentState != "" {
			state = fragmentState
		}
	}
	if strings.TrimSpace(code) == "" {
		return nil, errors.New("Claude OAuth callback carried no authorization code")
	}
	body := struct {
		GrantType    string `json:"grant_type"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirect_uri"`
		ClientID     string `json:"client_id"`
		CodeVerifier string `json:"code_verifier"`
		State        string `json:"state"`
	}{"authorization_code", code, redirect, claudeOAuthClientID, pkce.verifier, state}
	var response claudeOAuthTokenResponse
	if err := postClaudeOAuthJSON(ctx, hc, claudeOAuthTokenURL, body, &response); err != nil {
		return nil, fmt.Errorf("Claude token exchange failed: %w", err)
	}
	credentials := claudeCredentialsFromToken(response, time.Now())
	if credentials.AccessToken == "" {
		return nil, errors.New("Claude token exchange returned no access token")
	}
	if credentials.LoginExpiresAt.IsZero() {
		credentials.LoginExpiresAt = credentials.LastRefresh.Add(defaultLoginLifetime)
	}
	if profile, err := fetchClaudeOAuthProfile(ctx, hc, credentials.AccessToken); err == nil {
		mergeClaudeProfile(&credentials, profile)
	}
	if credentials.AccountID == "" {
		return nil, errors.New("Claude token exchange returned no account identity")
	}
	return &credentials, nil
}

func refreshClaudeToken(ctx context.Context, hc *http.Client, refreshToken string) (*claudeCredentials, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("Claude refresh token is required")
	}
	claudeRefreshBlockMu.Lock()
	blockedUntil := claudeRefreshBlocked[refreshToken]
	claudeRefreshBlockMu.Unlock()
	if blockedUntil.After(time.Now()) {
		return nil, fmt.Errorf("Claude refresh temporarily blocked until %s", blockedUntil.Format(time.RFC3339))
	}
	result, err, _ := claudeRefreshGroup.Do(refreshToken, func() (any, error) {
		refreshCtx := context.Background()
		if ctx != nil {
			refreshCtx = context.WithoutCancel(ctx)
		}
		refreshCtx, cancel := context.WithTimeout(refreshCtx, 30*time.Second)
		defer cancel()
		return refreshClaudeTokenOnce(refreshCtx, hc, refreshToken)
	})
	if err != nil {
		return nil, err
	}
	credentials, ok := result.(*claudeCredentials)
	if !ok || credentials == nil {
		return nil, errors.New("Claude refresh returned invalid credentials")
	}
	return credentials, nil
}

func refreshClaudeTokenOnce(ctx context.Context, hc *http.Client, refreshToken string) (*claudeCredentials, error) {
	body := struct {
		ClientID     string `json:"client_id"`
		GrantType    string `json:"grant_type"`
		RefreshToken string `json:"refresh_token"`
		Scope        string `json:"scope"`
	}{claudeOAuthClientID, "refresh_token", refreshToken, claudeOAuthScope}
	var response claudeOAuthTokenResponse
	if err := postClaudeOAuthJSON(ctx, hc, claudeOAuthTokenURL, body, &response); err != nil {
		var httpErr *claudeOAuthHTTPError
		if errors.As(err, &httpErr) && httpErr.status == http.StatusTooManyRequests {
			claudeRefreshBlockMu.Lock()
			claudeRefreshBlocked[refreshToken] = time.Now().Add(claudeRetryAfter(httpErr.retryAfter))
			claudeRefreshBlockMu.Unlock()
		}
		return nil, err
	}
	claudeRefreshBlockMu.Lock()
	delete(claudeRefreshBlocked, refreshToken)
	claudeRefreshBlockMu.Unlock()
	credentials := claudeCredentialsFromToken(response, time.Now())
	if credentials.RefreshToken == "" {
		credentials.RefreshToken = refreshToken
	}
	if credentials.AccessToken == "" {
		return nil, errors.New("Claude refresh returned no access token")
	}
	if profile, err := fetchClaudeOAuthProfile(ctx, hc, credentials.AccessToken); err == nil {
		mergeClaudeProfile(&credentials, profile)
	}
	return &credentials, nil
}

func postClaudeOAuthJSON(ctx context.Context, hc *http.Client, endpoint string, body any, into any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(encoded)))
	if err != nil {
		return err
	}
	claudeOAuthHeaders(req)
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return &claudeOAuthHTTPError{status: resp.StatusCode, body: strings.TrimSpace(string(payload)), retryAfter: parseClaudeRetryAfter(resp)}
	}
	if err := json.Unmarshal(payload, into); err != nil {
		return fmt.Errorf("decode Claude OAuth response: %w", err)
	}
	return nil
}

func parseClaudeRetryAfter(resp *http.Response) time.Duration {
	if resp == nil {
		return 5 * time.Second
	}
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After-Ms")); raw != "" {
		if value, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return clampClaudeRetryAfter(time.Duration(value) * time.Millisecond)
		}
	}
	if raw := strings.TrimSpace(resp.Header.Get("Retry-After")); raw != "" {
		if seconds, err := strconv.ParseFloat(raw, 64); err == nil {
			return clampClaudeRetryAfter(time.Duration(seconds * float64(time.Second)))
		}
		if when, err := http.ParseTime(raw); err == nil {
			return clampClaudeRetryAfter(time.Until(when))
		}
	}
	return 5 * time.Second
}

func clampClaudeRetryAfter(value time.Duration) time.Duration {
	if value < 5*time.Second {
		return 5 * time.Second
	}
	if value > 5*time.Minute {
		return 5 * time.Minute
	}
	return value
}

func claudeRetryAfter(value time.Duration) time.Duration {
	if value <= 0 {
		return 5 * time.Second
	}
	return clampClaudeRetryAfter(value)
}

func fetchClaudeOAuthProfile(ctx context.Context, hc *http.Client, accessToken string) (*claudeOAuthProfile, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, errors.New("Claude access token is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeOAuthProfileURL, nil)
	if err != nil {
		return nil, err
	}
	claudeOAuthHeaders(req)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("Claude profile endpoint returned %s", resp.Status)
	}
	var profile claudeOAuthProfile
	if err := json.NewDecoder(resp.Body).Decode(&profile); err != nil {
		return nil, err
	}
	if profile.Account.ID == "" {
		return nil, errors.New("Claude profile response omitted account UUID")
	}
	return &profile, nil
}

func claudeCredentialsFromToken(token claudeOAuthTokenResponse, now time.Time) claudeCredentials {
	credentials := claudeCredentials{
		AccessToken:      token.AccessToken,
		RefreshToken:     token.RefreshToken,
		AccountID:        token.Account.ID,
		Email:            token.Account.Email,
		OrganizationID:   token.Organization.ID,
		OrganizationName: token.Organization.Name,
		LastRefresh:      now,
	}
	if token.ExpiresIn > 0 {
		credentials.ExpiresAt = now.Add(time.Duration(token.ExpiresIn) * time.Second)
	}
	seconds, err := strconv.ParseFloat(string(token.RefreshTokenExpiresIn), 64)
	if err == nil && seconds > 0 && seconds <= maxReportedLoginLifetime.Seconds() {
		credentials.LoginExpiresAt = now.Add(time.Duration(seconds * float64(time.Second)))
	}
	return credentials
}

func accountFromClaudeCredentials(credentials *claudeCredentials) *Account {
	if credentials == nil {
		return nil
	}
	if credentials.DeviceID == "" {
		device, err := randomClaudeDeviceID()
		if err == nil {
			credentials.DeviceID = device
		}
	}
	return accountFromState(accountState{
		IDToken:      claudeIdentityToken(*credentials),
		AccessToken:  credentials.AccessToken,
		RefreshToken: credentials.RefreshToken,
		LastRefresh:  credentials.LastRefresh,
	})
}

func exchangeAccountRefreshToken(ctx context.Context, hc *http.Client, state accountState) (tokenResponse, bool, error) {
	if !isClaudeIdentityToken(state.IDToken) {
		return exchangeRefreshToken(ctx, hc, state.RefreshToken)
	}
	refreshed, err := refreshClaudeToken(ctx, hc, state.RefreshToken)
	if err != nil {
		return tokenResponse{}, claudeRefreshPermanent(err), err
	}
	credentials := *refreshed
	previous := claudeCredentialsFromIdentityToken(state.IDToken)
	credentials.AccountID = previous.AccountID
	credentials.OrganizationID = previous.OrganizationID
	if credentials.Email == "" {
		credentials.Email = previous.Email
	}
	if credentials.OrganizationName == "" {
		credentials.OrganizationName = previous.OrganizationName
	}
	if credentials.PlanType == "" {
		credentials.PlanType = previous.PlanType
	}
	if credentials.DeviceID == "" {
		credentials.DeviceID = previous.DeviceID
	}
	reported := credentials.LoginExpiresAt
	credentials.LoginExpiresAt = loginExpiryAfterRefresh(previous.LoginExpiresAt, reported)
	return tokenResponse{
		IDToken:             claudeIdentityToken(credentials),
		AccessToken:         credentials.AccessToken,
		RefreshToken:        credentials.RefreshToken,
		reportedLoginExpiry: reported,
	}, false, nil
}

func loginExpiryAfterRefresh(signedIn, reported time.Time) time.Time {
	if signedIn.IsZero() || reported.IsZero() || signedIn.Before(reported) {
		return signedIn
	}
	return reported
}

func isClaudeIdentityToken(token string) bool {
	var identity struct {
		Provider string `json:"provider"`
	}
	if json.Unmarshal([]byte(token), &identity) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(identity.Provider), "claude")
}

func claudeCredentialsFromIdentityToken(token string) claudeCredentials {
	var credentials claudeCredentials
	_ = json.Unmarshal([]byte(token), &credentials)
	return credentials
}

func claudeRefreshPermanent(err error) bool {
	if err == nil {
		return false
	}
	var httpErr *claudeOAuthHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.status == http.StatusUnauthorized || strings.Contains(strings.ToLower(httpErr.body), "invalid_grant")
	}
	reason := strings.ToLower(err.Error())
	for _, marker := range []string{"invalid_grant", "invalid_token", "refresh_token_expired", "refresh_token_reused", "refresh_token_invalidated"} {
		if strings.Contains(reason, marker) {
			return true
		}
	}
	return strings.Contains(reason, "token endpoint returned 401")
}

func randomClaudeDeviceID() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("generate Claude device ID: %w", err)
	}
	return hex.EncodeToString(bytes), nil
}

func claudeIdentityToken(credentials claudeCredentials) string {
	credentials.PlanType = strings.TrimSpace(credentials.PlanType)
	payload, _ := json.Marshal(struct {
		Provider string `json:"provider"`
		claudeCredentials
	}{"claude", credentials})
	return string(payload)
}

func mergeClaudeProfile(credentials *claudeCredentials, profile *claudeOAuthProfile) {
	if credentials == nil || profile == nil {
		return
	}
	if profile.Account.ID != "" {
		credentials.AccountID = profile.Account.ID
	}
	if profile.Account.Email != "" {
		credentials.Email = profile.Account.Email
	}
	if plan := claudeProfilePlan(profile); plan != "" {
		credentials.PlanType = plan
	}
	if profile.Organization.ID != "" {
		credentials.OrganizationID = profile.Organization.ID
	}
	if profile.Organization.Name != "" {
		credentials.OrganizationName = profile.Organization.Name
	}
}

func claudeProfilePlan(profile *claudeOAuthProfile) string {
	if profile == nil {
		return ""
	}
	if claudeFreeProfile(profile) {
		return "free"
	}
	for _, candidate := range []string{
		profile.Organization.RateLimitTier,
		profile.Organization.OrganizationType,
	} {
		if plan := strings.TrimSpace(candidate); plan != "" && plan != claudeSharedRateLimitTier {
			return plan
		}
	}
	if profile.Account.HasClaudeMax {
		return "claude_max"
	}
	if profile.Account.HasClaudePro {
		return "claude_pro"
	}
	return ""
}

func claudeFreeProfile(profile *claudeOAuthProfile) bool {
	if profile.Account.HasClaudeMax || profile.Account.HasClaudePro {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(profile.Organization.OrganizationType)) {
	case "", "claude_max", "claude_pro", "claude_team", "claude_enterprise":
		return false
	default:
		return true
	}
}

func randomClaudeOAuthToken(size int) (string, error) {
	if size < 1 {
		return "", errors.New("token size must be positive")
	}
	bytes := make([]byte, size)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}
