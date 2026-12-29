package helps

import (
	"context"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const CodexUsageURL = "https://chatgpt.com/backend-api/wham/usage"

// CodexSubscriptionError is account-scoped: the manager may try another eligible
// credential, but must never retry this account by falling back to paid credits.
type CodexSubscriptionError struct{ Reason string }

func (e *CodexSubscriptionError) Error() string              { return "codex subscription-only: " + e.Reason }
func (e *CodexSubscriptionError) StatusCode() int            { return http.StatusTooManyRequests }
func (e *CodexSubscriptionError) IsCredentialScoped() bool   { return true }
func (e *CodexSubscriptionError) RetryAfter() *time.Duration { d := time.Minute; return &d }

func subscriptionDenied(reason string) error { return &CodexSubscriptionError{Reason: reason} }

// CodexSubscriptionReadOnly permits only known, non-inference discovery routes.
// In particular, generic HTTP forwarding must not bypass the inference gate.
func CodexSubscriptionReadOnly(r *http.Request) bool {
	if r == nil || r.URL == nil || r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "chatgpt.com" || r.URL.User != nil {
		return false
	}
	if r.Host != "" && r.Host != "chatgpt.com" {
		return false
	}
	if r.URL.RawPath != "" && r.URL.RawPath != r.URL.Path {
		return false
	}
	switch r.URL.Path {
	case "/backend-api/wham/usage", "/backend-api/codex/models", "/backend-api/subscriptions", "/backend-api/wham/rate-limit-reset-credits":
		return true
	default:
		return false
	}
}

// CheckCodexSubscription deliberately does not cache a successful check. The
// allowance is shared with other devices and applications.
func CheckCodexSubscription(ctx context.Context, cfg *config.Config, a *auth.Auth) error {
	if a == nil {
		return subscriptionDenied("OAuth subscription credentials are required")
	}
	if auth.IsExplicitAPIKeyAuth(a) || strings.TrimSpace(a.Attributes[auth.AttributeAPIKey]) != "" {
		return subscriptionDenied("API-key billing is prohibited")
	}
	// A disabled routing flag must not mask an enabled SIWC flag in stored metadata.
	storedSIWC, _ := auth.ParseCredentialBool(a.Metadata["use_siwc"])
	if auth.IsCodexUseSIWC(a) || storedSIWC {
		return subscriptionDenied("SIWC billing is not verified as subscription-only")
	}
	if base := strings.TrimRight(strings.TrimSpace(a.Attributes["base_url"]), "/"); base != "" && base != "https://chatgpt.com/backend-api/codex" {
		return subscriptionDenied("custom billing endpoints are prohibited")
	}
	for key := range a.Attributes {
		lower := strings.ToLower(strings.TrimSpace(key))
		if strings.HasPrefix(lower, "header:") {
			switch strings.TrimSpace(strings.TrimPrefix(lower, "header:")) {
			case "authorization", "chatgpt-account-id", "host":
				return subscriptionDenied("credential header overrides are prohibited")
			}
		}
	}
	token, _ := a.Metadata["access_token"].(string)
	account, _ := a.Metadata["account_id"].(string)
	if strings.TrimSpace(token) == "" || strings.TrimSpace(account) == "" {
		return subscriptionDenied("OAuth subscription identity is missing")
	}
	if codexCredits.stopped(account) {
		return errCreditsSpentEarly
	}
	if ctx == nil {
		ctx = context.Background()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, CodexUsageURL, nil)
	if err != nil {
		return subscriptionDenied("could not construct the allowance check")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Chatgpt-Account-Id", account)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "codex-cli")
	client := NewUtlsHTTPClient(ctx, cfg, a, 0)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // the caller gave up, which says nothing about the account
		}
		return subscriptionDenied("subscription allowance could not be verified; request blocked")
	}
	defer func() {
		if errClose := response.Body.Close(); errClose != nil {
			log.WithError(errClose).Warn("codex: closing subscription usage response")
		}
	}()
	if response.StatusCode != http.StatusOK {
		return subscriptionDenied("subscription allowance check failed; request blocked")
	}
	const maxUsageBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxUsageBytes+1))
	if err != nil || len(body) > maxUsageBytes {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return subscriptionDenied("subscription allowance response is unreadable")
	}
	credits, errRefused := validateCodexSubscription(body, account)
	if credits != nil && codexCredits.spentEarly(account, *credits) {
		log.Errorf("codex: credits on auth %s were spent while included allowance remained; refusing the account until restart", a.ID)
		return errCreditsSpentEarly
	}
	return errRefused
}

