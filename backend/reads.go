package main

import (
	"context"
	"encoding/base64"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	threadPageSize  = 30
	commentPageSize = 50
	defaultLogBytes = 256 * 1024
)

type gtBranchSide struct {
	Ref    string `json:"ref"`
	Label  string `json:"label"`
	SHA    string `json:"sha"`
	RepoID int64  `json:"repo_id"`
	Repo   *struct {
		FullName string `json:"full_name"`
	} `json:"repo"`
}

// branch is the side's branch name. Once a head branch is deleted the forges
// report the pull ref ("refs/pull/1/head") and keep the name in the label.
func (s gtBranchSide) branch() string {
	if strings.HasPrefix(s.Ref, "refs/") && s.Label != "" {
		return s.Label
	}
	return s.Ref
}

func (s gtBranchSide) repoName() string {
	if s.Repo == nil {
		return ""
	}
	return s.Repo.FullName
}

type gtLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type gtPR struct {
	Number         int          `json:"number"`
	Title          string       `json:"title"`
	Body           string       `json:"body"`
	State          string       `json:"state"` // open | closed
	Draft          bool         `json:"draft"`
	Merged         bool         `json:"merged"`
	MergeCommitSHA string       `json:"merge_commit_sha"`
	HTMLURL        string       `json:"html_url"`
	User           *gtUser      `json:"user"`
	Labels         []gtLabel    `json:"labels"`
	Reviewers      []*gtUser    `json:"requested_reviewers"`
	Assignees      []*gtUser    `json:"assignees"`
	Head           gtBranchSide `json:"head"`
	Base           gtBranchSide `json:"base"`
	UpdatedAt      time.Time    `json:"updated_at"`
}

var draftPrefixRe = regexp.MustCompile(`(?i)^\s*(?:\[wip\]|wip:)\s*`)

// withDraft sets or clears a title's draft marker. Neither API has a draft flag:
// a pull request is a draft when its title starts with "WIP:" or "[WIP]" (the
// default WORK_IN_PROGRESS_PREFIXES of both forges).
func withDraft(title string, draft bool) string {
	title = draftPrefixRe.ReplaceAllString(title, "")
	if draft {
		return "WIP: " + title
	}
	return title
}

func (m gtPR) isDraft() bool { return m.Draft || draftPrefixRe.MatchString(m.Title) }

func (m gtPR) fromFork() bool { return m.Head.RepoID != m.Base.RepoID }

func logins(us []*gtUser) []string {
	var out []string
	for _, u := range us {
		if n := u.name(); n != "" {
			out = append(out, n)
		}
	}
	return out
}

func labelNames(ls []gtLabel) []string {
	var out []string
	for _, l := range ls {
		out = append(out, l.Name)
	}
	return out
}

func (s scope) toCR(m gtPR) gp.ChangeRequest {
	cr := gp.ChangeRequest{
		Number: strconv.Itoa(m.Number), Title: m.Title, Body: m.Body, Draft: m.isDraft(),
		Author: m.User.name(), URL: s.web("/pulls/" + strconv.Itoa(m.Number)), UpdatedAt: m.UpdatedAt,
		Labels: labelNames(m.Labels), Reviewers: logins(m.Reviewers),
		Head:  gp.Branch{Ref: m.Head.branch(), SHA: m.Head.SHA, Repo: m.Head.repoName(), FromFork: m.fromFork()},
		Base:  gp.Branch{Ref: m.Base.branch(), SHA: m.Base.SHA, Repo: s.fullPath},
		State: gp.CROpen,
	}
	switch {
	case m.Merged:
		cr.State = gp.CRMerged
	case m.State == "closed":
		cr.State = gp.CRClosed
	}
	return cr
}

func (s scope) getPR(num string) (gtPR, error) {
	var m gtPR
	err := s.api.get(s.path+"/pulls/"+num, &m)
	return m, err
}

// prScope validates a pull request number and opens the repository.
func (p *gtProvider) prScope(t gp.Target, n string) (scope, string, error) {
	num, err := number(n)
	if err != nil {
		return scope{}, "", err
	}
	s, err := p.scope(t)
	return s, num, err
}

