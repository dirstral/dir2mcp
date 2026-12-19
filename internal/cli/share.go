package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dirstral/dir2mcp/internal/shares"
)

// Operator commands only. Neither credentials nor counters are MCP resources.
func (a *App) runShare(ctx context.Context, global globalOptions, args []string) int {
	if len(args) != 1 || (args[0] != "usage" && args[0] != "check") {
		writeCLIError(a.stderr, global.jsonOutput, exitConfigInvalid, "usage: dir2mcp share check | share usage")
		return exitConfigInvalid
	}
	var result any
	if args[0] == "check" {
		p, err := shares.Load(os.Getenv("DIR2MCP_SHARES_FILE"))
		if err != nil {
			writeCLIError(a.stderr, global.jsonOutput, exitConfigInvalid, err.Error())
			return exitConfigInvalid
		}
		result = map[string]any{"publisher": p.Publisher, "shares": len(p.Shares), "valid": true}
	} else {
		cfg, err := loadConfigForDaemonParent(global)
		if err != nil {
			writeConfigLoadError(a.stderr, global.jsonOutput, err)
			return exitConfigInvalid
		}
		report, err := shares.Report(ctx, filepath.Join(cfg.StateDir, "share-usage.sqlite"))
		if err != nil {
			writeCLIError(a.stderr, global.jsonOutput, exitGeneric, "cannot read share usage")
			return exitGeneric
		}
		result = report
	}
	if err := json.NewEncoder(a.stdout).Encode(result); err != nil {
		writeCLIError(a.stderr, global.jsonOutput, exitGeneric, fmt.Sprintf("write report: %v", err))
		return exitGeneric
	}
	return exitSuccess
}
