package helps

import (
	"context"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const safeSubscription = `{"account_id":"account","plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":42},"secondary_window":{"used_percent":80}},"credits":{"has_credits":false,"unlimited":false,"balance":"0"}}`

func TestCodexSubscriptionDecision(t *testing.T) {
	tests := []struct {
		name, old, new string
		allow          bool
	}{
		{"included allowance", "", "", true},
		{"numeric zero", `"balance":"0"`, `"balance":0`, true},
		{"scaled zero", `"balance":"0"`, `"balance":"0E-10"`, true},
		{"plus", `"pro"`, `"plus"`, true},
		{"pro max", `"pro"`, `"promax"`, true},
		{"unknown pro plan", `"pro"`, `"pro_other"`, false},
		{"unlimited credits", `"unlimited":false`, `"unlimited":true`, false},
		{"contradictory balance", `"balance":"0"`, `"balance":"0.01"`, false},
		{"negative balance", `"balance":"0"`, `"balance":"-1"`, false},
		{"unknown balance", `"balance":"0"`, `"balance":null`, false},
		{"missing credit flag", `"has_credits":false,`, ``, false},
		{"missing unlimited flag", `"unlimited":false,`, ``, false},
		{"primary exhausted", `"used_percent":42`, `"used_percent":100`, false},
		{"weekly exhausted", `"used_percent":80`, `"used_percent":100`, false},
		{"missing window value", `"used_percent":42`, `"other":42`, false},
		{"missing primary", `"primary_window":{"used_percent":42}`, `"primary_window":null`, false},
		{"negative usage", `"used_percent":42`, `"used_percent":-1`, false},
		{"not allowed", `"allowed":true`, `"allowed":false`, false},
		{"missing allowed", `"allowed":true,`, ``, false},
		{"limit reached", `"limit_reached":false`, `"limit_reached":true`, false},
		{"missing reached", `"limit_reached":false,`, ``, false},
		{"wrong account", `"account_id":"account"`, `"account_id":"other"`, false},
		{"credit based plan", `"pro"`, `"business"`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := safeSubscription
			if tt.old != "" {
				body = strings.Replace(body, tt.old, tt.new, 1)
			}
			_, err := validateCodexSubscription([]byte(body), "account")
			if (err == nil) != tt.allow {
				t.Fatalf("allow=%v error=%v", tt.allow, err)
			}
		})
	}
	for _, body := range []string{"{}", "null", "invalid", safeSubscription + "{}"} {
		if _, err := validateCodexSubscription([]byte(body), "account"); err == nil {
			t.Fatalf("accepted unknown usage %s", body)
		}
	}
	usage := ojson.NewDocString(safeSubscription)
	if err := usage.SetRaw("additional_rate_limits", `[{"rate_limit":{"allowed":false,"limit_reached":true}}]`); err != nil {
		t.Fatal(err)
	}
	if _, err := validateCodexSubscription(usage.Bytes(), "account"); err == nil {
		t.Fatal("accepted exhausted additional limit")
	}
}

// fundedSubscription is a Pro Max account that also holds credits, as OpenAI reports it.
const fundedSubscription = `{"account_id":"account","plan_type":"promax","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":0,"limit_window_seconds":604800,"reset_after_seconds":600000,"reset_at":1800000000},"secondary_window":null},"additional_rate_limits":null,"credits":{"has_credits":true,"unlimited":false,"balance":"12345.6700000000"},"spend_control":{"reached":false},"rate_limit_reached_type":null,"rate_limit_upsell":null}`

