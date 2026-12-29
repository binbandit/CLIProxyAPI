// Package antigravityquota records how much quota every Antigravity account has left.
// Antigravity reports only the current amounts, so their history is whatever this recorder
// observed.
package antigravityquota

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
)

const (
	readInterval = 15 * time.Minute
	// retention covers the four weeks the dashboard pages back, plus the week it averages.
	retention = 40 * 24 * time.Hour
	// parallelReads keeps a large account pool from reaching Google as one burst.
	parallelReads    = 4
	historyKeyPrefix = "cpa:antigravity:quota:v1:"
)

// Reading is one observed amount.
type Reading struct {
	// At is the time of the reading in Unix seconds.
	At int64 `json:"at"`
	// Remaining is the percent of the window that is left, 0 to 100.
	Remaining float64 `json:"remaining"`
}

// Window is one limit of a model group, such as the weekly limit of the Gemini models.
type Window struct {
	Group string `json:"group"`
	ID    string `json:"id"`
	Label string `json:"label"`
	// Length is how Antigravity names the window's length, such as "5h" or "weekly".
	Length string `json:"length"`
	// ResetAt is in Unix seconds, or 0 when Antigravity did not say.
	ResetAt int64 `json:"reset_at"`
	// Readings are oldest first.
	Readings []Reading `json:"readings"`
}

// Account is what the recorder knows about one credential.
type Account struct {
	AuthIndex string `json:"auth_index"`
	// Plan is the ID of the paid tier, such as "g1-pro-tier", or empty.
	Plan string `json:"plan"`
	// Error is why the latest read failed, or empty. Earlier readings stay valid.
	Error string `json:"error"`
	// ObservedAt is the time of the latest successful read in Unix seconds, or 0.
	ObservedAt int64    `json:"observed_at"`
	Windows    []Window `json:"windows"`
}

// Snapshot is what the recorder knows now.
type Snapshot struct {
	Accounts []Account `json:"accounts"`
}

type accountRecord struct {
	Account
	// loaded is false until the stored history was read, so it is never overwritten unseen.
	loaded bool
}

// Recorder reads every account on an interval and keeps the history in the KV store.
type Recorder struct {
	now func() time.Time

	// mu guards accounts, by auth index, and is never held during a request upstream.
	mu       sync.Mutex
	accounts map[string]*accountRecord
}

// Default records the accounts of this proxy.
var Default = newRecorder(time.Now)

func newRecorder(now func() time.Time) *Recorder {
	return &Recorder{now: now, accounts: make(map[string]*accountRecord)}
}

// Run records every account now and then every readInterval until ctx ends.
func (r *Recorder) Run(ctx context.Context, upstream Upstream) {
	ticker := time.NewTicker(readInterval)
	defer ticker.Stop()
	for {
		// Requests have no timeout. One that still hangs when the next read is due is given up,
		// so it cannot stop the recording.
		round, cancel := context.WithCancel(ctx)
		go r.Read(round, upstream)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
	}
}

// Read observes every account once and records it. Failures are kept in the snapshot.
func (r *Recorder) Read(ctx context.Context, upstream Upstream) {
	auths := make(map[string]*coreauth.Auth)
	for _, auth := range upstream.List() {
		if index := auth.EnsureIndex(); index != "" && isRecorded(auth) {
			auths[index] = auth
		}
	}
	r.mu.Lock()
	maps.DeleteFunc(r.accounts, func(index string, _ *accountRecord) bool { return auths[index] == nil })
	r.mu.Unlock()

	var reads errgroup.Group
	reads.SetLimit(parallelReads)
	for index, auth := range auths {
		reads.Go(func() error {
			windows, errFetch := fetchWindows(ctx, upstream, auth)
			if ctx.Err() == nil {
				r.record(ctx, index, auth, windows, errFetch)
			}
			return nil
		})
	}
	_ = reads.Wait()
}

// isRecorded reports whether auth is a signed-in account. API keys have no quota windows.
func isRecorded(auth *coreauth.Auth) bool {
	return strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") &&
		!auth.Disabled && auth.Status != coreauth.StatusDisabled &&
		auth.AuthKind() != coreauth.AuthKindAPIKey
}

