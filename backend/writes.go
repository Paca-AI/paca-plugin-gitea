package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"slices"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	// labelColor is used for labels Paca has to create.
	labelColor           = "#ededed"
	maxStatusDescription = 255
)

// OpenChangeRequest implements gp.Provider. Labels and reviewers are applied
// afterwards and, if that fails, the pull request is still returned (retrying the
// open would only collide with the one just created). Neither forge has
// idempotency keys, so IdempotentWrites is not declared.
func (p *gtProvider) OpenChangeRequest(_ context.Context, req gp.OpenCRRequest) (gp.ChangeRequest, error) {
	if blank(req.Title) || blank(req.Head) || blank(req.Base) {
		return gp.ChangeRequest{}, gp.Errorf(gp.CodeValidation, "title, head and base are required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	title := req.Title
	if req.Draft {
		title = withDraft(title, true)
	}
	var m gtPR
	body := map[string]any{"title": title, "body": req.Body, "head": req.Head, "base": req.Base}
	if err := s.api.send("POST", s.path+"/pulls", body, &m); err != nil {
		return gp.ChangeRequest{}, err
	}
	num := strconv.Itoa(m.Number)
	applied := false
	if len(req.Labels) > 0 {
		if err := s.addLabels(num, req.Labels); err != nil {
			p.warn("gitea: pull request opened but labels not added: " + err.Error())
		} else {
			applied = true
		}
	}
	if len(req.Reviewers) > 0 {
		if err := s.requestReviewers(num, req.Reviewers); err != nil {
			p.warn("gitea: pull request opened but reviewers not requested: " + err.Error())
		} else {
			applied = true
		}
	}
	if applied {
		if fresh, err := s.getPR(num); err == nil {
			m = fresh
		}
	}
	return s.toCR(m), nil
}

// UpdateChangeRequest implements gp.Provider. Only open and closed can be set;
// merging is its own operation. Toggling draft rewrites the title prefix.
func (p *gtProvider) UpdateChangeRequest(_ context.Context, req gp.UpdateCRRequest) (gp.ChangeRequest, error) {
	if req.Title != nil && blank(*req.Title) {
		return gp.ChangeRequest{}, gp.Errorf(gp.CodeValidation, "title must not be empty")
	}
	patch := map[string]any{}
	if req.Body != nil {
		patch["body"] = *req.Body
	}
	if req.State != nil {
		if *req.State != gp.CROpen && *req.State != gp.CRClosed {
			return gp.ChangeRequest{}, gp.Errorf(gp.CodeValidation, "state can only be set to open or closed; merging is a separate operation")
		}
		patch["state"] = string(*req.State)
	}
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	var cur gtPR
	if req.Title != nil || req.Draft != nil || len(patch) == 0 {
		if cur, err = s.getPR(num); err != nil {
			return gp.ChangeRequest{}, err
		}
	}
	switch {
	case req.Draft != nil:
		title := cur.Title
		if req.Title != nil {
			title = *req.Title
		}
		patch["title"] = withDraft(title, *req.Draft)
	case req.Title != nil:
		// A new title alone must not mark a draft ready.
		title := *req.Title
		if cur.isDraft() && !draftPrefixRe.MatchString(title) {
			title = withDraft(title, true)
		}
		patch["title"] = title
	}
	if len(patch) == 0 {
		return s.toCR(cur), nil
	}
	var m gtPR
	if err := s.api.send("PATCH", s.path+"/pulls/"+num, patch, &m); err != nil {
		return gp.ChangeRequest{}, err
	}
	return s.toCR(m), nil
}

// Comment implements gp.Provider: a conversation comment on an issue or pull
// request.
func (p *gtProvider) Comment(_ context.Context, req gp.CommentRequest) (gp.CommentResult, error) {
	if blank(req.Body) {
		return gp.CommentResult{}, gp.Errorf(gp.CodeValidation, "the comment is empty")
	}
	if err := checkSubject(req.Subject.Kind); err != nil {
		return gp.CommentResult{}, err
	}
	s, num, err := p.prScope(req.Target, req.Subject.Number)
	if err != nil {
		return gp.CommentResult{}, err
	}
	var c gtComment
	if err := s.api.send("POST", s.path+"/issues/"+num+"/comments", map[string]any{"body": req.Body}, &c); err != nil {
		return gp.CommentResult{}, err
	}
	return gp.CommentResult{ID: strconv.FormatInt(c.ID, 10), URL: c.HTMLURL}, nil
}

// reviewComment is an inline comment of the review API: exactly one of the two
// line numbers is set.
type reviewComment struct {
	Path        string `json:"path"`
	Body        string `json:"body"`
	NewPosition int    `json:"new_position,omitempty"`
	OldPosition int    `json:"old_position,omitempty"`
}

// ReplyThread implements gp.Provider. The two forges reply to a review comment in
// different ways, and older Gitea has no reply call at all: there the reply is a
// new comment on the same line, which the web UI shows in the same conversation.
func (p *gtProvider) ReplyThread(_ context.Context, req gp.ReplyThreadRequest) (gp.CommentResult, error) {
	if blank(req.Body) {
		return gp.CommentResult{}, gp.Errorf(gp.CodeValidation, "the reply is empty")
	}
	if blank(req.ThreadID) {
		return gp.CommentResult{}, gp.Errorf(gp.CodeValidation, "thread_id is required")
	}
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.CommentResult{}, err
	}
	t, err := s.thread(num, req.ThreadID)
	if err != nil {
		return gp.CommentResult{}, err
	}
	f, err := s.api.flavor()
	if err != nil {
		return gp.CommentResult{}, err
	}
	line := reviewComment{Path: t.root.Path, Body: req.Body, NewPosition: t.root.Position}
	if line.NewPosition == 0 {
		line.OldPosition = t.root.OldPosition
	}
	base := s.path + "/pulls/" + num
	var c gtReviewComment
	switch {
	case f.forgejo:
		err = s.api.send("POST", base+"/reviews/"+strconv.FormatInt(t.root.ReviewID, 10)+"/comments", line, &c)
	case f.giteaAtLeast(1, 27):
		err = s.api.send("POST", base+"/comments/"+t.id()+"/replies", map[string]any{"body": req.Body}, &c)
	default:
		var r gtReview
		if err := s.api.send("POST", base+"/reviews", map[string]any{"event": "COMMENT", "comments": []reviewComment{line}}, &r); err != nil {
			return gp.CommentResult{}, err
		}
		var cs []gtReviewComment
		// The reply is posted: not learning its id is no failure.
		if err := s.api.get(base+"/reviews/"+strconv.FormatInt(r.ID, 10)+"/comments", &cs); err == nil && len(cs) > 0 {
			c = cs[0]
		}
	}
	if err != nil {
		return gp.CommentResult{}, err
	}
	return gp.CommentResult{ID: strconv.FormatInt(c.ID, 10), URL: c.HTMLURL}, nil
}

// SubmitReview implements gp.Provider with the native review call: the inline
// comments and the verdict are posted together. Paths and the head are checked
// first, so a stale or wrong review fails before anything is posted.
func (p *gtProvider) SubmitReview(_ context.Context, req gp.SubmitReviewRequest) (gp.ReviewResult, error) {
	event := map[gp.Verdict]string{
		gp.VerdictComment: "COMMENT", gp.VerdictApprove: "APPROVED", gp.VerdictRequestChanges: "REQUEST_CHANGES",
	}[req.Verdict]
	if event == "" {
		return gp.ReviewResult{}, gp.Errorf(gp.CodeValidation, "verdict must be comment, approve or request_changes")
	}
	comments := []reviewComment{}
	for _, c := range req.Comments {
		if blank(c.Path) || c.Line < 1 || blank(c.Body) {
			return gp.ReviewResult{}, gp.Errorf(gp.CodeValidation, "inline comments need a path, a line and a body")
		}
		rc := reviewComment{Path: c.Path, Body: c.Body, NewPosition: c.Line}
		if c.Side == "old" {
			rc.NewPosition, rc.OldPosition = 0, c.Line
		}
		comments = append(comments, rc)
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" && req.Verdict == gp.VerdictRequestChanges {
		summary = "Changes requested."
	}
	if len(comments) == 0 && summary == "" && req.Verdict != gp.VerdictApprove {
		return gp.ReviewResult{}, gp.Errorf(gp.CodeValidation, "a review needs a summary or inline comments")
	}
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.ReviewResult{}, err
	}
	m, err := s.getPR(num)
	if err != nil {
		return gp.ReviewResult{}, err
	}
	if req.HeadSHA != "" && m.Head.SHA != "" && !strings.EqualFold(req.HeadSHA, m.Head.SHA) {
		return gp.ReviewResult{}, gp.Errorf(gp.CodeConflict, "the pull request has new commits since the reviewed head")
	}
	if len(comments) > 0 {
		files, more, err := listAll[gtFile](s.api, s.path+"/pulls/"+num+"/files")
		if err != nil {
			return gp.ReviewResult{}, err
		}
		for _, c := range comments {
			in := slices.ContainsFunc(files, func(f gtFile) bool { return f.Filename == c.Path || f.Previous == c.Path })
			if !in && !more {
				return gp.ReviewResult{}, gp.Errorf(gp.CodeValidation, "%s is not part of this change", clip(c.Path))
			}
		}
	}
	body := map[string]any{"event": event, "body": summary, "comments": comments}
	if sha := firstNonEmpty(req.HeadSHA, m.Head.SHA); sha != "" {
		body["commit_id"] = sha
	}
	var r gtReview
	if err := s.api.send("POST", s.path+"/pulls/"+num+"/reviews", body, &r); err != nil {
		return gp.ReviewResult{}, err
	}
	return gp.ReviewResult{ID: strconv.FormatInt(r.ID, 10), URL: r.HTMLURL, Posted: len(comments)}, nil
}

