package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/dirstral/dir2mcp/internal/config"
	"github.com/dirstral/dir2mcp/internal/ingest"
	"github.com/dirstral/dir2mcp/internal/model"
	"github.com/dirstral/dir2mcp/internal/netutil"
	"github.com/dirstral/dir2mcp/internal/provider"
	"github.com/dirstral/dir2mcp/internal/providerfactory"
	"github.com/dirstral/dir2mcp/internal/retrieval"
	"github.com/dirstral/dir2mcp/internal/statefs"
	"github.com/dirstral/dir2mcp/internal/store"
)

// doctorCheck is one entry in the daemon-side `dir2mcp doctor` report.
// Status is one of "ok", "warn", or "error"; Detail is rendered
// verbatim in both the text and JSON output and should be a single
// human-readable line explaining the result or, on failure, the
// remediation hint.
type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

const (
	doctorStatusOK    = "ok"
	doctorStatusWarn  = "warn"
	doctorStatusError = "error"
)

// runServerDoctor produces a daemon-side preflight report covering
// config loadability, state-dir writability, provider resolution for
// each capability the server uses, extractor availability, daemon
// liveness/port drift, a stuck-pending-embedding backlog, and recent
// indexing-failure aggregation.
//
// By default it does NOT contact remote providers — keeping the command
// fast and side-effect-free was deliberately preferred over "ping"
// checks that could fail for transient unrelated reasons. The opt-in
// --deep flag activates a single cheap probe embed so a present-but-
// invalid/expired credential fails loudly instead of passing as ok (a
// constructed-but-never-called client cannot detect bad creds — #434).
func (a *App) runServerDoctor(ctx context.Context, global globalOptions, args []string) int {
	deep, code := parseDoctorFlags(a, global, args)
	if code != exitSuccess {
		return code
	}

	cfg, cfgErr := loadConfigWithGlobalOptions(global)
	checks := []doctorCheck{configCheck(cfgErr)}
	if cfgErr != nil {
		return a.renderDoctorReport(global, checks)
	}
	if strings.TrimSpace(cfg.StateDir) == "" {
		cfg.StateDir = filepath.Join(".", ".dir2mcp")
	}

	checks = append(checks,
		stateDirCheck(cfg.StateDir),
		providerCheck(ctx, cfg, "embed", provider.CapEmbed, true, deep),
		providerCheck(ctx, cfg, "chat", provider.CapChat, false, false),
		egressCheck(cfg),
		sttRoutesCheck(ctx, cfg),
		extractorCheck(cfg),
		corpusRecordCheck(ctx, a, cfg),
		extractionCoverageCheck(ctx, a, cfg),
		skippedDocumentsCheck(ctx, a, cfg),
		transcriptCoverageCheck(ctx, a, cfg),
		indexingFailureCheck(ctx, a, cfg),
		daemonLivenessCheck(cfg),
		stuckPendingCheck(ctx, a, cfg),
		evidenceThresholdCheck(ctx, a, cfg),
	)
	return a.renderDoctorReport(global, checks)
}

// parseDoctorFlags parses the server-side doctor flags. Only --deep is
// accepted; positional arguments are rejected (a client name would have
// been routed to the client-side doctor before reaching here).
func parseDoctorFlags(a *App, global globalOptions, args []string) (deep bool, code int) {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	deepFlag := fs.Bool("deep", false, "actively probe providers (a cheap embed call) instead of only constructing clients")
	if err := fs.Parse(args); err != nil {
		writeCLIError(a.stderr, global.jsonOutput, exitConfigInvalid, fmt.Sprintf("invalid doctor flags: %v", err))
		return false, exitConfigInvalid
	}
	if fs.NArg() > 0 {
		writeCLIError(a.stderr, global.jsonOutput, exitConfigInvalid,
			fmt.Sprintf("dir2mcp doctor (server-side) does not accept arguments: %s", strings.Join(fs.Args(), " ")))
		return false, exitConfigInvalid
	}
	return *deepFlag, exitSuccess
}

// configCheck reports whether the layered config loaded cleanly.
// A load failure short-circuits the rest of the doctor run since
// every subsequent check depends on it.
func configCheck(err error) doctorCheck {
	if err != nil {
		return doctorCheck{Name: "config", Status: doctorStatusError, Detail: err.Error()}
	}
	return doctorCheck{Name: "config", Status: doctorStatusOK, Detail: "loaded"}
}

// stateDirCheck verifies the configured state directory exists and is
// writable. It deliberately uses a real probe (touch a temp file)
// instead of a stat-only check because permission bits don't always
// reflect the effective writability of a path (mounts, ACLs).
func stateDirCheck(stateDir string) doctorCheck {
	if err := statefs.MkdirAllHardened(stateDir); err != nil {
		return doctorCheck{Name: "state_dir", Status: doctorStatusError, Detail: fmt.Sprintf("mkdir %s: %v", stateDir, err)}
	}
	probe, err := os.CreateTemp(stateDir, "doctor-probe-*")
	if err != nil {
		return doctorCheck{Name: "state_dir", Status: doctorStatusError, Detail: fmt.Sprintf("write %s: %v", stateDir, err)}
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())
	return doctorCheck{Name: "state_dir", Status: doctorStatusOK, Detail: stateDir}
}

// providerCheck resolves cap through the provider model and, when
// resolved, asks providerfactory to build the matching adapter so the
// check fails fast on a configured-but-unusable profile. required
// distinguishes capabilities that must be present (embed) from those
// that degrade gracefully when absent (chat).
//
// When deep is set (only for the embed capability, via `doctor --deep`)
// the built embedder is exercised with a single cheap probe embed so a
// present-but-invalid/expired credential surfaces as an error instead
// of passing as ok — constructing a client never touches the network,
// so it cannot detect bad creds (#434). The probe error is a provider
// error (status code + code, never the key/URL), so it is safe to show.
func providerCheck(ctx context.Context, cfg config.Config, label string, cap provider.Capability, required, deep bool) doctorCheck {
	prof, err := cfg.Providers().Resolve(cap)
	if err != nil {
		status := doctorStatusError
		if !required {
			status = doctorStatusWarn
		}
		var ce *provider.ConfigError
		if errors.As(err, &ce) {
			return doctorCheck{Name: "provider." + label, Status: status, Detail: ce.Error()}
		}
		return doctorCheck{Name: "provider." + label, Status: status, Detail: err.Error()}
	}
	if cap == provider.CapEmbed {
		emb, ferr := providerfactory.Embedder(prof)
		if ferr != nil {
			return doctorCheck{Name: "provider." + label, Status: doctorStatusError,
				Detail: fmt.Sprintf("profile %q unusable: %v", prof.Name, ferr)}
		}
		if deep {
			if perr := probeEmbedder(ctx, emb, prof); perr != nil {
				return doctorCheck{Name: "provider." + label, Status: doctorStatusError,
					Detail: fmt.Sprintf("profile %q failed live probe (credential invalid/expired or endpoint unreachable): %v", prof.Name, perr)}
			}
			return doctorCheck{Name: "provider." + label, Status: doctorStatusOK, Detail: prof.Name + " (probe ok)"}
		}
	}
	return doctorCheck{Name: "provider." + label, Status: doctorStatusOK, Detail: prof.Name}
}

// probeEmbedder issues one bounded, throwaway query-role embed so the
// doctor can distinguish a working credential from a present-but-bad
// one. The input is a fixed non-sensitive string and the result is
// discarded; only the error matters. A short timeout keeps `doctor
// --deep` responsive even when the endpoint hangs.
func probeEmbedder(ctx context.Context, emb model.Embedder, prof provider.Profile) error {
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := emb.Embed(pctx, prof.EmbedTextModel, model.EmbedQuery, []string{"dir2mcp doctor probe"})
	return err
}