// GetChangeRequest implements gp.Provider.
func (p *gtProvider) GetChangeRequest(_ context.Context, req gp.CRRequest) (gp.ChangeRequest, error) {
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	m, err := s.getPR(num)
	if err != nil {
		return gp.ChangeRequest{}, err
	}
	return s.toCR(m), nil
}

// ── files and diffs ──────────────────────────────────────────────────────────

type gtFile struct {
	Filename  string `json:"filename"`
	Previous  string `json:"previous_filename"`
	Status    string `json:"status"` // added | deleted | changed | renamed | copied | unchanged
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

func (f gtFile) neutral() gp.ChangedFile {
	out := gp.ChangedFile{Path: f.Filename, Status: "modified", Additions: f.Additions, Deletions: f.Deletions}
	switch f.Status {
	case "added", "copied":
		out.Status = "added"
	case "deleted", "removed":
		out.Status = "removed"
	case "renamed":
		out.Status, out.OldPath = "renamed", f.Previous
	}
	return out
}

// ListChangedFiles implements gp.Provider.
func (p *gtProvider) ListChangedFiles(_ context.Context, req gp.PagedCRRequest) (gp.ChangedFilePage, error) {
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.ChangedFilePage{}, err
	}
	pg, err := pageCursor(req.Cursor)
	if err != nil {
		return gp.ChangedFilePage{}, err
	}
	var files []gtFile
	more, err := s.api.list(s.path+"/pulls/"+num+"/files", pg, pageLimit, &files)
	if err != nil {
		return gp.ChangedFilePage{}, err
	}
	out := gp.ChangedFilePage{Items: []gp.ChangedFile{}, NextCursor: nextCursor(more, pg)}
	for _, f := range files {
		out.Items = append(out.Items, f.neutral())
	}
	return out, nil
}

// splitDiff cuts a git diff into one section per file.
func splitDiff(diff string) []string {
	var out []string
	start := -1
	for i := 0; i < len(diff); {
		if strings.HasPrefix(diff[i:], "diff --git ") {
			if start >= 0 {
				out = append(out, diff[start:i])
			}
			start = i
		}
		n := strings.IndexByte(diff[i:], '\n')
		if n < 0 {
			break
		}
		i += n + 1
	}
	if start >= 0 {
		out = append(out, diff[start:])
	}
	return out
}

// gitPath undoes git's quoting and the "a/" or "b/" side prefix.
func gitPath(s, prefix string) string {
	s = strings.TrimRight(s, "\t\r")
	if strings.HasPrefix(s, `"`) {
		if u, err := strconv.Unquote(s); err == nil {
			s = u
		}
	}
	return strings.TrimPrefix(s, prefix)
}

// diffPaths returns the paths one file's section is about.
func diffPaths(section string) []string {
	var paths []string
	lines := strings.Split(section, "\n")
	for _, l := range lines[1:] {
		if strings.HasPrefix(l, "@@") {
			break
		}
		for _, m := range []struct{ head, side string }{
			{"--- ", "a/"}, {"+++ ", "b/"}, {"rename from ", ""}, {"rename to ", ""},
		} {
			if rest, ok := strings.CutPrefix(l, m.head); ok && rest != "/dev/null" {
				paths = append(paths, gitPath(rest, m.side))
			}
		}
	}
	if len(paths) > 0 {
		return paths
	}
	// No content lines (binary file, mode change): "a/P b/P" from the header.
	head := strings.TrimPrefix(lines[0], "diff --git ")
	if i := len(head) / 2; i < len(head) && head[i] == ' ' {
		return []string{gitPath(head[:i], "a/"), gitPath(head[i+1:], "b/")}
	}
	return nil
}

