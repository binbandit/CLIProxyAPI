package executor

import (
	"context"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// CodexExecutor is a stateless executor for Codex (OpenAI Responses API entrypoint).
// If api_key is unavailable on auth, it falls back to legacy via ClientAdapter.
type CodexExecutor struct {
	cfg *config.Config
	// subscriptionCheck, when set, must pass immediately before every inference.
	subscriptionCheck func(context.Context, *config.Config, *cliproxyauth.Auth) error
}

func NewCodexExecutor(cfg *config.Config) *CodexExecutor { return &CodexExecutor{cfg: cfg} }

func (e *CodexExecutor) Identifier() string { return "codex" }

// checkSubscription refuses an inference that included allowance may not cover.
// Executors without the subscription-only policy always pass.
func (e *CodexExecutor) checkSubscription(ctx context.Context, auth *cliproxyauth.Auth) error {
	if e == nil || e.subscriptionCheck == nil {
		return nil
	}
	return e.subscriptionCheck(ctx, e.cfg, auth)
}

func (e *CodexExecutor) modelLevelCooling() bool {
	return e != nil && e.cfg != nil && e.cfg.Codex.ModelLevelCooling
}

// SupportsApplyPatch reports the actual executor contract, independent of its provider name.
func (e *CodexExecutor) SupportsApplyPatch() bool { return e != nil }
