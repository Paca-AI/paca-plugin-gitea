package main

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// gtProvider is the Gitea/Forgejo implementation of the Git provider SPI
// (gitprovider.v1, docs/plugins/git-provider-spi.md in the Paca repository).
type gtProvider struct {
	store spiStore
	// warn reports what an operator may want to know but no caller can act on.
	warn func(msg string)
}

func newProvider(store spiStore) *gtProvider {
	return &gtProvider{store: store, warn: func(string) {}}
}

// Describe implements gp.Provider. Capabilities are provider-wide: thread
// resolution and check re-runs exist only on some releases, and answer
// "unsupported" on the others (see the README).
func (p *gtProvider) Describe() gp.Info {
	return gp.Info{
		SPIVersion:      gp.SPIVersion,
		ID:              pluginID,
		DisplayName:     "Gitea / Forgejo",
		Icon:            "gitea",
		Hosts:           append([]string(nil), defaultHosts...),
		SelfHostedHosts: true,
		Terms:           gp.Terms{ChangeRequest: "Pull request", ChangeRequestPlural: "Pull requests", Repository: "Repository"},
		Capabilities: gp.Capabilities{
			IdentityKinds:      []gp.IdentityKind{gp.IdentityToken},
			CredentialModel:    gp.CredentialStatic,
			WebhookScope:       gp.WebhookRepo,
			StatusKind:         gp.StatusCommitStatus,
			Triggers:           []gp.TriggerKind{gp.TriggerMention, gp.TriggerLabel, gp.TriggerReviewRequest, gp.TriggerAssignment, gp.TriggerCIFailure, gp.TriggerOwnCRFeedback, gp.TriggerAutoReview},
			MultipleIdentities: true,

			IssueList:           true,
			ReviewList:          true,
			ResolveThreads:      true,
			FileRead:            true,
			Labels:              true,
			ReviewerRequests:    true,
			Assignees:           true,
			Merge:               true,
			RerunChecks:         true,
			WebhookManagement:   true,
			IdentityDeletion:    true,
			IdentityDescription: true,
			Branches:            true,

			BatchReview:         true,
			HiddenMarkers:       true,
			ForkChangeRequests:  true,
			DraftChangeRequests: true,
			CIConfigGlobs: []string{
				".gitea/workflows/**", ".forgejo/workflows/**", ".github/workflows/**",
				".woodpecker.yml", ".woodpecker.yaml", ".woodpecker/**",
			},
		},
	}
}

// ── identities and API views ─────────────────────────────────────────────────

func notFoundIdentity() error { return gp.Errorf(gp.CodeNotFound, "the identity does not exist") }

func (p *gtProvider) loadIdentity(id string) (identityRecord, error) {
	if blank(id) {
		return identityRecord{}, notFoundIdentity()
	}
	rec, err := p.store.loadIdentity(id)
	switch {
	case errors.Is(err, errNoSuchIdentity):
		return identityRecord{}, notFoundIdentity()
	case errors.Is(err, errUndecryptable):
		return identityRecord{}, gp.Errorf(gp.CodeInternal,
			"the stored token cannot be decrypted: the instance's ENCRYPTION_KEY is not the one it was stored with; restore that key, or connect again")
	case err != nil:
		return identityRecord{}, gp.Errorf(gp.CodeInternal, "could not load the identity")
	}
	return rec, nil
}

func (r identityRecord) api() *gtAPI { return &gtAPI{host: r.Host, token: r.Token} }

// scope is one operation's view of a repository through an identity.
type scope struct {
	rec      identityRecord
	api      *gtAPI
	path     string // "/repos/owner/name"
	fullPath string
}

func (s scope) web(suffix string) string { return webURL(s.rec.Host, s.fullPath, suffix) }

