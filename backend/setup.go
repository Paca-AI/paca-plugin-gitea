package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// Identity setup is a token form: Begin hands core the inputs to ask for, the
// user pastes an access token, Complete checks it against the instance and
// stores it. Neither forge has bot accounts or app installations to create; the
// recommended identity is a dedicated user for the bot.

const (
	fieldToken     = "token"
	fieldReadToken = "read_token"
)

const scopesHelp = "Scopes: write:repository, write:issue, read:user."

// BeginIdentitySetup implements gp.Provider.
func (p *gtProvider) BeginIdentitySetup(_ context.Context, req gp.BeginSetupRequest) (gp.SetupStep, error) {
	host, ok := normalizeHost(req.Host)
	if !ok {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "unknown host %q: expected a host name such as %s", clip(req.Host), defaultHosts[0])
	}
	if req.Scope != gp.SetupShared && req.Scope != gp.SetupAgent {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "scope must be shared or agent")
	}
	if req.WebhookURL == "" {
		return gp.SetupStep{}, gp.Errorf(gp.CodeValidation, "webhook_url is required")
	}
	state, err := randomHex(24)
	if err != nil {
		return gp.SetupStep{}, gp.Errorf(gp.CodeInternal, "could not generate state")
	}
	if err := p.store.saveSetup(setupSession{State: state, Host: host, ExpiresAt: now().Add(setupSessionLife)}); err != nil {
		return gp.SetupStep{}, gp.Errorf(gp.CodeInternal, "could not start setup")
	}
	return gp.SetupStep{
		Kind:  gp.StepTokenForm,
		State: state,
		Prompt: "Sign in to " + host + " as the account Paca should act as (a dedicated bot user is best), " +
			"create a token under Settings → Applications with the scopes write:repository, write:issue and read:user, " +
			"and paste it below. Give that account the Administrator role on each repository you link: " +
			"Paca needs it to register the webhook and to check who may trigger agents.",
		Form: []gp.FormField{
			{Name: fieldToken, Label: "Access token", Secret: true, Required: true,
				Help: scopesHelp + " Used for every API call, for git and to register webhooks."},
			{Name: fieldReadToken, Label: "Read-only token (optional)", Secret: true,
				Help: "Scope: read:repository. Used instead of the first token for read-only git access."},
		},
	}, nil
}

type gtUser struct {
	ID       int64  `json:"id"`
	Login    string `json:"login"`
	UserName string `json:"username"` // older payloads carry only this
	FullName string `json:"full_name"`
}

func (u *gtUser) name() string {
	if u == nil {
		return ""
	}
	return firstNonEmpty(u.Login, u.UserName)
}

// validateToken proves a token against the instance. A token the server rejects
// is a validation error (the user mistyped it), with what the server answered.
func validateToken(api *gtAPI, path string, out any) error {
	status, resp, err := api.doRaw("GET", path, nil)
	if err != nil {
		switch {
		case gp.AsError(err).Code == gp.CodeTransient:
			return gp.Errorf(gp.CodeTransient,
				"could not reach %s: self-hosted instances must be listed in the plugin's allowedOutboundDomains and resolve to a public address", api.host)
		case status == 401 || status == 403 || status == 404:
			detail := clip(errorMessage(resp.body))
			if detail == "" {
				detail = "no details"
			}
			return gp.Errorf(gp.CodeValidation,
				"%s rejected the token (HTTP %d: %s). Check that the token is correct and was created on this host. %s", api.host, status, detail, scopesHelp)
		}
		return err
	}
	return decodeInto(resp.body, out)
}

// CompleteIdentitySetup implements gp.Provider.
func (p *gtProvider) CompleteIdentitySetup(_ context.Context, req gp.CompleteSetupRequest) (gp.Identity, error) {
	token := strings.TrimSpace(req.Params[fieldToken])
	if blank(req.State) || token == "" {
		return gp.Identity{}, gp.Errorf(gp.CodeValidation, "state and token are required")
	}
	s, err := p.store.loadSetup(req.State)
	if err != nil || s.Completed || !now().Before(s.ExpiresAt) {
		return gp.Identity{}, gp.Errorf(gp.CodeForbidden, "unknown or expired setup state")
	}
	api := &gtAPI{host: s.Host, token: token}
	var user gtUser
	if err := validateToken(api, "/user", &user); err != nil {
		return gp.Identity{}, err
	}
	if user.name() == "" {
		return gp.Identity{}, gp.Errorf(gp.CodeInternal, "the server returned an incomplete user")
	}
	// A token's scopes cannot be listed, so probe the two areas by reading them;
	// a token that can read but not write is found at the first write.
	// The issue search is limited to the account's own repositories: across the
	// whole instance it takes far longer than a plugin call may run (about 30s
	// on codeberg.org).
	issues := "/repos/issues/search?limit=1&type=issues&owner=" + url.QueryEscape(user.name())
	for _, probe := range []string{"/repos/search?limit=1", issues} {
		var ignored any
		if err := validateToken(api, probe, &ignored); err != nil {
			return gp.Identity{}, err
		}
	}
	secret, err := randomHex(32)
	if err != nil {
		return gp.Identity{}, gp.Errorf(gp.CodeInternal, "could not generate a webhook secret")
	}
	rec := identityRecord{
		Host: s.Host, UserID: user.ID, Username: user.name(), Name: user.FullName,
		Token: token, WebhookSecret: secret,
	}
	if rt := strings.TrimSpace(req.Params[fieldReadToken]); rt != "" {
		var ignored any
		if err := validateToken(&gtAPI{host: s.Host, token: rt}, "/repos/search?limit=1", &ignored); err != nil {
			return gp.Identity{}, err
		}
		rec.ReadToken = rt
	}
	claimed, err := p.store.claimSetup(s.State)
	if err != nil {
		return gp.Identity{}, gp.Errorf(gp.CodeInternal, "could not record setup progress")
	}
	if !claimed {
		return gp.Identity{}, gp.Errorf(gp.CodeForbidden, "this setup was already completed")
	}
	if rec.ID, err = p.store.createIdentity(rec); err != nil {
		return gp.Identity{}, gp.Errorf(gp.CodeInternal, "could not store the identity")
	}
	return identityOf(rec), nil
}

func identityOf(rec identityRecord) gp.Identity {
	ref, _ := json.Marshal(map[string]any{"user_id": rec.UserID})
	return gp.Identity{
		Ref:         gp.IdentityRef{ID: rec.ID, Handle: rec.Username, ProviderRef: ref},
		Host:        rec.Host,
		Kind:        gp.IdentityToken,
		DisplayName: "Access token · " + rec.Username,
	}
}

// DescribeIdentity implements gp.IdentityDescriber from the stored record.
func (p *gtProvider) DescribeIdentity(_ context.Context, req gp.DescribeIdentityRequest) (gp.Identity, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return gp.Identity{}, err
	}
	return identityOf(rec), nil
}

// DeleteIdentity implements gp.IdentityDeleter: forget the tokens locally. The
// token stays valid on the server; its owner revokes it there.
func (p *gtProvider) DeleteIdentity(_ context.Context, req gp.DeleteIdentityRequest) (gp.Empty, error) {
	if err := p.store.deleteIdentity(req.Identity.ID); err != nil {
		return gp.Empty{}, gp.Errorf(gp.CodeInternal, "could not delete the identity")
	}
	return gp.Empty{}, nil
}
