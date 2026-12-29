package antigravityquota

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	geminiAndClaude = `{"groups":[
		{"displayName":"Gemini Models","buckets":[
			{"bucketId":"gemini-weekly","displayName":"Weekly Limit","window":"weekly","remainingFraction":0.960011,"resetTime":"2027-01-08T09:12:01Z"},
			{"bucketId":"gemini-5h","displayName":"Five Hour Limit","window":"5h","remainingFraction":0.5,"resetTime":"2027-01-03T18:01:02Z"}]},
		{"displayName":"Claude and GPT Models","buckets":[{"window":"5h","remainingFraction":0}]}]}`
	claudeOnly = `{"groups":[{"displayName":"Claude and GPT Models","buckets":[{"window":"5h","remainingFraction":0}]}]}`
)

// fakeGoogle answers quota requests per host, or with answer for every host.
type fakeGoogle struct {
	mu       sync.Mutex
	auths    []*coreauth.Auth
	status   int
	answer   string
	byHost   map[string]string
	err      error
	requests []string
}

// List returns copies, as the core auth manager does.
func (g *fakeGoogle) List() []*coreauth.Auth {
	var auths []*coreauth.Auth
	for _, auth := range g.auths {
		auths = append(auths, auth.Clone())
	}
	return auths
}

func (g *fakeGoogle) HttpRequest(_ context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	body, _ := io.ReadAll(req.Body)
	g.requests = append(g.requests, auth.Index+" "+req.URL.Host+" "+string(body))
	if g.err != nil {
		return nil, g.err
	}
	answer := g.answer
	if own, ok := g.byHost[req.URL.Host]; ok {
		answer = own
	}
	return &http.Response{StatusCode: max(g.status, http.StatusOK), Body: io.NopCloser(strings.NewReader(answer))}, nil
}

func account(index string) *coreauth.Auth {
	return &coreauth.Auth{Index: index, Provider: "antigravity", Metadata: map[string]any{
		"project_id": "project-" + index, "refresh_token": "token", "paid_tier": "g1-pro-tier",
	}}
}

func openStore(t *testing.T, path string) {
	t.Helper()
	if errOpen := kvstore.ConfigureLocal(true, path); errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() { _ = kvstore.ShutdownLocal() })
}

// remaining lists the amounts of one window of an account, or nil when it is not shown.
func remaining(t *testing.T, r *Recorder, index, group, id string) []float64 {
	t.Helper()
	for _, account := range r.Snapshot().Accounts {
		for _, window := range account.Windows {
			if account.AuthIndex == index && window.Group == group && window.ID == id {
				var amounts []float64
				for _, reading := range window.Readings {
					amounts = append(amounts, reading.Remaining)
				}
				return amounts
			}
		}
	}
	return nil
}

func only(t *testing.T, r *Recorder) Account {
	t.Helper()
	accounts := r.Snapshot().Accounts
	if len(accounts) != 1 {
		t.Fatalf("accounts = %+v, want one", accounts)
	}
	return accounts[0]
}

func TestReadRecordsEveryWindowOfEachSignedInAccount(t *testing.T) {
	disabled, apiKey, claude := account("off"), account("key"), account("claude")
	disabled.Disabled = true
	apiKey.Attributes = map[string]string{coreauth.AttributeAPIKey: "secret"}
	claude.Provider = "claude"
	google := &fakeGoogle{answer: geminiAndClaude, auths: []*coreauth.Auth{account("a"), disabled, apiKey, claude}}
	at := time.Unix(1_800_000_000, 0)
	recorder := newRecorder(func() time.Time { return at })
	recorder.Read(context.Background(), google)

	want := Account{AuthIndex: "a", Plan: "g1-pro-tier", ObservedAt: at.Unix(), Windows: []Window{
		{Group: "Gemini Models", ID: "gemini-weekly", Label: "Weekly Limit", Length: "weekly", ResetAt: 1_799_399_521, Readings: []Reading{{at.Unix(), 96}}},
		{Group: "Gemini Models", ID: "gemini-5h", Label: "Five Hour Limit", Length: "5h", ResetAt: 1_798_999_262, Readings: []Reading{{at.Unix(), 50}}},
		{Group: "Claude and GPT Models", ID: "5h", Label: "5h", Length: "5h", Readings: []Reading{{at.Unix(), 0}}},
	}}
	if got := only(t, recorder); !reflect.DeepEqual(got, want) {
		t.Fatalf("account = %+v\nwant %+v", got, want)
	}
	if want := []string{`a daily-cloudcode-pa.googleapis.com {"project":"project-a"}`}; !reflect.DeepEqual(google.requests, want) {
		t.Fatalf("requests = %q, want %q", google.requests, want)
	}

	google.auths = nil
	recorder.Read(context.Background(), google)
	if accounts := recorder.Snapshot().Accounts; len(accounts) != 0 {
		t.Fatalf("a removed credential is still reported: %+v", accounts)
	}
}

