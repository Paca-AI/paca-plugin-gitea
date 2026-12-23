package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	// runStatusPrefix is how core titles the commit status it posts for an agent
	// run; reading those back as CI would make a failed run start another.
	runStatusPrefix = "Paca / "
	zeroSHA         = "0000000000000000000000000000000000000000"
	// timelineBatch is how close together timeline entries are written by one
	// action (several labels picked at once).
	timelineBatch = 2 * time.Second
)

// header returns the first of the named request headers (keys are lower-cased).
func header(req gp.WebhookRequest, names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(req.Headers[n]); v != "" {
			return v
		}
	}
	return ""
}

// VerifyAndParseWebhook implements gp.Provider. It is the only place the two
// forges' webhook formats live: it checks the delivery against the identity's
// webhook secret and turns it into zero or more normalized events. What Paca has
// no use for, or cannot be told from the payload, is dropped, not guessed at.
func (p *gtProvider) VerifyAndParseWebhook(_ context.Context, req gp.WebhookRequest) ([]gp.Event, error) {
	rec, err := p.loadIdentity(req.Identity.ID)
	if err != nil {
		return nil, err
	}
	sig := header(req, "x-gitea-signature", "x-forgejo-signature", "x-hub-signature-256")
	if !verifySignature(req.Body, rec.WebhookSecret, sig) {
		return nil, gp.Errorf(gp.CodeInvalidSignature, "webhook signature does not match")
	}
	// The "event type" header is the precise one: "X-Gitea-Event" folds review
	// comments and label changes into their parent event.
	event := header(req, "x-forgejo-event-type", "x-gitea-event-type", "x-forgejo-event", "x-gitea-event")
	d := &delivery{p: p, rec: rec, event: event, base: header(req, "x-forgejo-delivery", "x-gitea-delivery")}
	if d.base == "" {
		sum := sha256.Sum256(req.Body)
		d.base = hex.EncodeToString(sum[:16])
	}
	var h payload
	if err := json.Unmarshal(req.Body, &h); err != nil {
		return nil, gp.Errorf(gp.CodeValidation, "webhook payload is not valid JSON (the webhook's content type must be application/json)")
	}
	switch {
	case event == "push":
		return d.push(h), nil
	case event == "delete":
		return d.delete(h), nil
	case event == "status":
		return d.status(req.Body)
	case event == "action_run_failure" || event == "action_run_success":
		return d.actionRun(h), nil
	case event == "issue_comment" || event == "pull_request_comment":
		return d.comment(h), nil
	case strings.HasPrefix(event, "pull_request_review_") && event != "pull_request_review_request":
		return d.review(h), nil
	case strings.HasPrefix(event, "pull_request"):
		return d.pullRequest(h), nil
	case strings.HasPrefix(event, "issue"):
		return d.issue(h), nil
	}
	return nil, nil // releases, wiki pages, … are not used
}

// delivery turns the payloads of one identity's webhook into events.
type delivery struct {
	p     *gtProvider
	rec   identityRecord
	event string
	base  string
}

type hookRepo struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
}

type hookChange struct {
	From string `json:"from"`
}

// payload is the union of the fields the webhook payloads are read for.
type payload struct {
	Action     string    `json:"action"`
	Repository *hookRepo `json:"repository"`
	Sender     *gtUser   `json:"sender"`

	// push and delete
	Ref     string `json:"ref"`
	RefType string `json:"ref_type"`
	Before  string `json:"before"`
	After   string `json:"after"`

	Issue             *hookSubject `json:"issue"`
	PullRequest       *gtPR        `json:"pull_request"`
	Comment           *gtComment   `json:"comment"`
	IsPull            bool         `json:"is_pull"`
	RequestedReviewer *gtUser      `json:"requested_reviewer"`
	Changes           *struct {
		Title *hookChange `json:"title"`
	} `json:"changes"`
	Review *struct {
		Type    string `json:"type"`
		Content string `json:"content"`
	} `json:"review"`

	// Forgejo's Actions events
	Run *struct {
		ID          int64     `json:"id"`
		Title       string    `json:"title"`
		Repository  *hookRepo `json:"repository"`
		WorkflowID  string    `json:"workflow_id"`
		CommitSHA   string    `json:"commit_sha"`
		IndexInRepo int64     `json:"index_in_repo"`
	} `json:"run"`
}