func (r *Recorder) record(ctx context.Context, index string, auth *coreauth.Auth, windows []Window, errFetch error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	account := r.accounts[index]
	if account == nil {
		account = &accountRecord{Account: Account{AuthIndex: index}}
		r.accounts[index] = account
	}
	// Load before looking at the failure, so the history survives a restart that cannot read.
	account.load(ctx)

	if errFetch != nil {
		// Log a lasting problem once, not on every read.
		if message := errFetch.Error(); account.Error != message {
			log.Debugf("antigravity quota of %s not recorded: %v", index, errFetch)
			account.Error = message
		}
		return
	}
	now := r.now()
	account.Error = ""
	account.Plan, _ = auth.Metadata["paid_tier"].(string)
	account.ObservedAt = now.Unix()
	for i := range windows {
		windows[i].Readings[0].At = account.ObservedAt
	}
	account.Windows = expire(merge(account.Windows, windows), now.Add(-retention).Unix())
	if account.loaded {
		kvstore.KVSetJSONBestEffort(ctx, historyKeyPrefix+index, account.Account, retention)
	}
}

// load puts the stored history in front of what was observed while the store was unavailable.
func (a *accountRecord) load(ctx context.Context) {
	if a.loaded {
		return
	}
	var stored Account
	kvMode, _, errGet := kvstore.KVGetJSONRequired(ctx, historyKeyPrefix+a.AuthIndex, &stored)
	if errGet != nil {
		log.Warnf("antigravity quota history is unavailable, retrying at the next read: %v", errGet)
		return
	}
	a.loaded = kvMode
	a.Windows = merge(stored.Windows, a.Windows)
	if a.ObservedAt == 0 {
		a.ObservedAt, a.Plan = stored.ObservedAt, stored.Plan
	}
}

// merge continues the older windows with the newer ones. A window missing from the newer
// answer keeps its readings, so one incomplete answer does not lose its history.
func merge(older, newer []Window) []Window {
	merged := slices.Clone(newer)
	for _, window := range older {
		same := slices.IndexFunc(merged, func(other Window) bool {
			return other.Group == window.Group && other.ID == window.ID
		})
		if same < 0 {
			merged = append(merged, window)
			continue
		}
		readings := window.Readings
		for _, reading := range merged[same].Readings {
			readings = appendReading(readings, reading)
		}
		merged[same].Readings = readings
	}
	return merged
}

// appendReading adds a reading. An unchanged amount keeps only its first and latest reading,
// which describe the same line.
func appendReading(readings []Reading, next Reading) []Reading {
	if n := len(readings); n >= 2 && readings[n-1].Remaining == next.Remaining && readings[n-2].Remaining == next.Remaining {
		readings = readings[:n-1]
	}
	return append(readings, next)
}

// expire drops readings from before oldest, and windows that have none left.
func expire(windows []Window, oldest int64) []Window {
	for i := range windows {
		windows[i].Readings = slices.DeleteFunc(windows[i].Readings, func(reading Reading) bool {
			return reading.At < oldest
		})
	}
	return slices.DeleteFunc(windows, func(window Window) bool { return len(window.Readings) == 0 })
}

// Snapshot returns a copy of the recorder's state, with the windows of each account's latest
// answer.
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := Snapshot{Accounts: make([]Account, 0, len(r.accounts))}
	for _, record := range r.accounts {
		account := record.Account
		account.Windows = make([]Window, 0, len(record.Windows))
		for _, window := range record.Windows {
			if window.Readings[len(window.Readings)-1].At == account.ObservedAt {
				window.Readings = slices.Clone(window.Readings)
				account.Windows = append(account.Windows, window)
			}
		}
		snapshot.Accounts = append(snapshot.Accounts, account)
	}
	slices.SortFunc(snapshot.Accounts, func(a, b Account) int { return cmp.Compare(a.AuthIndex, b.AuthIndex) })
	return snapshot
}