func TestHistorySurvivesRestartsAndFailedReads(t *testing.T) {
	openStore(t, filepath.Join(t.TempDir(), "kv.db"))
	at := time.Unix(1_800_000_000, 0)
	now := func() time.Time { return at }
	google := &fakeGoogle{answer: geminiAndClaude, auths: []*coreauth.Auth{account("a")}}
	newRecorder(now).Read(context.Background(), google)

	// The first read after a restart fails: the stored history shows, next to the reason.
	restarted := newRecorder(now)
	google.err = errors.New("invalid_grant for 1//0refreshtokenrefreshtoken")
	at = at.Add(readInterval)
	restarted.Read(context.Background(), google)
	failed := only(t, restarted)
	if failed.Error != "invalid_grant for [REDACTED]" || failed.ObservedAt != at.Add(-readInterval).Unix() || failed.Plan != "g1-pro-tier" {
		t.Fatalf("account after a failed read = %+v", failed)
	}
	if got := remaining(t, restarted, "a", "Gemini Models", "gemini-5h"); !reflect.DeepEqual(got, []float64{50}) {
		t.Fatalf("readings after a failed read = %v, want [50]", got)
	}

	google.err = nil
	google.answer = strings.Replace(geminiAndClaude, "0.5,", "0.25,", 1)
	at = at.Add(readInterval)
	restarted.Read(context.Background(), google)
	if got := remaining(t, restarted, "a", "Gemini Models", "gemini-5h"); !reflect.DeepEqual(got, []float64{50, 25}) || only(t, restarted).Error != "" {
		t.Fatalf("readings after recovery = %v, want [50 25] and no error", got)
	}
}

// Readings taken while the store is unavailable must not replace the history it holds.
func TestHistoryIsMergedOnceTheStoreOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kv.db")
	at := time.Unix(1_800_000_000, 0)
	now := func() time.Time { return at }
	google := &fakeGoogle{answer: geminiAndClaude, auths: []*coreauth.Auth{account("a")}}
	openStore(t, path)
	newRecorder(now).Read(context.Background(), google)
	if errClose := kvstore.ShutdownLocal(); errClose != nil {
		t.Fatal(errClose)
	}

	recorder := newRecorder(now)
	for _, fraction := range []string{"0.4,", "0.3,"} {
		google.answer = strings.Replace(geminiAndClaude, "0.5,", fraction, 1)
		at = at.Add(readInterval)
		recorder.Read(context.Background(), google)
		openStore(t, path)
	}
	if got := remaining(t, recorder, "a", "Gemini Models", "gemini-5h"); !reflect.DeepEqual(got, []float64{50, 40, 30}) {
		t.Fatalf("readings = %v, want [50 40 30]", got)
	}
}

func TestWindowMissingFromOneAnswerKeepsItsHistory(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	recorder := newRecorder(func() time.Time { return at })
	google := &fakeGoogle{auths: []*coreauth.Auth{account("a")}}
	read := func(answer string, after time.Duration) []float64 {
		google.answer = answer
		at = at.Add(after)
		recorder.Read(context.Background(), google)
		return remaining(t, recorder, "a", "Gemini Models", "gemini-5h")
	}
	read(geminiAndClaude, 0)
	if got := read(claudeOnly, readInterval); got != nil {
		t.Fatalf("a window Antigravity no longer reports is shown: %v", got)
	}
	if got := read(strings.Replace(geminiAndClaude, "0.5,", "0.2,", 1), readInterval); !reflect.DeepEqual(got, []float64{50, 20}) {
		t.Fatalf("readings once it is back = %v, want [50 20]", got)
	}
	if got := read(geminiAndClaude, retention); !reflect.DeepEqual(got, []float64{20, 50}) {
		t.Fatalf("readings after the first expired = %v, want [20 50]", got)
	}
}