type hookSubject struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	User      *gtUser   `json:"user"`
	Labels    []gtLabel `json:"labels"`
	Assignees []*gtUser `json:"assignees"`
	UpdatedAt time.Time `json:"updated_at"`
}

// repo builds the repository reference from the identity's host: the payload's
// URLs follow the server's configured ROOT_URL, which may be anything.
func (d *delivery) repo(r *hookRepo) gp.RepoRef {
	return gp.RepoRef{
		Host: d.rec.Host, FullPath: r.FullName, ExternalID: strconv.FormatInt(r.ID, 10),
		DefaultBranch: r.DefaultBranch, CloneURL: webURL(d.rec.Host, r.FullName, ".git"),
	}
}

func (d *delivery) isMe(login string) bool {
	return login != "" && strings.EqualFold(login, d.rec.Username)
}

// start builds the part of an event every kind shares; ok is false when the
// delivery names no repository or no actor.
func (d *delivery) start(r *hookRepo, login string) (gp.Event, bool) {
	if r == nil || login == "" {
		return gp.Event{}, false
	}
	if _, _, ok := splitFullPath(r.FullName); !ok {
		return gp.Event{}, false
	}
	kind := loginKind(login)
	if d.isMe(login) {
		kind = gp.ActorBot
	}
	return gp.Event{Repo: d.repo(r), Actor: gp.Actor{Login: login, Kind: kind}, RawRef: d.base}, true
}

// finish gives an event its deterministic id: the delivery's id, the event
// kind and whatever tells apart the events one delivery can produce.
func (d *delivery) finish(ev gp.Event, parts ...string) gp.Event {
	ev.ID = d.base + ":" + strings.Join(append([]string{string(ev.Kind)}, parts...), ":")
	return ev
}

func (d *delivery) mention(text string) []gp.Addressed {
	if mentionsHandle(text, d.rec.Username) {
		return []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaMention}}
	}
	return nil
}

// mentionsHandle reports whether text @-mentions handle. An e-mail address or a
// longer handle sharing the prefix is not a mention; names may hold dots and
// dashes, so a trailing dot ends a sentence but "@bot.name" is another user.
func mentionsHandle(text, handle string) bool {
	if handle == "" {
		return false
	}
	re := regexp.MustCompile(`(?i)(?:^|[^\w@])@` + regexp.QuoteMeta(handle) + `(?:$|[^\w.-]|\.(?:$|[^\w.-]))`)
	return re.MatchString(text)
}

func (d *delivery) scope(fullPath string) (scope, bool) {
	path, err := repoPath(fullPath)
	if err != nil {
		return scope{}, false
	}
	return scope{rec: d.rec, api: d.rec.api(), path: path, fullPath: fullPath}, true
}

// ── pull requests ────────────────────────────────────────────────────────────

func (d *delivery) prSubject(repo string, m *gtPR) *gp.EventSubject {
	return &gp.EventSubject{
		Kind: gp.SubjectChangeRequest, Number: strconv.Itoa(m.Number), Base: m.Base.branch(),
		Draft: m.isDraft(), Author: m.User.name(),
		URL:  webURL(d.rec.Host, repo, "/pulls/"+strconv.Itoa(m.Number)),
		Head: &gp.Branch{Ref: m.Head.branch(), SHA: m.Head.SHA, Repo: m.Head.repoName(), FromFork: m.fromFork()},
	}
}

