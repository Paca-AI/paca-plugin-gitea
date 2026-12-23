package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	plugin "github.com/Paca-AI/plugin-sdk-go"
	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

var bg = context.Background()

func wantCode(t *testing.T, err error, code gp.ErrorCode) {
	t.Helper()
	if err == nil || gp.AsError(err).Code != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func TestParseFlavor(t *testing.T) {
	for in, want := range map[string]flavor{
		"1.27.3":              {major: 1, minor: 27},
		"1.26.0+dev-12-gab":   {major: 1, minor: 26},
		"1.27.0-rc1":          {major: 1, minor: 27},
		"17.0.4+gitea-1.22.0": {forgejo: true, major: 17},
		"11.0.0+gitea-1.22.0": {forgejo: true, major: 11},
	} {
		if got := parseFlavor(in); got != want {
			t.Errorf("parseFlavor(%q) = %+v, want %+v", in, got, want)
		}
	}
}

func TestReplyThread(t *testing.T) {
	for _, tc := range []struct{ version, call string }{
		{giteaVersion, "POST /repos/acme/web/pulls/1/comments/301/replies"},
		{"1.25.5", "POST /repos/acme/web/pulls/1/reviews"},
		{forgejoVersion, "POST /repos/acme/web/pulls/1/reviews/40/comments"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			p, f, _ := seededProvider(t, tc.version)
			res, err := p.ReplyThread(bg, gp.ReplyThreadRequest{Target: fixtureTarget, Number: "1", ThreadID: "301", Body: "done"})
			if err != nil || res.ID == "" {
				t.Fatalf("ReplyThread: %+v %v", res, err)
			}
			if f.called(tc.call) != 1 {
				t.Errorf("expected %s, calls: %v", tc.call, f.calls)
			}
			// The reply joins the same thread.
			page, err := p.ListThreads(bg, gp.PagedCRRequest{Target: fixtureTarget, Number: "1"})
			if err != nil || len(page.Items) != 1 || len(page.Items[0].Comments) != 2 {
				t.Fatalf("threads after reply: %+v %v", page, err)
			}
			_, err = p.ReplyThread(bg, gp.ReplyThreadRequest{Target: fixtureTarget, Number: "1", ThreadID: "999", Body: "x"})
			wantCode(t, err, gp.CodeNotFound)
		})
	}
}

func TestVersionDependentOperationsSayUnsupported(t *testing.T) {
	for _, version := range []string{forgejoVersion, "1.25.5"} {
		p, _, _ := seededProvider(t, version)
		_, err := p.ResolveThread(bg, gp.ResolveThreadRequest{Target: fixtureTarget, Number: "1", ThreadID: "301", Resolved: true})
		wantCode(t, err, gp.CodeUnsupported)
	}
	for _, version := range []string{"1.25.5", "15.0.0+gitea-1.22.0"} {
		p, _, _ := seededProvider(t, version)
		_, err := p.GetCheckLogs(bg, gp.CheckLogsRequest{Target: fixtureTarget, CheckID: "job:12:77"})
		wantCode(t, err, gp.CodeUnsupported)
		_, err = p.RerunChecks(bg, gp.RerunRequest{Target: fixtureTarget, CheckID: "job:12:77"})
		wantCode(t, err, gp.CodeUnsupported)
	}
}

