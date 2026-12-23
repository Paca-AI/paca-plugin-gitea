package main

import (
	"errors"
	"time"
)

// spiStore is what the provider needs persisted. The production implementation
// (dbStore) is backed by the plugin's tables; tests use an in-memory one.
// Secrets are decrypted by the store, never by callers.
type spiStore interface {
	loadIdentity(id string) (identityRecord, error)
	createIdentity(r identityRecord) (id string, err error)
	deleteIdentity(id string) error

	saveSetup(s setupSession) error
	loadSetup(state string) (setupSession, error)
	// claimSetup marks the setup as completed and reports whether this call was
	// the one that did, so two concurrent completions cannot both create an
	// identity from the same state.
	claimSetup(state string) (bool, error)
}

var (
	errNoSuchIdentity = errors.New("gitea identity not found")
	errNoSuchSetup    = errors.New("setup session not found")
	// errUndecryptable is a stored secret the instance key does not open.
	errUndecryptable = errors.New("gitea identity secret cannot be decrypted")
)

// identityRecord is one access-token identity.
type identityRecord struct {
	ID       string // row id; the SPI IdentityRef.ID
	Host     string // e.g. codeberg.org or git.example.com
	UserID   int64  // the token's user
	Username string // the handle people mention
	Name     string
	// Token is used for every API call and for git writes.
	Token string
	// ReadToken, when set, is handed out instead of Token for read-only git use.
	ReadToken     string
	WebhookSecret string
}

// setupSession is one identity-setup attempt, keyed by its single-use state.
type setupSession struct {
	State     string
	Host      string
	Completed bool
	ExpiresAt time.Time
}
