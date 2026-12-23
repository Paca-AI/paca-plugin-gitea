package main

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

type gtHook struct {
	ID     int64             `json:"id"`
	Config map[string]string `json:"config"`
}

// hookEvents covers both forges in one list: each ignores the names it does not
// know. "issues" and "pull_request" include their assign, label, comment, review
// and sync variants. "status" is Gitea's (Actions and external CI);
// "action_run_*" is Forgejo's (Forgejo has no status webhook).
var hookEvents = []string{
	"push", "delete", "issues", "pull_request",
	"status", "action_run_failure", "action_run_success",
}

// EnsureWebhook implements gp.WebhookManager. It is idempotent: a hook that
// already points at the URL is updated instead of duplicated. Neither forge
// changes a hook's secret on update, so a hook whose secret was edited by hand
// has to be deleted on the server first. Needs the Administrator role.
func (p *gtProvider) EnsureWebhook(_ context.Context, req gp.EnsureWebhookRequest) (gp.WebhookRef, error) {
	u, err := url.Parse(strings.TrimSpace(req.URL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return gp.WebhookRef{}, gp.Errorf(gp.CodeValidation, "url must be an absolute http(s) URL")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.WebhookRef{}, err
	}
	adminHint := func(err error) error {
		if gp.AsError(err).Code == gp.CodeForbidden {
			return gp.Errorf(gp.CodeForbidden, "registering the webhook needs the Administrator role: give %s that role on %s", s.rec.Username, s.fullPath)
		}
		return err
	}
	hooks, _, err := listAll[gtHook](s.api, s.path+"/hooks")
	if err != nil {
		return gp.WebhookRef{}, adminHint(err)
	}
	config := map[string]string{"url": u.String(), "content_type": "json", "secret": s.rec.WebhookSecret}
	for _, h := range hooks {
		if h.Config["url"] != u.String() {
			continue
		}
		body := map[string]any{"config": config, "events": hookEvents, "branch_filter": "*", "active": true}
		if err := s.api.send("PATCH", s.path+"/hooks/"+strconv.FormatInt(h.ID, 10), body, nil); err != nil {
			return gp.WebhookRef{}, adminHint(err)
		}
		return gp.WebhookRef{ID: strconv.FormatInt(h.ID, 10)}, nil
	}
	var made gtHook
	body := map[string]any{"type": "gitea", "config": config, "events": hookEvents, "branch_filter": "*", "active": true}
	if err := s.api.send("POST", s.path+"/hooks", body, &made); err != nil {
		return gp.WebhookRef{}, adminHint(err)
	}
	if made.ID == 0 {
		return gp.WebhookRef{}, gp.Errorf(gp.CodeInternal, "the server returned no webhook id")
	}
	return gp.WebhookRef{ID: strconv.FormatInt(made.ID, 10)}, nil
}

// RemoveWebhook implements gp.WebhookManager. A hook already gone is no error.
func (p *gtProvider) RemoveWebhook(_ context.Context, req gp.RemoveWebhookRequest) (gp.Empty, error) {
	if !allDigits(req.Webhook.ID) {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "webhook id is required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.Empty{}, err
	}
	if err := s.api.send("DELETE", s.path+"/hooks/"+req.Webhook.ID, nil, nil); err != nil && gp.AsError(err).Code != gp.CodeNotFound {
		return gp.Empty{}, err
	}
	return gp.Empty{}, nil
}
