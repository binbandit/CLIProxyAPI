// Package higgsfield records the credit balance of the Higgsfield workspace signed in on
// this machine. Higgsfield reports only the current balance, so its history is whatever
// this recorder observed.
//
// Balances come from the Higgsfield CLI, which owns the login and refreshes its own token:
// the proxy never reads the credential.
package higgsfield

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/kvstore"
	log "github.com/sirupsen/logrus"
)

const (
	readInterval = 15 * time.Minute
	// retention covers the four weeks the dashboard pages back, plus the week it averages.
	retention = 40 * 24 * time.Hour
	// commandDeadline bounds the CLI process, so one that hangs cannot stop the recording.
	commandDeadline  = time.Minute
	historyKeyPrefix = "cpa:higgsfield:credits:v1:"
)

// ErrNotInstalled reports that the Higgsfield CLI is not on the proxy's PATH.
var ErrNotInstalled = errors.New("higgsfield CLI is not installed")

// Reading is one observed balance.
type Reading struct {
	// At is the time of the reading in Unix seconds.
	At      int64   `json:"at"`
	Credits float64 `json:"credits"`
}

// Snapshot is what the recorder knows now. Readings stay valid after a failed read.
type Snapshot struct {
	Installed bool   `json:"installed"`
	Plan      string `json:"plan"`
	// Error is why the latest read failed, or empty.
	Error string `json:"error"`
	// Readings are oldest first.
	Readings []Reading `json:"readings"`
}

type balance struct {
	WorkspaceID string   `json:"id"`
	Plan        string   `json:"plan_type"`
	Credits     *float64 `json:"credits"`
}

// Recorder reads the balance on an interval and keeps its history in the KV store.
type Recorder struct {
	fetch func(context.Context) (balance, error)
	now   func() time.Time

	// readMu serializes reads; mu guards the fields below and is never held during one.
	readMu sync.Mutex
	mu     sync.Mutex
	// key is the KV entry of the workspace the readings belong to.
	key string
	// loaded is false until the stored history was read, so it is never overwritten unseen.
	loaded   bool
	plan     string
	readings []Reading
	err      error
}

// Default records the account signed in on this machine.
var Default = &Recorder{fetch: fetchBalance, now: time.Now}

// Run records the balance now and then every readInterval until ctx ends.
func (r *Recorder) Run(ctx context.Context) {
	ticker := time.NewTicker(readInterval)
	defer ticker.Stop()
	for {
		r.Read(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Read observes the balance once and records it. A failure is kept in the snapshot.
func (r *Recorder) Read(ctx context.Context) {
	r.readMu.Lock()
	defer r.readMu.Unlock()
	current, errFetch := r.fetch(ctx)
	if ctx.Err() != nil {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if errFetch != nil {
		// Log a lasting problem once, not on every read.
		if r.err == nil || r.err.Error() != errFetch.Error() {
			log.Debugf("higgsfield credits not recorded: %v", errFetch)
		}
		r.err = errFetch
		return
	}
	r.err = nil
	r.plan = current.Plan
	r.record(ctx, current.WorkspaceID, Reading{At: r.now().Unix(), Credits: *current.Credits})
}

// record appends a reading to the history of its workspace. Callers hold mu.
func (r *Recorder) record(ctx context.Context, workspaceID string, reading Reading) {
	if key := historyKeyPrefix + workspaceID; key != r.key {
		r.key, r.loaded, r.readings = key, false, nil
	}
	if !r.loaded {
		var stored []Reading
		kvMode, _, errGet := kvstore.KVGetJSONRequired(ctx, r.key, &stored)
		switch {
		case errGet != nil:
			log.Warnf("higgsfield credit history is unavailable, retrying at the next read: %v", errGet)
		case kvMode:
			r.readings = append(stored, r.readings...)
			r.loaded = true
		}
	}
	r.readings = appendReading(r.readings, reading)
	if r.loaded {
		kvstore.KVSetJSONBestEffort(ctx, r.key, r.readings, retention)
	}
}

// appendReading adds a reading and drops expired ones. An unchanged balance keeps only its
// first and latest reading, which describe the same line.
func appendReading(readings []Reading, next Reading) []Reading {
	if n := len(readings); n >= 2 && readings[n-1].Credits == next.Credits && readings[n-2].Credits == next.Credits {
		readings = readings[:n-1]
	}
	readings = append(readings, next)
	oldest := next.At - int64(retention/time.Second)
	for len(readings) > 1 && readings[0].At < oldest {
		readings = readings[1:]
	}
	return readings
}

// Snapshot returns a copy of the recorder's state.
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snapshot := Snapshot{
		Installed: !errors.Is(r.err, ErrNotInstalled),
		Plan:      r.plan,
		Readings:  append([]Reading{}, r.readings...),
	}
	if r.err != nil {
		snapshot.Error = r.err.Error()
	}
	return snapshot
}

func fetchBalance(ctx context.Context) (balance, error) {
	path, errLook := exec.LookPath("higgsfield")
	if errLook != nil {
		return balance{}, ErrNotInstalled
	}
	ctx, cancel := context.WithTimeout(ctx, commandDeadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "workspace", "status", "--json")
	// The CLI is a wrapper around a native binary that can outlive it and hold the pipes.
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if errRun := cmd.Run(); errRun != nil {
		if ctx.Err() != nil {
			return balance{}, fmt.Errorf("higgsfield CLI did not answer: %w", ctx.Err())
		}
		return balance{}, commandError(stderr.String(), errRun)
	}
	return parseBalance(stdout.String())
}

// commandError prefers the CLI's own message, such as "Not authenticated.".
func commandError(stderr string, errRun error) error {
	for _, line := range strings.Split(stderr, "\n") {
		if message, ok := strings.CutPrefix(strings.TrimSpace(line), "Error: "); ok {
			return errors.New(message)
		}
	}
	return fmt.Errorf("higgsfield CLI failed: %w", errRun)
}

// parseBalance rejects an answer without a balance instead of recording it as zero.
func parseBalance(raw string) (balance, error) {
	var parsed balance
	if errUnmarshal := json.Unmarshal([]byte(raw), &parsed); errUnmarshal != nil {
		return balance{}, fmt.Errorf("higgsfield CLI answer is not valid JSON: %w", errUnmarshal)
	}
	if parsed.WorkspaceID == "" || parsed.Credits == nil {
		return balance{}, errors.New("higgsfield CLI answer has no credit balance")
	}
	return parsed, nil
}