func TestCodexSubscriptionKeepsCreditsUnspent(t *testing.T) {
	used := func(percent string) []string { return []string{`"used_percent":0`, `"used_percent":` + percent} }
	pro := []string{`"promax"`, `"pro"`}
	extra := func(window string) []string {
		return []string{`"additional_rate_limits":null`, `"additional_rate_limits":[{"rate_limit":{"allowed":true,"limit_reached":false,"primary_window":` + window + `}}]`}
	}
	for _, tt := range []struct {
		name    string
		changes [][]string
		allow   bool
	}{
		{"unused allowance", nil, true},
		{"pro max below reserve", [][]string{used("89")}, true},
		{"pro max at reserve", [][]string{used("90")}, false},
		{"pro max fraction below reserve", [][]string{used("89.99")}, true},
		{"pro max alias below reserve", [][]string{{`"promax"`, `"pro_max"`}, used("89")}, true},
		{"pro max alias at reserve", [][]string{{`"promax"`, `"pro_max"`}, used("90")}, false},
		{"pro below reserve", [][]string{pro, used("79")}, true},
		{"pro at reserve", [][]string{pro, used("80")}, false},
		{"exhausted", [][]string{used("100")}, false},
		{"over limit", [][]string{used("104")}, false},
		{"second window at reserve", [][]string{{`"secondary_window":null`, `"secondary_window":{"used_percent":90,"limit_window_seconds":604800}`}}, false},
		{"second window below reserve", [][]string{{`"secondary_window":null`, `"secondary_window":{"used_percent":89,"limit_window_seconds":2592000}`}}, true},
		{"five hour window", [][]string{{`604800`, `18000`}}, false},
		{"unknown window length", [][]string{{`"limit_window_seconds":604800,`, ``}}, false},
		{"plus", [][]string{{`"promax"`, `"plus"`}}, false},
		{"not allowed", [][]string{{`"allowed":true`, `"allowed":false`}}, false},
		{"limit reached", [][]string{{`"limit_reached":false`, `"limit_reached":true`}}, false},
		{"limit reached type", [][]string{{`"rate_limit_reached_type":null`, `"rate_limit_reached_type":{"type":"rate_limit_reached"}`}}, false},
		{"model limit banner", [][]string{{`"rate_limit_upsell":null`, `"rate_limit_upsell":{"banner_type":"selected_model_limit_reached"}`}}, false},
		{"spend limit reached", [][]string{{`"reached":false}`, `"reached":true}`}}, false},
		{"unknown spend limit", [][]string{{`"spend_control":{"reached":false}`, `"spend_control":{}`}}, false},
		{"signals absent", [][]string{{`,"spend_control":{"reached":false},"rate_limit_reached_type":null,"rate_limit_upsell":null`, ``}}, true},
		{"model allowance below reserve", [][]string{extra(`{"used_percent":89,"limit_window_seconds":604800}`)}, true},
		{"model allowance at reserve", [][]string{extra(`{"used_percent":90,"limit_window_seconds":604800}`)}, false},
		{"model allowance too short", [][]string{extra(`{"used_percent":1,"limit_window_seconds":18000}`)}, false},
		{"unlimited credits", [][]string{{`"unlimited":false`, `"unlimited":true`}}, false},
		{"credits unknown", [][]string{{`"has_credits":true,`, ``}}, false},
		{"balance unknown", [][]string{{`"balance":"12345.6700000000"`, `"balance":null`}}, false},
		{"negative balance", [][]string{{`"12345.6700000000"`, `"-5"`}}, false},
		{"balance as a fraction", [][]string{{`"12345.6700000000"`, `"1/2"`}}, false},
		{"unknown reset time", [][]string{{`,"reset_at":1800000000`, ``}}, false},
		{"balance malformed", [][]string{{`"12345.6700000000"`, `{"amount":"20"}`}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fundedSubscription
			for _, change := range tt.changes {
				if !strings.Contains(body, change[0]) {
					t.Fatalf("fixture has no %s", change[0])
				}
				body = strings.Replace(body, change[0], change[1], 1)
			}
			if _, err := validateCodexSubscription([]byte(body), "account"); (err == nil) != tt.allow {
				t.Fatalf("allow=%v error=%v", tt.allow, err)
			}
		})
	}
}