func TestActionsJobs(t *testing.T) {
	for _, tc := range []struct{ version, one, all string }{
		{giteaVersion, "actions/runs/12/jobs/77/rerun", "actions/runs/12/rerun-failed-jobs"},
		{forgejoVersion, "actions/jobs/602/rerun", "actions/jobs/602/rerun"},
	} {
		p, f, _ := seededProvider(t, tc.version)
		checks, err := p.GetChecks(bg, gp.ChecksRequest{Target: fixtureTarget, Ref: fakeHeadSHA})
		if err != nil || len(checks) != 2 {
			t.Fatalf("GetChecks: %+v %v", checks, err)
		}
		if checks[0].ID != failingCheck(tc.version) || !strings.HasPrefix(checks[0].URL, "https://codeberg.org/acme/web/actions/") {
			t.Errorf("actions check: %+v", checks[0])
		}
		if checks[1].ID != "status:external/lint" {
			t.Errorf("external check: %+v", checks[1])
		}
		logs, err := p.GetCheckLogs(bg, gp.CheckLogsRequest{Target: fixtureTarget, CheckID: checks[0].ID})
		if err != nil || logs.Text != "Running tests\n--- FAIL: TestLogin\n" {
			t.Errorf("logs: %q %v", logs.Text, err)
		}
		_, err = p.GetCheckLogs(bg, gp.CheckLogsRequest{Target: fixtureTarget, CheckID: checks[1].ID})
		wantCode(t, err, gp.CodeNotFound)
		if _, err := p.RerunChecks(bg, gp.RerunRequest{Target: fixtureTarget, CheckID: checks[0].ID}); err != nil {
			t.Fatal(err)
		}
		if _, err := p.RerunChecks(bg, gp.RerunRequest{Target: fixtureTarget, Ref: fakeHeadSHA}); err != nil {
			t.Fatal(err)
		}
		if want := []string{tc.one, tc.all}; !slices.Equal(f.reran, want) {
			t.Errorf("reran %v, want %v", f.reran, want)
		}
	}
}

func TestExternalCIURLIsNotAnActionsJob(t *testing.T) {
	s := scope{rec: seededIdentity(), fullPath: "acme/web"}
	for _, u := range []string{
		"https://ci.example/acme/web/actions/runs/1/jobs/2",
		"/other/repo/actions/runs/1/jobs/2",
		"https://codeberg.org/acme/web/builds/1",
	} {
		if _, _, ok := s.actionsJob(u); ok {
			t.Errorf("%q was taken for an Actions job", u)
		}
	}
}

func TestDiffPerFile(t *testing.T) {
	p, _, _ := seededProvider(t, giteaVersion)
	for path, want := range map[string]string{
		"src/main.go":     "+func main() {}",
		"src/util.go":     "rename to src/util.go",
		"src/old name.go": "rename to src/util.go",
		"docs/guide.md":   "+héllo",
	} {
		d, err := p.GetDiff(bg, gp.DiffRequest{Target: fixtureTarget, Number: "1", Path: path})
		if err != nil || !strings.Contains(d.Text, want) || strings.Count(d.Text, "diff --git ") != 1 {
			t.Errorf("GetDiff(%s): %q %v", path, d.Text, err)
		}
	}
	if got := diffPaths("diff --git a/img/a b.png b/img/a b.png\nBinary files differ\n"); !slices.Contains(got, "img/a b.png") {
		t.Errorf("binary file paths: %v", got)
	}
	if got := diffPaths("diff --git \"a/h\\303\\251.txt\" \"b/h\\303\\251.txt\"\n--- \"a/h\\303\\251.txt\"\n+++ \"b/h\\303\\251.txt\"\n@@\n"); !slices.Contains(got, "hé.txt") {
		t.Errorf("quoted paths: %v", got)
	}
}

func TestDraftTitles(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	yes, no := true, false
	cr, err := p.UpdateChangeRequest(bg, gp.UpdateCRRequest{Target: fixtureTarget, Number: "1", Draft: &yes})
	if err != nil || !cr.Draft || cr.Title != "WIP: Add login" {
		t.Fatalf("to draft: %+v %v", cr, err)
	}
	// A new title alone must not mark it ready.
	title := "Add sign-in"
	cr, err = p.UpdateChangeRequest(bg, gp.UpdateCRRequest{Target: fixtureTarget, Number: "1", Title: &title})
	if err != nil || !cr.Draft || cr.Title != "WIP: Add sign-in" {
		t.Fatalf("retitled draft: %+v %v", cr, err)
	}
	cr, err = p.UpdateChangeRequest(bg, gp.UpdateCRRequest{Target: fixtureTarget, Number: "1", Draft: &no})
	if err != nil || cr.Draft || f.prs[1].Title != "Add sign-in" {
		t.Fatalf("to ready: %+v %v", cr, err)
	}
}