// extractorCheck delegates to ingest.DescribeDocumentExtractor so the
// doctor, the up banner, and the support-bundle all agree on the
// routing story for OCR. Disabled extractors and fallback selections
// surface as warns (not errors) — operators may intentionally turn
// OCR off, and the Mistral fallback is functional even if not the
// preferred choice.
func extractorCheck(cfg config.Config) doctorCheck {
	d := ingest.DescribeDocumentExtractor(cfg)
	if d.Name == "" {
		return doctorCheck{Name: "extractor", Status: doctorStatusWarn, Detail: d.Reason}
	}
	detail := d.Name
	if d.Reason != "" {
		detail = fmt.Sprintf("%s (%s)", d.Name, d.Reason)
	}
	status := doctorStatusOK
	if d.Source == "fallback" {
		status = doctorStatusWarn
	}
	return doctorCheck{Name: "extractor", Status: status, Detail: detail}
}

// transcriptCoverageCheck is the SPEECH half of the §7.7 honest-coverage report
// (#972): how much of the corpus was never HEARD.
//
// It is a separate check rather than a branch of extractionCoverageCheck because
// it answers a different question with a different remediation, and folding it in
// would make one check's status the max of two unrelated verdicts.
//
// It reports the clean corpus POSITIVELY, which the banner does not. §7.7
// requires that, and doctor is the right surface for it: an omitted line and a
// clean corpus read identically, and doctor is the surface an operator ASKS,
// where a banner is one they pass on every start.
func transcriptCoverageCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	const name = "transcript_coverage"
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no index yet"}
		}
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("stat %s: %v", metaPath, err)}
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: "store is not SQLite-backed; coverage aggregation unavailable"}
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("initialize store: %v", err)}
	}
	cov, err := computeTranscriptCoverage(ctx, sqliteStore, cfg)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}
	}
	if !cov.Partial() {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: cov.Summary()}
	}
	// A warning, not an error. The partial transcripts ARE indexed and their text
	// is genuinely useful; `media.stt.on_partial_transcript: warn` indexes them
	// deliberately. What is wrong is that the shortfall was silent.
	return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: cov.Summary() + ". " + cov.Remedy}
}

// corpusRecordCheck reports how much the durable record actually holds (#980).
//
// Every other check reads counts and reports ok when they are zero, so a corpus
// that indexed NOTHING produced the same all-green report as one that indexed
// everything: `indexing_failures ok 0 failures`, `pending_backlog ok 0 chunks
// pending`, and no line anywhere stating how many documents exist. That state is
// reachable by a plain typo — `source.path` pointing at the wrong directory, a
// symlink, a volume not yet mounted — or by a first scan that died after `up`
// created meta.sqlite. Every search then returns nothing while the health report
// says the install is perfect.
//
// The ENOENT branches elsewhere already say "no index yet" correctly, but they
// only fire when meta.sqlite is MISSING. An existing-but-empty database fell
// straight through to the green path, and that is the case a failed first scan
// leaves behind.
func corpusRecordCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	const name = "corpus_record"
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no index yet"}
		}
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("stat %s: %v", metaPath, err)}
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: "store is not SQLite-backed; corpus size unavailable"}
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("initialize store: %v", err)}
	}
	stats, err := sqliteStore.CorpusStats(ctx)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}
	}
	if stats.TotalDocs > 0 {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: fmt.Sprintf(
			"%d document(s) in the record; %d chunk(s), %d embedded",
			stats.TotalDocs, stats.ChunksTotal, stats.EmbeddedOK)}
	}
	// The counts lead on EVERY path, including the empty ones. That is the whole
	// point of the check: "nothing indexed" must never look like "everything
	// fine" through a line that is simply absent, and a branch that describes the
	// situation without stating the numbers reintroduces exactly that gap.
	//
	// It also makes one inconsistency visible that no other check names: zero
	// documents with a non-zero chunk count is a store whose chunks outlived
	// their documents, and "the record holds no documents" alone would describe
	// it as merely empty.
	counts := fmt.Sprintf("%d document(s) and %d chunk(s) in the record",
		stats.TotalDocs, stats.ChunksTotal)
	probe := probeRoot(cfg)
	switch {
	case !probe.probed:
		// The record is empty and this check could not look at the source, so it
		// does not know whether anything SHOULD have been indexed. Saying "the
		// directory is empty too" here would assert a fact it never established,
		// which is the bug class this check exists to remove.
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
			"%s, and the corpus source could not be inspected (%s), "+
				"so this check cannot tell whether anything should have been indexed. "+
				"`dir2mcp status` reports what the last run saw.", counts, probe.reason)}
	case probe.hasEntries:
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
			"%s, but %s is not empty. Nothing is searchable. "+
				"Check that source.path points at the corpus you meant, then run `dir2mcp reindex`.",
			counts, cfg.RootDir)}
	default:
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: counts + " (the corpus directory is empty too)"}
	}
}

// rootProbe is what probeRoot could establish about the corpus source. The
// three states are kept apart on purpose: "empty", "not empty" and "I could not
// look" are different answers, and collapsing the third into the first is what
// lets an empty record over an unreachable mount read as a clean bill.
type rootProbe struct {
	hasEntries bool
	probed     bool
	// reason explains why the source could not be inspected. Set only when
	// probed is false.
	reason string
}

// probeRoot reports whether the configured root holds at least one entry that is
// not dir2mcp's own state directory.
//
// The state directory is why this is not a one-line check: it lives INSIDE the
// root by default, so the root is never empty once `up` has run, and a naive
// probe would warn on every genuinely empty corpus. That is a false alarm on a
// first run, which is exactly when an operator is least able to tell a real
// warning from noise. It is skipped only when it really sits in the root, so a
// state dir configured elsewhere cannot mask a same-named corpus entry.
//
// It reads entries in small batches rather than walking, because this runs in a
// health check over corpora that can be millions of files, and one qualifying
// entry is all the verdict needs: the question is "did we index nothing from
// something", not "how much is there". The cap bounds the pathological case of a
// directory holding only state-dir-named entries.
//
// A remote source (nfs/s3) is NOT probed: it cannot be inspected cheaply, and a
// guess would put an invented fact into a report whose value is that it states
// only what it knows. An unreadable root is not probed either, for the same
// reason. Both come back with probed=false and a reason the caller reports.
func probeRoot(cfg config.Config) rootProbe {
	if kind := strings.ToLower(strings.TrimSpace(cfg.Source.Kind)); kind != "" && kind != "local" {
		return rootProbe{reason: fmt.Sprintf("source.kind is %q, which this check does not read", kind)}
	}
	root := strings.TrimSpace(cfg.RootDir)
	if root == "" {
		return rootProbe{reason: "no corpus path is configured"}
	}
	f, err := os.Open(root)
	if err != nil {
		return rootProbe{reason: fmt.Sprintf("%s: %v", root, err)}
	}
	defer func() { _ = f.Close() }()

	// Only skip the state dir when it actually sits inside the root.
	skip := ""
	if state := strings.TrimSpace(cfg.StateDir); state != "" {
		if abs, absErr := filepath.Abs(state); absErr == nil {
			if rootAbs, rootErr := filepath.Abs(root); rootErr == nil && filepath.Dir(abs) == rootAbs {
				skip = filepath.Base(abs)
			}
		}
	}

	for read := 0; read < rootProbeMaxEntries; {
		names, readErr := f.Readdirnames(rootProbeBatch)
		for _, name := range names {
			if name != skip {
				return rootProbe{hasEntries: true, probed: true}
			}
		}
		read += len(names)
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				// The whole directory was read and held nothing but the state
				// dir: a genuine empty, established rather than assumed.
				return rootProbe{probed: true}
			}
			return rootProbe{reason: fmt.Sprintf("read %s: %v", root, readErr)}
		}
		if len(names) == 0 {
			return rootProbe{probed: true}
		}
	}
	// The cap was hit without finding a non-state entry. Not established either
	// way, so it is not claimed either way.
	return rootProbe{reason: fmt.Sprintf("%s holds more than %d entries named like the state directory", root, rootProbeMaxEntries)}
}