// The balance must hold still while allowance remains. If it falls, stop using the account.
func TestCodexSubscriptionStopsWhenCreditsAreSpentEarly(t *testing.T) {
	const hour, week, start = 60 * 60, weekSeconds, 1800000000
	type reading struct {
		used    int
		balance string // "none" reports an account without credits
		resetAt int64  // 0 leaves it out
		allow   bool
	}
	for name, readings := range map[string][]reading{
		"unchanged":                   {{10, "100.5", start, true}, {10, "100.50", start + 3, true}},
		"always without credits":      {{10, "none", start, true}, {99, "none", start, true}, {99, "none", 0, true}},
		"topped up then spent":        {{10, "100", start, true}, {10, "200", start, true}, {10, "199", start, false}},
		"stays closed":                {{10, "100", start, true}, {10, "99.99", start + 2, false}, {0, "500", start + week, false}},
		"last credit":                 {{10, "1", start, true}, {10, "none", start, false}, {10, "100", start, false}},
		"last credit, undated":        {{10, "1", start, true}, {10, "none", 0, false}},
		"last credit, invalid date":   {{10, "1", start, true}, {10, "none", -1, false}},
		"while entering the reserve":  {{88, "100", start, true}, {91, "95", start, false}, {0, "95", start + week, false}},
		"inside the reserve":          {{91, "100", start, false}, {92, "95", start, false}, {0, "95", start + week, false}},
		"after the limit":             {{88, "100", start, true}, {100, "60", start, false}, {100, "40", start, false}, {0, "40", start + week, true}, {1, "39", start + week, false}},
		"after the limit, unobserved": {{88, "100", start, true}, {3, "40", start + week, true}},
		"after an early reset":        {{88, "100", start, true}, {100, "60", start, false}, {0, "50", start + 60, true}},
		"late response from old week": {{10, "100", start + week, true}, {80, "100", start, true}, {10, "99", start + week, false}},
		"late lower balance":          {{10, "100", start + week, true}, {70, "90", start, true}, {10, "100", start + week, true}},
		"undated reading between":     {{10, "100", start, true}, {10, "100", 0, false}, {10, "99", start, false}},
		"unused period keeps moving":  {{0, "100", start, true}, {0, "99", start + 5*hour, false}},
		"unused for over a week":      {{0, "100", start, true}, {0, "99", start + week, true}},
	} {
		t.Run(name, func(t *testing.T) {
			previous := codexCredits.accounts
			codexCredits.accounts = make(map[string]creditReading)
			t.Cleanup(func() { codexCredits.accounts = previous })
			a := &auth.Auth{Metadata: map[string]any{"access_token": "token", "account_id": "account"}}
			stopped := false
			for i, r := range readings {
				body := ojson.NewDocString(fundedSubscription)
				set := func(path string, value any) {
					if err := body.Set(path, value); err != nil {
						t.Fatal(err)
					}
				}
				set("rate_limit.primary_window.used_percent", r.used)
				set("rate_limit.limit_reached", r.used >= 100)
				set("rate_limit.primary_window.reset_at", r.resetAt)
				if r.resetAt == 0 {
					if err := body.Delete("rate_limit.primary_window.reset_at"); err != nil {
						t.Fatal(err)
					}
				}
				set("credits.balance", r.balance)
				if r.balance == "none" {
					set("credits.has_credits", false)
					set("credits.balance", "0")
				}
				ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", subscriptionTransport(func(req *http.Request) (*http.Response, error) {
					if stopped {
						t.Error("probed an account that is refused until restart")
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body.String())), Request: req}, nil
				}))
				err := CheckCodexSubscription(ctx, nil, a)
				if (err == nil) != r.allow {
					t.Fatalf("reading %d: allow=%v error=%v", i, r.allow, err)
				}
				stopped = errors.Is(err, errCreditsSpentEarly)
			}
		})
	}
}

// A check already in flight when the account is stopped must not reopen it.
func TestCodexSubscriptionStaysStoppedForChecksInFlight(t *testing.T) {
	w := creditWatch{accounts: make(map[string]creditReading)}
	for i, balance := range []int64{100, 99, 99, 100} {
		if spent := w.spentEarly("account", creditReading{balance: big.NewRat(balance, 1), resetAt: 1800000000}); spent != (i > 0) {
			t.Fatalf("reading %d: spent early=%t", i, spent)
		}
	}
}

// Without credits there is nothing to protect, so the whole allowance stays usable.
func TestCodexSubscriptionWithoutCreditsUsesWholeAllowance(t *testing.T) {
	body := strings.NewReplacer(`"used_percent":0`, `"used_percent":99`, `"has_credits":true`, `"has_credits":false`, `"12345.6700000000"`, `"0"`).Replace(fundedSubscription)
	if _, err := validateCodexSubscription([]byte(body), "account"); err != nil {
		t.Fatal(err)
	}
}

type subscriptionTransport func(*http.Request) (*http.Response, error)