// statusRef is what SetStatus hands back so a later call updates the same
// status: the forges identify one by (sha, context).
type statusRef struct {
	SHA     string `json:"s"`
	Context string `json:"c"`
}

func (r statusRef) encode() string {
	b, _ := json.Marshal(r)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeStatusRef(s string) (statusRef, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return statusRef{}, false
	}
	var r statusRef
	if json.Unmarshal(raw, &r) != nil || r.SHA == "" || r.Context == "" {
		return statusRef{}, false
	}
	return r, true
}

// SetStatus implements gp.Provider as a commit status named after the run.
func (p *gtProvider) SetStatus(_ context.Context, req gp.SetStatusRequest) (gp.StatusResult, error) {
	if blank(req.Title) {
		return gp.StatusResult{}, gp.Errorf(gp.CodeValidation, "title is required")
	}
	state := map[gp.RunState]string{
		gp.RunQueued: "pending", gp.RunInProgress: "pending", gp.RunSuccess: "success",
		gp.RunFailure: "failure", gp.RunCancelled: "warning",
	}[req.State]
	if state == "" {
		return gp.StatusResult{}, gp.Errorf(gp.CodeValidation, "unknown state %q", clip(string(req.State)))
	}
	ref := statusRef{SHA: req.SHA, Context: req.Title}
	if req.StatusRef != "" {
		r, ok := decodeStatusRef(req.StatusRef)
		if !ok {
			return gp.StatusResult{}, gp.Errorf(gp.CodeValidation, "status_ref is not one this provider issued")
		}
		ref = r
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.StatusResult{}, err
	}
	if ref.SHA == "" && req.Subject.Kind == gp.SubjectChangeRequest && req.Subject.Number != "" {
		num, err := number(req.Subject.Number)
		if err != nil {
			return gp.StatusResult{}, err
		}
		m, err := s.getPR(num)
		if err != nil {
			return gp.StatusResult{}, err
		}
		ref.SHA = m.Head.SHA
	}
	if ref.SHA == "" {
		return gp.StatusResult{}, gp.Errorf(gp.CodeValidation, "sha or a change request is required")
	}
	body := map[string]any{
		"state": state, "context": ref.Context,
		"description": cutRunes(firstNonEmpty(strings.TrimSpace(req.Summary), req.Title), maxStatusDescription),
	}
	if req.URL != "" {
		body["target_url"] = req.URL
	}
	if err := s.api.send("POST", s.path+"/statuses/"+url.PathEscape(ref.SHA), body, nil); err != nil {
		return gp.StatusResult{}, err
	}
	return gp.StatusResult{StatusRef: ref.encode()}, nil
}