// GetDiff implements gp.Provider. A diff longer than MaxBytes is cut and
// flagged, never silently.
func (p *gtProvider) GetDiff(_ context.Context, req gp.DiffRequest) (gp.Diff, error) {
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.Diff{}, err
	}
	resp, err := s.api.do("GET", s.path+"/pulls/"+num+".diff", nil)
	if err != nil {
		return gp.Diff{}, err
	}
	text := resp.body
	if req.Path != "" {
		var b strings.Builder
		for _, sec := range splitDiff(text) {
			if slices.Contains(diffPaths(sec), req.Path) {
				b.WriteString(sec)
			}
		}
		if b.Len() == 0 {
			return gp.Diff{}, gp.Errorf(gp.CodeNotFound, "%s is not part of this change", clip(req.Path))
		}
		text = b.String()
	}
	cut, truncated := cutHead(text, req.MaxBytes)
	return gp.Diff{Text: cut, Truncated: truncated}, nil
}

// ── review threads ───────────────────────────────────────────────────────────

type gtReview struct {
	ID            int64     `json:"id"`
	User          *gtUser   `json:"user"`
	State         string    `json:"state"` // APPROVED | PENDING | COMMENT | REQUEST_CHANGES | REQUEST_REVIEW
	Body          string    `json:"body"`
	CommitID      string    `json:"commit_id"`
	CommentsCount int       `json:"comments_count"`
	Dismissed     bool      `json:"dismissed"`
	HTMLURL       string    `json:"html_url"`
	SubmittedAt   time.Time `json:"submitted_at"`
}

type gtReviewComment struct {
	ID          int64     `json:"id"`
	ReviewID    int64     `json:"pull_request_review_id"`
	Body        string    `json:"body"`
	User        *gtUser   `json:"user"`
	Resolver    *gtUser   `json:"resolver"`
	Path        string    `json:"path"`
	Position    int       `json:"position"`          // line in the new file, or 0
	OldPosition int       `json:"original_position"` // line in the old file, or 0
	CreatedAt   time.Time `json:"created_at"`
	HTMLURL     string    `json:"html_url"`
}

// gtThread is a review discussion. Neither API has threads: the comments on one
// line of one file, across reviews, are what the web UI shows as one.
type gtThread struct {
	root     gtReviewComment
	comments []gtReviewComment
}

func (t gtThread) id() string { return strconv.FormatInt(t.root.ID, 10) }

func loginKind(login string) gp.ActorKind {
	switch login {
	case "gitea-actions", "forgejo-actions":
		return gp.ActorBot
	}
	if strings.HasSuffix(login, "[bot]") {
		return gp.ActorBot
	}
	return gp.ActorUser
}

func (s scope) threads(num string) ([]gtThread, error) {
	reviews, _, err := listAll[gtReview](s.api, s.path+"/pulls/"+num+"/reviews")
	if err != nil {
		return nil, err
	}
	var all []gtReviewComment
	for _, r := range reviews {
		if r.State == "PENDING" || r.CommentsCount == 0 {
			continue
		}
		var cs []gtReviewComment
		if err := s.api.get(s.path+"/pulls/"+num+"/reviews/"+strconv.FormatInt(r.ID, 10)+"/comments", &cs); err != nil {
			return nil, err
		}
		for i := range cs {
			if cs[i].ReviewID == 0 {
				cs[i].ReviewID = r.ID
			}
		}
		all = append(all, cs...)
	}
	slices.SortFunc(all, func(a, b gtReviewComment) int { return int(a.ID - b.ID) })
	type place struct {
		path     string
		new, old int
	}
	at := map[place]int{}
	var out []gtThread
	for _, c := range all {
		k := place{c.Path, c.Position, c.OldPosition}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, gtThread{root: c})
		}
		out[i].comments = append(out[i].comments, c)
	}
	return out, nil
}

func (s scope) thread(num, id string) (gtThread, error) {
	missing := gp.Errorf(gp.CodeNotFound, "no review thread %q on this pull request", clip(id))
	if !allDigits(id) {
		return gtThread{}, missing
	}
	ts, err := s.threads(num)
	if err != nil {
		return gtThread{}, err
	}
	for _, t := range ts {
		// Any comment of the thread names it: a webhook may hand out a reply's id.
		for _, c := range t.comments {
			if strconv.FormatInt(c.ID, 10) == id {
				return t, nil
			}
		}
	}
	return gtThread{}, missing
}