func (f subscriptionTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCodexSubscriptionProbeFailsClosedAndNeverCaches(t *testing.T) {
	a := &auth.Auth{Metadata: map[string]any{"access_token": "secret-token", "account_id": "account"}}
	for _, tt := range []struct {
		name    string
		status  int
		body    string
		failure bool
		allow   bool
	}{
		{"allowed", 200, safeSubscription, false, true},
		{"unauthorized", 401, safeSubscription, false, false},
		{"redirect", 302, "", false, false},
		{"unavailable", 503, "", false, false},
		{"malformed", 200, "{}", false, false},
		{"oversize", 200, strings.Repeat(" ", 1<<20) + safeSubscription, false, false},
		{"network failure", 0, "", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", subscriptionTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != CodexUsageURL || r.Method != "GET" || r.Header.Get("Chatgpt-Account-Id") != "account" || r.Header.Get("Authorization") != "Bearer secret-token" {
					t.Fatalf("incorrect probe identity/destination")
				}
				if tt.failure {
					return nil, errors.New("sensitive network detail secret-token")
				}
				return &http.Response{StatusCode: tt.status, Header: http.Header{"Location": []string{"https://example.com/"}}, Body: io.NopCloser(strings.NewReader(tt.body)), Request: r}, nil
			}))
			for range 2 {
				err := CheckCodexSubscription(ctx, nil, a)
				if (err == nil) != tt.allow {
					t.Fatalf("allow=%v err=%v", tt.allow, err)
				}
				if err != nil && strings.Contains(err.Error(), "secret-token") {
					t.Fatal("leaked credentials")
				}
			}
			if calls != 2 {
				t.Fatalf("probes=%d; want 2, with no caching or redirects", calls)
			}
		})
	}
}

// A disconnected client must not make the account look out of allowance.
func TestCodexSubscriptionProbeReportsCancellation(t *testing.T) {
	a := &auth.Auth{Metadata: map[string]any{"access_token": "token", "account_id": "account"}}
	for name, respond := range map[string]func(*http.Request, context.CancelFunc) (*http.Response, error){
		"before the response": func(r *http.Request, cancel context.CancelFunc) (*http.Response, error) {
			cancel()
			return nil, r.Context().Err()
		},
		"during the response": func(r *http.Request, cancel context.CancelFunc) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(cancelingReader(func() error { cancel(); return r.Context().Err() })), Request: r}, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ctx = context.WithValue(ctx, "cliproxy.roundtripper", subscriptionTransport(func(r *http.Request) (*http.Response, error) { return respond(r, cancel) }))
			if err := CheckCodexSubscription(ctx, nil, a); !errors.Is(err, context.Canceled) {
				t.Fatalf("error=%v, want the cancellation", err)
			}
		})
	}
}

type cancelingReader func() error

func (f cancelingReader) Read([]byte) (int, error) { return 0, f() }

func TestCodexSubscriptionRejectsPaidCredentialRoutes(t *testing.T) {
	for _, attrs := range []map[string]string{
		{"api_key": "key"}, {"base_url": "https://api.openai.com/v1"}, {"use_siwc": "true"},
		{"header:Authorization": "other"}, {"header:chatgpt-account-id": "other"}, {"header:Host": "other"},
	} {
		a := &auth.Auth{Attributes: attrs, Metadata: map[string]any{"access_token": "token", "account_id": "account"}}
		calls := 0
		ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", subscriptionTransport(func(*http.Request) (*http.Response, error) { calls++; return nil, errors.New("must not send") }))
		if CheckCodexSubscription(ctx, nil, a) == nil || calls != 0 {
			t.Fatalf("paid credential route was not blocked before network: %v", attrs)
		}
	}
}

func TestCodexSubscriptionGenericForwarding(t *testing.T) {
	for _, tt := range []struct {
		method, url, host string
		allow             bool
	}{
		{"GET", CodexUsageURL, "", true},
		{"GET", "https://chatgpt.com/backend-api/codex/models?client_version=0.154.0", "", true},
		{"POST", CodexUsageURL, "", false},
		{"POST", "https://chatgpt.com/backend-api/codex/responses", "", false},
		{"GET", "https://chatgpt.com/backend-api/codex/responses", "", false},
		{"GET", CodexUsageURL, "api.openai.com", false},
		{"GET", "https://chatgpt.com.evil.invalid/backend-api/wham/usage", "", false},
		{"GET", "http://chatgpt.com/backend-api/wham/usage", "", false},
		{"GET", "https://user@chatgpt.com/backend-api/wham/usage", "", false},
	} {
		r, _ := http.NewRequest(tt.method, tt.url, nil)
		if tt.host != "" {
			r.Host = tt.host
		}
		if got := CodexSubscriptionReadOnly(r); got != tt.allow {
			t.Errorf("%s %s host=%s allow=%v", tt.method, tt.url, tt.host, got)
		}
	}
}