// rootProbeBatch and rootProbeMaxEntries bound the corpus-presence probe. The
// cap only matters when every entry read so far is the state directory, which
// takes one batch in practice.
const (
	rootProbeBatch      = 32
	rootProbeMaxEntries = 256
)

// skippedDocumentsCheck surfaces the durable skips (#980).
//
// SkipSummary is read by `status` and `reindex` and by no doctor check, so a
// corpus with 1,200 files over ingest.max_file_mb and 30 recordings refused for
// a partial transcript reported an all-green doctor. extraction_coverage catches
// only the format-class gap, and on a multilingual archive `language_uncovered`
// is the same silence §7.7 spent three PRs removing for transcripts, reached by
// a different route.
func skippedDocumentsCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	const name = "skipped_documents"
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no index yet"}
		}
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("stat %s: %v", metaPath, err)}
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: "store is not SQLite-backed; skip aggregation unavailable"}
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("initialize store: %v", err)}
	}
	stats, err := sqliteStore.CorpusStats(ctx)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}
	}
	if stats.SkipSummary == nil || len(stats.SkipSummary.Categories) == 0 {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no document was recorded as skipped"}
	}
	// A warning, not an error: a skip is a decision the daemon already made and
	// recorded honestly. What was wrong is that doctor never mentioned it.
	return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
		"%d document(s) are recorded as skipped and are NOT searchable: %s. "+
			"`dir2mcp status` lists examples; the reason names the setting that skipped them.",
		stats.Skipped, skipReasonBreakdown(stats.SkipSummary.Categories))}
}

// skipReasonBreakdown renders "reason (n), reason (n)" ordered by count then
// name, so the dominant reason leads and the line is stable between runs.
func skipReasonBreakdown(categories map[string]int64) string {
	reasons := make([]string, 0, len(categories))
	for reason := range categories {
		reasons = append(reasons, reason)
	}
	sort.Slice(reasons, func(i, j int) bool {
		if categories[reasons[i]] != categories[reasons[j]] {
			return categories[reasons[i]] > categories[reasons[j]]
		}
		return reasons[i] < reasons[j]
	})
	parts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		parts = append(parts, fmt.Sprintf("%s (%d)", reason, categories[reason]))
	}
	return strings.Join(parts, ", ")
}

// extractionCoverageCheck surfaces the two silent failures behind a corpus
// that returns "no relevant context" on every ask: (A) documents that need an
// extractor (pdf/image/document) exist, but no extractor is available, so they
// produce no searchable text; and (B) chunks exist but none are embedded, so
// search matches nothing. Both are reported with the concrete document/chunk
// counts and the remedial command, since the user-facing symptom (empty
// answers) gives no hint of the cause.
//
// Like indexingFailureCheck, it reads CorpusStats from the SQLite store and
// degrades gracefully when there is no index yet or the store is not
// SQLite-backed.
func extractionCoverageCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	const name = "extraction_coverage"
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no index yet"}
		}
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("stat %s: %v", metaPath, err)}
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: "store is not SQLite-backed; coverage aggregation unavailable"}
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("initialize store: %v", err)}
	}
	stats, err := sqliteStore.CorpusStats(ctx)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}
	}

	// Count documents whose type requires an extractor to become searchable.
	// Restrict to index-eligible rows (deleted=0 AND status='ok') so skipped
	// or already-errored documents don't inflate the "needs extraction" count
	// or trip a false error — those are surfaced by indexing_failures instead.
	okCounts, err := sqliteStore.ActiveDocCountsByStatus(ctx, "ok")
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}
	}
	var extractable int64
	for docType, n := range okCounts {
		if ingest.ShouldGenerateExtractedMarkdown(docType) {
			extractable += n
		}
	}

	// (A/A') Report either a hard dead-end (index-eligible extractable documents
	// exist but no extractor at all) or partial coverage (an active extractor that
	// cannot read some present formats). The coverage half runs even when no
	// status="ok" extractable row exists, because the uncovered documents are by
	// construction NOT status="ok" (§7.7, spec 0.60.1). Factored out to keep this
	// function's branching under the complexity budget.
	if check, reported := extractionAvailabilityCheck(ctx, sqliteStore, cfg, name, extractable); reported {
		return check
	}

	// (B) Chunks were created but none are embedded: extraction succeeded yet
	// search still matches nothing. Warn (it can also be a transient mid-index
	// state) with the remedial action.
	if stats.ChunksTotal > 0 && stats.EmbeddedOK == 0 {
		detail := fmt.Sprintf(
			"%d chunk(s) indexed but 0 embedded; no embedding provider has run. "+
				"Set a provider credential (e.g. MISTRAL_API_KEY / OPENAI_API_KEY) and run `dir2mcp reindex`.",
			stats.ChunksTotal)
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: detail}
	}

	return doctorCheck{Name: name, Status: doctorStatusOK, Detail: fmt.Sprintf(
		"%d extractable doc(s); %d/%d chunks embedded", extractable, stats.EmbeddedOK, stats.ChunksTotal)}
}

// extractionAvailabilityCheck reports the extractor-coverage verdict. It returns
// (check, true) when it has a verdict to surface — either:
//
//	(A)  index-eligible (status="ok") extractable documents exist but no extractor
//	     is available at all → a hard configuration dead-end (error); or
//	(A') an extractor is active but cannot read some formats present in the durable
//	     record → those documents are recorded as skipped (lenient) or error
//	     (strict), never as indexed (§7.4.B.2), so partial coverage is a warning
//	     that NAMES the exact uncovered extensions (within §7.7's "surface the
//	     reason" mandate) so the remedy is actionable — "install docling / add a
//	     provider for .odt, .tiff" (#395) — instead of an opaque failure count.
//
// (A') counts extractable documents of EVERY status via the shared
// computeExtractionCoverage verdict (the same one the `up` banner prints). It
// used to count status="ok" rows only, which went blind the moment #584 recorded
// the gap honestly as status="skipped": measured on main, a store holding an .odt
// durably skipped and a .tiff errored produced "ok (1 extractable doc(s); 0/0
// chunks embedded)" and named neither format.
//
// It returns (_, false) when nothing needs surfacing, letting the caller fall
// through to the embedding checks.
func extractionAvailabilityCheck(ctx context.Context, sqliteStore *store.SQLiteStore, cfg config.Config, name string, okExtractable int64) (doctorCheck, bool) {
	decision := ingest.DescribeDocumentExtractorContext(ctx, cfg)
	if decision.Name == "" && okExtractable > 0 {
		detail := fmt.Sprintf(
			"%d document(s) need extraction (pdf/image/document) but no extractor is available: %s. "+
				"They produce no searchable text. Enable an extractor (set ingest.extractor to auto/docling/mistral, "+
				"not off), then make one available (install docling or set MISTRAL_API_KEY), and run `dir2mcp reindex`.",
			okExtractable, decision.Reason)
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: detail}, true
	}
	// The coverage half runs even with NO primary engine: on a lean install whose
	// only extractable documents are already durably skipped, nothing is
	// status="ok", so (A) above does not fire, yet the corpus still holds formats
	// nothing reads. The verdict then lists every present extractable format.
	cov, err := computeExtractionCoverage(ctx, sqliteStore, cfg, decision)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}, true
	}
	if len(cov.Uncovered) == 0 {
		return doctorCheck{}, false
	}
	engine := cov.Engine
	if engine == "" {
		engine = "none"
	}
	return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
		"%d document(s) in %d format(s) are uncovered by the active extractor (%s): %s. "+
			"They produce no searchable text (recorded as skipped or error, never as indexed). %s",
		cov.Docs, len(cov.Uncovered), engine, strings.Join(cov.Uncovered, ", "), cov.Remedy)}, true
}