// ── optional operations ──────────────────────────────────────────────────────

// ResolveThread implements gp.ThreadResolver. Only Gitea 1.26 and later have the
// call.
func (p *gtProvider) ResolveThread(_ context.Context, req gp.ResolveThreadRequest) (gp.Empty, error) {
	if blank(req.ThreadID) {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "thread_id is required")
	}
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	f, err := s.api.flavor()
	if err != nil {
		return gp.Empty{}, err
	}
	if !f.giteaAtLeast(1, 26) {
		return gp.Empty{}, gp.Errorf(gp.CodeUnsupported, "%s cannot resolve review threads over its API (Gitea 1.26 or later can)", f)
	}
	t, err := s.thread(num, req.ThreadID)
	if err != nil {
		return gp.Empty{}, err
	}
	verb := "resolve"
	if !req.Resolved {
		verb = "unresolve"
	}
	return gp.Empty{}, s.api.send("POST", s.path+"/pulls/comments/"+t.id()+"/"+verb, nil, nil)
}

// labelIDs maps label names onto ids, creating the ones neither the repository
// nor its organization has.
func (s scope) labelIDs(names []string) ([]int64, error) {
	have, _, err := listAll[gtLabel](s.api, s.path+"/labels")
	if err != nil {
		return nil, err
	}
	owner, _, _ := splitFullPath(s.fullPath)
	// A user-owned repository has no organization labels: not an error.
	if org, _, err := listAll[gtLabel](s.api, "/orgs/"+owner+"/labels"); err == nil {
		have = append(have, org...)
	}
	ids := make([]int64, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, gp.Errorf(gp.CodeValidation, "a label name is empty")
		}
		i := slices.IndexFunc(have, func(l gtLabel) bool { return strings.EqualFold(l.Name, name) })
		if i >= 0 {
			ids = append(ids, have[i].ID)
			continue
		}
		var made gtLabel
		if err := s.api.send("POST", s.path+"/labels", map[string]any{"name": name, "color": labelColor}, &made); err != nil {
			return nil, err
		}
		have = append(have, made)
		ids = append(ids, made.ID)
	}
	return ids, nil
}

