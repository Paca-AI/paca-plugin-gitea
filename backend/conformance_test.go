package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
	"github.com/Paca-AI/plugin-sdk-go/gitprovider/conformance"
)

func sign(body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// hook builds a signed delivery of one event type, with the headers of the
// flavour that sends it.
func hook(version, event, id string, payload obj) gp.WebhookRequest {
	body, _ := json.Marshal(payload)
	vendor := "gitea"
	if version == forgejoVersion {
		vendor = "forgejo"
	}
	return gp.WebhookRequest{
		Identity: fixtureIdentity, Method: "POST", Body: body,
		Headers: map[string]string{
			"x-" + vendor + "-event-type": event, "x-" + vendor + "-delivery": id,
			"x-" + vendor + "-signature": sign(body, fakeWebhookSecret), "content-type": "application/json",
		},
	}
}

var hookRepoJSON = obj{"id": 1, "full_name": "acme/web", "default_branch": "main", "clone_url": "http://internal:3000/acme/web.git"}

func with(base obj, extra obj) obj {
	out := obj{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func hookPR(extra obj) obj {
	side := func(ref, sha string) obj {
		return obj{"ref": ref, "label": ref, "sha": sha, "repo_id": 1, "repo": obj{"full_name": "acme/web"}}
	}
	return with(obj{"number": 1, "title": "Add login", "body": "", "state": "open", "user": user("octocat"),
		"head": side("feat/PACA-12-login", fakeHeadSHA), "base": side("main", "sha-main"), "updated_at": "2026-01-02T03:04:05Z"}, extra)
}

func hookIssue(extra obj) obj {
	return with(obj{"number": 7, "title": "Bug", "body": "It breaks", "user": user("octocat"), "updated_at": "2026-01-02T03:04:05Z"}, extra)
}

func webhookCases(version string) []conformance.WebhookCase {
	n := 0
	mk := func(event string, payload obj) gp.WebhookRequest {
		n++
		return hook(version, event, "d"+string(rune('a'+n%26))+string(rune('a'+n/26)), with(obj{"repository": hookRepoJSON, "sender": user("octocat")}, payload))
	}
	comment := func(body, sender string, extra obj) gp.WebhookRequest {
		return mk("pull_request_comment", with(obj{"action": "created", "is_pull": true, "sender": user(sender),
			"issue": hookIssue(obj{"number": 1}), "pull_request": hookPR(nil), "comment": obj{"id": 11, "body": body}}, extra))
	}
	issueComment := func(body string) gp.WebhookRequest {
		return mk("issue_comment", obj{"action": "created", "is_pull": false, "sender": user("reader"), "issue": hookIssue(nil), "comment": obj{"id": 12, "body": body}})
	}
	pr := func(event, action string, prExtra, extra obj) gp.WebhookRequest {
		return mk(event, with(obj{"action": action, "number": 1, "pull_request": hookPR(prExtra)}, extra))
	}
	issue := func(event, action string, issueExtra obj) gp.WebhookRequest {
		return mk(event, obj{"action": action, "number": 7, "issue": hookIssue(issueExtra)})
	}

	mention := []gp.AddressVia{gp.ViaMention}
	assignment := []gp.AddressVia{gp.ViaAssignment}
	reviewRequest := []gp.AddressVia{gp.ViaReviewRequest}
	one := func(w conformance.Want) []conformance.Want { return []conformance.Want{w} }

	cases := []conformance.WebhookCase{
		{Name: "mention-in-pr-comment", Request: comment("@paca-bot please fix the test", "octocat", nil),
			Want: one(conformance.Want{Kind: gp.EventComment, Action: "created", RepoPath: "acme/web", SubjectKind: gp.SubjectChangeRequest, SubjectNumber: "1", ActorLogin: "octocat", ActorKind: gp.ActorUser, Addressed: mention})},
		{Name: "mention-is-case-insensitive", Request: comment("hey @Paca-Bot, look", "octocat", nil), Want: one(conformance.Want{Kind: gp.EventComment, Addressed: mention})},
		{Name: "mention-ending-a-sentence", Request: comment("ask @paca-bot.", "octocat", nil), Want: one(conformance.Want{Kind: gp.EventComment, Addressed: mention})},
		{Name: "email-address-is-not-a-mention", Request: comment("mail dev@paca-bot.example", "octocat", nil), Want: one(conformance.Want{Kind: gp.EventComment})},
		{Name: "longer-handle-is-not-a-mention", Request: comment("@paca-bot-2 is another", "octocat", nil), Want: one(conformance.Want{Kind: gp.EventComment})},
		{Name: "dotted-handle-is-another-user", Request: comment("@paca-bot.other check", "octocat", nil), Want: one(conformance.Want{Kind: gp.EventComment})},
		{Name: "comment-on-an-issue", Request: issueComment("thanks!"),
			Want: one(conformance.Want{Kind: gp.EventComment, SubjectKind: gp.SubjectIssue, SubjectNumber: "7", ActorLogin: "reader", ActorKind: gp.ActorUser})},
		{Name: "edited-comment-is-not-addressed", Request: comment("@paca-bot now", "octocat", obj{"action": "edited"}), Want: one(conformance.Want{Kind: gp.EventComment, Action: "edited"})},
		{Name: "deleted-comment-is-dropped", Request: comment("gone", "octocat", obj{"action": "deleted"})},
		{Name: "own-comments-are-bot-actions", Request: comment("done", fakeUsername, nil),
			Want: one(conformance.Want{Kind: gp.EventComment, ActorLogin: fakeUsername, ActorKind: gp.ActorBot})},

		{Name: "pr-opened-with-mention", Request: pr("pull_request", "opened", obj{"body": "@paca-bot can you review?", "labels": []obj{{"name": "paca"}}, "assignees": []obj{user(fakeUsername)}}, nil),
			Want: one(conformance.Want{Kind: gp.EventChangeRequest, Action: "opened", SubjectKind: gp.SubjectChangeRequest, SubjectNumber: "1", Addressed: mention})},
		{Name: "pr-new-commits", Request: pr("pull_request_sync", "synchronized", nil, nil), Want: one(conformance.Want{Kind: gp.EventChangeRequest, Action: "synchronized"})},
		{Name: "pr-marked-ready", Request: pr("pull_request", "edited", nil, obj{"changes": obj{"title": obj{"from": "WIP: Add login"}}}),
			Want: []conformance.Want{{Kind: gp.EventChangeRequest, Action: "ready"}, {Kind: gp.EventChangeRequest, Action: "edited"}}},
		{Name: "pr-made-draft", Request: pr("pull_request", "edited", obj{"title": "[WIP] Add login"}, obj{"changes": obj{"title": obj{"from": "Add login"}}}),
			Want: []conformance.Want{{Kind: gp.EventChangeRequest, Action: "draft"}, {Kind: gp.EventChangeRequest, Action: "edited"}}},
		{Name: "pr-description-edited", Request: pr("pull_request", "edited", nil, obj{"changes": obj{"body": obj{"from": ""}}}), Want: one(conformance.Want{Kind: gp.EventChangeRequest, Action: "edited"})},
		{Name: "pr-merged", Request: pr("pull_request", "closed", obj{"merged": true}, nil), Want: one(conformance.Want{Kind: gp.EventChangeRequest, Action: "merged"})},
		{Name: "pr-closed", Request: pr("pull_request", "closed", nil, nil), Want: one(conformance.Want{Kind: gp.EventChangeRequest, Action: "closed"})},
		{Name: "pr-reopened", Request: pr("pull_request", "reopened", nil, nil), Want: one(conformance.Want{Kind: gp.EventChangeRequest, Action: "reopened"})},
		{Name: "review-requested-from-the-bot", Request: pr("pull_request_review_request", "review_requested", nil, obj{"requested_reviewer": user(fakeUsername)}),
			Want: one(conformance.Want{Kind: gp.EventReviewRequest, Action: "requested", SubjectKind: gp.SubjectChangeRequest, SubjectNumber: "1", Addressed: reviewRequest})},
		{Name: "review-requested-from-a-person", Request: pr("pull_request_review_request", "review_requested", nil, obj{"requested_reviewer": user("bob")})},
		{Name: "review-request-removed", Request: pr("pull_request_review_request", "review_request_removed", nil, obj{"requested_reviewer": user(fakeUsername)})},
		{Name: "pr-assigned-to-the-bot", Request: pr("pull_request_assign", "assigned", obj{"assignees": []obj{user(fakeUsername)}}, nil),
			Want: one(conformance.Want{Kind: gp.EventAssignment, Action: "assigned", SubjectKind: gp.SubjectChangeRequest, Addressed: assignment})},
		{Name: "pr-label-added", Request: pr("pull_request_label", "label_updated", nil, nil),
			Want: one(conformance.Want{Kind: gp.EventLabel, Action: "labeled", SubjectKind: gp.SubjectChangeRequest})},
		{Name: "review-with-an-inline-mention", Request: pr("pull_request_review_rejected", "reviewed", nil, obj{"review": obj{"type": "pull_request_review_rejected", "content": "please fix"}}),
			Want: []conformance.Want{
				{Kind: gp.EventReview, Action: "submitted", SubjectNumber: "1", ReviewState: "changes_requested", ReviewCommitSHA: fakeHeadSHA},
				{Kind: gp.EventComment, Action: "created", SubjectNumber: "1", Addressed: mention},
			}},
		{Name: "review-approved", Request: pr("pull_request_review_approved", "reviewed", nil, obj{"review": obj{"type": "pull_request_review_approved", "content": "lgtm"}}),
			Want: one(conformance.Want{Kind: gp.EventReview, Action: "submitted", ReviewState: "approved"})},
		{Name: "review-commented", Request: pr("pull_request_review_comment", "reviewed", nil, obj{"review": obj{"type": "pull_request_review_comment", "content": "hm"}}),
			Want: one(conformance.Want{Kind: gp.EventReview, Action: "submitted", ReviewState: "commented"})},

		{Name: "issue-opened-with-mention", Request: issue("issues", "opened", obj{"body": "@paca-bot please look", "labels": []obj{{"name": "paca"}}}),
			Want: one(conformance.Want{Kind: gp.EventComment, Action: "created", SubjectKind: gp.SubjectIssue, SubjectNumber: "7", Addressed: mention})},
		{Name: "issue-assigned-to-the-bot", Request: issue("issue_assign", "assigned", obj{"assignees": []obj{user(fakeUsername)}}),
			Want: one(conformance.Want{Kind: gp.EventAssignment, Action: "assigned", SubjectKind: gp.SubjectIssue, SubjectNumber: "7", Addressed: assignment})},
		{Name: "issue-assigned-to-a-person", Request: issue("issue_assign", "assigned", obj{"assignees": []obj{user("bob")}})},
		{Name: "issue-label-added", Request: issue("issue_label", "label_updated", nil),
			Want: one(conformance.Want{Kind: gp.EventLabel, Action: "labeled", SubjectKind: gp.SubjectIssue, SubjectNumber: "7"})},
		{Name: "issue-closed-is-dropped", Request: issue("issues", "closed", nil)},

		{Name: "branch-created-by-push", Request: mk("push", obj{"ref": "refs/heads/feat/x", "before": zeroSHA, "after": "def456"}),
			Want: one(conformance.Want{Kind: gp.EventPush, Action: "created", ActorLogin: "octocat"})},
		{Name: "branch-push", Request: mk("push", obj{"ref": "refs/heads/feat/x", "before": "abc", "after": "def456"}), Want: one(conformance.Want{Kind: gp.EventPush, Action: "pushed"})},
		{Name: "tag-push-is-dropped", Request: mk("push", obj{"ref": "refs/tags/v1", "after": "def456"})},
		{Name: "branch-deleted", Request: mk("delete", obj{"ref": "old", "ref_type": "branch"}), Want: one(conformance.Want{Kind: gp.EventPush, Action: "deleted"})},
		{Name: "tag-deleted-is-dropped", Request: mk("delete", obj{"ref": "v1", "ref_type": "tag"})},
		{Name: "release-is-dropped", Request: mk("release", obj{"action": "published"})},
	}

	if version == forgejoVersion {
		run := func(action, sha string) gp.WebhookRequest {
			return mk("action_run_"+action, obj{"action": action, "run": obj{"id": 30, "title": "Add login", "repository": hookRepoJSON,
				"workflow_id": "ci.yml", "commit_sha": sha, "index_in_repo": 3}})
		}
		return append(cases,
			conformance.WebhookCase{Name: "ci-failed-on-a-pull-request", Request: run("failure", fakeHeadSHA),
				Want: one(conformance.Want{Kind: gp.EventCheck, Action: "completed", CheckConclusion: "failure", SubjectKind: gp.SubjectChangeRequest, SubjectNumber: "1", ActorLogin: "forgejo-actions", ActorKind: gp.ActorBot})},
			conformance.WebhookCase{Name: "ci-passed", Request: run("success", "other"), Want: one(conformance.Want{Kind: gp.EventCheck, CheckConclusion: "success"})},
		)
	}
	status := func(state, context, sender string) gp.WebhookRequest {
		return mk("status", obj{"sha": fakeHeadSHA, "state": state, "context": context, "sender": user(sender),
			"target_url": "/acme/web/actions/runs/12/jobs/77"})
	}
	return append(cases,
		conformance.WebhookCase{Name: "ci-failed-on-a-pull-request", Request: status("failure", "ci / test (push)", "gitea-actions"),
			Want: one(conformance.Want{Kind: gp.EventCheck, Action: "completed", CheckConclusion: "failure", SubjectKind: gp.SubjectChangeRequest, SubjectNumber: "1", ActorLogin: "gitea-actions", ActorKind: gp.ActorBot})},
		conformance.WebhookCase{Name: "ci-passed", Request: status("success", "external/lint", "bob"), Want: one(conformance.Want{Kind: gp.EventCheck, CheckConclusion: "success"})},
		conformance.WebhookCase{Name: "pending-status-is-dropped", Request: status("pending", "ci / test (push)", "gitea-actions")},
		conformance.WebhookCase{Name: "pacas-own-run-status-is-dropped", Request: status("failure", "Paca / dev", "bob")},
		conformance.WebhookCase{Name: "status-posted-by-the-identity-is-dropped", Request: status("failure", "x", fakeUsername)},
	)
}

// seedTimeline records what the label payloads do not say: what was added.
func seedTimeline(f *fakeForge) {
	f.timeline = []obj{
		{"id": 1, "type": "label", "body": "1", "label": obj{"name": "old"}, "user": user("octocat"), "created_at": "2026-01-02T03:03:30Z"},
		{"id": 2, "type": "label", "body": "1", "label": obj{"name": "paca"}, "user": user("octocat"), "created_at": "2026-01-02T03:04:05Z"},
	}
}

func conformanceFixtures(version string) conformance.Fixtures {
	bad := hook(version, "push", "d-bad", obj{"ref": "refs/heads/x", "repository": hookRepoJSON, "sender": user("octocat")})
	for k := range bad.Headers {
		if k == "x-gitea-signature" || k == "x-forgejo-signature" {
			bad.Headers[k] = sign(bad.Body, "not-the-secret")
		}
	}
	f := conformance.Fixtures{
		Identity: fixtureIdentity, Repo: fixtureRepo,
		InvisibleRepo: gp.RepoRef{Host: fakeHost, FullPath: "secret/hidden"},
		RepoURL:       "https://codeberg.org/acme/web.git", Candidates: []gp.IdentityRef{fixtureIdentity},
		ExpectedRepoPaths: []string{"acme/web", "acme/api"},

		ChangeRequest: "1", MissingCR: "999",
		ChangedFiles: []string{"src/main.go", "src/util.go", "docs/guide.md"},
		HeadSHA:      fakeHeadSHA, FailingCheckID: failingCheck(version),
		IssueNumber: "7", ThreadID: "301",
		Actors: map[string]gp.Permission{"octocat": gp.PermissionWrite, "reader": gp.PermissionRead, "owner": gp.PermissionAdmin, "lead": gp.PermissionAdmin},

		BadSignature: bad,
		Secrets:      []string{fakeWebhookSecret, fakeToken, fakeReadToken, fakeNewToken},
		Webhooks:     webhookCases(version),

		SetupHost:           fakeHost,
		SetupCompleteParams: map[string]string{fieldToken: fakeNewToken},

		MutationsAllowed: true,
		NewBranchHead:    "feat/new", BaseBranch: "main",
		File:     struct{ Ref, Path string }{Ref: "main", Path: "README.md"},
		Reviewer: "reader",
	}
	if version == forgejoVersion {
		// Forgejo has no call to resolve a thread, which the suite's thread
		// checks would need; replies are covered by TestReplyThread.
		f.ThreadID = ""
	}
	return f
}

// TestProviderConformance runs the SDK's provider conformance suite against the
// adapter wired to a fake Gitea and to a fake Forgejo.
func TestProviderConformance(t *testing.T) {
	for name, version := range map[string]string{"gitea": giteaVersion, "forgejo": forgejoVersion} {
		t.Run(name, func(t *testing.T) {
			conformance.Run(t, conformance.Harness{
				New: func(t *testing.T) gp.Provider {
					p, f, _ := seededProvider(t, version)
					seedTimeline(f)
					return p
				},
				Fixtures: conformanceFixtures(version),
			})
		})
	}
}