// extractorIsStructured maps a resolved extractor name (ExtractorDecision.Name)
// to the structured/flat distinction the ingest capability table uses: the
// docling family (docling / docling-serve) emits a DoclingDocument and reads the
// broader structured set; mistral-ocr is the flat path. It mirrors the
// structuredExtractor type-assertion Service.extractorCanReadExt performs at
// runtime, so the doctor's coverage verdict matches what indexing will actually
// route.
func extractorIsStructured(name string) bool {
	switch strings.TrimSpace(name) {
	case "docling", "docling-serve":
		return true
	default:
		return false
	}
}

// uncoveredExtractableExtensions returns the sorted, distinct extensions present
// in extCounts that no active extraction engine can read, plus the total document
// count they account for. It consults the SAME per-format router the indexing path
// uses (ingest.ExtractionCovered → selectExtractionRoute), so the doctor names
// exactly the formats that will be skipped with an unsupported-format diagnostic
// (#394/#395) — including the pandoc (T2, #393) tier the coarse structured/flat
// boolean cannot express, and the libreoffice (T2, spec 0.99.0) tier for legacy
// .doc. `engines` are the active engines derived from the extractor decision;
// `policy` is ingest.extractor. Extension-less assets (bucketed under "") are
// ignored: they carry no format to name.
func uncoveredExtractableExtensions(extCounts map[string]int64, policy string, engines ingest.ActiveEngines) (exts []string, docs int64) {
	for ext, n := range extCounts {
		if ext == "" {
			continue
		}
		if ingest.ExtractionCovered(policy, engines, ext) {
			continue
		}
		exts = append(exts, ext)
		docs += n
	}
	sort.Strings(exts)
	return exts, docs
}

// uncoveredExtractionRemedy tailors the remediation hint to the engines NOT yet
// active. It names only engines that would actually help: docling for the
// OpenXML-Office/tiff/bmp formats, pandoc (T2, #393) for the born-digital
// OpenDocument/RTF/EPUB family, and the libreoffice engine (T2, spec 0.99.0) for
// legacy .doc. Formats no installable engine can read (e.g. .gif/.svg/.odp/.ods)
// get a pre-conversion hint. `engines` reports which engines are already active,
// so an already-active engine is never suggested. pandocHint is the remedy
// that names the missing pandoc binary and the policy change when another
// engine is pinned (ingest.PandocInstallHint); it is used only when a
// pandoc-readable format is uncovered. libreofficeHint is the
// remedy that names the missing soffice and/or pandoc binary, the TMPDIR step,
// and the policy change when another engine is pinned
// (ingest.LibreOfficeInstallHint); it is used only when a .doc is uncovered.
func uncoveredExtractionRemedy(uncovered []string, engines ingest.ActiveEngines, pandocHint, libreofficeHint string) string {
	// The §7.7 coverage report MUST, for each uncovered class, name the engine to
	// add AND the ingest.on_unsupported knob that governs whether the gap is a
	// warning (lenient, the default) or a per-document error (strict).
	const onUnsupportedHint = " Or set ingest.on_unsupported: strict to fail instead of skip these documents."

	doclingWouldCover, pandocWouldCover, libreofficeWouldCover := false, false, false
	for _, ext := range uncovered {
		if !engines.Structured && ingest.ExtractorSupportsExt(true, ext) {
			doclingWouldCover = true
		}
		if !engines.Pandoc && ingest.PandocSupportsExt(ext) {
			pandocWouldCover = true
		}
		if !engines.LibreOffice && ingest.LibreOfficeSupportsExt(ext) {
			libreofficeWouldCover = true
		}
	}

	var fixes []string
	if doclingWouldCover {
		fixes = append(fixes, "install docling (or set ingest.extractor=docling) for the Office/tiff/bmp formats")
	}
	if pandocWouldCover {
		// A pin that excludes pandoc needs a policy change: installing pandoc
		// alone does not activate the engine (ingest.PandocInstallHint).
		hint := strings.TrimSpace(pandocHint)
		if hint == "" {
			hint = "install pandoc (#393) for the born-digital OpenDocument/RTF/EPUB formats"
		}
		fixes = append(fixes, hint)
	}
	if libreofficeWouldCover {
		// The hint names every step still necessary, the policy change
		// included when another engine is pinned (ingest.LibreOfficeInstallHint).
		hint := strings.TrimSpace(libreofficeHint)
		if hint == "" {
			hint = "set ingest.extractor to auto or libreoffice for legacy .doc"
		}
		fixes = append(fixes, hint)
	}
	if len(fixes) == 0 {
		// Every engine that could help is already active (or none reads these):
		// no installable extractor covers them.
		return "These formats are read by no available extractor; pre-convert them to a supported format." + onUnsupportedHint
	}
	return "To cover them: " + strings.Join(fixes, "; ") + "; or pre-convert to a supported format." + onUnsupportedHint
}

// indexingFailureCheck reads the store-level FailureSummary (set by
// CorpusStats) and reports the dominant failure category, if any. The
// goal is to surface "67 of 89 errors are rate_limit" at preflight
// time so the operator knows where to look without having to grep
// server.log. Missing state and zero-failure corpora both pass.
//
// The check requires the SQLite-backed store because CorpusStats is
// not on the model.Store interface; with a non-sqlite store the check
// degrades to a warn rather than failing the whole doctor run.
func indexingFailureCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		// Only ENOENT is the legitimate "no index yet" path. A
		// permission or I/O failure here would otherwise be reported
		// as healthy, hiding the actual blocker.
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: "indexing_failures", Status: doctorStatusOK, Detail: "no index yet"}
		}
		return doctorCheck{Name: "indexing_failures", Status: doctorStatusError,
			Detail: fmt.Sprintf("stat %s: %v", metaPath, err)}
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return doctorCheck{Name: "indexing_failures", Status: doctorStatusWarn,
			Detail: "store is not SQLite-backed; failure aggregation unavailable"}
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return doctorCheck{Name: "indexing_failures", Status: doctorStatusError, Detail: fmt.Sprintf("initialize store: %v", err)}
	}
	stats, err := sqliteStore.CorpusStats(ctx)
	if err != nil {
		return doctorCheck{Name: "indexing_failures", Status: doctorStatusError, Detail: err.Error()}
	}
	return renderIndexingFailureCheck(stats)
}

// renderIndexingFailureCheck combines document-level and chunk-level
// failure counters into one doctor row. Document-level errors
// (CorpusStats.Errors) come from the extraction/representation stage
// — they happen *before* chunks are ever created, so a corpus that
// fails entirely at extraction has 0 chunk-level failures and
// previously slipped through this check as "0 failures" even though
// every PDF in the corpus had failed. Both counts are surfaced so
// neither stage can hide.
func renderIndexingFailureCheck(stats model.CorpusStats) doctorCheck {
	docErrors := stats.Errors
	var chunkCategories map[string]int64
	var lastFailureUnix int64
	if stats.FailureSummary != nil {
		chunkCategories = stats.FailureSummary.Categories
		lastFailureUnix = stats.FailureSummary.LastFailureUnix
	}
	if docErrors == 0 && len(chunkCategories) == 0 {
		return doctorCheck{Name: "indexing_failures", Status: doctorStatusOK, Detail: "0 failures"}
	}
	parts := []string{}
	if docErrors > 0 {
		parts = append(parts, fmt.Sprintf("%d document(s) failed extraction", docErrors))
	}
	if len(chunkCategories) > 0 {
		chunkPart := "chunk failures: " + summarizeFailureCategories(chunkCategories)
		// These counts are chunks CURRENTLY in a failed state, which may have
		// been recorded by a long-past run. Say when the newest of them happened
		// so the reader does not take a stale set for a live one (#783).
		if lastFailureUnix > 0 {
			chunkPart += fmt.Sprintf(" (latest %s)", time.Unix(lastFailureUnix, 0).UTC().Format(time.RFC3339))
		}
		parts = append(parts, chunkPart)
		if hint := retryableFailureHint(chunkCategories); hint != "" {
			parts = append(parts, hint)
		}
	}
	return doctorCheck{Name: "indexing_failures", Status: doctorStatusWarn, Detail: strings.Join(parts, "; ")}
}

