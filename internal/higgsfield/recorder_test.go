package higgsfield

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
)

type fakeAccount struct {
	workspace string
	credits   float64
	err       error
	at        time.Time
}

func (a *fakeAccount) recorder() *Recorder {
	return &Recorder{
		now: func() time.Time { return a.at },
		fetch: func(context.Context) (balance, error) {
			if a.err != nil {
				return balance{}, a.err
			}
			credits := a.credits
			return balance{WorkspaceID: a.workspace, Plan: "plus", Credits: &credits}, nil
		},
	}
}

func openStore(t *testing.T, path string) {
	t.Helper()
	if errOpen := kvstore.ConfigureLocal(true, path); errOpen != nil {
		t.Fatal(errOpen)
	}
	t.Cleanup(func() { _ = kvstore.ShutdownLocal() })
}

func credits(readings []Reading) []float64 {
	var out []float64
	for _, reading := range readings {
		out = append(out, reading.Credits)
	}
	return out
}

func TestRecorderKeepsHistoryAcrossRestartsPerWorkspace(t *testing.T) {
	openStore(t, filepath.Join(t.TempDir(), "kv.db"))
	account := &fakeAccount{workspace: "a", credits: 100, at: time.Unix(1_800_000_000, 0)}

	account.recorder().Read(context.Background())
	account.credits, account.at = 80, account.at.Add(readInterval)
	restarted := account.recorder()
	restarted.Read(context.Background())
	if got := credits(restarted.Snapshot().Readings); !reflect.DeepEqual(got, []float64{100, 80}) {
		t.Fatalf("readings after restart = %v, want [100 80]", got)
	}

	account.workspace, account.credits = "b", 5
	restarted.Read(context.Background())
	if got := credits(restarted.Snapshot().Readings); !reflect.DeepEqual(got, []float64{5}) {
		t.Fatalf("readings of another workspace = %v, want [5]", got)
	}
	account.workspace, account.credits = "a", 70
	restarted.Read(context.Background())
	if got := credits(restarted.Snapshot().Readings); !reflect.DeepEqual(got, []float64{100, 80, 70}) {
		t.Fatalf("readings after switching back = %v, want [100 80 70]", got)
	}
}

// Readings taken while the store is unavailable must not replace the history it holds.
func TestRecorderMergesHistoryOnceTheStoreOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kv.db")
	account := &fakeAccount{workspace: "a", credits: 100, at: time.Unix(1_800_000_000, 0)}
	openStore(t, path)
	account.recorder().Read(context.Background())
	if errClose := kvstore.ShutdownLocal(); errClose != nil {
		t.Fatal(errClose)
	}

	recorder := account.recorder()
	account.credits, account.at = 80, account.at.Add(readInterval)
	recorder.Read(context.Background())
	openStore(t, path)
	account.credits, account.at = 60, account.at.Add(readInterval)
	recorder.Read(context.Background())
	if got := credits(recorder.Snapshot().Readings); !reflect.DeepEqual(got, []float64{100, 80, 60}) {
		t.Fatalf("readings = %v, want [100 80 60]", got)
	}
}

func TestRecorderFailureKeepsReadingsAndIsReported(t *testing.T) {
	account := &fakeAccount{workspace: "a", credits: 100, at: time.Unix(1_800_000_000, 0)}
	recorder := account.recorder()
	recorder.Read(context.Background())

	account.err = errors.New("Session expired.")
	recorder.Read(context.Background())
	snapshot := recorder.Snapshot()
	if snapshot.Error != "Session expired." || !snapshot.Installed || len(snapshot.Readings) != 1 {
		t.Fatalf("snapshot after failure = %+v", snapshot)
	}
	account.err = ErrNotInstalled
	recorder.Read(context.Background())
	if recorder.Snapshot().Installed {
		t.Fatal("a missing CLI is reported as installed")
	}
	account.err = nil
	recorder.Read(context.Background())
	if snapshot = recorder.Snapshot(); snapshot.Error != "" || !snapshot.Installed {
		t.Fatalf("snapshot after recovery = %+v", snapshot)
	}
}

func TestAppendReadingCompactsUnchangedBalancesAndExpires(t *testing.T) {
	var readings []Reading
	for index, value := range []float64{10, 10, 10, 10, 7, 7} {
		readings = appendReading(readings, Reading{At: int64(index), Credits: value})
	}
	want := []Reading{{0, 10}, {3, 10}, {4, 7}, {5, 7}}
	if !reflect.DeepEqual(readings, want) {
		t.Fatalf("readings = %v, want %v", readings, want)
	}
	late := int64(retention/time.Second) + 4
	readings = appendReading(readings, Reading{At: late, Credits: 6})
	if want = []Reading{{4, 7}, {5, 7}, {late, 6}}; !reflect.DeepEqual(readings, want) {
		t.Fatalf("readings after expiry = %v, want %v", readings, want)
	}
}

func TestParseBalanceNeverInventsAnAmount(t *testing.T) {
	parsed, errParse := parseBalance(`{"id":"w","name":null,"plan_type":"plus","credits":1156.75}`)
	if errParse != nil || *parsed.Credits != 1156.75 || parsed.Plan != "plus" {
		t.Fatalf("parseBalance() = %+v, %v", parsed, errParse)
	}
	if parsed, errParse = parseBalance(`{"id":"w","credits":0}`); errParse != nil || *parsed.Credits != 0 {
		t.Fatalf("an empty balance is a real reading: %+v, %v", parsed, errParse)
	}
	for _, raw := range []string{`{}`, `{"id":"w"}`, `{"id":"w","credits":null}`, `{"credits":3}`, `oops`} {
		if _, errParse = parseBalance(raw); errParse == nil {
			t.Errorf("parseBalance(%s) accepted an answer without a balance", raw)
		}
	}
}

func TestCommandErrorPrefersTheCLIMessage(t *testing.T) {
	exit := errors.New("exit status 4")
	if got := commandError("Error: No workspace selected.\nHint: Run: hf workspace set\n", exit).Error(); got != "No workspace selected." {
		t.Fatalf("commandError() = %q", got)
	}
	if got := commandError("panic", exit); !errors.Is(got, exit) {
		t.Fatalf("commandError() = %v, want the exit error", got)
	}
}
