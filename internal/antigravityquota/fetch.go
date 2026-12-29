package antigravityquota

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const maxAnswerBytes = 1 << 20

// Upstream lists the credentials and sends requests with them, refreshing their tokens. The
// core auth manager implements it.
type Upstream interface {
	List() []*coreauth.Auth
	HttpRequest(ctx context.Context, auth *coreauth.Auth, req *http.Request) (*http.Response, error)
}

// fetchWindows asks each quota endpoint in turn until one answers. The first endpoint is the
// one Antigravity uses, so its error explains a failure best.
func fetchWindows(ctx context.Context, upstream Upstream, auth *coreauth.Auth) ([]Window, error) {
	project := coreauth.NormalizeAntigravityQuotaProjectID(coreauth.AntigravityProjectID(auth))
	if project == "" {
		return nil, errors.New("the credential has no project_id")
	}
	body := ojson.NewDocString("{}")
	if errSet := body.Set("project", project); errSet != nil {
		return nil, fmt.Errorf("build quota request: %w", errSet)
	}
	var errFirst error
	for _, endpoint := range sdkauth.AntigravityQuotaSummaryURLs() {
		windows, errFetch := fetchFrom(ctx, upstream, auth, endpoint, body.Bytes())
		if errFetch == nil {
			return windows, nil
		}
		errFirst = cmp.Or(errFirst, errFetch)
		if ctx.Err() != nil {
			break
		}
	}
	return nil, errors.New(util.RedactCredentialSecrets(errFirst.Error()))
}

func fetchFrom(ctx context.Context, upstream Upstream, auth *coreauth.Auth, endpoint string, body []byte) ([]Window, error) {
	req, errRequest := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if errRequest != nil {
		return nil, errRequest
	}
	req.Header.Set("Content-Type", "application/json")
	resp, errDo := upstream.HttpRequest(ctx, auth, req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("close antigravity quota response body: %v", errClose)
		}
	}()
	answer, errRead := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if errRead != nil {
		return nil, fmt.Errorf("read antigravity quota: %w", errRead)
	}
	// Google can also report an error in the body of a 200 answer.
	if rpcError, found := sdkauth.ParseAntigravityRPCError(answer); found {
		return nil, fmt.Errorf("antigravity quota request failed: %s", rpcError.Summary())
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("antigravity quota request failed: HTTP %d", resp.StatusCode)
	}
	windows := parseWindows(answer)
	if len(windows) == 0 {
		return nil, errors.New("the antigravity answer has no quota")
	}
	return windows, nil
}

// parseWindows skips a limit without an amount instead of recording it as empty. Each window
// has one reading, whose time the recorder sets.
func parseWindows(answer []byte) []Window {
	var windows []Window
	for _, group := range sdkauth.ParseAntigravityQuotaSummary(answer) {
		for _, bucket := range group.Buckets {
			id := cmp.Or(bucket.BucketID, bucket.Window, bucket.DisplayName)
			if id == "" || !bucket.HasRemainingFraction {
				continue
			}
			window := Window{
				Group:  group.DisplayName,
				ID:     id,
				Label:  cmp.Or(bucket.DisplayName, id),
				Length: bucket.Window,
				// Two decimals keep the noise of an idle window from looking like use.
				Readings: []Reading{{Remaining: math.Round(min(max(bucket.RemainingFraction, 0), 1)*10000) / 100}},
			}
			if reset, errParse := time.Parse(time.RFC3339, bucket.ResetTime); errParse == nil {
				window.ResetAt = reset.Unix()
			}
			windows = append(windows, window)
		}
	}
	return windows
}