func (d *delivery) pullRequest(h payload) []gp.Event {
	m := h.PullRequest
	base, ok := d.start(h.Repository, h.Sender.name())
	if !ok || m == nil || m.Number == 0 {
		return nil
	}
	base.Subject = d.prSubject(h.Repository.FullName, m)
	var out []gp.Event
	emit := func(action string, addressed []gp.Addressed, parts ...string) {
		ev := base
		ev.Kind, ev.Action, ev.Text, ev.Addressed = gp.EventChangeRequest, action, m.Title, addressed
		out = append(out, d.finish(ev, append([]string{action}, parts...)...))
	}
	switch h.Action {
	case "opened":
		// Labels, assignees and review requests present at creation arrive as
		// deliveries of their own.
		emit("opened", d.mention(m.Title+"\n"+m.Body))
	case "reopened":
		emit("reopened", nil)
	case "closed":
		if m.Merged {
			emit("merged", nil)
		} else {
			emit("closed", nil)
		}
	case "synchronized":
		emit("synchronized", nil, m.Head.SHA)
	case "edited":
		if h.Changes != nil && h.Changes.Title != nil {
			was, is := draftPrefixRe.MatchString(h.Changes.Title.From), m.isDraft()
			if was && !is {
				emit("ready", nil)
			} else if !was && is {
				emit("draft", nil)
			}
		}
		emit("edited", nil)
	case "review_requested":
		if d.isMe(h.RequestedReviewer.name()) {
			ev := base
			ev.Kind, ev.Action, ev.Text = gp.EventReviewRequest, "requested", m.Title
			ev.Addressed = []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaReviewRequest}}
			out = append(out, d.finish(ev, "requested"))
		}
	case "assigned":
		out = d.assigned(base, h.Repository.FullName, m.Number, m.Assignees, m.UpdatedAt, m.Title)
	case "label_updated":
		out = d.labeled(base, h.Repository.FullName, m.Number, m.UpdatedAt)
	}
	return out
}

// ── issues ───────────────────────────────────────────────────────────────────

func (d *delivery) issueSubject(repo string, is *hookSubject, pull bool) *gp.EventSubject {
	kind, seg := gp.SubjectIssue, "/issues/"
	if pull {
		kind, seg = gp.SubjectChangeRequest, "/pulls/"
	}
	n := strconv.Itoa(is.Number)
	return &gp.EventSubject{Kind: kind, Number: n, Author: is.User.name(), URL: webURL(d.rec.Host, repo, seg+n)}
}

func (d *delivery) issue(h payload) []gp.Event {
	is := h.Issue
	base, ok := d.start(h.Repository, h.Sender.name())
	if !ok || is == nil || is.Number == 0 {
		return nil
	}
	base.Subject = d.issueSubject(h.Repository.FullName, is, false)
	text := strings.TrimSpace(is.Title + "\n\n" + is.Body)
	switch h.Action {
	case "opened":
		// The issue body is the first message of the thread: a comment with no
		// comment id, which is how core tells an issue was opened.
		ev := base
		ev.Kind, ev.Action, ev.Text, ev.Addressed = gp.EventComment, "created", text, d.mention(text)
		return []gp.Event{d.finish(ev, "created")}
	case "assigned":
		return d.assigned(base, h.Repository.FullName, is.Number, is.Assignees, is.UpdatedAt, text)
	case "label_updated":
		return d.labeled(base, h.Repository.FullName, is.Number, is.UpdatedAt)
	}
	return nil
}

// ── labels and assignments ───────────────────────────────────────────────────

type gtTimeline struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	Body      string    `json:"body"` // for labels: "1" added, "" removed
	Label     *gtLabel  `json:"label"`
	User      *gtUser   `json:"user"`
	Assignee  *gtUser   `json:"assignee"`
	Removed   bool      `json:"removed_assignee"`
	CreatedAt time.Time `json:"created_at"`
}

