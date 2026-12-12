package cli

import (
	"context"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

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
	cursor := fs.String("after", "", "continue from the previous page cursor")
	fs.IntVar(&opts.limit, "limit", 100, "maximum paths per page (1-1000)")
	if err := fs.Parse(args); err != nil {
		return opts, err
	}
	if !*skipped || fs.NArg() != 0 {
		return opts, fmt.Errorf("usage: dir2mcp status --skipped [--reason REASON] [--limit N] [--after CURSOR]")
	}
	if opts.limit < 1 || opts.limit > 1000 {
		return opts, fmt.Errorf("--limit must be between 1 and 1000")
	}
	if *cursor != "" {
		value, ok := strings.CutPrefix(*cursor, skippedCursorPrefix)
		raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
		if !ok || err != nil || len(raw) == 0 || strings.ContainsAny(value, "\r\n") {
			return opts, fmt.Errorf("invalid --after cursor, use the continuation value from the previous page")
		}
		opts.after = string(raw)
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
	page := newSkippedPage(files, opts.limit)
	if err := page.render(a.stdout, global); err != nil {
		writeCLIError(a.stderr, global.jsonOutput, exitGeneric, fmt.Sprintf("write skipped paths: %v", err))
		return exitGeneric
	}
	return exitSuccess
}

// Cursor bytes must survive both JSON's UTF-8 conversion and shell parsing.
const skippedCursorPrefix = "v1."

type skippedFile struct {
	model.SkipSample
	PathBytes []byte `json:"rel_path_base64,omitempty"`
}

type skippedPage struct {
	Files     []skippedFile `json:"files"`
	NextAfter string        `json:"next_after,omitempty"`
}

func newSkippedPage(files []model.SkipSample, limit int) skippedPage {
	var page skippedPage
	if len(files) > limit {
		files = files[:limit]
		last := files[limit-1].RelPath
		page.NextAfter = skippedCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(last))
	}
	page.Files = make([]skippedFile, len(files))
	for i, file := range files {
		page.Files[i].SkipSample = file
		// JSON replaces invalid bytes with U+FFFD. Include the exact path
		// as well when the display string alone would be lossy.
		if !utf8.ValidString(file.RelPath) {
			page.Files[i].PathBytes = []byte(file.RelPath)
		}
	}
	return page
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
		_, err := fmt.Fprintf(out, "More results. Continue with --after %s\n", p.NextAfter)
		return err
	}
	return nil
}