func TestParseRepoInput(t *testing.T) {
	for in, want := range map[string][2]string{
		"acme/web":                                    {"", "acme/web"},
		"https://codeberg.org/acme/web.git":           {"codeberg.org", "acme/web"},
		"https://git.example.com:3000/acme/web":       {"git.example.com:3000", "acme/web"},
		"https://codeberg.org/acme/web/pulls/3":       {"codeberg.org", "acme/web"},
		"git@codeberg.org:acme/web.git":               {"codeberg.org", "acme/web"},
		"ssh://git@codeberg.org:2222/acme/web.git":    {"codeberg.org", "acme/web"},
		"https://codeberg.org/acme/web/src/branch/x/": {"codeberg.org", "acme/web"},
	} {
		host, path, err := parseRepoInput(in)
		if err != nil || host != want[0] || path != want[1] {
			t.Errorf("parseRepoInput(%q) = %q %q %v", in, host, path, err)
		}
	}
	for _, in := range []string{"", "acme", "a/b/c", "../x", "acme/..", "https://codeberg.org/", "acme/we b"} {
		if _, _, err := parseRepoInput(in); err == nil {
			t.Errorf("parseRepoInput(%q) was accepted", in)
		}
	}
}

func TestTokenNeverLeavesItsHost(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	other := fixtureTarget
	other.Repo.Host = "evil.example"
	_, err := p.MintCredential(bg, gp.MintRequest{Target: other, Access: gp.AccessWrite})
	wantCode(t, err, gp.CodeValidation)
	_, err = p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: "https://evil.example/acme/web", Candidates: []gp.IdentityRef{fixtureIdentity}})
	wantCode(t, err, gp.CodeNotFound)
	for _, path := range []string{"../admin", "acme/web/../../user", "acme/w?x"} {
		bad := fixtureTarget
		bad.Repo.FullPath = path
		_, err = p.GetChangeRequest(bg, gp.CRRequest{Target: bad, Number: "1"})
		wantCode(t, err, gp.CodeValidation)
	}
	if len(f.calls) != 0 {
		t.Errorf("requests were sent: %v", f.calls)
	}
}

func TestCredentials(t *testing.T) {
	p, _, _ := seededProvider(t, giteaVersion)
	read, err := p.MintCredential(bg, gp.MintRequest{Target: fixtureTarget, Access: gp.AccessRead})
	if err != nil || read.Secret != fakeReadToken || read.Username != fakeUsername {
		t.Fatalf("read: %+v %v", read.Username, err)
	}
	write, err := p.MintCredential(bg, gp.MintRequest{Target: fixtureTarget, Access: gp.AccessWrite})
	if err != nil || write.Secret != fakeToken {
		t.Fatal("write access must use the write token", err)
	}
	// acme/api is visible but read-only.
	api := fixtureTarget
	api.Repo.FullPath = "acme/api"
	_, err = p.MintCredential(bg, gp.MintRequest{Target: api, Access: gp.AccessWrite})
	wantCode(t, err, gp.CodeForbidden)
	_, err = p.ResolveRepository(bg, gp.ResolveRepoRequest{PathOrURL: "acme/api", Candidates: []gp.IdentityRef{fixtureIdentity}})
	wantCode(t, err, gp.CodeForbidden)
}

func TestSetup(t *testing.T) {
	p, f, st := seededProvider(t, giteaVersion)
	begin := func() string {
		step, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: "Codeberg.org", WebhookURL: "https://paca.test/h"})
		if err != nil {
			t.Fatal(err)
		}
		return step.State
	}
	state := begin()
	_, err := p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: state, Params: map[string]string{fieldToken: "wrong"}})
	wantCode(t, err, gp.CodeValidation)
	f.forceError["GET /repos/issues/search"] = plugin.FetchResponse{Status: 403, Body: `{"message":"token does not have at least one of required scope(s): [read:issue]"}`}
	_, err = p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: state, Params: map[string]string{fieldToken: fakeNewToken}})
	wantCode(t, err, gp.CodeValidation)
	if !strings.Contains(err.Error(), "read:issue") {
		t.Errorf("the missing scope is not named: %v", err)
	}
	delete(f.forceError, "GET /repos/issues/search")
	// The state survives a rejected token, then works exactly once.
	req := gp.CompleteSetupRequest{State: state, Params: map[string]string{fieldToken: " " + fakeNewToken + "\n", fieldReadToken: fakeReadToken}}
	id, err := p.CompleteIdentitySetup(bg, req)
	if err != nil || id.Ref.Handle != fakeUsername || id.Host != "codeberg.org" {
		t.Fatalf("complete: %+v %v", id, err)
	}
	rec := st.identities[id.Ref.ID]
	if rec.Token != fakeNewToken || rec.ReadToken != fakeReadToken || len(rec.WebhookSecret) != 64 || rec.UserID != 77 {
		t.Errorf("stored record: %+v", rec)
	}
	_, err = p.CompleteIdentitySetup(bg, req)
	wantCode(t, err, gp.CodeForbidden)

	for _, host := range []string{"https://codeberg.org", "codeberg.org/x", "a b", ""} {
		_, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: host, WebhookURL: "https://paca.test/h"})
		wantCode(t, err, gp.CodeValidation)
	}
}