// latest returns the sender's entries of one type that the change behind this
// delivery wrote: the newest one and those written together with it. The
// payloads carry only the current labels and assignees, not what changed.
func (d *delivery) latest(repo string, num int, updated time.Time, kind, sender string) []gtTimeline {
	s, ok := d.scope(repo)
	if !ok {
		return nil
	}
	path := s.path + "/issues/" + strconv.Itoa(num) + "/timeline"
	if !updated.IsZero() {
		path += "?since=" + url.QueryEscape(updated.Add(-time.Minute).UTC().Format(time.RFC3339))
	}
	all, _, err := listAll[gtTimeline](s.api, path)
	if err != nil {
		d.p.warn("gitea: could not read the timeline, so a " + kind + " change was dropped: " + err.Error())
		return nil
	}
	mine := slices.DeleteFunc(all, func(e gtTimeline) bool {
		return e.Type != kind || !strings.EqualFold(e.User.name(), sender)
	})
	var newest time.Time
	for _, e := range mine {
		if e.CreatedAt.After(newest) {
			newest = e.CreatedAt
		}
	}
	return slices.DeleteFunc(mine, func(e gtTimeline) bool { return newest.Sub(e.CreatedAt) > timelineBatch })
}

func (d *delivery) labeled(base gp.Event, repo string, num int, updated time.Time) []gp.Event {
	var out []gp.Event
	for _, e := range d.latest(repo, num, updated, "label", base.Actor.Login) {
		if e.Body != "1" || e.Label == nil {
			continue
		}
		ev := base
		ev.Kind, ev.Action, ev.Label = gp.EventLabel, "labeled", e.Label.Name
		out = append(out, d.finish(ev, "labeled", e.Label.Name))
	}
	return out
}

// assigned reports an assignment of the identity itself. The payload lists all
// current assignees, so with more than one the timeline says who was added.
func (d *delivery) assigned(base gp.Event, repo string, num int, assignees []*gtUser, updated time.Time, text string) []gp.Event {
	if !slices.ContainsFunc(assignees, func(u *gtUser) bool { return d.isMe(u.name()) }) {
		return nil
	}
	ev := base
	ev.Kind, ev.Action, ev.Text = gp.EventAssignment, "assigned", text
	ev.Addressed = []gp.Addressed{{IdentityID: d.rec.ID, Via: gp.ViaAssignment}}
	if len(assignees) == 1 {
		return []gp.Event{d.finish(ev, "assigned")}
	}
	for _, e := range d.latest(repo, num, updated, "assignees", base.Actor.Login) {
		if !e.Removed && d.isMe(e.Assignee.name()) {
			ev = d.finish(ev, "assigned")
			// Keyed by the timeline entry: assigning several people at once
			// sends one delivery each, all showing this same entry.
			ev.ID = "assignment:" + d.rec.ID + ":" + strconv.FormatInt(e.ID, 10)
			return []gp.Event{ev}
		}
	}
	return nil
}

// ── comments and reviews ─────────────────────────────────────────────────────

func (d *delivery) comment(h payload) []gp.Event {
	c := h.Comment
	ev, ok := d.start(h.Repository, h.Sender.name())
	action := map[string]string{"created": "created", "edited": "edited"}[h.Action]
	if !ok || action == "" || c == nil || c.ID == 0 || blank(c.Body) {
		return nil
	}
	switch {
	case h.PullRequest != nil && h.PullRequest.Number != 0:
		ev.Subject = d.prSubject(h.Repository.FullName, h.PullRequest)
	case h.Issue != nil && h.Issue.Number != 0:
		ev.Subject = d.issueSubject(h.Repository.FullName, h.Issue, h.IsPull)
	default:
		return nil
	}
	ev.Kind, ev.Action, ev.Text = gp.EventComment, action, c.Body
	ev.Location = &gp.Location{CommentID: strconv.FormatInt(c.ID, 10)}
	if action == "created" {
		ev.Addressed = d.mention(c.Body)
	}
	return []gp.Event{d.finish(ev, action, strconv.FormatInt(c.ID, 10))}
}