func (p *gtProvider) scope(t gp.Target) (scope, error) {
	path, err := repoPath(t.Repo.FullPath)
	if err != nil {
		return scope{}, err
	}
	rec, err := p.loadIdentity(t.Identity.ID)
	if err != nil {
		return scope{}, err
	}
	// The token is only ever sent to the host it was checked against.
	if t.Repo.Host != "" && !strings.EqualFold(t.Repo.Host, rec.Host) {
		return scope{}, gp.Errorf(gp.CodeValidation, "the repository is on %s but the identity belongs to %s", t.Repo.Host, rec.Host)
	}
	return scope{rec: rec, api: rec.api(), path: path, fullPath: strings.Trim(t.Repo.FullPath, "/")}, nil
}

// ── repositories ─────────────────────────────────────────────────────────────

type gtPerm struct {
	Admin bool `json:"admin"`
	Push  bool `json:"push"`
	Pull  bool `json:"pull"`
}

type gtRepo struct {
	ID            int64   `json:"id"`
	FullName      string  `json:"full_name"`
	DefaultBranch string  `json:"default_branch"`
	Private       bool    `json:"private"`
	Internal      bool    `json:"internal"`
	Description   string  `json:"description"`
	Permissions   *gtPerm `json:"permissions"`
}

func (g gtRepo) canPush() bool {
	return g.Permissions != nil && (g.Permissions.Push || g.Permissions.Admin)
}

// repoRefOf builds addresses from the identity's host, not from the server's
// configured ROOT_URL: git credentials must only go where the token was checked.
func repoRefOf(host string, g gtRepo) gp.RepoRef {
	return gp.RepoRef{
		Host: host, FullPath: g.FullName, ExternalID: strconv.FormatInt(g.ID, 10),
		DefaultBranch: g.DefaultBranch, CloneURL: webURL(host, g.FullName, ".git"),
	}
}

func repositoryOf(host string, g gtRepo) gp.Repository {
	return gp.Repository{Ref: repoRefOf(host, g), Private: g.Private || g.Internal, Description: g.Description}
}

func pageCursor(cursor string) (int, error) {
	if cursor == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(cursor)
	if err != nil || n < 1 {
		return 0, gp.Errorf(gp.CodeValidation, "invalid cursor")
	}
	return n, nil
}

func nextCursor(more bool, page int) string {
	if more {
		return strconv.Itoa(page + 1)
	}
	return ""
}

// ListRepositories implements gp.Provider: the repositories the token's user
// owns or contributes to. /repos/search is used because it is the list that can
// be searched; with uid it is limited to the user's own.
func (p *gtProvider) ListRepositories(_ context.Context, req gp.ListReposRequest) (gp.RepositoryPage, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return gp.RepositoryPage{}, err
	}
	per := req.PageSize
	if per <= 0 {
		per = 30
	}
	if per > pageLimit {
		per = pageLimit
	}
	pg, err := pageCursor(req.Cursor)
	if err != nil {
		return gp.RepositoryPage{}, err
	}
	q := url.Values{"uid": {strconv.FormatInt(rec.UserID, 10)}, "archived": {"false"}, "sort": {"alpha"}, "order": {"asc"}}
	if s := strings.TrimSpace(req.Query); s != "" {
		// The search matches repository names, not "owner/name".
		if i := strings.LastIndex(s, "/"); i >= 0 {
			s = s[i+1:]
		}
		q.Set("q", s)
	}
	var out struct {
		Data []gtRepo `json:"data"`
	}
	resp, err := rec.api().do("GET", paged("/repos/search?"+q.Encode(), pg, per), nil)
	if err != nil {
		return gp.RepositoryPage{}, err
	}
	if err := decodeInto(resp.body, &out); err != nil {
		return gp.RepositoryPage{}, err
	}
	link := headerOf(resp.headers, "link")
	more := strings.Contains(link, `rel="next"`) || (link == "" && len(out.Data) >= per)
	res := gp.RepositoryPage{Items: []gp.Repository{}, NextCursor: nextCursor(more, pg)}
	for _, g := range out.Data {
		res.Items = append(res.Items, repositoryOf(rec.Host, g))
	}
	return res, nil
}

