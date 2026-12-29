package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	auth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	core "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	translator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestSubscriptionOnlyExecutorGuardsBothTransports(t *testing.T) {
	guarded := NewSubscriptionOnlyCodexExecutor(&config.Config{})
	scoped := guarded.ForAPIKey().(*CodexAutoExecutor)
	a := &auth.Auth{Metadata: map[string]any{"access_token": "token", "account_id": t.Name()}}
	for name, exec := range map[string]*CodexExecutor{
		"http": guarded.httpExec, "websocket": guarded.wsExec.CodexExecutor,
		"scoped http": scoped.httpExec, "scoped websocket": scoped.wsExec.CodexExecutor,
	} {
		for used, allow := range map[int]bool{89: true, 90: false} {
			ctx := context.WithValue(t.Context(), "cliproxy.roundtripper", roundTripFunc(func(r *http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"account_id":%q,"plan_type":"promax","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":%d,"limit_window_seconds":604800,"reset_at":1800000000}},"credits":{"has_credits":true,"unlimited":false,"balance":"20000"}}`, t.Name(), used)
				return &http.Response{Request: r, StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			}))
			if err := exec.checkSubscription(ctx, a); (err == nil) != allow {
				t.Errorf("%s at %d%%: allow=%t error=%v", name, used, allow, err)
			}
		}
	}
}

// One duplex socket carries many inferences after dispatch checked only the first.
func TestCodexDuplexChecksSubscriptionBeforeEachFollowup(t *testing.T) {
	for _, followup := range []struct{ name, frame, sent string }{
		{"create", `{"type":"response.create","previous_response_id":"r1","input":[]}`, "response.create"},
		{"append", `{"type":"response.append","input":[]}`, "response.create"},
		{"steer", `{"type":"response.steer","previous_response_id":"r1","input":"more"}`, "response.steer"},
		{"local compaction", `{"type":"response.create","input":[{"role":"user","content":"history"},{"type":"compaction_trigger"}]}`, "HTTP summary"},
	} {
		for _, covered := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/covered=%t", followup.name, covered), func(t *testing.T) {
				received := make(chan string, 4)
				socketClosed := make(chan struct{})
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !websocket.IsWebSocketUpgrade(r) {
						received <- "HTTP summary"
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					defer close(socketClosed)
					c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
					if errUpgrade != nil {
						t.Error(errUpgrade)
						return
					}
					defer func() { _ = c.Close() }()
					if _, _, errRead := c.ReadMessage(); errRead != nil {
						t.Error(errRead)
						return
					}
					for _, event := range []string{`{"type":"response.created","response":{"id":"r1"}}`, `{"type":"response.completed","response":{"id":"r1","output":[]}}`} {
						if errWrite := c.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
							t.Error(errWrite)
							return
						}
					}
					for {
						_, payload, errRead := c.ReadMessage()
						if errRead != nil {
							return
						}
						received <- ojson.GetBytes(payload, "type").String()
					}
				}))
				defer upstream.Close()

				const model = "duplex-subscription-model"
				id := t.Name()
				cfg := &config.Config{CodexKey: []config.CodexKey{{APIKey: "test-key", BaseURL: upstream.URL, Models: []config.CodexModel{{Name: model, IsCompat: true}}}}}
				cfg.Codex.ResponseSteering = true
				cfg.CodexResponseSteering = true
				checks := 0
				check := func(context.Context, *config.Config, *auth.Auth) error {
					checks++
					if checks > 1 && !covered {
						return &helps.CodexSubscriptionError{Reason: "included allowance is nearly used up"}
					}
					return nil
				}
				exec := NewCodexAutoExecutor(cfg)
				exec.httpExec.subscriptionCheck, exec.wsExec.subscriptionCheck = check, check
				manager := auth.NewManager(nil, nil, nil)
				manager.SetConfig(cfg)
				manager.RegisterExecutor(exec)
				defer exec.CloseExecutionSession(id)
				if _, errRegister := manager.Register(t.Context(), &auth.Auth{ID: id, Provider: "codex", Status: auth.StatusActive, Attributes: map[string]string{"api_key": "test-key", "base_url": upstream.URL, "websockets": "true"}}); errRegister != nil {
					t.Fatal(errRegister)
				}
				registry.GetGlobalRegistry().RegisterClient(id, "codex", []*registry.ModelInfo{{ID: model, IsCompat: true}})
				defer registry.GetGlobalRegistry().UnregisterClient(id)

				ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
				defer cancel()
				input := make(chan core.WebsocketInput, 1)
				ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
				stream, errStream := manager.ExecuteStream(ctx, []string{"codex"}, core.Request{Model: model, Payload: []byte(`{"model":"duplex-subscription-model","input":[]}`)}, core.Options{SourceFormat: translator.FormatOpenAIResponse, Metadata: map[string]any{core.ExecutionSessionMetadataKey: id}})
				if errStream != nil {
					t.Fatal(errStream)
				}
				var terminal error
				for chunk := range stream.Chunks {
					if chunk.Err != nil && terminal == nil {
						terminal = chunk.Err
					}
					if ojson.GetBytes(chunk.Payload, "type").String() != "response.completed" {
						continue
					}
					input <- core.WebsocketInput{Payload: []byte(followup.frame)}
					if covered {
						select {
						case got := <-received:
							if got != followup.sent {
								t.Errorf("upstream got %q, want %q", got, followup.sent)
							}
						case <-ctx.Done():
							t.Fatal("a follow-up covered by the allowance was not sent")
						}
						cancel()
					}
				}
				if checks != 2 {
					t.Errorf("allowance checks=%d, want one per inference", checks)
				}
				if covered {
					return
				}
				// Everything written before the socket closed has been read once this returns.
				<-socketClosed
				if got := len(received); got != 0 {
					t.Errorf("sent %d inferences after the allowance ran low", got)
				}
				var refused *helps.CodexSubscriptionError
				if !errors.As(terminal, &refused) {
					t.Fatalf("stream ended with %v, want a subscription refusal", terminal)
				}
				if current, _ := manager.GetByID(id); !current.Quota.Exceeded || current.Quota.Reason != "credential_quota" {
					t.Errorf("refusal did not rest the whole account: %+v", current.Quota)
				}
			})
		}
	}
}

// A create sent mid-response waits for it, so its check counts that usage and a
// refusal cannot cut the response off. Steering the running response still works.
func TestCodexDuplexGuardedCreatesRunOneAtATime(t *testing.T) {
	var low atomic.Bool // the second response uses up what was left
	checks := make(chan struct{}, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, errUpgrade := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Error(errUpgrade)
			return
		}
		defer func() { _ = c.Close() }()
		read := func() string {
			_, payload, errRead := c.ReadMessage()
			if errRead != nil {
				return ""
			}
			return ojson.GetBytes(payload, "type").String()
		}
		write := func(event string) {
			if errWrite := c.WriteMessage(websocket.TextMessage, []byte(event)); errWrite != nil {
				t.Error(errWrite)
			}
		}
		read()
		write(`{"type":"response.created","response":{"id":"r1"}}`)
		if got := read(); got != "response.steer" {
			t.Errorf("upstream got %q while a response was running, want the steer", got)
		}
		write(`{"type":"response.steer.failed","steer":{"id":"s1","previous_response_id":"r1"}}`)
		write(`{"type":"response.completed","response":{"id":"r1","output":[]}}`)
		if got := read(); got != "response.create" {
			t.Errorf("upstream got %q after the first response, want the queued create", got)
		}
		for range 2 { // the steer and the create just received
			<-checks
		}
		select {
		case <-checks:
			t.Error("the second queued create was checked before the first one ran")
		case <-time.After(100 * time.Millisecond):
		}
		write(`{"type":"response.created","response":{"id":"r2"}}`)
		low.Store(true)
		write(`{"type":"response.completed","response":{"id":"r2","output":[]}}`)
		if got := read(); got != "" {
			t.Errorf("upstream got %q after the allowance ran low", got)
		}
	}))
	defer upstream.Close()

	cfg := &config.Config{}
	cfg.Codex.ResponseSteering = true
	exec := NewCodexWebsocketsExecutor(cfg)
	exec.store = &codexWebsocketSessionStore{sessions: make(map[string]*codexWebsocketSession)}
	exec.subscriptionCheck = func(context.Context, *config.Config, *auth.Auth) error {
		checks <- struct{}{}
		if low.Load() {
			return &helps.CodexSubscriptionError{Reason: "included allowance is nearly used up"}
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	input := make(chan core.WebsocketInput, 4)
	create := core.WebsocketInput{Payload: []byte(`{"type":"response.create","previous_response_id":"r1","input":[]}`)}
	// The queue must not move on until the client has the end of the response either.
	exec.duplexStateObserver = func(state string, _ bool) {
		if state != "terminal_pending" || !low.Load() {
			return
		}
		input <- create // wakes the queue
		select {
		case <-checks:
			t.Error("the next create was checked before the response was delivered")
		case <-time.After(100 * time.Millisecond):
		}
	}
	ctx = core.WithWebsocketInput(core.WithDownstreamWebsocket(ctx), input)
	a := &auth.Auth{ID: t.Name(), Provider: "codex", Attributes: map[string]string{"api_key": "test-key", "base_url": upstream.URL, "websockets": "true"}}
	stream, errStream := exec.ExecuteStream(ctx, a, core.Request{Model: "gpt-6.3-astra", Payload: []byte(`{"model":"gpt-6.3-astra","input":[]}`)}, core.Options{SourceFormat: translator.FromString("codex"), Metadata: map[string]any{core.ExecutionSessionMetadataKey: t.Name()}})
	if errStream != nil {
		t.Fatal(errStream)
	}
	completed := 0
	var terminal error
	for chunk := range stream.Chunks {
		if chunk.Err != nil {
			terminal = chunk.Err
			continue
		}
		switch ojson.GetBytes(chunk.Payload, "type").String() {
		case "response.created":
			if ojson.GetBytes(chunk.Payload, "response.id").String() != "r1" {
				continue
			}
			for range 2 {
				input <- create
			}
			input <- core.WebsocketInput{Payload: []byte(`{"type":"response.steer","previous_response_id":"r1","input":"more"}`)}
		case "response.completed":
			completed++
		}
	}
	var refused *helps.CodexSubscriptionError
	if completed != 2 || !errors.As(terminal, &refused) {
		t.Fatalf("completed=%d error=%v, want both responses delivered before the refusal", completed, terminal)
	}
}