var errCreditsSpentEarly = subscriptionDenied("the account's credits were spent while included allowance remained; refusing it until restart")

// creditReading is a credit balance and the state of the allowance it came with.
type creditReading struct {
	balance    *big.Rat
	resetAt    int64 // when the allowance period ends, or 0 if not reported
	unused     bool  // the period starts on first use; until then resetAt keeps moving
	exhausted  bool  // no included allowance left, so any device may be spending credits
	spentEarly bool
}

// creditWatch catches credits being spent before included allowance runs out. That
// would mean OpenAI bills some request differently from what the reserve assumes.
type creditWatch struct {
	mu       sync.Mutex
	accounts map[string]creditReading
}

var codexCredits = creditWatch{accounts: make(map[string]creditReading)}

func (w *creditWatch) stopped(account string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.accounts[account].spentEarly
}

func (w *creditWatch) spentEarly(account string, now creditReading) bool {
	// The reported reset time drifts by a few seconds within one period.
	const drift = 60 * 60
	w.mu.Lock()
	defer w.mu.Unlock()
	last, seen := w.accounts[account]
	if seen && now.resetAt <= 0 {
		now.resetAt = last.resetAt
	}
	moved := now.resetAt - last.resetAt
	if last.spentEarly || (seen && moved < -drift) {
		return last.spentEarly // a late response from an earlier period changes nothing
	}
	samePeriod := moved < drift || (last.unused && moved < weekSeconds-drift)
	now.spentEarly = seen && samePeriod && !last.exhausted && !now.exhausted && now.balance.Cmp(last.balance) < 0
	w.accounts[account] = now
	return now.spentEarly
}

const weekSeconds = 7 * 24 * 60 * 60

// creditReserves is how much of its weekly allowance, in percentage points, an
// account that holds credits must keep unused. OpenAI spends included usage first,
// then credits, and has no per-request opt-out. The reserve therefore has to absorb
// whatever can still land after a passing check: requests already in flight, other
// devices on the account and delayed readings.
//
// Each covers twelve simultaneous GPT-6.3 Astra requests in Fast mode with a full
// uncached context and maximum output: about 5 points on Pro Max and 12 on Pro. The
// rest is slack, including a point for used_percent being rounded down. Dearer models
// and Ultrafast use more: with both, only two or three fit. A larger burst can overrun
// the reserve, but only by requests sent before a check sees the higher usage.
// Plus is absent: one such request can use a tenth or more of its five-hour window.
var creditReserves = map[string]float64{"pro": 20, "promax": 10, "pro_max": 10}

type subscriptionWindow struct {
	UsedPercent *float64 `json:"used_percent"`
	Seconds     float64  `json:"limit_window_seconds"`
	ResetAt     int64    `json:"reset_at"`
}
type subscriptionLimit struct {
	Allowed   *bool               `json:"allowed"`
	Reached   *bool               `json:"limit_reached"`
	Primary   *subscriptionWindow `json:"primary_window"`
	Secondary *subscriptionWindow `json:"secondary_window"`
}

func (l *subscriptionLimit) windows() []*subscriptionWindow {
	if l.Secondary == nil {
		return []*subscriptionWindow{l.Primary}
	}
	return []*subscriptionWindow{l.Primary, l.Secondary}
}

func (l *subscriptionLimit) known() bool {
	if l == nil || l.Allowed == nil || l.Reached == nil || l.Primary == nil {
		return false
	}
	for _, window := range l.windows() {
		if window.UsedPercent == nil || math.IsNaN(*window.UsedPercent) || math.IsInf(*window.UsedPercent, 0) || *window.UsedPercent < 0 {
			return false
		}
	}
	return true
}

func (l *subscriptionLimit) exhausted() bool {
	for _, window := range l.windows() {
		if *window.UsedPercent >= 100 {
			return true
		}
	}
	return !*l.Allowed || *l.Reached
}

