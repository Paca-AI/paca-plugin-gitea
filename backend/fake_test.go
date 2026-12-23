package main

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	plugin "github.com/Paca-AI/plugin-sdk-go"
	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// memStore is an in-memory spiStore.
type memStore struct {
	mu         sync.Mutex
	identities map[string]identityRecord
	setups     map[string]setupSession
	seq        int
}

func newMemStore() *memStore {
	return &memStore{identities: map[string]identityRecord{}, setups: map[string]setupSession{}}
}

func (m *memStore) loadIdentity(id string) (identityRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.identities[id]
	if !ok {
		return identityRecord{}, errNoSuchIdentity
	}
	return r, nil
}

func (m *memStore) createIdentity(r identityRecord) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	r.ID = "created-" + strconv.Itoa(m.seq)
	m.identities[r.ID] = r
	return r.ID, nil
}

func (m *memStore) deleteIdentity(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.identities, id)
	return nil
}

func (m *memStore) saveSetup(s setupSession) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.setups[s.State] = s
	return nil
}

func (m *memStore) loadSetup(state string) (setupSession, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[state]
	if !ok {
		return setupSession{}, errNoSuchSetup
	}
	return s, nil
}

func (m *memStore) claimSetup(state string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.setups[state]
	if !ok || s.Completed {
		return false, nil
	}
	s.Completed = true
	m.setups[state] = s
	return true, nil
}

const (
	fakeHost          = "codeberg.org"
	fakeToken         = "fake-token-0123456789abcdef"
	fakeReadToken     = "fake-read-0123456789abcdef"
	fakeNewToken      = "fake-new-0123456789abcdef"
	fakeWebhookSecret = "hook-secret-value-123456"
	fakeUsername      = "paca-bot"
	fakeIdentityID    = "ident-1"
	fakeHeadSHA       = "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678"

	giteaVersion   = "1.27.3"
	forgejoVersion = "17.0.4+gitea-1.22.0"
)

var (
	fixtureIdentity = gp.IdentityRef{ID: fakeIdentityID, Handle: fakeUsername}
	fixtureRepo     = gp.RepoRef{Host: fakeHost, FullPath: "acme/web", ExternalID: "1", DefaultBranch: "main"}
	fixtureTarget   = gp.Target{Identity: fixtureIdentity, Repo: fixtureRepo}
)

func seededIdentity() identityRecord {
	return identityRecord{
		ID: fakeIdentityID, Host: fakeHost, UserID: 77, Username: fakeUsername, Name: "Paca Bot",
		Token: fakeToken, ReadToken: fakeReadToken, WebhookSecret: fakeWebhookSecret,
	}
}

type obj = map[string]any

type fakeReviewComment struct {
	ID, ReviewID     int64
	Path, Body, User string
	New, Old         int
	Resolver         string
}

type fakeReview struct {
	ID          int64
	User, State string
	Body        string
	CommitID    string
	Dismissed   bool
}

type fakeLabel struct {
	ID   int64
	Name string
}

type fakePR struct {
	Number             int
	Title, Body, State string
	Merged             bool
	Head, SHA          string
	Labels             []string
	Reviewers          []string
}

type fakeHook struct {
	URL    string
	Secret string
	Events []string
}

// fakeForge answers the subset of the REST API the provider uses, as Gitea or as
// Forgejo, from seeded data. It enforces what the servers enforce and what bugs
// in the provider would violate: calls need a known token, unknown repositories
// answer 404, lists are paged with a Link header, each flavour only has its own
// routes, and writes change what later reads show.
type fakeForge struct {
	t       *testing.T
	version string

	mu         sync.Mutex
	calls      []string
	forceError map[string]plugin.FetchResponse

	prs      map[int]*fakePR
	nextNum  int
	reviews  []fakeReview
	comments []fakeReviewComment
	nextID   int64
	branches map[string]string
	hooks    map[int64]fakeHook
	nextHook int64
	labels   []fakeLabel
	statuses []obj
	timeline []obj
	reran    []string
}