// parseRepoInput accepts owner/name, https and ssh URLs, ".git" suffixes and
// pull request, issue or source page URLs. host is empty for a bare path.
func parseRepoInput(in string) (host, fullPath string, err error) {
	s := strings.TrimSpace(in)
	if s == "" {
		return "", "", gp.Errorf(gp.CodeValidation, "a repository is required")
	}
	switch {
	case strings.Contains(s, "://"):
		u, perr := url.Parse(s)
		if perr != nil || u.Hostname() == "" {
			return "", "", gp.Errorf(gp.CodeValidation, "not a valid repository URL")
		}
		host, s = strings.ToLower(u.Host), u.Path
		if u.Scheme == "ssh" {
			host = strings.ToLower(u.Hostname()) // the port is the SSH one
		}
	case strings.HasPrefix(s, "git@"):
		h, path, ok := strings.Cut(strings.TrimPrefix(s, "git@"), ":")
		if !ok {
			return "", "", gp.Errorf(gp.CodeValidation, "not a valid repository address")
		}
		host, s = strings.ToLower(h), path
	}
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) > 2 && host != "" { // a page of the repository: /pulls/3, /src/branch/x
		parts = parts[:2]
	}
	if len(parts) == 2 {
		parts[1] = strings.TrimSuffix(parts[1], ".git")
	}
	full := strings.Join(parts, "/")
	if _, _, ok := splitFullPath(full); !ok {
		return "", "", gp.Errorf(gp.CodeValidation, "repository must be owner/name or its URL")
	}
	return host, full, nil
}

// ResolveRepository implements gp.Provider: the first candidate identity that
// can see the repository and push to it wins.
func (p *gtProvider) ResolveRepository(_ context.Context, req gp.ResolveRepoRequest) (gp.ResolvedRepository, error) {
	urlHost, fullPath, err := parseRepoInput(req.PathOrURL)
	if err != nil {
		return gp.ResolvedRepository{}, err
	}
	if urlHost != "" && req.Host != "" && !strings.EqualFold(urlHost, req.Host) {
		return gp.ResolvedRepository{}, gp.Errorf(gp.CodeValidation, "the URL points at %s, not %s", urlHost, req.Host)
	}
	want := firstNonEmpty(urlHost, strings.ToLower(req.Host))
	if len(req.Candidates) == 0 {
		return gp.ResolvedRepository{}, gp.Errorf(gp.CodeForbidden, "no Gitea or Forgejo identity is available to look this repository up")
	}
	var last error
	var readOnly []string
	for _, c := range req.Candidates {
		rec, err := p.loadIdentity(c.ID)
		if err != nil {
			if gp.AsError(err).Code == gp.CodeNotFound {
				last = err
				continue
			}
			return gp.ResolvedRepository{}, err
		}
		if want != "" && !strings.EqualFold(rec.Host, want) {
			continue
		}
		path, _ := repoPath(fullPath)
		var g gtRepo
		if err := rec.api().get(path, &g); err != nil {
			if code := gp.AsError(err).Code; code == gp.CodeNotFound || code == gp.CodeForbidden {
				last = err
				continue
			}
			return gp.ResolvedRepository{}, err
		}
		// A public repository answers any token: only push access counts.
		if !g.canPush() {
			readOnly = append(readOnly, rec.Username)
			continue
		}
		return gp.ResolvedRepository{
			Repository: repositoryOf(rec.Host, g),
			Identity:   gp.IdentityRef{ID: rec.ID, Handle: rec.Username},
		}, nil
	}
	if len(readOnly) > 0 {
		return gp.ResolvedRepository{}, gp.Errorf(gp.CodeForbidden,
			"%s cannot push to %s. Add the account to the repository as a collaborator with the Administrator role, then try again.",
			strings.Join(readOnly, ", "), fullPath)
	}
	if last != nil && gp.AsError(last).Code == gp.CodeForbidden {
		return gp.ResolvedRepository{}, last
	}
	return gp.ResolvedRepository{}, gp.Errorf(gp.CodeNotFound, "no identity can see %s", fullPath)
}