// window returns one page of an already complete list; the cursor is an offset.
func window[T any](items []T, cursor string, size int) ([]T, string, error) {
	start := 0
	if cursor != "" {
		n, err := strconv.Atoi(cursor)
		if err != nil || n < 0 {
			return nil, "", gp.Errorf(gp.CodeValidation, "invalid cursor")
		}
		start = min(n, len(items))
	}
	end := min(start+size, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return items[start:end], next, nil
}

// ListThreads implements gp.Provider.
func (p *gtProvider) ListThreads(_ context.Context, req gp.PagedCRRequest) (gp.ThreadPage, error) {
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.ThreadPage{}, err
	}
	all, err := s.threads(num)
	if err != nil {
		return gp.ThreadPage{}, err
	}
	page, next, err := window(all, req.Cursor, threadPageSize)
	if err != nil {
		return gp.ThreadPage{}, err
	}
	out := gp.ThreadPage{Items: []gp.Thread{}, NextCursor: next}
	for _, t := range page {
		th := gp.Thread{ID: t.id(), Path: t.root.Path, Line: t.root.Position, Resolved: t.root.Resolver != nil}
		if th.Line == 0 {
			th.Line = t.root.OldPosition
		}
		for _, c := range t.comments {
			th.Comments = append(th.Comments, gp.Comment{
				ID: strconv.FormatInt(c.ID, 10), Author: c.User.name(), AuthorKind: loginKind(c.User.name()),
				Body: c.Body, URL: c.HTMLURL, CreatedAt: c.CreatedAt,
			})
		}
		out.Items = append(out.Items, th)
	}
	return out, nil
}

// verdict is the review's neutral state; ok is false for what is not a submitted
// review (an unsubmitted draft, or a mere request for one).
func (r gtReview) verdict() (state string, ok bool) {
	switch r.State {
	case "APPROVED":
		state = "approved"
	case "REQUEST_CHANGES":
		state = "changes_requested"
	case "COMMENT":
		state = "commented"
	default:
		return "", false
	}
	if r.Dismissed {
		state = "dismissed"
	}
	return state, true
}

// ListReviews implements gp.ReviewLister.
func (p *gtProvider) ListReviews(_ context.Context, req gp.PagedCRRequest) (gp.ReviewPage, error) {
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.ReviewPage{}, err
	}
	pg, err := pageCursor(req.Cursor)
	if err != nil {
		return gp.ReviewPage{}, err
	}
	var reviews []gtReview
	more, err := s.api.list(s.path+"/pulls/"+num+"/reviews", pg, pageLimit, &reviews)
	if err != nil {
		return gp.ReviewPage{}, err
	}
	out := gp.ReviewPage{Items: []gp.Review{}, NextCursor: nextCursor(more, pg)}
	for _, r := range reviews {
		state, ok := r.verdict()
		if !ok {
			continue
		}
		out.Items = append(out.Items, gp.Review{
			ID: strconv.FormatInt(r.ID, 10), Author: r.User.name(), AuthorKind: loginKind(r.User.name()),
			State: state, Body: r.Body, CommitSHA: r.CommitID, URL: r.HTMLURL, SubmittedAt: r.SubmittedAt,
		})
	}
	return out, nil
}

// ── conversation comments and issues ─────────────────────────────────────────