func newFakeForge(t *testing.T, version string) *fakeForge {
	t.Helper()
	f := &fakeForge{
		t: t, version: version, forceError: map[string]plugin.FetchResponse{},
		prs: map[int]*fakePR{1: {Number: 1, Title: "Add login", Body: "body", State: "open", Head: "feat/PACA-12-login", SHA: fakeHeadSHA}},
		// Issues and pull requests share numbers: 7 is the issue.
		nextNum:  8,
		reviews:  []fakeReview{{ID: 40, User: "octocat", State: "REQUEST_CHANGES", Body: "please fix", CommitID: fakeHeadSHA}},
		comments: []fakeReviewComment{{ID: 301, ReviewID: 40, Path: "src/main.go", Body: "@paca-bot rename this", User: "octocat", New: 3}},
		nextID:   9000,
		branches: map[string]string{"main": "sha-main", "feat/PACA-12-login": fakeHeadSHA, "feat/new": "sha-new", "draft-branch": "sha-draft"},
		hooks:    map[int64]fakeHook{}, nextHook: 500,
		labels: []fakeLabel{{ID: 1, Name: "bug"}},
		statuses: []obj{
			{"status": "failure", "context": "ci / test (push)", "target_url": "/acme/web/actions/runs/" + jobURL(version), "description": "Failing after 3s"},
			{"status": "success", "context": "external/lint", "target_url": "https://lint.example/1", "description": "ok"},
		},
	}
	prev := fetch
	fetch = f.serve
	t.Cleanup(func() { fetch = prev })
	return f
}

// jobURL is the tail of an Actions job URL: run id and job id on Gitea, run
// number and job position on Forgejo.
func jobURL(version string) string {
	if strings.Contains(version, "+gitea-") {
		return "3/jobs/1"
	}
	return "12/jobs/77"
}

func failingCheck(version string) string {
	run, job, _ := strings.Cut(jobURL(version), "/jobs/")
	return "job:" + run + ":" + job
}

func (f *fakeForge) forgejo() bool { return strings.Contains(f.version, "+gitea-") }

func (f *fakeForge) giteaAtLeast(minor int) bool {
	v := parseFlavor(f.version)
	return v.giteaAtLeast(1, minor)
}