// ── credentials and policy inputs ────────────────────────────────────────────

// MintCredential implements gp.Provider. Neither forge mints narrower tokens, so
// the credential is the stored token: the read-only one for read access when the
// identity has one. The repository is checked first, so an identity that cannot
// see it, or cannot push to it, gets nothing.
func (p *gtProvider) MintCredential(_ context.Context, req gp.MintRequest) (gp.Credential, error) {
	if req.Access != gp.AccessRead && req.Access != gp.AccessWrite {
		return gp.Credential{}, gp.Errorf(gp.CodeValidation, "access must be read or write")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.Credential{}, err
	}
	var g gtRepo
	if err := s.api.get(s.path, &g); err != nil {
		return gp.Credential{}, err
	}
	if req.Access == gp.AccessWrite && !g.canPush() {
		return gp.Credential{}, gp.Errorf(gp.CodeForbidden, "the identity may not push to this repository")
	}
	secret := s.rec.Token
	if req.Access == gp.AccessRead && s.rec.ReadToken != "" {
		secret = s.rec.ReadToken
	}
	return gp.Credential{Username: s.rec.Username, Secret: secret}, nil
}

func permissionOf(level string) gp.Permission {
	switch level {
	case "owner", "admin":
		return gp.PermissionAdmin
	case "write":
		return gp.PermissionWrite
	case "read":
		return gp.PermissionRead
	}
	return gp.PermissionNone
}

// GetActorPermission implements gp.Provider. An unknown user has no access.
// Asking about another user needs the Administrator role on the repository.
func (p *gtProvider) GetActorPermission(_ context.Context, req gp.ActorPermissionRequest) (gp.Permission, error) {
	login := strings.TrimSpace(req.Login)
	if login == "" {
		return gp.PermissionNone, gp.Errorf(gp.CodeValidation, "login is required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.PermissionNone, err
	}
	if !segmentOK(login) {
		return gp.PermissionNone, nil
	}
	var out struct {
		Permission string `json:"permission"`
	}
	if err := s.api.get(s.path+"/collaborators/"+login+"/permission", &out); err != nil {
		switch gp.AsError(err).Code {
		case gp.CodeNotFound:
			// The user, or the repository: tell them apart.
			if rerr := s.api.get(s.path, &gtRepo{}); rerr != nil {
				return gp.PermissionNone, rerr
			}
			return gp.PermissionNone, nil
		case gp.CodeForbidden:
			return gp.PermissionNone, gp.Errorf(gp.CodeForbidden,
				"cannot read other users' permissions: give %s the Administrator role on %s", s.rec.Username, s.fullPath)
		}
		return gp.PermissionNone, err
	}
	return permissionOf(out.Permission), nil
}

// GetBranchProtection implements gp.Provider using the branch endpoint, which
// needs only read access (the protection rules need Administrator).
func (p *gtProvider) GetBranchProtection(_ context.Context, req gp.BranchProtectionRequest) (gp.BranchProtection, error) {
	if blank(req.Branch) {
		return gp.BranchProtection{}, gp.Errorf(gp.CodeValidation, "branch is required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.BranchProtection{}, err
	}
	var b gtBranch
	if err := s.api.get(s.path+"/branches/"+pathPart(req.Branch), &b); err != nil {
		if gp.AsError(err).Code == gp.CodeNotFound {
			return gp.BranchProtection{}, nil // a branch that does not exist is not protected
		}
		return gp.BranchProtection{}, err
	}
	return gp.BranchProtection{
		Protected: b.Protected, RequiresReview: b.RequiredApprovals > 0, RequiresStatusChecks: b.EnableStatusCheck,
	}, nil
}
