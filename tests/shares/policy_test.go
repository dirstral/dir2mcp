package shares_test

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dirstral/dir2mcp/internal/shares"
)

const policyJSON = `{
  "publisher":"atlas",
  "shares":[{
    "id":"public", "revision":"r1", "path_prefix":"news/",
    "assets":{"news/Clip A.mp4":{"id":"a","title":"Clip","owner":"Atlas","license":"Review"}},
    "consumers":[{"id":"desk","token_env":"DESK_KEY","scopes":["search"],
      "expires_at":"2031-02-01T04:00:00+04:00","per_minute":1,"monthly":10,"monthly_chars":100}]
  }]
}`

func writePolicy(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyAuthorizationAndRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	key := rand.Text()
	t.Setenv("DESK_KEY", key)
	writePolicy(t, path, policyJSON)
	p, err := shares.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2031, 1, 31, 23, 59, 59, 0, time.UTC)
	s, c, ok := p.Authorize("public", key, now)
	if !ok || c.ID != "desk" || s.Assets["news/Clip A.mp4"].ID != "a" || !p.UsesToken(key) {
		t.Fatal("expected scoped grant")
	}
	for _, denied := range []struct {
		id, token string
		at        time.Time
	}{
		{"private", key, now},
		{"public", key + "x", now},
		{"public", "", now},
		{"public", key, now.Add(time.Second)},
	} {
		if _, _, ok := p.Authorize(denied.id, denied.token, denied.at); ok {
			t.Fatal("unauthorized request accepted")
		}
	}
	s.Consumers = []shares.Consumer{}
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	writePolicy(t, path, string(body))
	p, err = shares.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok := p.Authorize("public", key, now); ok {
		t.Fatal("revoked consumer still authorized")
	}
}

func TestPolicyRejectsAmbiguousGrants(t *testing.T) {
	path := filepath.Join(t.TempDir(), "policy.json")
	t.Setenv("DESK_KEY", rand.Text())
	for _, tc := range [][2]string{
		{`"publisher"`, `"publisher":"other","publisher"`},
		{`"id":"public"`, `"ID":"public"`},
		{`"per_minute":1`, `"per_minute":0`},
		{`"scopes":["search"]`, `"scopes":["search","open_file"]`},
		{`"monthly":10`, `"monthly":-1`},
		{`"expires_at"`, `"expires"`},
		{`"owner":"Atlas"`, `"owner":"Atlas","secret_field":"x"`},
		{`"license":"Review"`, `"license":""`},
		{`"assets":`, `"assets":{}, "assets":`},
		{`"news/"`, `"news"`},
		{`"news/"`, `"/"`},
		{`"r1"`, `"../x"`},
		{`news/Clip A.mp4`, `news/../private.txt`},
		{`news/Clip A.mp4`, `news/./notes`},
		{`news/Clip A.mp4`, `news/.dir2mcp/notes`},
		{`news/Clip A.mp4`, `news/\\private`},
		{`news/Clip A.mp4`, `news/C:secret`},
		{`news/Clip A.mp4`, `news//file`},
		{`news/Clip A.mp4`, `newsroom/Clip A.mp4`},
	} {
		writePolicy(t, path, strings.Replace(policyJSON, tc[0], tc[1], 1))
		if _, err := shares.Load(path); err == nil {
			t.Errorf("accepted policy with %q", tc[1])
		}
	}
	writePolicy(t, path, policyJSON+" {}")
	if _, err := shares.Load(path); err == nil {
		t.Fatal("accepted trailing JSON")
	}
}

func TestPolicyUniqueCredentials(t *testing.T) {
	var p shares.Policy
	if err := json.Unmarshal([]byte(policyJSON), &p); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	writePolicy(t, path, policyJSON)
	key := rand.Text()
	t.Setenv("DIR2MCP_AUTH_TOKEN", key)
	for _, bad := range []string{"", "short", key, key + " "} {
		t.Setenv("DESK_KEY", bad)
		if _, err := shares.Load(path); err == nil || strings.Contains(err.Error(), key) {
			t.Fatal("bad token accepted or leaked")
		}
	}
	key = rand.Text()
	t.Setenv("DESK_KEY", key)
	t.Setenv("DESK_SECOND", key)
	other := p.Shares[0].Consumers[0]
	other.ID, other.TokenEnv = "desk2", "DESK_SECOND"
	p.Shares[0].Consumers = append(p.Shares[0].Consumers, other)
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	writePolicy(t, path, string(body))
	if _, err := shares.Load(path); err == nil || strings.Contains(err.Error(), key) {
		t.Fatal("shared token accepted or leaked")
	}
	t.Setenv("DESK_SECOND", rand.Text())
	loaded, err := shares.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	body, err = json.Marshal(loaded)
	if err != nil || strings.Contains(string(body), key) {
		t.Fatal("could not safely serialize policy")
	}
}
