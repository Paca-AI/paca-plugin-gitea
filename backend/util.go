package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	plugin "github.com/Paca-AI/plugin-sdk-go"
	gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"
)

const (
	pluginID  = "com.paca.gitea"
	apiPrefix = "/api/v1"

	// setupSessionLife is how long a user has to submit the token form.
	setupSessionLife = time.Hour
)

var defaultHosts = []string{"codeberg.org", "gitea.com"}

// now is the clock; a variable so tests can move it.
var now = time.Now

// fetch is the outbound HTTP call; a variable so tests can stub the forge.
var fetch = plugin.Fetch

// hostRe accepts a bare host name with an optional port: no scheme, no path.
var hostRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?(?::[0-9]{1,5})?$`)

func normalizeHost(h string) (string, bool) {
	h = strings.ToLower(strings.TrimSpace(h))
	return h, hostRe.MatchString(h)
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// verifySignature checks the hex HMAC-SHA256 of the raw body that Gitea and
// Forgejo put in X-Gitea-Signature (and X-Hub-Signature-256, prefixed).
func verifySignature(body []byte, secret, signature string) bool {
	got, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(signature), "sha256="))
	if err != nil || secret == "" || len(got) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

func blank(s string) bool { return strings.TrimSpace(s) == "" }

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// number validates an issue or pull request number before it goes into a URL.
func number(n string) (string, error) {
	if _, err := strconv.ParseUint(n, 10, 32); err != nil {
		return "", gp.Errorf(gp.CodeValidation, "%q is not a valid number", clip(n))
	}
	return n, nil
}

// cutHead keeps at most max bytes from the start, never splitting a rune.
func cutHead(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max], true
}

// cutTail keeps at most max bytes from the end, never splitting a rune.
func cutTail(s string, max int) (string, bool) {
	if max <= 0 || len(s) <= max {
		return s, false
	}
	i := len(s) - max
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:], true
}

func cutRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max-1]) + "…"
}
