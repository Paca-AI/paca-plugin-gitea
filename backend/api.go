package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

// gtAPI is one authenticated view of an instance's REST API v1, which Gitea and
// Forgejo share. Every failure comes back as a *gp.Error; the forge's wording is
// kept short and never carries credentials.
type gtAPI struct {
	host  string
	token string
}

const (
	maxErrorMessage = 200
	// pageLimit is the default MAX_RESPONSE_ITEMS of both forges: a larger
	// "limit" is silently cut to it.
	pageLimit = 50
	maxPages  = 20
)

// response is what a successful call returned.
type response struct {
	body    string
	headers map[string]string
}

func (a *gtAPI) do(method, path string, body any) (response, error) {
	_, resp, err := a.doRaw(method, path, body)
	return resp, err
}

func (a *gtAPI) doRaw(method, path string, body any) (int, response, error) {
	h := map[string]string{"Accept": "application/json"}
	if a.token != "" {
		h["Authorization"] = "token " + a.token
	}
	payload := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, response{}, gp.Errorf(gp.CodeInternal, "could not encode request")
		}
		payload = string(b)
		h["Content-Type"] = "application/json"
	}
	resp, err := fetch(method, "https://"+a.host+apiPrefix+path, h, payload)
	if err != nil {
		return 0, response{}, gp.Errorf(gp.CodeTransient, "%s is unreachable", a.host)
	}
	out := response{body: resp.Body, headers: resp.Headers}
	// A redirect the host did not follow (a renamed repository) is no answer.
	if resp.Status >= 300 && resp.Status < 400 {
		return resp.Status, out, gp.Errorf(gp.CodeNotFound, "the repository has moved: link it again under its new name")
	}
	if resp.Status >= 400 {
		return resp.Status, out, mapError(resp.Status, resp.Body, resp.Headers)
	}
	return resp.Status, out, nil
}

func (a *gtAPI) get(path string, out any) error {
	resp, err := a.do("GET", path, nil)
	if err != nil {
		return err
	}
	return decodeInto(resp.body, out)
}

func (a *gtAPI) send(method, path string, body, out any) error {
	resp, err := a.do(method, path, body)
	if err != nil {
		return err
	}
	if out == nil || strings.TrimSpace(resp.body) == "" {
		return nil
	}
	return decodeInto(resp.body, out)
}

// list fetches one page of a list endpoint into out and reports whether more
// pages follow. limit must not exceed pageLimit.
func (a *gtAPI) list(path string, page, limit int, out any) (bool, error) {
	resp, err := a.do("GET", paged(path, page, limit), nil)
	if err != nil {
		return false, err
	}
	if err := decodeInto(resp.body, out); err != nil {
		return false, err
	}
	// The Link header is exact even when the server caps the page size lower
	// than asked; without it, a full page means there may be more.
	if link := headerOf(resp.headers, "link"); link != "" {
		return strings.Contains(link, `rel="next"`), nil
	}
	var items []json.RawMessage
	_ = json.Unmarshal([]byte(resp.body), &items)
	return len(items) >= limit, nil
}

// listAll reads every page of a list endpoint (up to maxPages); more reports
// that the cap was reached with pages left.
func listAll[T any](a *gtAPI, path string) (out []T, more bool, err error) {
	for pg := 1; pg <= maxPages; pg++ {
		var batch []T
		more, err = a.list(path, pg, pageLimit, &batch)
		if err != nil {
			return nil, false, err
		}
		out = append(out, batch...)
		if !more || len(batch) == 0 {
			return out, false, nil
		}
	}
	return out, more, nil
}

func paged(path string, page, limit int) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "limit=" + strconv.Itoa(limit) + "&page=" + strconv.Itoa(page)
}

func decodeInto(text string, out any) error {
	if out == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return gp.Errorf(gp.CodeInternal, "the server returned an unreadable response")
	}
	return nil
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorMessage {
		cut, _ := cutHead(s, maxErrorMessage)
		return cut + "…"
	}
	return s
}

func errorMessage(body string) string {
	var eb struct {
		Message string `json:"message"`
	}
	if json.Unmarshal([]byte(body), &eb) != nil {
		return ""
	}
	return eb.Message
}