// review reports a submitted review. The payload carries neither the review's id,
// the commit it was written against nor its inline comments, so the review is
// read back: for the commit, and so that a mention inside an inline comment is
// not lost. A failed read-back still reports the review, without them.
func (d *delivery) review(h payload) []gp.Event {
	m := h.PullRequest
	base, ok := d.start(h.Repository, h.Sender.name())
	if !ok || h.Action != "reviewed" || h.Review == nil || m == nil || m.Number == 0 {
		return nil
	}
	state := reviewState(h.Review.Type)
	if state == "" {
		return nil
	}
	base.Subject = d.prSubject(h.Repository.FullName, m)
	num := strconv.Itoa(m.Number)
	s, found, ok := d.findReview(h.Repository.FullName, num, base.Actor.Login, state, h.Review.Content)
	ev := base
	ev.Kind, ev.Action, ev.Text = gp.EventReview, "submitted", h.Review.Content
	ev.ReviewState, ev.ReviewCommitSHA = state, found.CommitID
	ev.Addressed = d.mention(h.Review.Content)
	out := []gp.Event{d.finish(ev, "submitted")}
	if !ok || found.CommentsCount == 0 {
		return out
	}
	threads, err := s.threads(num)
	if err != nil {
		d.p.warn("gitea: could not read a review's comments: " + err.Error())
		return out
	}
	for _, t := range threads {
		for _, c := range t.comments {
			if c.ReviewID != found.ID {
				continue
			}
			e := base
			e.Kind, e.Action, e.Text = gp.EventComment, "created", c.Body
			id := strconv.FormatInt(c.ID, 10)
			e.Location = &gp.Location{Path: c.Path, Line: c.Position, ThreadID: t.id(), CommentID: id}
			if e.Location.Line == 0 {
				e.Location.Line = c.OldPosition
			}
			e.Addressed = d.mention(c.Body)
			out = append(out, d.finish(e, "created", id))
		}
	}
	return out
}

// reviewState maps the payload's review type onto the neutral verdict, or ""
// for a type that is not a submitted review.
func reviewState(kind string) string {
	switch {
	case strings.HasSuffix(kind, "approved"):
		return "approved"
	case strings.HasSuffix(kind, "rejected"):
		return "changes_requested"
	case strings.HasSuffix(kind, "comment"):
		return "commented"
	}
	return ""
}

// findReview reads back the review a delivery is about: the sender's newest one
// with that verdict and body.
func (d *delivery) findReview(repo, num, sender, state, content string) (s scope, found gtReview, ok bool) {
	s, ok = d.scope(repo)
	if !ok {
		return s, found, false
	}
	reviews, _, err := listAll[gtReview](s.api, s.path+"/pulls/"+num+"/reviews")
	if err != nil {
		d.p.warn("gitea: could not read a review back: " + err.Error())
		return s, found, false
	}
	for _, r := range reviews {
		// A review dismissed since keeps the verdict it was submitted with here.
		r.Dismissed = false
		got, submitted := r.verdict()
		if submitted && got == state && r.ID > found.ID && r.Body == content && strings.EqualFold(r.User.name(), sender) {
			found = r
		}
	}
	return s, found, found.ID != 0
}

// ── CI ───────────────────────────────────────────────────────────────────────

// maxOpenPRPages bounds the search for a commit's pull request, newest activity
// first: a commit CI has just run on belongs to a recently updated one.
const maxOpenPRPages = 5

// subjectOfCommit finds the open pull request a commit is the head of, so that a
// CI failure can reach whoever opened it. Best effort: none is a normal answer.
// (GET /commits/{sha}/pull only answers for merged pull requests.)
func (d *delivery) subjectOfCommit(repo, sha string) *gp.EventSubject {
	s, ok := d.scope(repo)
	if !ok || sha == "" {
		return nil
	}
	for pg := 1; pg <= maxOpenPRPages; pg++ {
		var open []gtPR
		more, err := s.api.list(s.path+"/pulls?state=open&sort=recentupdate", pg, pageLimit, &open)
		if err != nil {
			d.p.warn("gitea: could not find the pull request of a commit: " + err.Error())
			return nil
		}
		for i := range open {
			if strings.EqualFold(open[i].Head.SHA, sha) {
				return d.prSubject(repo, &open[i])
			}
		}
		if !more {
			break
		}
	}
	return nil
}