type gtComment struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	User      *gtUser   `json:"user"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
}

func checkSubject(k gp.SubjectKind) error {
	if k != gp.SubjectIssue && k != gp.SubjectChangeRequest {
		return gp.Errorf(gp.CodeValidation, "subject kind must be issue or change_request")
	}
	return nil
}

// ListComments implements gp.Provider. The endpoint serves issues and pull
// requests alike and returns everything at once, so pages are cut here.
func (p *gtProvider) ListComments(_ context.Context, req gp.ListCommentsRequest) (gp.CommentPage, error) {
	if err := checkSubject(req.Subject.Kind); err != nil {
		return gp.CommentPage{}, err
	}
	s, num, err := p.prScope(req.Target, req.Subject.Number)
	if err != nil {
		return gp.CommentPage{}, err
	}
	var all []gtComment
	if err := s.api.get(s.path+"/issues/"+num+"/comments", &all); err != nil {
		return gp.CommentPage{}, err
	}
	page, next, err := window(all, req.Cursor, commentPageSize)
	if err != nil {
		return gp.CommentPage{}, err
	}
	out := gp.CommentPage{Items: []gp.Comment{}, NextCursor: next}
	for _, c := range page {
		out.Items = append(out.Items, gp.Comment{
			ID: strconv.FormatInt(c.ID, 10), Author: c.User.name(), AuthorKind: loginKind(c.User.name()),
			Body: c.Body, URL: c.HTMLURL, CreatedAt: c.CreatedAt,
		})
	}
	return out, nil
}

type gtIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	User        *gtUser   `json:"user"`
	Labels      []gtLabel `json:"labels"`
	Assignees   []*gtUser `json:"assignees"`
	PullRequest *struct{} `json:"pull_request"`
}

func (s scope) toIssue(is gtIssue) gp.Issue {
	state := "open"
	if is.State == "closed" {
		state = "closed"
	}
	return gp.Issue{
		Number: strconv.Itoa(is.Number), Title: is.Title, Body: is.Body, State: state, Author: is.User.name(),
		URL: s.web("/issues/" + strconv.Itoa(is.Number)), Labels: labelNames(is.Labels), Assignees: logins(is.Assignees),
	}
}

// GetIssue implements gp.Provider.
func (p *gtProvider) GetIssue(_ context.Context, req gp.IssueRequest) (gp.Issue, error) {
	s, num, err := p.prScope(req.Target, req.Number)
	if err != nil {
		return gp.Issue{}, err
	}
	var is gtIssue
	if err := s.api.get(s.path+"/issues/"+num, &is); err != nil {
		return gp.Issue{}, err
	}
	if is.PullRequest != nil {
		return gp.Issue{}, gp.Errorf(gp.CodeNotFound, "#%s is a pull request, not an issue", num)
	}
	return s.toIssue(is), nil
}

// ListIssues implements gp.IssueLister.
func (p *gtProvider) ListIssues(_ context.Context, req gp.ListIssuesRequest) (gp.IssuePage, error) {
	state := req.State
	switch state {
	case "":
		state = "open"
	case "open", "closed", "all":
	default:
		return gp.IssuePage{}, gp.Errorf(gp.CodeValidation, "invalid issue state")
	}
	pg, err := pageCursor(req.Cursor)
	if err != nil {
		return gp.IssuePage{}, err
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.IssuePage{}, err
	}
	var issues []gtIssue
	more, err := s.api.list(s.path+"/issues?type=issues&state="+state, pg, pageLimit, &issues)
	if err != nil {
		return gp.IssuePage{}, err
	}
	out := gp.IssuePage{Items: make([]gp.Issue, 0, len(issues)), NextCursor: nextCursor(more, pg)}
	for _, is := range issues {
		if is.PullRequest == nil {
			out.Items = append(out.Items, s.toIssue(is))
		}
	}
	return out, nil
}

// ── checks ───────────────────────────────────────────────────────────────────

type gtStatus struct {
	Status      string `json:"status"` // pending | success | error | failure | warning | skipped
	Context     string `json:"context"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
}

func checkStateOf(status string) gp.CheckState {
	switch status {
	case "success":
		return gp.CheckSuccess
	case "failure", "error":
		return gp.CheckFailure
	case "warning", "skipped":
		return gp.CheckSkipped
	}
	return gp.CheckPending
}

var actionsURLRe = regexp.MustCompile(`/actions/runs/([0-9]+)/jobs/([0-9]+)`)

