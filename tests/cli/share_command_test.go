package tests

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dirstral/dir2mcp/internal/cli"
)

func TestShareOperatorCommands(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	path := filepath.Join(root, "shares.json")
	const policy = `{"publisher":"wire","shares":[{
		"id":"public","revision":"v1","path_prefix":"news/","assets":{},
		"consumers":[{"id":"desk","token_env":"DESK_TOKEN","scopes":["search"],
		"expires_at":"2099-01-01T00:00:00Z","per_minute":1,"monthly":10,"monthly_chars":500}]
	}]}`
	if err := os.WriteFile(path, []byte(policy), 0600); err != nil {
		t.Fatal(err)
	}
	key := rand.Text()
	t.Setenv("DIR2MCP_SHARES_FILE", path)
	t.Setenv("DESK_TOKEN", key)
	run := func(sub string, success bool) string {
		t.Helper()
		var out, diag bytes.Buffer
		app := cli.NewAppWithIO(&out, &diag)
		code := app.RunWithContext(t.Context(), []string{
			"--dir", root, "--state-dir", state, "--json", "share", sub,
		})
		if strings.Contains(out.String()+diag.String(), key) {
			t.Fatal("share command exposed the consumer credential")
		}
		if (code == 0) != success {
			t.Fatalf("share %s returned exit code %d, stderr=%s", sub, code, diag.String())
		}
		return strings.TrimSpace(out.String())
	}
	var report struct {
		Publisher string
		Shares    int
		Valid     bool
	}
	if err := json.Unmarshal([]byte(run("check", true)), &report); err != nil ||
		report.Publisher != "wire" || report.Shares != 1 || !report.Valid {
		t.Fatalf("unexpected policy report %+v, error %v", report, err)
	}
	if run("usage", true) != "[]" {
		t.Fatal("a new publisher should have no usage")
	}
	if _, err := os.Stat(filepath.Join(state, "share-usage.sqlite")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("reading usage must not create a ledger")
	}
	run("unknown", false)
	t.Setenv("DESK_TOKEN", "")
	run("check", false)
}