// mapError classifies a failed REST call onto the SPI's error set.
func mapError(status int, body string, headers map[string]string) error {
	msg := clip(errorMessage(body))
	if msg == "" {
		msg = fmt.Sprintf("the server answered HTTP %d", status)
	}
	lower := strings.ToLower(msg)
	switch {
	case status == 429:
		e := gp.Errorf(gp.CodeRateLimited, "the server is rate limiting this identity")
		if n, err := strconv.Atoi(headerOf(headers, "retry-after")); err == nil && n > 0 {
			e.RetryAfterSeconds = n
		}
		return e
	case status == 401:
		return gp.Errorf(gp.CodeForbidden, "the server rejected the identity's token")
	case status == 403:
		return gp.Errorf(gp.CodeForbidden, "%s", msg)
	case status == 404:
		return gp.Errorf(gp.CodeNotFound, "%s", msg)
	case status == 405 || status == 409 || status == 412 || status == 423:
		// 405: not mergeable; 409: the head moved or the thing exists;
		// 423: the repository is archived or locked.
		return gp.Errorf(gp.CodeConflict, "%s", msg)
	case status == 400 || status == 413 || status == 422:
		if strings.Contains(lower, "already exists") {
			return gp.Errorf(gp.CodeConflict, "%s", msg)
		}
		return gp.Errorf(gp.CodeValidation, "%s", msg)
	case status >= 500:
		return gp.Errorf(gp.CodeTransient, "the server is temporarily unavailable")
	}
	return gp.Errorf(gp.CodeInternal, "%s", msg)
}

func headerOf(h map[string]string, name string) string {
	for k, v := range h {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

// ── repository paths ─────────────────────────────────────────────────────────

// segmentOK reports whether s can be an owner or repository name.
func segmentOK(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
		default:
			return false
		}
	}
	return true
}

// splitFullPath validates "owner/name"; neither forge nests repositories.
func splitFullPath(p string) (owner, name string, ok bool) {
	owner, name, ok = strings.Cut(strings.Trim(p, "/"), "/")
	if !ok || !segmentOK(owner) || !segmentOK(name) {
		return "", "", false
	}
	return owner, name, true
}

func repoPath(fullPath string) (string, error) {
	owner, name, ok := splitFullPath(fullPath)
	if !ok {
		return "", gp.Errorf(gp.CodeValidation, "repository must be owner/name")
	}
	return "/repos/" + owner + "/" + name, nil
}

// pathPart escapes one value for use inside a URL path ("/" included).
func pathPart(s string) string { return url.PathEscape(s) }

// filePath escapes a repository file path, keeping its slashes.
func filePath(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// webURL is the browser address of a path inside a repository.
func webURL(host, fullPath, suffix string) string {
	return "https://" + host + "/" + strings.Trim(fullPath, "/") + suffix
}

// ── server flavor ────────────────────────────────────────────────────────────

// flavor is which forge and release a host runs. The two have diverged in their
// Actions and review-thread APIs, so those operations ask first. It is read from
// the server when needed, not stored, so an upgrade takes effect at once.
type flavor struct {
	forgejo bool
	major   int
	minor   int
}

func (f flavor) String() string {
	name := "Gitea"
	if f.forgejo {
		name = "Forgejo"
	}
	return name + " " + strconv.Itoa(f.major) + "." + strconv.Itoa(f.minor)
}

// atLeast reports whether this is a Gitea release at or above major.minor.
func (f flavor) giteaAtLeast(major, minor int) bool {
	return !f.forgejo && (f.major > major || (f.major == major && f.minor >= minor))
}

// parseFlavor reads /api/v1/version. Forgejo answers
// "<forgejo version>+gitea-<compatible gitea version>"; Gitea a plain version.
func parseFlavor(v string) flavor {
	f := flavor{forgejo: strings.Contains(v, "+gitea-")}
	parts := strings.SplitN(strings.TrimPrefix(v, "v"), ".", 3)
	num := func(i int) int {
		if i >= len(parts) {
			return 0
		}
		end := 0
		for end < len(parts[i]) && parts[i][end] >= '0' && parts[i][end] <= '9' {
			end++
		}
		n, _ := strconv.Atoi(parts[i][:end])
		return n
	}
	f.major, f.minor = num(0), num(1)
	return f
}

func (a *gtAPI) flavor() (flavor, error) {
	var out struct {
		Version string `json:"version"`
	}
	if err := a.get("/version", &out); err != nil {
		return flavor{}, err
	}
	if out.Version == "" {
		return flavor{}, gp.Errorf(gp.CodeInternal, "the server did not report a version")
	}
	return parseFlavor(out.Version), nil
}