// actionsJob recognises the target URL of an Actions job's status in this
// repository. What the two numbers are depends on the server (see resolveJob).
func (s scope) actionsJob(target string) (run, job string, ok bool) {
	u, err := url.Parse(target)
	if err != nil || (u.Host != "" && !strings.EqualFold(u.Host, s.rec.Host)) {
		return "", "", false
	}
	if !strings.Contains(strings.ToLower(u.Path), "/"+strings.ToLower(s.fullPath)+"/actions/") {
		return "", "", false
	}
	m := actionsURLRe.FindStringSubmatch(u.Path)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

func (s scope) statuses(ref string) ([]gtStatus, error) {
	var out []gtStatus
	for pg := 1; pg <= maxPages; pg++ {
		var page struct {
			Statuses []gtStatus `json:"statuses"`
		}
		resp, err := s.api.do("GET", paged(s.path+"/commits/"+pathPart(ref)+"/status", pg, pageLimit), nil)
		if err != nil {
			return nil, err
		}
		if err := decodeInto(resp.body, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Statuses...)
		// "total_count" in the body only counts the page; the header has the
		// real total.
		total, err := strconv.Atoi(headerOf(resp.headers, "x-total-count"))
		if len(page.Statuses) == 0 || (err == nil && len(out) >= total) || (err != nil && len(page.Statuses) < pageLimit) {
			break
		}
	}
	return out, nil
}

func (s scope) checkOf(st gtStatus) gp.Check {
	c := gp.Check{ID: "status:" + st.Context, Name: st.Context, State: checkStateOf(st.Status), URL: st.TargetURL, Summary: st.Description}
	if run, job, ok := s.actionsJob(st.TargetURL); ok {
		c.ID = "job:" + run + ":" + job
	}
	if strings.HasPrefix(c.URL, "/") {
		c.URL = "https://" + s.rec.Host + c.URL
	}
	return c
}

// GetChecks implements gp.Provider: the latest commit status of each context,
// which covers Actions jobs and external CI. Ids are "job:<run>:<job>" for
// Actions and "status:<context>" otherwise.
func (p *gtProvider) GetChecks(_ context.Context, req gp.ChecksRequest) ([]gp.Check, error) {
	if blank(req.Ref) {
		return nil, gp.Errorf(gp.CodeValidation, "ref is required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return nil, err
	}
	sts, err := s.statuses(req.Ref)
	if err != nil {
		return nil, err
	}
	out := []gp.Check{}
	for _, st := range sts {
		out = append(out, s.checkOf(st))
	}
	return out, nil
}

// actionJob is a job of an Actions run, resolved to the ids the API takes.
type actionJob struct {
	flavor flavor
	runID  string
	jobID  string
}

func parseJobID(checkID string) (run, job string, ok bool) {
	rest, ok := strings.CutPrefix(checkID, "job:")
	if !ok {
		return "", "", false
	}
	run, job, ok = strings.Cut(rest, ":")
	return run, job, ok && allDigits(run) && allDigits(job)
}

// resolveJob turns the numbers of an Actions job URL into API ids. Gitea 1.26
// and later put the run id and job id there; Forgejo puts the run's number in
// the repository and the job's position in the run.
func (s scope) resolveJob(run, job string) (actionJob, error) {
	f, err := s.api.flavor()
	if err != nil {
		return actionJob{}, err
	}
	switch {
	case f.giteaAtLeast(1, 26):
		var got struct {
			RunID int64 `json:"run_id"`
		}
		if err := s.api.get(s.path+"/actions/jobs/"+job, &got); err != nil {
			return actionJob{}, err
		}
		if strconv.FormatInt(got.RunID, 10) != run {
			return actionJob{}, gp.Errorf(gp.CodeNotFound, "that job is no longer available")
		}
		return actionJob{flavor: f, runID: run, jobID: job}, nil
	case f.forgejo && f.major >= 17:
		var runs struct {
			Runs []struct {
				ID int64 `json:"id"`
			} `json:"workflow_runs"`
		}
		if err := s.api.get(s.path+"/actions/runs?run_number="+run, &runs); err != nil {
			return actionJob{}, err
		}
		if len(runs.Runs) != 1 {
			return actionJob{}, gp.Errorf(gp.CodeNotFound, "Actions run %s was not found", run)
		}
		runID := strconv.FormatInt(runs.Runs[0].ID, 10)
		var jobs []struct {
			ID int64 `json:"id"`
		}
		if err := s.api.get(s.path+"/actions/runs/"+runID+"/jobs", &jobs); err != nil {
			return actionJob{}, err
		}
		slices.SortFunc(jobs, func(a, b struct {
			ID int64 `json:"id"`
		}) int {
			return int(a.ID - b.ID)
		})
		i, err := strconv.Atoi(job)
		if err != nil || i >= len(jobs) {
			return actionJob{}, gp.Errorf(gp.CodeNotFound, "Actions job %s was not found in run %s", job, run)
		}
		return actionJob{flavor: f, runID: runID, jobID: strconv.FormatInt(jobs[i].ID, 10)}, nil
	}
	return actionJob{}, gp.Errorf(gp.CodeUnsupported, "%s does not offer job logs or re-runs over its API: it needs Gitea 1.26 or Forgejo 17", f)
}

// GetCheckLogs implements gp.Provider: the log of an Actions job.
func (p *gtProvider) GetCheckLogs(_ context.Context, req gp.CheckLogsRequest) (gp.Logs, error) {
	run, job, ok := parseJobID(req.CheckID)
	if !ok {
		return gp.Logs{}, gp.Errorf(gp.CodeNotFound, "no logs for check %q: only Actions jobs have them", clip(req.CheckID))
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.Logs{}, err
	}
	j, err := s.resolveJob(run, job)
	if err != nil {
		return gp.Logs{}, err
	}
	resp, err := s.api.do("GET", s.path+"/actions/jobs/"+j.jobID+"/logs", nil)
	if err != nil {
		return gp.Logs{}, err
	}
	text := strings.ReplaceAll(ansiRe.ReplaceAllString(resp.body, ""), "\r", "")
	if blank(text) {
		return gp.Logs{}, gp.Errorf(gp.CodeNotFound, "this job produced no log output")
	}
	limit := req.TailBytes
	if limit <= 0 {
		limit = defaultLogBytes
	}
	cut, truncated := cutTail(text, limit)
	return gp.Logs{Text: cut, Truncated: truncated}, nil
}

var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")

// ── files ────────────────────────────────────────────────────────────────────

// GetFile implements gp.FileReader.
func (p *gtProvider) GetFile(_ context.Context, req gp.FileRequest) (gp.File, error) {
	path := strings.Trim(req.Path, "/")
	if path == "" || slices.Contains(strings.Split(path, "/"), "..") {
		return gp.File{}, gp.Errorf(gp.CodeValidation, "a file path is required")
	}
	s, err := p.scope(req.Target)
	if err != nil {
		return gp.File{}, err
	}
	q := ""
	if ref := strings.TrimSpace(req.Ref); ref != "" {
		q = "?ref=" + url.QueryEscape(ref)
	}
	resp, err := s.api.do("GET", s.path+"/contents/"+filePath(path)+q, nil)
	if err != nil {
		return gp.File{}, err
	}
	// A directory answers with a list.
	if strings.HasPrefix(strings.TrimSpace(resp.body), "[") {
		return gp.File{}, gp.Errorf(gp.CodeValidation, "%s is a directory", clip(path))
	}
	var f struct {
		Type     string `json:"type"`
		SHA      string `json:"sha"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
	}
	if err := decodeInto(resp.body, &f); err != nil {
		return gp.File{}, err
	}
	if f.Type != "file" || f.Encoding != "base64" {
		return gp.File{}, gp.Errorf(gp.CodeValidation, "%s is not a regular file, or is too large to read this way", clip(path))
	}
	content, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(f.Content))
	if err != nil {
		return gp.File{}, gp.Errorf(gp.CodeInternal, "the server returned an unreadable file")
	}
	out := gp.File{Path: path, SHA: f.SHA, Content: content}
	if req.MaxBytes > 0 && len(content) > req.MaxBytes {
		out.Content, out.Truncated = content[:req.MaxBytes], true
	}
	return out, nil
}