func (d *delivery) check(ev gp.Event, repo, name, conclusion, runID, sha string) []gp.Event {
	ev.Kind, ev.Action = gp.EventCheck, "completed"
	ev.Check = &gp.CheckInfo{Name: name, Conclusion: conclusion, RunID: runID, SHA: sha}
	if conclusion == "failure" {
		ev.Subject = d.subjectOfCommit(repo, sha)
	}
	return []gp.Event{d.finish(ev, name, conclusion)}
}

// status handles Gitea's commit statuses, which Actions jobs and external CI
// both report through.
func (d *delivery) status(body []byte) ([]gp.Event, error) {
	var h struct {
		SHA         string    `json:"sha"`
		State       string    `json:"state"`
		Context     string    `json:"context"`
		TargetURL   string    `json:"target_url"`
		Repository  *hookRepo `json:"repository"`
		Sender      *gtUser   `json:"sender"`
		Description string    `json:"description"`
	}
	if err := json.Unmarshal(body, &h); err != nil {
		return nil, gp.Errorf(gp.CodeValidation, "webhook payload is not a valid status event")
	}
	conclusion := map[string]string{"success": "success", "failure": "failure", "error": "failure", "warning": "skipped"}[h.State]
	login := firstNonEmpty(h.Sender.name(), "gitea")
	// Our own statuses are not CI, and neither is a pending one.
	if conclusion == "" || h.Context == "" || strings.HasPrefix(h.Context, runStatusPrefix) || d.isMe(login) {
		return nil, nil
	}
	ev, ok := d.start(h.Repository, login)
	if !ok {
		return nil, nil
	}
	runID := ""
	if s, ok := d.scope(h.Repository.FullName); ok {
		runID, _, _ = s.actionsJob(h.TargetURL)
	}
	return d.check(ev, h.Repository.FullName, h.Context, conclusion, runID, h.SHA), nil
}

// actionRun handles Forgejo's Actions results: Forgejo has no status webhook.
func (d *delivery) actionRun(h payload) []gp.Event {
	run := h.Run
	conclusion := map[string]string{"failure": "failure", "success": "success"}[h.Action]
	if run == nil || conclusion == "" {
		return nil
	}
	// The actor is CI itself, not whoever pushed: that may be the identity.
	ev, ok := d.start(run.Repository, "forgejo-actions")
	if !ok {
		return nil
	}
	name := firstNonEmpty(run.WorkflowID, run.Title, "actions")
	return d.check(ev, run.Repository.FullName, name, conclusion, strconv.FormatInt(run.IndexInRepo, 10), run.CommitSHA)
}

// ── branches ─────────────────────────────────────────────────────────────────

func (d *delivery) push(h payload) []gp.Event {
	branch, ok := strings.CutPrefix(h.Ref, "refs/heads/")
	// A deletion is reported by the delete event.
	if !ok || branch == "" || h.After == zeroSHA {
		return nil
	}
	ev, ok := d.start(h.Repository, h.Sender.name())
	if !ok {
		return nil
	}
	created := h.Before == zeroSHA
	ev.Kind, ev.Action = gp.EventPush, "pushed"
	if created {
		ev.Action = "created"
	}
	ev.Push = &gp.PushInfo{Ref: branch, SHA: h.After, Created: created}
	return []gp.Event{d.finish(ev, h.After)}
}

func (d *delivery) delete(h payload) []gp.Event {
	branch := strings.TrimPrefix(h.Ref, "refs/heads/")
	ev, ok := d.start(h.Repository, h.Sender.name())
	if !ok || h.RefType != "branch" || branch == "" {
		return nil
	}
	ev.Kind, ev.Action = gp.EventPush, "deleted"
	ev.Push = &gp.PushInfo{Ref: branch, Deleted: true}
	return []gp.Event{d.finish(ev, branch)}
}
