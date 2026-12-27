package discussion

import (
	"context"

	"github.com/shurcooL/githubv4"
	"github.com/wnarutou/gitrieve/internal/config"
	"github.com/wnarutou/gitrieve/internal/githubapi"
	"github.com/wnarutou/gitrieve/internal/httpdiag"
	"github.com/wnarutou/gitrieve/internal/retry"
	"github.com/wnarutou/gitrieve/internal/ui"
	"golang.org/x/oauth2"
)

func queryDiscussionPage(ctx context.Context, accounts []githubapi.Account, operation string,
	query func(context.Context, *githubv4.Client) (githubapi.Observation, error),
) error {
	cfg := config.GetRetryConfigContext(ctx)
	status := 0
	cfg.OnFailure = func(event retry.Event) {
		if event.Exhausted {
			ui.Printf("%s: attempt=%d status=%d action=exhausted", operation, event.Attempt, status)
		} else {
			ui.Printf("%s: attempt=%d status=%d action=retry wait=%s", operation, event.Attempt, status, event.Wait)
		}
	}
	return retry.Do(ctx, cfg, func() error {
		status = 0
		return githubapi.Do(ctx, "graphql", accounts, func(token string) (githubapi.Observation, error) {
			src := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token})
			client := oauth2.NewClient(ctx, src)
			client.Transport = httpdiag.ObserveTransport(client.Transport)
			requestCtx, trace := httpdiag.Start(ctx)
			obs, err := query(requestCtx, githubv4.NewClient(client))
			if err != nil {
				status = trace.Status()
				trace.LogFailure(operation, err)
			}
			return obs, err
		})
	})
}