// retryableFailureHint names the recovery command when some of the failed
// chunks are in a category a plain embed retry can clear (#783). Without it the
// doctor reports the stranded chunks but leaves the operator to guess that the
// only supported fix used to be a full re-ingest.
func retryableFailureHint(categories map[string]int64) string {
	var retryable int64
	for category, n := range categories {
		if store.IsRequeueableCategory(category) {
			retryable += n
		}
	}
	if retryable == 0 {
		return ""
	}
	return fmt.Sprintf("%d retryable after fixing the provider: run `dir2mcp reindex --embeddings-only`", retryable)
}

// summarizeFailureCategories renders the failure-category map as a
// compact "category=count, ..." string sorted by count descending so
// the most-frequent failure mode appears first.
func summarizeFailureCategories(categories map[string]int64) string {
	type entry struct {
		category string
		count    int64
	}
	entries := make([]entry, 0, len(categories))
	for k, v := range categories {
		entries = append(entries, entry{category: k, count: v})
	}
	// Insertion sort for stability + simplicity over a tiny N. Tied
	// counts break by category name ascending so the output is
	// byte-identical across runs (Go map iteration would otherwise
	// randomize the seed order before the sort, leaving ties
	// non-deterministic).
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0; j-- {
			if entries[j-1].count > entries[j].count {
				break
			}
			if entries[j-1].count == entries[j].count && entries[j-1].category < entries[j].category {
				break
			}
			entries[j-1], entries[j] = entries[j], entries[j-1]
		}
	}
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, fmt.Sprintf("%s=%d", e.category, e.count))
	}
	return strings.Join(parts, ", ")
}

// daemonProcess reports the pid recorded for this state dir and whether
// that process is currently alive. A missing/unreadable pid file yields
// (0, false). Used by both the liveness and stuck-pending checks.
func daemonProcess(stateDir string) (pid int, alive bool) {
	p, err := readPIDFile(pidFilePath(stateDir))
	if err != nil {
		return 0, false
	}
	return p, processIsAlive(p)
}

// daemonLivenessCheck reports whether a daemon is registered/alive for
// this state dir and whether its recorded listen port is still
// resolvable. It catches the port-drift class (#434): a daemon killed
// with SIGKILL or stopped by the service manager can leave a stale pid
// file or a connection.json pointing at a dead port, so clients hold a
// URL that no longer serves. All checks are local file reads — no
// network — so the row is cheap and always safe to run.
func daemonLivenessCheck(cfg config.Config) doctorCheck {
	const name = "daemon_liveness"
	pid, err := readPIDFile(pidFilePath(cfg.StateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no daemon registered (not running)"}
		}
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf("pid file unreadable: %v", err)}
	}
	if !processIsAlive(pid) {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
			"stale pid file: pid %d is not running; a prior daemon exited without cleanup — run `dir2mcp down` to clear it", pid)}
	}
	port := readPreviousListenPort(cfg.StateDir)
	if port == "" {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
			"daemon running (pid %d) but connection.json is missing/unreadable; clients may hold a stale URL", pid)}
	}
	return doctorCheck{Name: name, Status: doctorStatusOK, Detail: fmt.Sprintf("daemon running (pid %d) on port %s", pid, port)}
}

// stuckPendingCheck surfaces a pending-embedding backlog that nothing is
// draining. The existing extraction_coverage row only fires at
// EmbeddedOK==0; a corpus with 40/100 chunks embedded and no running
// daemon previously passed as ok even though the remaining 60 were stuck
// forever (#434). This warns when chunks remain pending AND no daemon is
// alive to embed them; while a daemon is running, a backlog is normal
// mid-index and stays ok.
func stuckPendingCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	const name = "pending_backlog"
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no index yet"}
		}
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("stat %s: %v", metaPath, err)}
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: "store is not SQLite-backed; pending aggregation unavailable"}
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: fmt.Sprintf("initialize store: %v", err)}
	}
	stats, err := sqliteStore.CorpusStats(ctx)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusError, Detail: err.Error()}
	}
	if stats.EmbeddedPending == 0 {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "0 chunks pending embedding"}
	}
	if _, alive := daemonProcess(cfg.StateDir); alive {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: fmt.Sprintf(
			"%d chunk(s) pending; a daemon is running and draining them", stats.EmbeddedPending)}
	}
	return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
		"%d chunk(s) stuck pending embedding and no daemon is running to drain them; start it with `dir2mcp up` (or run `dir2mcp reindex`)", stats.EmbeddedPending)}
}

// evidenceThresholdCheck reports the absolute evidence threshold in effect on
// the cosine scale and the null baseline behind it (SPEC §9.4.3, spec 0.80.0;
// #1081). It reads the baseline the daemon cached in the state dir, so it
// touches no provider and needs no daemon. The row is informational: a
// baseline that is not computed yet is the normal state before the first
// indexing run ends, and the service applies the fixed floor meanwhile, which
// is the shipped behaviour of before.
func evidenceThresholdCheck(ctx context.Context, a *App, cfg config.Config) doctorCheck {
	const name = "evidence_threshold"
	auto, pinned := cfg.EvidenceThreshold()
	baseline, cachedKey, err := retrieval.LoadEvidenceBaselineWithKey(cfg.StateDir)
	if err != nil {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
			"cached null baseline unreadable, the daemon recomputes it: %v", err)}
	}
	// A cache must match the embedding identity, model, probe set, chunk
	// count and the choice of quantile for the indexed representations.
	// A cache under any other key is stale: the daemon recomputes it on its
	// next ask, and the fixed floor applies until then, so the cached quantile
	// must not be shown as the threshold. When the key cannot be built (no
	// store to count chunks) the cache cannot be verified, and the floor is
	// reported for the same reason.
	stale := ""
	if baseline != nil {
		stale = cachedBaselineStaleness(ctx, a, cfg, baseline, cachedKey)
	}
	current := baseline
	if stale != "" {
		current = nil
	}
	value, source := retrieval.EvidenceCosineThreshold(retrieval.EvidenceCosineFloor, current, auto, pinned)
	var b strings.Builder
	fmt.Fprintf(&b, "cosine threshold %.3f", value)
	switch source {
	case model.EvidenceThresholdSourceConfig:
		b.WriteString(" pinned by rag.evidence_threshold")
	case model.EvidenceThresholdSourceAuto:
		if current.TranscriptP25 != nil {
			b.WriteString(" from the null baseline p25 (transcripts only)")
		} else {
			b.WriteString(" from the null baseline p90")
		}
	default:
		b.WriteString(" (fixed floor)")
	}
	switch {
	case stale != "":
		fmt.Fprintf(&b, "; cached null baseline is not applied (%s), the daemon recomputes it on its next ask", stale)
	case baseline != nil:
		fmt.Fprintf(&b, "; null baseline over %d probes p50=%.3f p90=%.3f max=%.3f (%s, %d chunks)",
			baseline.Probes, baseline.P50, baseline.P90, baseline.Max, baseline.EmbedModel, baseline.Chunks)
	default:
		b.WriteString("; null baseline not computed yet: the daemon computes it when indexing stops or on the first ask")
	}
	fmt.Fprintf(&b, "; rerank %.2f", retrieval.EvidenceRerankFloor)
	return doctorCheck{Name: name, Status: doctorStatusOK, Detail: b.String()}
}