func TestAppendReadingCompactsUnchangedAmounts(t *testing.T) {
	var readings []Reading
	for index, amount := range []float64{10, 10, 10, 10, 7, 7} {
		readings = appendReading(readings, Reading{At: int64(index), Remaining: amount})
	}
	if want := []Reading{{0, 10}, {3, 10}, {4, 7}, {5, 7}}; !reflect.DeepEqual(readings, want) {
		t.Fatalf("readings = %v, want %v", readings, want)
	}
}

func TestReadFallsBackToTheOtherEndpoints(t *testing.T) {
	denied := `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"Verify your account."}}`
	google := &fakeGoogle{answer: denied, auths: []*coreauth.Auth{account("a")}, byHost: map[string]string{
		"daily-cloudcode-pa.sandbox.googleapis.com": `{}`,
		"cloudcode-pa.googleapis.com":               geminiAndClaude,
	}}
	recorder := newRecorder(time.Now)
	recorder.Read(context.Background(), google)
	if got := remaining(t, recorder, "a", "Gemini Models", "gemini-5h"); !reflect.DeepEqual(got, []float64{50}) || len(google.requests) != 3 {
		t.Fatalf("readings = %v after %d requests, want [50] after 3", got, len(google.requests))
	}

	delete(google.byHost, "cloudcode-pa.googleapis.com")
	recorder.Read(context.Background(), google)
	if got := only(t, recorder).Error; !strings.Contains(got, "Verify your account.") {
		t.Fatalf("error = %q, want the reason from the first endpoint", got)
	}
}

func TestReadNeverInventsAnAmount(t *testing.T) {
	missingProject := account("a")
	delete(missingProject.Metadata, "project_id")
	for name, google := range map[string]*fakeGoogle{
		"no amount":     {answer: `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"b","window":"5h","resetTime":"2027-01-03T18:01:02Z"}]}]}`},
		"not JSON":      {answer: `<html>`},
		"server error":  {answer: geminiAndClaude, status: http.StatusBadGateway},
		"no project ID": {answer: geminiAndClaude, auths: []*coreauth.Auth{missingProject}},
	} {
		if google.auths == nil {
			google.auths = []*coreauth.Auth{account("a")}
		}
		recorder := newRecorder(time.Now)
		recorder.Read(context.Background(), google)
		if got := only(t, recorder); got.Error == "" || len(got.Windows) != 0 || got.ObservedAt != 0 {
			t.Errorf("%s: account = %+v, want only an error", name, got)
		}
	}
}

// hangingOnce never answers the first request, as a dead connection would.
type hangingOnce struct {
	fakeGoogle
	hung sync.Once
}

func (g *hangingOnce) HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error) {
	g.hung.Do(func() { <-ctx.Done() })
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return g.fakeGoogle.HttpRequest(ctx, auth, req)
}

func TestRunRecordsOnAnIntervalPastARequestThatHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		google := &hangingOnce{fakeGoogle: fakeGoogle{answer: geminiAndClaude, auths: []*coreauth.Auth{account("a")}}}
		recorder := newRecorder(time.Now)
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			recorder.Run(ctx, google)
			close(stopped)
		}()

		time.Sleep(readInterval - time.Second)
		if accounts := recorder.Snapshot().Accounts; len(accounts) != 0 {
			t.Fatalf("accounts while the first request hangs = %+v", accounts)
		}
		for _, fraction := range []string{"0.5,", "0.4,"} {
			google.mu.Lock()
			google.answer = strings.Replace(geminiAndClaude, "0.5,", fraction, 1)
			google.mu.Unlock()
			time.Sleep(readInterval)
		}
		if got := remaining(t, recorder, "a", "Gemini Models", "gemini-5h"); !reflect.DeepEqual(got, []float64{50, 40}) {
			t.Fatalf("readings = %v, want [50 40]", got)
		}
		cancel()
		<-stopped
	})
}
