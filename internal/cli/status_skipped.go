package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/model"
)

type skippedOptions struct {
	reason string
	after  string
	limit  int
}

func parseSkippedOptions(args []string) (skippedOptions, error) {
	var opts skippedOptions
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	skipped := fs.Bool("skipped", false, "list stored skipped paths and reasons")
	fs.StringVar(&opts.reason, "reason", "", "only show skips with this reason")
	fs.StringVar(&opts.after, "after", "", "continue after this relative path")
	fs.IntVar(&opts.limit, "limit", 100, "maximum paths per page (1-1000)")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if !*skipped || fs.NArg() != 0 {
		return opts, fmt.Errorf("usage: dir2mcp status --skipped [--reason REASON] [--limit N] [--after PATH]")
	}
	if opts.limit < 1 || opts.limit > 1000 {
		return opts, fmt.Errorf("--limit must be between 1 and 1000")
	}
	opts.reason = strings.TrimSpace(opts.reason)
	return opts, nil
}

// A cached snapshot holds only a sample. A path listing must read the live
// store or fail, even if ordinary status could fall back to corpus.json.
func (a *App) runSkippedStatus(ctx context.Context, global globalOptions, cfg config.Config, opts skippedOptions) int {
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "meta.sqlite")); err != nil {
		writeCLIError(a.stderr, global.jsonOutput, exitGeneric, fmt.Sprintf("read skipped paths: %v", err))
		return exitGeneric
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	if err := st.Init(ctx); err != nil {
		writeStoreInitError(a.stderr, global.jsonOutput, exitIndexLoadFailure, err, fmt.Sprintf("initialize metadata store: %v", err))
		return exitIndexLoadFailure
	}
	type skippedLister interface {
		ListSkipped(ctx context.Context, reason, after string, limit int) ([]model.SkipSample, error)
	}
	lister, ok := st.(skippedLister)
	if !ok {
		writeCLIError(a.stderr, global.jsonOutput, exitGeneric, "metadata store cannot list skipped paths")
		return exitGeneric
	}
	// One extra row distinguishes the last full page from an intermediate page.
	files, err := lister.ListSkipped(ctx, opts.reason, opts.after, opts.limit+1)
	if err != nil {
		writeCLIError(a.stderr, global.jsonOutput, exitGeneric, fmt.Sprintf("list skipped paths: %v", err))
		return exitGeneric
	}
	page := skippedPage{Files: files}
	if len(files) > opts.limit {
		page.Files = files[:opts.limit]
		page.NextAfter = page.Files[opts.limit-1].RelPath
	}
	if err := page.render(a.stdout, global); err != nil {
		writeCLIError(a.stderr, global.jsonOutput, exitGeneric, fmt.Sprintf("write skipped paths: %v", err))
		return exitGeneric
	}
	return exitSuccess
}

type skippedPage struct {
	Files     []model.SkipSample `json:"files"`
	NextAfter string             `json:"next_after,omitempty"`
}

func (p skippedPage) render(out io.Writer, global globalOptions) error {
	if global.jsonOutput {
		return emitJSON(out, p)
	}
	if global.quiet {
		return nil
	}
	if len(p.Files) == 0 {
		_, err := fmt.Fprintln(out, "No matching skipped files.")
		return err
	}
	for _, file := range p.Files {
		if _, err := fmt.Fprintf(out, "%s  %q\n", file.Reason, file.RelPath); err != nil {
			return err
		}
	}
	if p.NextAfter != "" {
		_, err := fmt.Fprintf(out, "More results. Last path for --after is %q.\n", p.NextAfter)
		return err
	}
	return nil
}