// validateCodexSubscription treats missing or contradictory quota fields as
// unknown, never as zero usage or permission to use a credit balance. A refusal
// because of usage still returns the credit reading, so that credits spent on the
// way there are noticed. The reading is nil if the response cannot be trusted.
func validateCodexSubscription(body []byte, account string) (*creditReading, error) {
	var usage struct {
		Account    string             `json:"account_id"`
		Plan       string             `json:"plan_type"`
		Limit      *subscriptionLimit `json:"rate_limit"`
		Additional []struct {
			Limit *subscriptionLimit `json:"rate_limit"`
		} `json:"additional_rate_limits"`
		Credits *struct {
			HasCredits *bool           `json:"has_credits"`
			Unlimited  *bool           `json:"unlimited"`
			Balance    json.RawMessage `json:"balance"`
		} `json:"credits"`
		ReachedType  json.RawMessage `json:"rate_limit_reached_type"`
		Upsell       json.RawMessage `json:"rate_limit_upsell"`
		SpendControl *struct {
			Reached *bool `json:"reached"`
		} `json:"spend_control"`
	}
	if json.Unmarshal(body, &usage) != nil || usage.Account != account || account == "" {
		return nil, subscriptionDenied("subscription identity or usage response is unverified")
	}
	switch usage.Plan {
	case "plus", "pro", "promax", "pro_max":
	default:
		return nil, subscriptionDenied("an included Plus, Pro or Pro Max subscription allowance is required")
	}
	c := usage.Credits
	if c == nil || c.HasCredits == nil || c.Unlimited == nil {
		return nil, subscriptionDenied("credit availability is unknown")
	}
	if *c.Unlimited {
		return nil, subscriptionDenied("unlimited credits are not a verified included allowance")
	}
	balance := strings.TrimSpace(string(c.Balance))
	if strings.HasPrefix(balance, "\"") {
		if json.Unmarshal(c.Balance, &balance) != nil {
			return nil, subscriptionDenied("credit balance is unknown")
		}
	}
	amount, ok := new(big.Rat).SetString(balance)
	if !ok || amount.Sign() < 0 || strings.Contains(balance, "/") {
		return nil, subscriptionDenied("credit balance is unknown")
	}
	if !*c.HasCredits && amount.Sign() != 0 {
		return nil, subscriptionDenied("a verified zero credit balance is required")
	}
	reserve, reserved := creditReserves[usage.Plan]
	if *c.HasCredits && !reserved {
		return nil, subscriptionDenied("this plan's allowance is too small to keep requests clear of the account's credits")
	}
	if !usage.Limit.known() {
		return nil, subscriptionDenied("included subscription allowance is unknown")
	}
	primary := usage.Limit.Primary
	if *c.HasCredits && primary.ResetAt <= 0 {
		return nil, subscriptionDenied("the allowance reset time is unknown")
	}
	credits := &creditReading{balance: amount, resetAt: primary.ResetAt, unused: *primary.UsedPercent == 0, exhausted: usage.Limit.exhausted()}

	maxUsed, minWindow := 100.0, 0.0
	if *c.HasCredits {
		// A limit on one model can be reached, and billed to credits, while overall
		// usage is still allowed. Codex reports that through these fields alone.
		if isSet(usage.ReachedType) || isSet(usage.Upsell) || (usage.SpendControl != nil && (usage.SpendControl.Reached == nil || *usage.SpendControl.Reached)) {
			return credits, subscriptionDenied("a usage limit is reported; the account's credits could be spent")
		}
		maxUsed, minWindow = 100-reserve, weekSeconds
	}
	limits := []*subscriptionLimit{usage.Limit}
	for _, extra := range usage.Additional {
		limits = append(limits, extra.Limit)
	}
	for _, limit := range limits {
		if err := checkSubscriptionLimit(limit, maxUsed, minWindow); err != nil {
			return credits, err
		}
	}
	return credits, nil
}

func isSet(raw json.RawMessage) bool {
	value := strings.TrimSpace(string(raw))
	return value != "" && value != "null"
}

// checkSubscriptionLimit requires every window to be below maxUsed percent. A window
// shorter than minWindow seconds is refused because the reserve is not sized for it.
func checkSubscriptionLimit(limit *subscriptionLimit, maxUsed, minWindow float64) error {
	if !limit.known() || limit.exhausted() {
		return subscriptionDenied("included subscription allowance is exhausted or unknown")
	}
	for _, window := range limit.windows() {
		if window.Seconds < minWindow {
			return subscriptionDenied("an allowance window is too short to keep requests clear of the account's credits")
		}
		if *window.UsedPercent >= maxUsed {
			return subscriptionDenied(fmt.Sprintf("%g%% of the included allowance is used; stopping at %g%% so the account's credits are not spent", *window.UsedPercent, maxUsed))
		}
	}
	return nil
}