func TestSetupUnreachableHostExplainsItself(t *testing.T) {
	p, _, _ := seededProvider(t, giteaVersion)
	step, err := p.BeginIdentitySetup(bg, gp.BeginSetupRequest{Scope: gp.SetupShared, Host: "git.internal", WebhookURL: "https://paca.test/h"})
	if err != nil {
		t.Fatal(err)
	}
	fetch = func(string, string, map[string]string, string) (*plugin.FetchResponse, error) {
		return nil, errors.New("blocked")
	}
	_, err = p.CompleteIdentitySetup(bg, gp.CompleteSetupRequest{State: step.State, Params: map[string]string{fieldToken: "x"}})
	wantCode(t, err, gp.CodeTransient)
	if !strings.Contains(err.Error(), "allowedOutboundDomains") {
		t.Errorf("message: %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	for status, want := range map[int]gp.ErrorCode{
		301: gp.CodeNotFound, 401: gp.CodeForbidden, 403: gp.CodeForbidden, 404: gp.CodeNotFound, 405: gp.CodeConflict,
		409: gp.CodeConflict, 422: gp.CodeValidation, 423: gp.CodeConflict, 429: gp.CodeRateLimited, 502: gp.CodeTransient,
	} {
		p, f, _ := seededProvider(t, giteaVersion)
		f.forceError["GET /repos/acme/web/pulls/1"] = plugin.FetchResponse{Status: status, Body: `{"message":"nope"}`, Headers: map[string]string{"Retry-After": "7"}}
		_, err := p.GetChangeRequest(bg, gp.CRRequest{Target: fixtureTarget, Number: "1"})
		wantCode(t, err, want)
		if status == 429 && gp.AsError(err).RetryAfterSeconds != 7 {
			t.Errorf("retry after = %d", gp.AsError(err).RetryAfterSeconds)
		}
	}
}

func TestListRepositoriesUsesForgeAddressNotRootURL(t *testing.T) {
	p, _, _ := seededProvider(t, giteaVersion)
	page, err := p.ListRepositories(bg, gp.ListReposRequest{Identity: fixtureIdentity, Query: "acme/web"})
	if err != nil || len(page.Items) != 1 || page.Items[0].Ref.CloneURL != "https://codeberg.org/acme/web.git" {
		t.Fatalf("%+v %v", page, err)
	}
}

func TestPaginationReadsEveryPage(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	for i := range 120 {
		f.labels = append(f.labels, fakeLabel{ID: int64(100 + i), Name: "l" + strconv.Itoa(i)})
	}
	if _, err := p.AddLabels(bg, gp.LabelsRequest{Target: fixtureTarget, Subject: gp.SubjectRef{Kind: gp.SubjectChangeRequest, Number: "1"}, Labels: []string{"L119", "org-label"}}); err != nil {
		t.Fatal(err)
	}
	if f.called("POST /repos/acme/web/labels") != 0 {
		t.Error("existing labels (on a later page, or the organization's) were created again")
	}
}

func TestEnsureWebhook(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	ref, err := p.EnsureWebhook(bg, gp.EnsureWebhookRequest{Target: fixtureTarget, URL: "https://paca.test/hook"})
	if err != nil {
		t.Fatal(err)
	}
	id, _ := strconv.ParseInt(ref.ID, 10, 64)
	h := f.hooks[id]
	if h.Secret != fakeWebhookSecret || !slices.Contains(h.Events, "status") || !slices.Contains(h.Events, "action_run_failure") {
		t.Errorf("hook: %+v", h)
	}
	f.forceError["GET /repos/acme/web/hooks"] = plugin.FetchResponse{Status: 403, Body: `{"message":"user should be an owner or a collaborator with admin write of a repository"}`}
	_, err = p.EnsureWebhook(bg, gp.EnsureWebhookRequest{Target: fixtureTarget, URL: "https://paca.test/hook"})
	wantCode(t, err, gp.CodeForbidden)
	if !strings.Contains(err.Error(), "Administrator") {
		t.Errorf("message: %v", err)
	}
}

func TestWebhookSignatureAndPayload(t *testing.T) {
	p, _, _ := seededProvider(t, giteaVersion)
	req := hook(giteaVersion, "push", "d1", obj{"ref": "refs/heads/x", "before": "a", "after": "b", "repository": hookRepoJSON, "sender": user("octocat")})

	// The GitHub-style header alone is accepted too.
	sig := req.Headers["x-gitea-signature"]
	delete(req.Headers, "x-gitea-signature")
	_, err := p.VerifyAndParseWebhook(bg, req)
	wantCode(t, err, gp.CodeInvalidSignature)
	req.Headers["x-hub-signature-256"] = "sha256=" + sig
	evs, err := p.VerifyAndParseWebhook(bg, req)
	if err != nil || len(evs) != 1 || evs[0].Repo.CloneURL != "https://codeberg.org/acme/web.git" {
		t.Fatalf("%+v %v", evs, err)
	}

	req.Body = []byte("payload=%7B%7D")
	req.Headers["x-hub-signature-256"] = "sha256=" + sign(req.Body, fakeWebhookSecret)
	_, err = p.VerifyAndParseWebhook(bg, req)
	wantCode(t, err, gp.CodeValidation)
}

func TestLabelAndAssignmentFromTimeline(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	labeled := hook(giteaVersion, "issue_label", "d1", obj{"action": "label_updated", "repository": hookRepoJSON, "sender": user("octocat"), "issue": hookIssue(nil)})

	// Only what this change added: not the earlier label, not another user's,
	// not a removal.
	seedTimeline(f)
	f.timeline = append(f.timeline,
		obj{"id": 3, "type": "label", "body": "", "label": obj{"name": "gone"}, "user": user("octocat"), "created_at": "2026-01-02T03:04:05Z"},
		obj{"id": 4, "type": "label", "body": "1", "label": obj{"name": "other"}, "user": user("bob"), "created_at": "2026-01-02T03:04:06Z"},
	)
	evs, err := p.VerifyAndParseWebhook(bg, labeled)
	if err != nil || len(evs) != 1 || evs[0].Label != "paca" {
		t.Fatalf("labels: %+v %v", evs, err)
	}
	// Without the timeline nothing is guessed.
	f.forceError["GET /repos/acme/web/issues/7/timeline"] = plugin.FetchResponse{Status: 500}
	if evs, err = p.VerifyAndParseWebhook(bg, labeled); err != nil || len(evs) != 0 {
		t.Fatalf("labels without timeline: %+v %v", evs, err)
	}
	delete(f.forceError, "GET /repos/acme/web/issues/7/timeline")

	both := hook(giteaVersion, "issue_assign", "d2", obj{"action": "assigned", "repository": hookRepoJSON, "sender": user("octocat"),
		"issue": hookIssue(obj{"assignees": []obj{user("bob"), user(fakeUsername)}})})
	f.timeline = []obj{{"id": 9, "type": "assignees", "assignee": user(fakeUsername), "user": user("octocat"), "created_at": "2026-01-02T03:04:05Z"}}
	evs, err = p.VerifyAndParseWebhook(bg, both)
	if err != nil || len(evs) != 1 || evs[0].ID != "assignment:"+fakeIdentityID+":9" {
		t.Fatalf("assignment: %+v %v", evs, err)
	}
	// Someone else was added to an issue the identity was already on.
	f.timeline = []obj{{"id": 10, "type": "assignees", "assignee": user("bob"), "user": user("octocat"), "created_at": "2026-01-02T03:04:05Z"}}
	if evs, err = p.VerifyAndParseWebhook(bg, both); err != nil || len(evs) != 0 {
		t.Fatalf("assignment of another: %+v %v", evs, err)
	}
}

func TestEveryCheckIsListed(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	for i := range 120 {
		f.statuses = append(f.statuses, obj{"status": "success", "context": "c" + strconv.Itoa(i)})
	}
	checks, err := p.GetChecks(bg, gp.ChecksRequest{Target: fixtureTarget, Ref: fakeHeadSHA})
	if err != nil || len(checks) != 122 {
		t.Fatalf("%d checks, %v", len(checks), err)
	}
}

func TestCIFailureFindsItsOpenPullRequest(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	// Enough newer pull requests that the one wanted is on the second page.
	for i := range 60 {
		f.prs[100+i] = &fakePR{Number: 100 + i, Title: "x", State: "open", Head: "b" + strconv.Itoa(i), SHA: "sha" + strconv.Itoa(i)}
	}
	req := hook(giteaVersion, "status", "d1", obj{"sha": fakeHeadSHA, "state": "failure", "context": "ci", "repository": hookRepoJSON, "sender": user("bob")})
	evs, err := p.VerifyAndParseWebhook(bg, req)
	if err != nil || len(evs) != 1 || evs[0].Subject == nil || evs[0].Subject.Number != "1" || evs[0].Subject.Head.SHA != fakeHeadSHA {
		t.Fatalf("%+v %v", evs, err)
	}
	// A closed one is not reported.
	f.prs[1].State = "closed"
	if evs, _ = p.VerifyAndParseWebhook(bg, req); len(evs) != 1 || evs[0].Subject != nil {
		t.Fatalf("closed: %+v", evs)
	}
}

func TestListReviews(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	f.reviews = append(f.reviews,
		fakeReview{ID: 41, User: "owner", State: "APPROVED", Dismissed: true, CommitID: "old"},
		fakeReview{ID: 42, User: "bob", State: "PENDING", Body: "draft"},
		fakeReview{ID: 43, User: "bob", State: "REQUEST_REVIEW"},
		fakeReview{ID: 44, User: "lead", State: "COMMENT", Body: "a finding with no inline thread"},
	)
	page, err := p.ListReviews(bg, gp.PagedCRRequest{Target: fixtureTarget, Number: "1"})
	if err != nil || page.NextCursor != "" {
		t.Fatalf("%+v %v", page, err)
	}
	var got []string
	for _, r := range page.Items {
		got = append(got, r.ID+" "+r.Author+" "+r.State+" "+r.CommitSHA)
		if r.SubmittedAt.IsZero() || r.AuthorKind != gp.ActorUser || r.URL == "" {
			t.Errorf("incomplete review: %+v", r)
		}
	}
	want := []string{"40 octocat changes_requested " + fakeHeadSHA, "41 owner dismissed old", "44 lead commented "}
	if !slices.Equal(got, want) {
		t.Errorf("reviews = %q, want %q", got, want)
	}
	// Every page is reachable.
	for i := range 60 {
		f.reviews = append(f.reviews, fakeReview{ID: int64(100 + i), User: "bob", State: "COMMENT"})
	}
	total, cursor := 0, ""
	for {
		page, err := p.ListReviews(bg, gp.PagedCRRequest{Target: fixtureTarget, Number: "1", Cursor: cursor})
		if err != nil {
			t.Fatal(err)
		}
		total += len(page.Items)
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	if total != 63 {
		t.Errorf("paged through %d reviews, want 63", total)
	}
	_, err = p.ListReviews(bg, gp.PagedCRRequest{Target: fixtureTarget, Number: "999"})
	wantCode(t, err, gp.CodeNotFound)
}

func TestReviewEventSurvivesAFailedReadBack(t *testing.T) {
	p, f, _ := seededProvider(t, giteaVersion)
	f.forceError["GET /repos/acme/web/pulls/1/reviews"] = plugin.FetchResponse{Status: 502}
	evs, err := p.VerifyAndParseWebhook(bg, hook(giteaVersion, "pull_request_review_rejected", "d1", obj{"action": "reviewed",
		"repository": hookRepoJSON, "sender": user("octocat"), "pull_request": hookPR(nil),
		"review": obj{"type": "pull_request_review_rejected", "content": "please fix"}}))
	// The commit is left empty, not guessed from the current head.
	if err != nil || len(evs) != 1 || evs[0].ReviewState != "changes_requested" || evs[0].ReviewCommitSHA != "" {
		t.Fatalf("%+v %v", evs, err)
	}
}
