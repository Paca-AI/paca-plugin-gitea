package main

import (
	"strings"
	"testing"

	plugin "github.com/Paca-AI/plugin-sdk-go"
)

type mapConfig map[string]string

func (m mapConfig) Get(k string) (string, bool) {
	v, ok := m[k]
	return v, ok
}

// recordingDB remembers what the store writes and answers the next read with it.
type recordingDB struct {
	sql    []string
	params [][]any
	result plugin.DBQueryResult
	n      int64
}

func (d *recordingDB) Query(sql string, params ...any) (*plugin.DBQueryResult, error) {
	d.sql, d.params = append(d.sql, sql), append(d.params, params)
	return &d.result, nil
}

func (d *recordingDB) Exec(sql string, params ...any) (int64, error) {
	d.sql, d.params = append(d.sql, sql), append(d.params, params)
	return d.n, nil
}

func testStore(t *testing.T) (dbStore, *recordingDB) {
	t.Helper()
	ctx := plugin.NewContextForTest(nil, nil, nil, nil, mapConfig{"ENCRYPTION_KEY": strings.Repeat("ab", 32)}, nil)
	db := &recordingDB{}
	return dbStore{p: &giteaPlugin{cfg: ctx.Config()}, db: db}, db
}

func TestDBStoreEncryptsSecrets(t *testing.T) {
	s, db := testStore(t)
	db.result = plugin.DBQueryResult{Columns: []string{"id"}, Rows: [][]any{{"row-1"}}}
	id, err := s.createIdentity(seededIdentity())
	if err != nil || id != "row-1" {
		t.Fatal(id, err)
	}
	for _, v := range db.params[0] {
		for _, secret := range []string{fakeToken, fakeReadToken, fakeWebhookSecret} {
			if str, ok := v.(string); ok && strings.Contains(str, secret) {
				t.Fatalf("a secret is written in the clear: %v", v)
			}
		}
	}
	// What was written reads back.
	p := db.params[0]
	db.result = plugin.DBQueryResult{
		Columns: []string{"id", "host", "user_id", "username", "display_name", "token_enc", "read_token_enc", "webhook_secret_enc"},
		Rows:    [][]any{{"row-1", p[0], float64(77), p[2], p[3], p[4], p[5], p[6]}},
	}
	rec, err := s.loadIdentity("row-1")
	if err != nil {
		t.Fatal(err)
	}
	want := seededIdentity()
	want.ID = "row-1"
	if rec != want {
		t.Errorf("loaded %+v, want %+v", rec, want)
	}
}

func TestDBStoreClaimsSetupOnce(t *testing.T) {
	s, db := testStore(t)
	db.n = 1
	if ok, err := s.claimSetup("s"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	db.n = 0
	if ok, _ := s.claimSetup("s"); ok {
		t.Fatal("claimed twice")
	}
}