// cachedBaselineStaleness explains why the cached baseline is not the one the
// daemon applies, or returns "" when its key matches the key the daemon
// builds now. The probe set and the model are named first because they are
// the operator-visible causes; the full key then catches the chunk count and
// the embed identity.
func cachedBaselineStaleness(ctx context.Context, a *App, cfg config.Config, baseline *model.EvidenceBaseline, cachedKey string) string {
	if baseline.ProbeSet != retrieval.NullProbeSetVersion {
		return fmt.Sprintf("stale: probe set %q, shipped %q", baseline.ProbeSet, retrieval.NullProbeSetVersion)
	}
	want := resolvedTextEmbedModel(cfg)
	if want != "" && baseline.EmbedModel != want {
		return fmt.Sprintf("stale: model %q, configured %q", baseline.EmbedModel, want)
	}
	chunks, transcriptsOnly, reason := storedEmbeddedCorpusShape(ctx, a, cfg)
	if reason != "" {
		return "cannot verify the cache against the index: " + reason
	}
	if chunks != int64(baseline.Chunks) {
		return fmt.Sprintf("stale: computed over %d chunks, the index holds %d", baseline.Chunks, chunks)
	}
	if transcriptsOnly != (baseline.TranscriptP25 != nil) {
		return "stale: the cached quantile does not match the indexed representations"
	}
	if expected := retrieval.EvidenceBaselineKey(cfg.Providers().EmbedIdentity(), want, int(chunks)); cachedKey != expected {
		return "stale: the embed identity changed"
	}
	return ""
}

// Read the count and transcript classification used by retrieval without
// starting a daemon or loading the vector index.
func storedEmbeddedCorpusShape(ctx context.Context, a *App, cfg config.Config) (int64, bool, string) {
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		return 0, false, "no index store"
	}
	st := a.storeForConfig(cfg)
	defer func() { _ = st.Close() }()
	sqliteStore, ok := st.(*store.SQLiteStore)
	if !ok {
		return 0, false, "store is not SQLite-backed"
	}
	if err := sqliteStore.Init(ctx); err != nil && !errors.Is(err, model.ErrNotImplemented) {
		return 0, false, fmt.Sprintf("initialize store: %v", err)
	}
	chunks, transcriptsOnly, err := sqliteStore.EmbeddedCorpusShape(ctx)
	if err != nil {
		return 0, false, err.Error()
	}
	return chunks, transcriptsOnly, ""
}

// resolvedTextEmbedModel is the text embedding model the configuration
// resolves, or "" when no embed provider resolves (the provider check above
// reports that on its own row).
func resolvedTextEmbedModel(cfg config.Config) string {
	prof, err := cfg.Providers().Resolve(provider.CapEmbed)
	if err != nil {
		return ""
	}
	text, _ := provider.EffectiveEmbedModels(prof)
	return strings.TrimSpace(text)
}

// egressCheck reports, per content-carrying capability (embed, chat, ocr,
// stt), whether the resolved provider's effective endpoint is a public /
// third-party host — meaning corpus content leaves this machine — or a
// local/loopback/LAN endpoint (no egress). It exists so an operator with a
// data-residency / on-prem requirement can VERIFY "nothing leaves the host"
// from the resolved configuration instead of inferring it from the absence of
// cloud base_urls (#493).
//
// The check is purely informational and never fails or warns: sending corpus
// content to a cloud provider is the intended default for most users, not a
// misconfiguration, so it stays at "ok" and puts the verdict in Detail. All
// work is local config resolution and host classification — no network is
// touched, so the row is cheap and always safe to run.
//
// A capability that does not resolve (not configured) is skipped: an
// unconfigured provider sends nothing. When a resolved profile has no explicit
// base_url, the effective host is the provider kind's built-in default (e.g.
// kind: mistral -> api.mistral.ai), so a happy-path cloud setup is correctly
// reported as egress even though its base_url is blank.
// sttRoutesCheck reports the resolved STT route table (SPEC §8.2.4): the
// language identifier when one is bound, each language route's candidates in
// order with the model each binds and its eligibility under
// media.stt.require_validation, and the on_route_error policy. A language whose
// candidates are all ineligible is a warning naming the default profile that
// decodes it instead. With nothing configured the check reports that
// positively, because an omitted line and a clean configuration read the same
// (§7.7). The informational stt_validation fields are surfaced unchanged. The
// check also counts the transcripts that hold a route-fallback result and names
// when the next is due (SPEC §8.2.4, spec 0.82.0), and says so positively when
// there is none.
func sttRoutesCheck(ctx context.Context, cfg config.Config) doctorCheck {
	const name = "stt_routes"
	fallbacks := routeFallbackSummary(ctx, cfg)
	identifier := strings.TrimSpace(cfg.MediaSTTLanguageIdentifier)
	if identifier == "" && len(cfg.MediaSTTLanguageProviders) == 0 {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no language routes configured: the default STT profile decodes every language; " + fallbacks}
	}
	byName := cfg.Providers().ByName()
	defName, _, hasDefault := ingest.ResolveSTTProviderModel(cfg)
	if !hasDefault {
		defName = "(none)"
	}
	var parts []string
	if identifier != "" {
		scope := strings.ToLower(strings.TrimSpace(cfg.MediaSTTLanguageScope))
		if scope == "" {
			scope = "item"
		}
		parts = append(parts, fmt.Sprintf("identifier %s (%s) under %s scope, probe %ds",
			identifier, sttModelLabel(byName[identifier]), scope, cfg.MediaSTTLanguageProbeSec))
	}
	langs := make([]string, 0, len(cfg.MediaSTTLanguageProviders))
	for lang := range cfg.MediaSTTLanguageProviders {
		langs = append(langs, lang)
	}
	sort.Strings(langs)
	var uneligible []string
	for _, lang := range langs {
		line, eligible := sttRouteLine(cfg, byName, lang)
		if eligible == 0 {
			uneligible = append(uneligible, lang)
		}
		parts = append(parts, line)
	}
	policy := strings.TrimSpace(cfg.MediaSTTOnRouteError)
	if policy == "" {
		policy = "fail"
	}
	parts = append(parts, "on_route_error="+policy, "route_retry_after="+cfg.MediaSTTRouteRetryAfter.String(), fallbacks)
	detail := strings.Join(parts, "; ")
	if len(uneligible) > 0 {
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: fmt.Sprintf(
			"%s. No eligible candidate for %s under media.stt.require_validation: the default profile %s decodes them; add an stt_validation record or route them explicitly",
			detail, strings.Join(uneligible, ", "), defName)}
	}
	return doctorCheck{Name: name, Status: doctorStatusOK, Detail: detail}
}

// routeFallbackSummary counts the live transcripts that hold a route-fallback
// result (SPEC §8.2.4) and names when the next is due: the earliest
// route_fallback_at plus media.stt.route_retry_after, or "due on the next run"
// when one records no valid time, its route_fallback_by is absent or is not the
// current default profile, the interval is 0, or the policy is fail. It also
// counts the retries that could not run (a host problem) and, under fail, the
// transcripts whose dropped windows are decoded again on every run. Each line
// is stated positively when its count is 0.
func routeFallbackSummary(ctx context.Context, cfg config.Config) string {
	records, err := routeFallbackRecords(ctx, cfg)
	if err != nil {
		return "route-fallback transcripts unknown: " + err.Error()
	}
	if len(records) == 0 {
		return "no route-fallback transcripts; every due route-fallback retry ran"
	}
	parts := []string{
		fmt.Sprintf("%d route-fallback transcript(s), %s", len(records), routeFallbackNextDue(cfg, records, time.Now().UTC())),
		routeFallbackSkipLine(records),
	}
	if !cfg.RouteErrorFallsBack() {
		parts = append(parts, routeFallbackFailCostLine(records))
	}
	return strings.Join(parts, "; ")
}