func (s scope) addLabels(num string, names []string) error {
	ids, err := s.labelIDs(names)
	if err != nil {
		return err
	}
	return s.api.send("POST", s.path+"/issues/"+num+"/labels", map[string]any{"labels": ids}, nil)
}

// AddLabels implements gp.LabelManager.
func (p *gtProvider) AddLabels(_ context.Context, req gp.LabelsRequest) (gp.Empty, error) {
	if err := checkSubject(req.Subject.Kind); err != nil {
		return gp.Empty{}, err
	}
	if len(req.Labels) == 0 {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "at least one label is required")
	}
	s, num, err := p.prScope(req.Target, req.Subject.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	return gp.Empty{}, s.addLabels(num, req.Labels)
}

// checkUsers refuses unknown user names before they reach a call that would
// answer them with a less useful error.
func (s scope) checkUsers(names []string) ([]string, error) {
	out := make([]string, 0, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		var u gtUser
		if !segmentOK(n) {
			return nil, gp.Errorf(gp.CodeValidation, "there is no user %q", clip(n))
		}
		if err := s.api.get("/users/"+n, &u); err != nil {
			if gp.AsError(err).Code == gp.CodeNotFound {
				return nil, gp.Errorf(gp.CodeValidation, "there is no user %q", clip(n))
			}
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func (s scope) requestReviewers(num string, names []string) error {
	users, err := s.checkUsers(names)
	if err != nil {
		return err
	}
	return s.api.send("POST", s.path+"/pulls/"+num+"/requested_reviewers", map[string]any{"reviewers": users}, nil)
}

// RequestReviewers implements gp.ReviewerRequester; reviewers already requested
// stay.
func (p *gtProvider) RequestReviewers(_ context.Context, req gp.PeopleRequest) (gp.Empty, error) {
	if req.Subject.Kind != gp.SubjectChangeRequest {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "reviewers can only be requested on a pull request")
	}
	if len(req.Logins) == 0 {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "at least one login is required")
	}
	s, num, err := p.prScope(req.Target, req.Subject.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	return gp.Empty{}, s.requestReviewers(num, req.Logins)
}

// SetAssignees implements gp.AssigneeSetter: the assignees become exactly logins.
// Issues and pull requests share the endpoint.
func (p *gtProvider) SetAssignees(_ context.Context, req gp.PeopleRequest) (gp.Empty, error) {
	if err := checkSubject(req.Subject.Kind); err != nil {
		return gp.Empty{}, err
	}
	s, num, err := p.prScope(req.Target, req.Subject.Number)
	if err != nil {
		return gp.Empty{}, err
	}
	users, err := s.checkUsers(req.Logins)
	if err != nil {
		return gp.Empty{}, err
	}
	return gp.Empty{}, s.api.send("PATCH", s.path+"/issues/"+num, map[string]any{"assignees": users}, nil)
}

// MergeChangeRequest implements gp.Merger. The server refuses (409) when the head
// moved since ExpectedHeadSHA, which is the guarantee core relies on.
func (p *gtProvider) MergeChangeRequest(_ context.Context, req gp.MergeRequest) (gp.MergeResult, error) {
	if blank(req.ExpectedHeadSHA) {
		return gp.MergeResult{}, gp.Errorf(gp.CodeValidation, "expected_head_sha is required")
	}
	method := firstNonEmpty(req.Method, "merge")
	if method != "merge" && method != "squash" && method != "rebase" {
		return gp.MergeResult{}, gp.Errorf(gp.CodeValidation, "method must be merge, squash or rebase")
	}
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.MergeResult{}, err
	}
	body := map[string]any{"do": method, "head_commit_id": req.ExpectedHeadSHA}
	if err := s.api.send("POST", s.path+"/pulls/"+num+"/merge", body, nil); err != nil {
		return gp.MergeResult{}, err
	}
	// The call answers with nothing: read the merge commit back.
	m, err := s.getPR(num)
	if err != nil {
		p.warn("gitea: merged, but the merge commit could not be read: " + err.Error())
		return gp.MergeResult{}, nil
	}
	return gp.MergeResult{SHA: m.MergeCommitSHA}, nil
}

// RerunChecks implements gp.CheckRerunner for Actions: one job, or everything
// that failed on a ref. External CI cannot be re-run from here.
func (p *gtProvider) RerunChecks(_ context.Context, req gp.RerunRequest) (gp.Empty, error) {
	type target struct{ run, job string }
	var targets []target
	if req.CheckID != "" {
		run, job, ok := parseJobID(req.CheckID)
		if !ok {
			return gp.Empty{}, gp.Errorf(gp.CodeNotFound, "only Actions jobs can be re-run")
		}
		targets = []target{{run, job}}
	} else if blank(req.Ref) {
		return gp.Empty{}, gp.Errorf(gp.CodeValidation, "ref is required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.Empty{}, err
	}
	if req.CheckID == "" {
		sts, err := s.statuses(req.Ref)
		if err != nil {
			return gp.Empty{}, err
		}
		for _, st := range sts {
			if checkStateOf(st.Status) != gp.CheckFailure {
				continue
			}
			if run, job, ok := s.actionsJob(st.TargetURL); ok {
				targets = append(targets, target{run, job})
			}
		}
		if len(targets) == 0 {
			return gp.Empty{}, gp.Errorf(gp.CodeNotFound, "no failed Actions jobs on %s", clip(req.Ref))
		}
	}
	// Resolve every job before re-running any: on Forgejo a job is named by its
	// position in the run.
	jobs := make([]actionJob, 0, len(targets))
	for _, t := range targets {
		j, err := s.resolveJob(t.run, t.job)
		if err != nil {
			return gp.Empty{}, err
		}
		jobs = append(jobs, j)
	}
	done := map[string]bool{}
	for _, j := range jobs {
		var path string
		switch {
		case j.flavor.forgejo:
			path = "/actions/jobs/" + j.jobID + "/rerun"
		case req.CheckID != "":
			path = "/actions/runs/" + j.runID + "/jobs/" + j.jobID + "/rerun"
		default:
			path = "/actions/runs/" + j.runID + "/rerun-failed-jobs"
		}
		if done[path] {
			continue
		}
		done[path] = true
		if err := s.api.send("POST", s.path+path, nil, nil); err != nil {
			return gp.Empty{}, err
		}
	}
	return gp.Empty{}, nil
}