func (f *fakeForge) called(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func reply(status int, v any) (*plugin.FetchResponse, error) {
	b, _ := json.Marshal(v)
	return &plugin.FetchResponse{Status: status, Body: string(b), Headers: map[string]string{}}, nil
}

func text(body string) (*plugin.FetchResponse, error) {
	return &plugin.FetchResponse{Status: 200, Body: body, Headers: map[string]string{}}, nil
}

func fail(status int, msg string) (*plugin.FetchResponse, error) {
	return reply(status, obj{"message": msg, "url": "https://" + fakeHost + "/api/swagger"})
}

func pageOf[T any](q url.Values, items []T) ([]T, bool) {
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 50 {
		limit = 30
	}
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	start := min((page-1)*limit, len(items))
	end := min(start+limit, len(items))
	return items[start:end], end < len(items)
}

func replyPage[T any](q url.Values, items []T, wrap func([]T) any) (*plugin.FetchResponse, error) {
	part, more := pageOf(q, items)
	if part == nil {
		part = []T{}
	}
	var v any = part
	if wrap != nil {
		v = wrap(part)
	}
	r, _ := reply(200, v)
	if more {
		r.Headers["Link"] = `<https://x/next>; rel="next",<https://x/last>; rel="last"`
	} else {
		r.Headers["Link"] = `<https://x/first>; rel="first"`
	}
	return r, nil
}

func user(login string) obj {
	if login == "" {
		return nil
	}
	return obj{"id": fakeUsers[login], "login": login, "username": login}
}

var fakeUsers = map[string]int64{"octocat": 1, "reader": 2, "owner": 3, "lead": 4, "bob": 5, fakeUsername: 77}

var fakeAccess = map[string]string{"octocat": "write", "reader": "read", "owner": "owner", "lead": "admin", fakeUsername: "admin"}

type fakeRepo struct {
	id      int64
	name    string
	private bool
	push    bool
}

// acme/api is public and read-only to the identity; anything else is invisible.
var fakeRepos = []fakeRepo{
	{id: 2, name: "acme/api", private: false, push: false},
	{id: 1, name: "acme/web", private: true, push: true},
}

func repoJSON(r fakeRepo) obj {
	return obj{"id": r.id, "full_name": r.name, "default_branch": "main", "private": r.private,
		"clone_url": "http://internal:3000/" + r.name + ".git", "permissions": obj{"admin": r.push, "push": r.push, "pull": true}}
}

func (f *fakeForge) prJSON(p *fakePR) obj {
	labels := []obj{}
	for i, l := range p.Labels {
		labels = append(labels, obj{"id": i + 1, "name": l})
	}
	reviewers := []obj{}
	for _, r := range p.Reviewers {
		reviewers = append(reviewers, user(r))
	}
	merge := ""
	if p.Merged {
		merge = "merge-sha"
	}
	return obj{
		"number": p.Number, "title": p.Title, "body": p.Body, "state": p.State, "merged": p.Merged, "merge_commit_sha": merge,
		"draft": draftPrefixRe.MatchString(p.Title), "user": user("octocat"), "labels": labels, "requested_reviewers": reviewers,
		"head":       obj{"ref": p.Head, "label": p.Head, "sha": p.SHA, "repo_id": 1, "repo": obj{"full_name": "acme/web"}},
		"base":       obj{"ref": "main", "label": "main", "sha": "sha-main", "repo_id": 1, "repo": obj{"full_name": "acme/web"}},
		"updated_at": "2026-01-02T03:04:05Z",
	}
}

const fakeDiff = `diff --git a/src/main.go b/src/main.go
index 1111111..2222222 100644
--- a/src/main.go
+++ b/src/main.go
@@ -1,2 +1,3 @@
 package main
+// added
+func main() {}
diff --git a/src/old name.go b/src/util.go
similarity index 90%
rename from src/old name.go
rename to src/util.go
diff --git a/docs/guide.md b/docs/guide.md
new file mode 100644
--- /dev/null
+++ b/docs/guide.md
@@ -0,0 +1 @@
+héllo
`

var fakeFiles = []obj{
	{"filename": "src/main.go", "status": "changed", "additions": 2, "deletions": 0},
	{"filename": "src/util.go", "previous_filename": "src/old name.go", "status": "renamed"},
	{"filename": "docs/guide.md", "status": "added", "additions": 1},
}

func (f *fakeForge) reviewCommentJSON(c fakeReviewComment) obj {
	return obj{
		"id": c.ID, "pull_request_review_id": c.ReviewID, "body": c.Body, "user": user(c.User), "resolver": user(c.Resolver),
		"path": c.Path, "position": c.New, "original_position": c.Old, "created_at": "2026-01-02T03:04:05Z",
		"html_url": "https://" + fakeHost + "/acme/web/pulls/1/files#issuecomment-" + strconv.FormatInt(c.ID, 10),
	}
}

func (f *fakeForge) reviewJSON(r fakeReview) obj {
	n := 0
	for _, c := range f.comments {
		if c.ReviewID == r.ID {
			n++
		}
	}
	return obj{"id": r.ID, "user": user(r.User), "state": r.State, "body": r.Body, "comments_count": n,
		"commit_id": r.CommitID, "dismissed": r.Dismissed, "submitted_at": "2026-01-02T03:04:05Z",
		"html_url": "https://" + fakeHost + "/acme/web/pulls/1#pullrequestreview-" + strconv.FormatInt(r.ID, 10)}
}

func (f *fakeForge) serve(method, rawURL string, headers map[string]string, body string) (*plugin.FetchResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || u.Host != fakeHost || !strings.HasPrefix(u.Path, "/api/v1/") {
		f.t.Errorf("unexpected request URL %q", rawURL)
		return fail(404, "no")
	}
	path := strings.TrimPrefix(u.EscapedPath(), "/api/v1")
	q := u.Query()
	f.calls = append(f.calls, method+" "+path)
	in := obj{}
	if body != "" {
		if err := json.Unmarshal([]byte(body), &in); err != nil {
			f.t.Errorf("request body is not JSON: %s", body)
		}
	}
	if forced, ok := f.forceError[method+" "+path]; ok {
		return &forced, nil
	}
	switch headers["Authorization"] {
	case "token " + fakeToken, "token " + fakeReadToken, "token " + fakeNewToken:
	default:
		return fail(401, "user does not exist [uid: 0, name: ]")
	}
	str := func(k string) string { s, _ := in[k].(string); return s }
	seg := strings.Split(strings.Trim(path, "/"), "/")
	for i := range seg {
		seg[i], _ = url.PathUnescape(seg[i])
	}

	switch {
	case path == "/version":
		return reply(200, obj{"version": f.version})
	case path == "/user":
		return reply(200, obj{"id": 77, "login": fakeUsername, "full_name": "Paca Bot"})
	case path == "/repos/issues/search":
		// Unscoped, this search outlasts a plugin call on codeberg.org.
		if q.Get("owner") == "" {
			return reply(500, obj{"message": "search not limited to an owner"})
		}
		return reply(200, []obj{})
	case path == "/repos/search":
		var out []obj
		for _, r := range fakeRepos {
			if strings.Contains(r.name, q.Get("q")) {
				out = append(out, repoJSON(r))
			}
		}
		return replyPage(q, out, func(p []obj) any { return obj{"ok": true, "data": p} })
	case seg[0] == "users" && len(seg) == 2:
		if _, ok := fakeUsers[seg[1]]; !ok {
			return fail(404, "user redirect does not exist")
		}
		return reply(200, user(seg[1]))
	case seg[0] == "orgs":
		return replyPage(q, []obj{{"id": 90, "name": "org-label"}}, nil)
	case seg[0] != "repos" || len(seg) < 3:
		return fail(404, "not found")
	}

	var repo *fakeRepo
	for i := range fakeRepos {
		if fakeRepos[i].name == seg[1]+"/"+seg[2] {
			repo = &fakeRepos[i]
		}
	}
	if repo == nil {
		return fail(404, "The target couldn't be found.")
	}
	rest := seg[3:]
	route := method + " " + strings.Join(rest, "/")
	at := func(i int) string {
		if i < len(rest) {
			return rest[i]
		}
		return ""
	}
	num, _ := strconv.Atoi(at(1))
	pr := f.prs[num]
	newID := func() int64 { f.nextID++; return f.nextID }

	switch {
	case route == "GET ":
		return reply(200, repoJSON(*repo))

	// ── permissions and branches ──
	case at(0) == "collaborators" && at(2) == "permission":
		p, ok := fakeAccess[at(1)]
		if !ok {
			return fail(404, "user redirect does not exist")
		}
		return reply(200, obj{"permission": p})
	case method == "GET" && at(0) == "branches" && len(rest) == 2:
		sha, ok := f.branches[at(1)]
		if !ok {
			return fail(404, "branch does not exist")
		}
		return reply(200, obj{"name": at(1), "commit": obj{"id": sha}, "protected": at(1) == "main", "required_approvals": 1})
	case route == "POST branches":
		name := str("new_branch_name")
		if _, ok := f.branches[name]; ok {
			return fail(409, "The branch with the same name already exists.")
		}
		f.branches[name] = str("old_ref_name")
		return reply(201, obj{"name": name, "commit": obj{"id": f.branches[name]}})

	// ── pull requests ──
	case route == "GET pulls":
		var nums []int
		for n, p := range f.prs {
			if q.Get("state") != "open" || p.State == "open" {
				nums = append(nums, n)
			}
		}
		// Newest first, standing in for "recentupdate".
		sort.Sort(sort.Reverse(sort.IntSlice(nums)))
		var out []obj
		for _, n := range nums {
			out = append(out, f.prJSON(f.prs[n]))
		}
		return replyPage(q, out, nil)
	case route == "POST pulls":
		if _, ok := f.branches[str("head")]; !ok {
			return fail(404, "head does not exist")
		}
		for _, p := range f.prs {
			if p.Head == str("head") && p.State == "open" {
				return fail(409, "pull request already exists for these targets")
			}
		}
		p := &fakePR{Number: f.nextNum, Title: str("title"), Body: str("body"), State: "open", Head: str("head"), SHA: f.branches[str("head")]}
		f.prs[p.Number] = p
		f.nextNum++
		return reply(201, f.prJSON(p))
	case at(0) == "pulls" && at(1) == "comments" && method == "POST":
		if f.forgejo() || !f.giteaAtLeast(26) {
			return fail(404, "not found")
		}
		for i := range f.comments {
			if strconv.FormatInt(f.comments[i].ID, 10) == at(2) {
				f.comments[i].Resolver = fakeUsername
				if at(3) == "unresolve" {
					f.comments[i].Resolver = ""
				}
				return reply(204, nil)
			}
		}
		return fail(404, "no comment")
	case at(0) == "pulls" && strings.HasSuffix(at(1), ".diff"):
		if at(1) != "1.diff" {
			return fail(404, "not found")
		}
		return text(fakeDiff)
	case at(0) == "pulls" && pr == nil:
		return fail(404, "not found")
	case method == "GET" && at(0) == "pulls" && len(rest) == 2:
		return reply(200, f.prJSON(pr))
	case method == "PATCH" && at(0) == "pulls" && len(rest) == 2:
		if v, ok := in["title"].(string); ok {
			pr.Title = v
		}
		if v, ok := in["body"].(string); ok {
			pr.Body = v
		}
		if v := str("state"); v != "" {
			pr.State = v
		}
		return reply(201, f.prJSON(pr))
	case at(0) == "pulls" && at(2) == "files":
		return replyPage(q, fakeFiles, nil)
	case at(0) == "pulls" && at(2) == "merge":
		if str("head_commit_id") != pr.SHA {
			return fail(409, "head out of date")
		}
		pr.Merged, pr.State = true, "closed"
		return reply(200, nil)
	case at(0) == "pulls" && at(2) == "requested_reviewers":
		names, _ := in["reviewers"].([]any)
		for _, n := range names {
			pr.Reviewers = append(pr.Reviewers, n.(string))
		}
		return reply(201, []obj{})
	case method == "POST" && at(0) == "pulls" && at(2) == "comments" && at(4) == "replies":
		if f.forgejo() || !f.giteaAtLeast(27) {
			return fail(404, "not found")
		}
		for _, c := range f.comments {
			if strconv.FormatInt(c.ID, 10) == at(3) {
				n := c
				n.ID, n.Body, n.User, n.Resolver = newID(), str("body"), fakeUsername, ""
				f.comments = append(f.comments, n)
				return reply(201, f.reviewCommentJSON(n))
			}
		}
		return fail(404, "no comment")
	case at(0) == "pulls" && at(2) == "reviews" && at(4) == "comments":
		rid, _ := strconv.ParseInt(at(3), 10, 64)
		if method == "GET" {
			out := []obj{}
			for _, c := range f.comments {
				if c.ReviewID == rid {
					out = append(out, f.reviewCommentJSON(c))
				}
			}
			return reply(200, out)
		}
		if !f.forgejo() {
			return fail(405, "method not allowed")
		}
		n := fakeReviewComment{ID: newID(), ReviewID: rid, Path: str("path"), Body: str("body"), User: fakeUsername, New: intOf(in["new_position"]), Old: intOf(in["old_position"])}
		f.comments = append(f.comments, n)
		return reply(200, f.reviewCommentJSON(n))
	case method == "GET" && at(0) == "pulls" && at(2) == "reviews":
		var out []obj
		for _, r := range f.reviews {
			out = append(out, f.reviewJSON(r))
		}
		return replyPage(q, out, nil)
	case method == "POST" && at(0) == "pulls" && at(2) == "reviews":
		r := fakeReview{ID: newID(), User: fakeUsername, State: str("event"), Body: str("body"), CommitID: str("commit_id")}
		f.reviews = append(f.reviews, r)
		cs, _ := in["comments"].([]any)
		for _, c := range cs {
			m := c.(obj)
			path, _ := m["path"].(string)
			body, _ := m["body"].(string)
			f.comments = append(f.comments, fakeReviewComment{ID: newID(), ReviewID: r.ID, Path: path, Body: body, User: fakeUsername, New: intOf(m["new_position"]), Old: intOf(m["old_position"])})
		}
		return reply(200, f.reviewJSON(r))

	// ── issues, comments, labels ──
	case at(0) == "issues" && len(rest) == 1:
		return replyPage(q, []obj{f.issueJSON()}, nil)
	case at(0) == "labels" && method == "GET":
		var out []obj
		for _, l := range f.labels {
			out = append(out, obj{"id": l.ID, "name": l.Name})
		}
		return replyPage(q, out, nil)
	case at(0) == "labels":
		l := fakeLabel{ID: newID(), Name: str("name")}
		f.labels = append(f.labels, l)
		return reply(201, obj{"id": l.ID, "name": l.Name})
	case at(0) == "issues" && pr == nil && num != 7:
		return fail(404, "issue does not exist")
	case method == "GET" && at(0) == "issues" && len(rest) == 2:
		if pr != nil {
			return reply(200, obj{"number": num, "title": pr.Title, "state": pr.State, "pull_request": obj{}})
		}
		return reply(200, f.issueJSON())
	case method == "PATCH" && at(0) == "issues":
		return reply(201, f.issueJSON())
	case at(0) == "issues" && at(2) == "comments" && method == "GET":
		return reply(200, []obj{{"id": 8001, "body": "first", "user": user("octocat"), "html_url": "https://x/1"}})
	case at(0) == "issues" && at(2) == "comments":
		id := newID()
		return reply(201, obj{"id": id, "body": str("body"), "html_url": "https://" + fakeHost + "/acme/web/pulls/1#issuecomment-" + strconv.FormatInt(id, 10)})
	case at(0) == "issues" && at(2) == "labels":
		ids, _ := in["labels"].([]any)
		for _, id := range ids {
			for _, l := range f.labels {
				if int64(intOf(id)) == l.ID && pr != nil {
					pr.Labels = append(pr.Labels, l.Name)
				}
			}
		}
		return reply(200, []obj{})
	case at(0) == "issues" && at(2) == "timeline":
		return replyPage(q, f.timeline, nil)

	// ── CI ──
	case at(0) == "commits" && at(2) == "status":
		// As the servers do: "total_count" counts this page only.
		r, err := replyPage(q, f.statuses, func(p []obj) any { return obj{"statuses": p, "total_count": len(p)} })
		r.Headers["X-Total-Count"] = strconv.Itoa(len(f.statuses))
		return r, err
	case at(0) == "commits" && at(2) == "pull":
		// Only merged pull requests, as on both servers.
		for _, p := range f.prs {
			if p.Merged && at(1) == "merge-sha" {
				return reply(200, f.prJSON(p))
			}
		}
		return fail(404, "pull request does not exist")
	case at(0) == "statuses":
		state := str("state")
		for _, s := range f.statuses {
			if s["context"] == str("context") {
				s["status"] = state
				return reply(201, s)
			}
		}
		f.statuses = append(f.statuses, obj{"status": state, "context": str("context"), "target_url": str("target_url"), "description": str("description")})
		return reply(201, obj{})
	case at(0) == "actions" && at(1) == "jobs" && at(3) == "logs":
		if at(2) != f.realJobID() {
			return fail(404, "job not found")
		}
		return text("\x1b[32mRunning tests\x1b[0m\r\n--- FAIL: TestLogin\r\n")
	case method == "GET" && at(0) == "actions" && at(1) == "jobs" && !f.forgejo():
		if at(2) != "77" {
			return fail(404, "job not found")
		}
		return reply(200, obj{"id": 77, "run_id": 12})
	case route == "GET actions/runs" && f.forgejo():
		if q.Get("run_number") != "3" {
			return reply(200, obj{"workflow_runs": []obj{}, "total_count": 0})
		}
		return reply(200, obj{"workflow_runs": []obj{{"id": 30}}, "total_count": 1})
	case route == "GET actions/runs/30/jobs" && f.forgejo():
		return reply(200, []obj{{"id": 602, "run_id": 30}, {"id": 601, "run_id": 30}})
	case method == "POST" && at(0) == "actions":
		ok := false
		if f.forgejo() {
			ok = strings.Join(rest, "/") == "actions/jobs/602/rerun"
		} else if f.giteaAtLeast(26) {
			ok = strings.Join(rest, "/") == "actions/runs/12/jobs/77/rerun" || strings.Join(rest, "/") == "actions/runs/12/rerun-failed-jobs"
		}
		if !ok {
			return fail(404, "not found")
		}
		f.reran = append(f.reran, strings.Join(rest, "/"))
		return reply(201, obj{})

	// ── files and hooks ──
	case at(0) == "contents":
		switch strings.Join(rest[1:], "/") {
		case "README.md":
			return reply(200, obj{"type": "file", "sha": "blob1", "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("# Web\nhello\n"))})
		case "src":
			return reply(200, []obj{{"type": "file", "path": "src/main.go"}})
		}
		return fail(404, "not found")
	case route == "GET hooks":
		var ids []int64
		for id := range f.hooks {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		out := []obj{}
		for _, id := range ids {
			out = append(out, obj{"id": id, "config": obj{"url": f.hooks[id].URL, "content_type": "json"}})
		}
		return replyPage(q, out, nil)
	case route == "POST hooks", method == "PATCH" && at(0) == "hooks":
		cfg, _ := in["config"].(obj)
		var events []string
		for _, e := range in["events"].([]any) {
			events = append(events, e.(string))
		}
		h := fakeHook{URL: cfg["url"].(string), Events: events}
		id := int64(0)
		if method == "POST" {
			if str("type") != "gitea" {
				return fail(422, "Invalid hook type")
			}
			f.nextHook++
			id, h.Secret = f.nextHook, cfg["secret"].(string)
		} else {
			id, _ = strconv.ParseInt(at(1), 10, 64)
			old, ok := f.hooks[id]
			if !ok {
				return fail(404, "no hook")
			}
			h.Secret = old.Secret // neither forge changes a secret on update
		}
		f.hooks[id] = h
		return reply(201, obj{"id": id})
	case method == "DELETE" && at(0) == "hooks":
		id, _ := strconv.ParseInt(at(1), 10, 64)
		if _, ok := f.hooks[id]; !ok {
			return fail(404, "no hook")
		}
		delete(f.hooks, id)
		return reply(204, nil)
	}
	return fail(404, "not found")
}

func (f *fakeForge) realJobID() string {
	if f.forgejo() {
		return "602" // position 1 of the run, once sorted by id
	}
	return "77"
}

func (f *fakeForge) issueJSON() obj {
	return obj{"number": 7, "title": "Bug", "body": "It breaks", "state": "open", "user": user("octocat"),
		"labels": []obj{}, "assignees": []obj{}}
}

func intOf(v any) int {
	n, _ := v.(float64)
	return int(n)
}

// seededProvider returns a provider holding the fixture identity.
func seededProvider(t *testing.T, version string) (*gtProvider, *fakeForge, *memStore) {
	t.Helper()
	f := newFakeForge(t, version)
	st := newMemStore()
	st.identities[fakeIdentityID] = seededIdentity()
	return newProvider(st), f, st
}