// routeFallbackSkipLine counts the fallback results whose last due retry could
// not run, with the first reason.
func routeFallbackSkipLine(records []model.RouteFallbackRecord) string {
	n, reason := 0, ""
	for _, r := range records {
		if r.SkipReason != "" {
			if n == 0 {
				reason = r.SkipReason
			}
			n++
		}
	}
	if n == 0 {
		return "every due route-fallback retry ran"
	}
	return fmt.Sprintf("%d route-fallback retries could not run: %s", n, reason)
}

// routeFallbackFailCostLine counts, under on_route_error: fail, the transcripts
// whose dropped windows their route decodes again on every run. A route that
// stays broken costs one decode per window per run there.
func routeFallbackFailCostLine(records []model.RouteFallbackRecord) string {
	transcripts, windows := 0, 0
	for _, r := range records {
		if r.DroppedCachedWindows > 0 {
			transcripts++
			windows += r.DroppedCachedWindows
		}
	}
	if transcripts == 0 {
		return "no transcript holds a window dropped under on_route_error=fail"
	}
	return fmt.Sprintf("%d window(s) in %d transcript(s) dropped under on_route_error=fail; their route decodes them again on every run", windows, transcripts)
}

// routeFallbackRecords reads the fallback records from the index through a
// read-only connection: a diagnostic never initialises, migrates or locks a
// live index. No index yet is no records.
func routeFallbackRecords(ctx context.Context, cfg config.Config) ([]model.RouteFallbackRecord, error) {
	metaPath := filepath.Join(cfg.StateDir, "meta.sqlite")
	if _, err := os.Stat(metaPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return store.ReadRouteFallbackTranscripts(ctx, metaPath)
}

// routeFallbackNextDue names when the next fallback result is due (SPEC
// §8.2.4), with the same decision the ingest gate makes
// (ingest.DecideRouteFallback).
func routeFallbackNextDue(cfg config.Config, records []model.RouteFallbackRecord, now time.Time) string {
	defName, defModel, _ := ingest.ResolveSTTProviderModel(cfg)
	policy := ingest.RouteFallbackPolicy{
		Fail:       !cfg.RouteErrorFallsBack(),
		RetryAfter: cfg.MediaSTTRouteRetryAfter,
		Producer:   strings.TrimSpace(defName) + "|" + strings.TrimSpace(defModel),
	}
	var earliest time.Time
	for _, r := range records {
		// The same decision the gate makes: a transcript with a window dropped
		// while the cache keeps its text is processed on the next run.
		dropped := ingest.DroppedNone
		switch {
		case r.DroppedCachedWindows > 0:
			dropped = ingest.DroppedCached
		case r.Dropped:
			dropped = ingest.DroppedWithoutText
		}
		d := ingest.DecideRouteFallback(policy, r.At, r.By, dropped, now)
		if d.Due {
			return "due on the next run"
		}
		if earliest.IsZero() || d.NextDue.Before(earliest) {
			earliest = d.NextDue
		}
	}
	return "next due " + earliest.UTC().Format(time.RFC3339)
}

// sttRouteLine renders one language's candidates in order, each with the model
// it binds, its validation records for the language, and its eligibility under
// media.stt.require_validation, and counts the eligible ones.
func sttRouteLine(cfg config.Config, byName map[string]provider.Profile, lang string) (string, int) {
	cands := cfg.MediaSTTLanguageCandidates[lang]
	if len(cands) == 0 {
		cands = []string{cfg.MediaSTTLanguageProviders[lang]}
	}
	eligible := 0
	descs := make([]string, 0, len(cands))
	for _, cand := range cands {
		prof := byName[cand]
		desc := cand + " (" + sttModelLabel(prof) + ")"
		if rec := sttValidationLabel(prof, lang); rec != "" {
			desc += " validated " + rec
		}
		if cfg.MediaSTTRequireValidation && !prof.ValidatedFor(lang) {
			desc += " INELIGIBLE: no stt_validation record for " + lang
		} else {
			eligible++
		}
		descs = append(descs, desc)
	}
	return lang + " -> " + strings.Join(descs, " > "), eligible
}

// sttModelLabel names a profile's STT model for the doctor line, or says that
// the endpoint's own default decodes when the profile binds none.
func sttModelLabel(prof provider.Profile) string {
	if m := strings.TrimSpace(prof.STTModel); m != "" {
		return m
	}
	return "endpoint default model"
}

// sttValidationLabel renders a profile's stt_validation records for one
// language exactly as the operator wrote them (SPEC §8.2.3: method and score
// are informational and surfaced unchanged), joined when there are several.
func sttValidationLabel(prof provider.Profile, lang string) string {
	key := provider.PrimarySubtag(lang)
	var out []string
	for _, v := range prof.STTValidation {
		if provider.PrimarySubtag(v.Language) != key {
			continue
		}
		fields := make([]string, 0, 4)
		for _, f := range []string{v.Method, v.Sample, v.Score, v.Date} {
			if f = strings.TrimSpace(f); f != "" {
				fields = append(fields, f)
			}
		}
		out = append(out, "["+strings.Join(fields, ", ")+"]")
	}
	return strings.Join(out, " ")
}

func egressCheck(cfg config.Config) doctorCheck {
	const name = "egress"
	res := cfg.Providers()
	// Ordered so the detail reads the same regardless of map iteration; each pair
	// is a corpus-content-carrying capability.
	//
	// rerank and tts are here because they carry content outward exactly as the
	// others do, and leaving them out made this check's positive verdict false
	// (#979). A reranker is sent the candidate CHUNK TEXTS: cohere's client POSTs
	// {query, documents} to api.cohere.com. Rerank is also activated by
	// credential presence alone, so a stale COHERE_API_KEY from another project
	// turns it on without anything in the config naming it, which is precisely
	// the case an operator needs this check to catch. tts is sent the text it is
	// asked to speak.
	//
	// A capability MUST NOT be omitted from this list quietly: the check makes an
	// absolute claim ("no third-party egress"), and an unexamined path folded
	// into that claim is worse than no check.
	caps := []struct {
		label string
		cap   provider.Capability
	}{
		{"embed", provider.CapEmbed},
		{"chat", provider.CapChat},
		// vision sends corpus images (video frames) out: SPEC §8.1.10.
		{"vision", provider.CapVision},
		{"ocr", provider.CapOCR},
		{"stt", provider.CapSTT},
		{"rerank", provider.CapRerank},
		{"tts", provider.CapTTS},
	}

	// Group public destinations by host so the same provider serving several
	// capabilities renders once (e.g. "api.mistral.ai (embed, chat, ocr)").
	byHost := map[string][]string{}
	hostOrder := []string{}
	resolvedAny := false
	// Capabilities whose configured base_url could not be parsed, so this check
	// cannot say where their content goes.
	var unreadable []string
	for _, c := range caps {
		prof, err := res.Resolve(c.cap)
		if err != nil {
			continue // capability not configured -> nothing egresses for it
		}
		resolvedAny = true
		host := effectiveProviderHost(prof)
		if host == "" {
			// Two different states share this value, and only one of them is
			// safe to fold into a no-egress verdict.
			//
			// A self-hosted kind with no base_url has no known endpoint: it
			// contacts nothing until configured, and other checks surface that.
			//
			// A base_url that is SET but unparseable is the operator naming a
			// destination this check then failed to read. Counting that as local
			// is a guess, and the guess is in the direction that produces a
			// reassuring answer. It is reported instead.
			if strings.TrimSpace(prof.BaseURL) != "" {
				unreadable = append(unreadable, c.label)
			}
			continue
		}
		if hostIsLocal(host) {
			continue // loopback / LAN / self-hosted
		}
		if _, seen := byHost[host]; !seen {
			hostOrder = append(hostOrder, host)
		}
		byHost[host] = append(byHost[host], c.label)
	}

	if !resolvedAny {
		return doctorCheck{Name: name, Status: doctorStatusOK, Detail: "no content providers resolved"}
	}
	// An unreadable endpoint outranks the CLEAN verdict: the whole value of this
	// check is that "no third-party egress" is a statement and not a hope. It
	// must not outrank a CONFIRMED one, though. Returning only the uncertainty
	// would hide a destination we positively know about behind one we do not,
	// which trades a known fact for a caveat.
	if len(unreadable) > 0 {
		sort.Strings(unreadable)
		detail := fmt.Sprintf(
			"cannot say where content goes: %s has a base_url this check could not parse. "+
				"Fix or remove it; until then no egress verdict covers it.",
			strings.Join(unreadable, ", "))
		if known := thirdPartyDestinations(hostOrder, byHost); known != "" {
			detail = "corpus content egresses to third-party host(s): " + known + ". " + detail
		}
		return doctorCheck{Name: name, Status: doctorStatusWarn, Detail: detail}
	}
	if len(hostOrder) == 0 {
		return doctorCheck{Name: name, Status: doctorStatusOK,
			Detail: "no third-party egress: all resolved providers target local/loopback or private/LAN endpoints " +
				"(checked embed, chat, ocr, stt, rerank, tts)"}
	}
	return doctorCheck{Name: name, Status: doctorStatusOK, Detail: fmt.Sprintf(
		"corpus content egresses to third-party host(s): %s. For an on-prem/no-egress setup, see 'Fully local / no-egress setup' in docs/configuration.md.",
		thirdPartyDestinations(hostOrder, byHost))}
}

// thirdPartyDestinations renders "host (cap, cap); host (cap)" for the public
// destinations found, sorted. Shared so the uncertainty verdict reports the same
// confirmed destinations the clean-path verdict would have.
func thirdPartyDestinations(hostOrder []string, byHost map[string][]string) string {
	if len(hostOrder) == 0 {
		return ""
	}
	sort.Strings(hostOrder)
	parts := make([]string, 0, len(hostOrder))
	for _, h := range hostOrder {
		parts = append(parts, fmt.Sprintf("%s (%s)", h, strings.Join(byHost[h], ", ")))
	}
	return strings.Join(parts, "; ")
}

// kindDefaultHost maps a provider kind to the cloud host its client contacts
// when a profile sets no explicit base_url. It mirrors the defaultBaseURL
// constants in the per-provider clients (internal/{mistral,openai,anthropic,
// gemini,cohere,elevenlabs}). Self-hosted-only kinds (whisper/omniembed/colbert
// and the credential-less `local` openai profile) have no cloud default and are
// intentionally absent, so a blank base_url on those resolves to no host.
var kindDefaultHost = map[provider.Kind]string{
	provider.KindMistral:    "api.mistral.ai",
	provider.KindOpenAI:     "api.openai.com",
	provider.KindAnthropic:  "api.anthropic.com",
	provider.KindGemini:     "generativelanguage.googleapis.com",
	provider.KindCohere:     "api.cohere.com",
	provider.KindElevenLabs: "api.elevenlabs.io",
}

// effectiveProviderHost returns the hostname the resolved profile will actually
// contact: the host of its explicit base_url when set, else the kind's built-in
// cloud default. Returns "" when neither is known (a self-hosted kind whose
// base_url was left unset — misconfigured, surfaced by other checks, not egress
// to a known third party).
func effectiveProviderHost(prof provider.Profile) string {
	if raw := strings.TrimSpace(prof.BaseURL); raw != "" {
		if h := hostFromBaseURL(raw); h != "" {
			return h
		}
		return ""
	}
	return kindDefaultHost[prof.Kind]
}

// hostFromBaseURL extracts the lowercased hostname (no port) from a provider
// base_url. It tolerates a scheme-less value (e.g. "gpu-vps:9001") by parsing
// it as an authority.
func hostFromBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err == nil && u.Host != "" {
		return strings.ToLower(u.Hostname())
	}
	// The reparse is ONLY for a value that names no TRANSPORT scheme. Applied to
	// one that does, it manufactures a host out of a typo: "http://[::1" becomes
	// "http://http://[::1", whose host parses as "http" — a bare single-label
	// name, which hostIsLocal treats as LAN. A mistyped PUBLIC endpoint would
	// then be certified as no-egress, which is the one answer this check must
	// never give by accident (#979).
	//
	// The test is the scheme and NOT the "://" substring, because a single slash
	// is enough to lose the host: url.Parse("https:/api.example.com") succeeds
	// with scheme "https" and an EMPTY host, and the reparse then yields "https".
	//
	// It is also not "any scheme". url.Parse reads the documented scheme-less
	// form "gpu-vps:9001" as scheme "gpu-vps" with an empty host, so rejecting
	// every scheme-bearing value would break exactly the case the reparse exists
	// for. Only a value naming a scheme this client actually speaks is malformed
	// when it carries no host.
	if err == nil && isTransportScheme(u.Scheme) {
		return ""
	}
	if strings.Contains(raw, "://") {
		return ""
	}
	// Scheme-less: reparse with a scheme so host/port split correctly.
	if u2, err2 := url.Parse("http://" + raw); err2 == nil && u2.Host != "" {
		return strings.ToLower(u2.Hostname())
	}
	return ""
}

// isTransportScheme reports whether s names a scheme a provider client speaks.
// A value carrying one of these but no host is malformed, not a host:port.
func isTransportScheme(s string) bool {
	switch strings.ToLower(s) {
	case "http", "https":
		return true
	}
	return false
}

// hostIsLocal reports whether host denotes a loopback, private/LAN, or
// otherwise non-public endpoint — i.e. one that does not send corpus content
// off the machine/network. A bare single-label hostname (no dot, e.g.
// "gpu-vps") is treated as LAN. Public FQDNs and public IPs return false.
func hostIsLocal(host string) bool {
	// The classifier moved to netutil so the tei transport rule (SPEC 8.1.1,
	// config validation) and this egress check agree on what "local" means.
	return netutil.IsLocalOrPrivateHost(host)
}

// renderDoctorReport emits checks as either JSON (one object with an
// "ok" rollup boolean + the checks array) or as a human-readable text
// block. Exit code is 0 unless any check is at error severity; warn
// does not fail the command so operators can keep using doctor in
// scripts that only care about hard failures.
func (a *App) renderDoctorReport(global globalOptions, checks []doctorCheck) int {
	exitCode := exitSuccess
	for _, c := range checks {
		if c.Status == doctorStatusError {
			exitCode = exitGeneric
			break
		}
	}

	if global.jsonOutput {
		_ = emitJSON(a.stdout, map[string]interface{}{
			"ok":     exitCode == exitSuccess,
			"checks": checks,
		})
		return exitCode
	}

	if !global.quiet {
		printDoctorChecks(a.stdout, checks)
	}
	return exitCode
}

// printDoctorChecks emits checks as one line per check, with a
// leading status tag so the output is easy to scan. Kept dependency-
// free of the styles package so it works identically under --quiet
// suppression and inside support-bundle captures.
func printDoctorChecks(out io.Writer, checks []doctorCheck) {
	for _, c := range checks {
		_, _ = fmt.Fprintf(out, "%-20s %-5s  %s\n", c.Name, c.Status, c.Detail)
	}
}
