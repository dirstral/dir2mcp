# Configure dir2mcp

## Configuration

### YAML configuration (`.dir2mcp.yaml`)

The primary on‑disk configuration file is `.dir2mcp.yaml` (created by `dir2mcp config init`).
Use it for persistent, non‑sensitive settings such as connector definitions, defaults, and other options
you might want to check into source control. Values defined here may be overridden at runtime by
environment variables.

A key that no setting claims does not fail the load. `dir2mcp up` prints one warning that
names every unrecognized key, then starts, so a typo or a stale key from an older release
is reported instead of being dropped in silence.
The maps `media.stt.language_providers` and `media.translate.glossary` are read only
in nested form under `media:`, one key per line. A dotted spelling, such as
`media.stt.language_providers: {ru: gigaam}` at the top level or inside `media:` and
`stt:`, or a dotted section line such as `media.stt:`, is an unrecognized key.

Comments follow YAML. A `#` at the start of a line, or after a space or tab
outside quotes, starts a comment, so `key: value  # note` reads as `value`. A `#`
with no space before it (`a#b`) or inside quotes (`"Team #1"`) is part of the
value. Quote the whole value when it contains ` #`, so that the value starts with
the quote: `name: "Team #1"`. Written without quotes, `name: Team #1` reads as
`Team`, and in `name: Team "A #1"` the quotes are part of a plain value, so
`#1"` is still a comment. Before #1142 the comment was kept in the value.

#### Chunking keys

```yaml
chunking:
  max_tokens: 0        # 0 = the chunker default
  overlap_tokens: 0    # must be smaller than max_tokens when max_tokens is set
```

`chunking.strategy` is **not** a setting. Releases before this one accepted the key, saved
it, and never read it: chunking is selected per document type (characters for text, line
windows for code, time windows for a transcript), and the canonical spec defines no
strategy selector. The key is now unrecognized, so a config that still carries it loads
with the warning above and no longer publishes the key back into the saved config or the
effective snapshot.

#### Ingest size cap

```yaml
ingest:
  max_file_mb: 20      # default: 20
```

`ingest.max_file_mb` is the per-file size policy, and it is enforced as a bound on the
reads themselves, not only as a check at discovery. Discovery refuses a file over it, and
so does every read that follows: the document read, the subtitle sidecar, the
object-store download, the multimodal media read, the on-demand `annotate` /
`transcribe` reads, and the `open_file` raw-text read. A check only measures a file at
one instant; a file that grows afterwards, or an object that serves more bytes than it
listed, is caught by the read. `open_file` reads the whole source, up to the cap, and
checks all of it against the secret patterns before it returns a window. A source over
the cap returns `FILE_TOO_LARGE`, because ingest never checked or indexed it either.

During indexing a file over the cap is a **skip, not an error**: it keeps a visible
`skipped` row with reason `size_cap`, it is counted in the skip breakdown `dir2mcp status`
reports, and its chunks leave retrieval. It was refused by policy, not by a failure, so it
never lands in the failure list. On a tool request the refusal is reported as
`FILE_TOO_LARGE`, which names the setting instead of a generic failure.

With `media.variants.group: true` (SPEC §8.6.5) the cap judges the rendition the group
ends on, not every rendition. Grouping runs first, over every rendition that exists, and
the cap then decides which of them may be ingested: the media is indexed as the best
rendition that fits. A rendition grouping discards leaves no row at all, whichever side
of the cap it fell. Discovery says so when the two settings meet: it logs which rendition
the media ends on and how many renditions the cap excluded, and, when no rendition fits,
it records one `size_cap` skip for the media on the rendition the policy would have
chosen. With grouping off (the default) every file is judged on its own, as before.

Raw text now follows this setting exactly. Earlier releases gated raw-text indexing on a
hard-coded 10 MiB, so a 15 MiB text file was admitted by the configured cap and then
failed anyway. Text, code, markdown, data and HTML files between 10 MiB and the
configured cap are indexed. To keep the old ceiling, set `max_file_mb: 10`.

Zero or a negative value is not "unlimited": it selects the built-in default bound.

#### Media identity: hash the whole file or a sample

```yaml
ingest:
  media_identity: full   # default: full | sampled
```

dir2mcp decides whether a document changed by its content hash. For audio and
video, `full` (the default) hashes the whole file, which means the first scan
reads every media file in full, even one whose transcript then comes from a
subtitle sidecar and whose bytes are never used. On a large video archive that
read is most of the first pass: tens of terabytes over NFS.

`sampled` hashes the file's size plus three fixed 4 MiB slices: the start, the
middle and the end. The whole file is then read only when a representation needs
its bytes, which is speech-to-text or direct media embedding. A subtitle sidecar
removes only the speech-to-text read. Thus a subtitled video is not read in full
only to hash it. If direct media embedding is on, that step still reads the
whole file.

The exact digest bytes (the domain tag, the size, the slice offsets and the
sidecar fold) and three test vectors are in
[SPEC §7.6](../dirstral-spec/docs/SPEC.md). In short: SHA-256 over
`dir2mcp-media-identity-v1`, one `0x00` byte, the size as ASCII decimal, one
`0x00` byte, then the slices at offset 0, at `floor(size/2) - 2 MiB` and at
`size - 4 MiB`. A file of 12 MiB or less is hashed whole.

| | `full` | `sampled` |
|---|---|---|
| Bytes read for a subtitled 1 GB video, with no direct media embedding | 1 GB | 12 MiB |
| Detects an edit that keeps the same size and only touches bytes outside the three slices | yes | no |
| Media no larger than 12 MiB | whole file | whole file, same hash as `full` |

The blind spot is an in-place edit that rewrites bytes outside the slices
without changing the file's length. Transcoded media is not edited that way. Keep
`full` for a corpus where it might be.

Switching an existing corpus between the two changes every large media
document's identity once, so the next scan re-processes them. Transcripts come
from the transcript cache, so speech-to-text does not run again. Under
`media.batch.two_phase`, the translation pass also skips its read when there is
nothing to translate: a transcript that came from a sidecar, or translations
already present for the current models.

#### Retrieval answer keys

```yaml
rag:
  generate_answer: true   # false serves every ask as search-only
  k_default: 15           # hits for a request that sends no k (1..50)
```

`rag.k_default` sets how many hits a request that omits `k` gets. It applies to every
tool that takes a `k`: `search`, `ask`, `related`, `ask_audio` and `transcribe_and_ask`,
plus the `ask` and `search` CLI commands. Precedence is fixed: the `k` on the request,
then `rag.k_default`, then the shipped default of 15.

The value carries the same `1..50` bound as the request field. A value outside it fails
at startup with `CONFIG_INVALID`, because a default that asks for a `k` the tools forbid
would otherwise only fail later, on a request the operator never wrote.

`k` also sets how much evidence the answer reasons over, up to `rag.max_context_chars`
(20000 by default). That character budget is the only bound: a larger `k` gives the model
more documents and not only a longer citation list. The budget is divided into equal
shares, one per document, and no share falls below 400 characters, so the budget caps the
document count as well. A document longer than its share is sent as a match-centered
window of that share, and the text past the window does not reach the model. Short chunks
(a recognition annotation runs to about 130 characters) therefore fit whole and the whole
result set can reach the prompt; long ones (a PDF page) fill the budget sooner.

The served tool schemas advertise the **effective** value. `tools/list` reports
`"default": <your k_default>` for `k`, so a client that reads the schema and sends the
advertised number explicitly gets the same result as a client that omits the field.

`rag.generate_answer: false` turns answer generation off for the whole server. Every
`ask`, `ask_audio` and `transcribe_and_ask` request then behaves as `mode=search_only`:
the response shape is unchanged, `answer` is `""`, `citations` is `[]`, and the retrieval
hits are still returned. No chat provider is called. A request cannot switch generation
back on, so `mode=answer` is served as search-only rather than refused.

#### Grounding check

`rag.verify_faithfulness: true` reads each generated answer back against the exact
passages the model was shown, and withholds the answer when a claim is not supported.
It is **off by default**, because it costs one extra generation call per answered
request.

It is the refusal setting for a question that is **on topic but unanswered**: such a
question retrieves evidence as strong as an answerable one, so no similarity
threshold (the guard below) can separate them. Measured on the end-to-end benchmark
with local models (`bench/results/2026-09-28-local-qwen2.5-7b-verify/`, 120
questions, `qwen2.5:7b-instruct-q4_K_M`): refusals of unanswerable questions rise
from 25% to 75%, answers that contain a gold answer fall from 75% to 67.5%, false
refusals of answerable questions rise from 6.2% to 22.5%, and the p50 latency goes
from 10.9 s to 16.7 s. Turn it on when a wrong answer costs more than a missed one.

The evidence verdict and this check answer different questions. The verdict says whether
the retrieved material is relevant. It cannot say whether the answer reports what that
material states, and the two come apart. A corpus that records `Buddy Kennedy
challenged (pitch result), call on the field was confirmed` can answer "who was ejected"
with `Buddy Kennedy was ejected`: the passage really is the nearest material to the
question, so the verdict correctly reads `sufficient`, and the rename from `challenged`
to `ejected` survives. Only reading the answer back catches it.

A withheld answer keeps the shape of every other refusal: the answer text says the claim
could not be verified, `citations` is empty, and the retrieval hits are still returned so
the reader can judge the material. `evidence` still reports what the evidence was
worth, because what failed is the answer and not the retrieval.

The result carries a second verdict, `faithfulness`, so a client can tell these apart
without reading prose:

| value | meaning |
| --- | --- |
| `verified` | the answer was checked and every claim was supported |
| `unsupported` | at least one claim was not supported, so the answer was withheld |
| `unchecked` | verification produced no verdict, and this is the default |

`unchecked` is not a weak `verified`. It says no answer-level judgement is available,
which happens both when the check is off and when it ran and could not finish.

Read the two verdicts together. `evidence` describes the **retrieval**, `faithfulness`
describes the **answer**, and they move independently: a withheld answer still carries
the verdict its retrieval earned, normally `evidence: sufficient`. A client that reads
only `evidence` therefore sees a healthy verdict on a refusal and takes it for an
answer, which is the reason the second field exists.

The check fails open. When the verifier cannot be reached the answer is published
unchecked and the failure is logged, because dropping every answer during a provider
outage would turn a trust feature into an availability problem.

#### Answer language

The default system prompt tells the model to answer in the language of the
**question**. It asks for a Russian answer to a Russian question about a Russian archive,
and for an English answer when a partner asks the same archive in English. The rule ships
with the prompt, so it needs no configuration. Compliance still rests with the chat
model: a weak model can ignore any instruction, so check yours if answers arrive in the
wrong language.

A question that mixes languages resolves to its dominant language. The same rule covers
the short conversational reply the server sends when a message asks for nothing from the
corpus.

The language of the retrieved documents does not select the answer language. A
multilingual corpus holds several languages at once, so the context names no single one.
The person who asks is the person who reads, so the question is the anchor.

The prompt also tells the model to refuse a language switch demanded by a retrieved
document. Document text reaches the model inside untrusted-data markers, and the prompt
rejects every instruction found there, a language change included.

The server also checks the answer after the model writes it. It counts the letters of
each script it knows in the question and in the answer: Latin, Cyrillic, Greek, Arabic,
Hebrew, Devanagari, Han, Hiragana, Katakana, Hangul, Georgian, Armenian, Thai, Bengali,
Tamil and Ethiopic. A text in another script has no clear script, so the check does not
run on it. Han, Hiragana and Katakana count as one script. Only the answer's own words
count: a `Sources:` footer, citation tags, link URLs, code and passages in quotation
marks do not, so an English answer that quotes a Russian document is still an English
answer.
When both have a clear script and the two differ, for example a Chinese answer to an
English question, the server asks the model for the answer once more, with an instruction
that names the script of the question. The second answer replaces the first only when it
is in the script of the question. Otherwise the first answer stays. This costs at most one
extra generation, and only on a mismatch. The check follows the answer-language rule: when
your `rag.system_prompt` drops that rule, the check does not run. Each mismatch writes one
line to the server log. The check sees the script, not the language, so it does not catch
a Spanish answer to an English question.

To pin one answer language for all requests, write your own `rag.system_prompt`. It
replaces the shipped grounding rule, answer-language rule and `[rel_path]` citation rule,
so keep in your text the ones you still want.

#### Reference a shipped rule, do not copy it

Keep a shipped rule by REFERENCE. Write `${rag.answer_language_rule}` or
`${rag.citation_rule}` in your `rag.system_prompt`, and the server replaces each one with
the rule this version ships.

A copy goes stale, and it goes stale in silence. The server matches both rules exactly:
the trailing answer-language reminder is appended only when the prompt in force states the
answer-language rule, and a client parses the bracketed tag the citation rule asks for. A
release that rewords a rule therefore disarms every prompt that reproduced the previous
wording. Config load still passes, the daemon still starts, answers still come back, and
only the quality changes. A reference cannot go stale, because it names the rule instead
of restating it.

The reference is resolved when the prompt is loaded, never when it is saved. Your config
file keeps the token, so the next release reaches you without an edit. A misspelled name
inside the `${rag.*}` namespace is a config error at startup. Any other `${...}` text is
prompt text and is left alone.

A prompt that still holds part of a shipped rule, from a copy made before this, is
reported at load:

```
warning: rag.system_prompt reproduces PART of the shipped rag.answer_language_rule but not
all of it. That is a copy taken from an older release: ...
```

The report changes nothing on its own. Replace the copied sentences with the reference to
clear it.

The setup wizard's `legal` and `code` profiles write these references, so a config the
wizard generates tracks the server too.

#### The untrusted-data guard is not replaceable

`rag.system_prompt` supplies domain rules only. The server appends the untrusted-data
guard to every RAG system prompt, after your text, and there is no setting that switches
it off. The guard explains the markers that wrap each retrieved document, so it must reach
the model whatever the prompt says. A prompt that already ends with the guard, for
example a copy of the shipped one, keeps a single copy: nothing is appended twice. A
prompt that quotes the guard and then writes more still gets the guard appended, because
the guard must be the last rule the model reads.

The setup wizard's `legal` and `code` profiles are domain rules of this kind, and they
gain the guard the same way.

### Which files are processed first (`ingest.priority_list`)

By default each scan processes files in relative-path order. To process some
files first, for example the newest videos of a large backlog, name them in a
list file:

```yaml
ingest:
  priority_list: priority.txt   # relative to the corpus root; default: empty
```

The file holds one corpus-relative path per line, with `/` separators. A line
can name a file or a directory; a directory covers every file under it. Lines
that start with `#` and blank lines are skipped. Files that a line covers are
processed first, in the order of the lines; every other file follows in
relative-path order. A line that is exactly `*` stands for those other files
and places them where it stands: put `*` first to process files added since
the list was made (new uploads) before the listed ones. That holds only for a
new file that no line covers: a new file under a listed directory keeps that
directory's place. The list changes only
the order: the same files are indexed and produce the same output.

The list is read at the start of each scan, so you can regenerate it between
runs. A missing or unreadable list, and a line that is absolute or contains
`..`, is logged as a warning and the scan goes on without it. The environment
variable `DIR2MCP_INGEST_PRIORITY_LIST` overrides the key.

For an archive whose paths carry no date, a list of folders sorted newest first
works well. In a hash tree where each video has its own folder, that folder's
own date changes whenever a file in it is written (write-back included), but
the date of the folder one level up records when the video arrived, even after
a re-encode changed the file dates. For a tree whose video folders sit 20
levels deep:

```bash
cd /path/to/corpus
{ echo '*'; find . -mindepth 19 -maxdepth 19 -type d -printf '%T@ %P\n' \
  | sort -rn | cut -d' ' -f2-; } > priority.txt
```

The `*` line first keeps uploads made after the list was built at the front:
each upload gets a new folder, which no line names yet. (An upload into a
folder the list already names would keep that folder's place.) Regenerate the
list now and then (a nightly job is enough) so those uploads also take their
place in date order.

### Environment variables (overrides / secrets)

Sensitive keys and temporary runtime overrides are supplied via environment variables. They take
precedence over entries in the YAML file and are convenient for API keys, tokens, or settings that
vary by deployment. The commonly used variables are:

| Variable | Required | Description |
|---|---|---|
| `MISTRAL_API_KEY` | Conditional | Required for embeddings, Mistral-based extraction/STT, and generation; not required for docling-only read-only extraction flows |
| `DIR2MCP_SKIP_EMBED_PROBE` | No | When set to any non-empty value, skips the startup embedding-credential probe (a one-shot embed that validates the key/model before serving). Provider resolution and adapter-build checks still run; only the network probe is skipped, so an invalid credential resurfaces at first real embed instead of at startup. Intended for air-gapped bring-up and hermetic CI |
| `DIR2MCP_INGEST_EXTRACTOR` | No | Extraction mode: `auto` (default), `docling`, `docling-serve`, `pandoc`, `libreoffice`, `mistral`, or `off` |
| `DIR2MCP_DOCLING_COMMAND` | No | Optional local command template for document extraction (default: `docling --to json --output {output} {input}`). dir2mcp replaces `{input}` with the document path and `{output}` with a new temporary directory for each call, then reads the output file from that directory (JSON with the default template). Do not use `--output -`: docling writes a file named `-` and dir2mcp reads no output. When set/available, it is preferred for PDF/image/office-style document extraction. The default requests structured JSON so ingestion preserves reading order, section hierarchy, and per-element page/bbox provenance (region citations); a custom `--to md` template still works and falls back to flat Markdown |
| `DIR2MCP_DOCLING_SERVE_URL` | No | HTTP endpoint of a running [docling-serve](https://github.com/docling-project/docling-serve) container (e.g. `http://127.0.0.1:5001`). Required when `ingest.extractor=docling-serve`; under `auto` it is used only when the docling CLI is not on `PATH` |
| `DIR2MCP_DOCLING_TIMEOUT_SEC` | No | Time limit in seconds for one docling CLI call on one document (default: `3600`). Must be an integer greater than `0`. Same as `ingest.docling.timeout_sec`; see [docling time limit per document](#docling-time-limit-per-document) |
| `DIR2MCP_LIBREOFFICE_TIMEOUT_SEC` | No | Time limit in seconds for one LibreOffice conversion of one legacy `.doc` file (default: `300`). Must be an integer greater than `0`. Same as `ingest.libreoffice.timeout_sec`; see [legacy Word .doc (libreoffice engine)](#legacy-word-doc-libreoffice-engine) |
| `DIR2MCP_INGEST_WATCH` | No | When `true`, a running `dir2mcp up` keeps a filesystem watcher live and incrementally indexes added/changed/deleted files (default: `false`) |
| `DIR2MCP_INGEST_WATCH_DEBOUNCE` | No | Per-file debounce window for coalescing editor write bursts before re-indexing (default: `500ms`) |
| _(Mistral endpoint)_ | — | The Mistral base URL is **not** configurable via an environment variable. To proxy Mistral or point at a private/custom endpoint, add a `providers:` entry with a `base_url` (see [Self-hosted / GPU-VPS provider endpoints](#self-hosted--gpu-vps-provider-endpoints-embed--ocr--stt)) |
| `DIR2MCP_AUTH_TOKEN` | No | Auth token override |
| `DIR2MCP_SERVER_NAME` | No | Override the MCP server name (and suggested `claude mcp add` alias). Defaults to a unique `dir2mcp-<slug>-<6-hex>` derived from the indexed directory |
| `DIR2MCP_SESSION_INACTIVITY_TIMEOUT` | No | Session inactivity timeout (default: `24h`) |
| `DIR2MCP_SESSION_TIMEOUT` | No | Deprecated alias for `DIR2MCP_SESSION_INACTIVITY_TIMEOUT`; still supported but deprecated |
| `DIR2MCP_SESSION_MAX_LIFETIME` | No | Maximum session lifetime |
| `DIR2MCP_HEALTH_CHECK_INTERVAL` | No | Connector health poll interval (default: `5s`) |
| `DIR2MCP_ALLOWED_ORIGINS` | No | Comma-separated additional browser origins |
| `DIR2MCP_X402_FACILITATOR_TOKEN` | No | x402 facilitator bearer token |
| `COHERE_API_KEY` | Optional | When set, auto-enables the post-fusion rerank stage (provider `cohere`); secret, never persisted to the config snapshot |
| `DIR2MCP_RERANK_ENABLED` | No | Tri-state override of the auto behavior: `false` forces reranking off even with a credential; `true` requires it (warns + falls back if no credential) |
| `DIR2MCP_RERANK_MODEL` | No | Cohere rerank model override (default: `rerank-v3.5`) |
| `ELEVENLABS_API_KEY` | No | ElevenLabs key for TTS/STT |
| `ELEVENLABS_BASE_URL` | No | ElevenLabs base URL (default: `https://api.elevenlabs.io`) |
| `GEMINI_API_KEY` | Optional | Google Gemini key; enables the `gemini` provider profile (embeddings, chat, and native STT/TTS via `generateContent`). Bind it explicitly to a capability (e.g. `model.embed.provider: gemini`, `stt.provider: gemini`) — auto-selection still prefers Mistral. Secret, never persisted |

For Homebrew and other installed workflows, you can persist this in `.dir2mcp.yaml`:

```yaml
ingest_extractor: auto
ingest_on_unsupported: lenient   # lenient (default) | strict
docling_command: docling --to json --output {output} {input}
```

### Storing credentials in the OS keychain

Provider API keys can live in the OS keychain (macOS Keychain, Linux Secret Service,
Windows Credential Manager) — encrypted at rest — instead of a plaintext `.env.local`:

```bash
dir2mcp config set-secret MISTRAL_API_KEY   # hidden prompt, or pipe: op read … | dir2mcp config set-secret MISTRAL_API_KEY
dir2mcp config secrets                       # show which keys are in the keychain / env (never prints values)
dir2mcp config rm-secret MISTRAL_API_KEY
```

Credentials resolve in the order defined by SPEC §16.1.1: **environment variable → OS
keychain → `.env.local` / `.env` file**. So an explicit env var always wins, a keychain
entry beats a plaintext file, and the keychain is consulted only for the built-in provider
keys (`MISTRAL_API_KEY`, `COHERE_API_KEY`, `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`,
`GEMINI_API_KEY`, `OPENROUTER_API_KEY`, `ELEVENLABS_API_KEY`). Keychain access is fail-open
(a missing entry or an unavailable/locked backend simply falls through to the file/env
sources) and can be turned off entirely with `DIR2MCP_DISABLE_KEYCHAIN=1`.

> **Background daemons:** a launchd/systemd service may not be able to unlock the keychain
> unattended. For always-on `service install` deployments, persist the credential to
> `.env.local` first with `dir2mcp config init` (`service install` warns when no persisted
> credential is present); the keychain is most useful for the interactive `dir2mcp up` / CLI.
> Resolution is fail-open, so a daemon that cannot read the keychain falls back to `.env.local`.

### Where dotenv files are read from

`dir2mcp` reads dotenv files from two directories, in this fixed order:

1. `<config dir>/.env.local`
2. `<config dir>/.env`
3. `<working dir>/.env.local`
4. `<working dir>/.env`

`<config dir>` is the directory that holds the resolved config file: the `--config`
path when you pass one, otherwise `.dir2mcp.yaml` in the working directory. `config
init` writes credentials to `<config dir>/.env.local`, so the file the wizard writes
is the first file the loader reads.

The rule is **first non-empty value wins**. The first file in that list that gives a
variable a non-empty value wins; the later files only fill in variables nobody
claimed yet. The environment and the OS keychain are consulted before the files
(SPEC §16.1.1), under the same rule: a variable exported as an empty string counts
as unset, so a dotenv file still fills it. When the config directory and the working
directory are the same (the common case), the list collapses to two files and
nothing changes.

When dotenv files exist in **both** directories, startup prints a warning that names
the files in precedence order. Values are never printed. A dotenv file that exists but
cannot be read fails the load with the path in the message; a dotenv file that is
absent is normal and silent.

### Which files are indexed

Each file is classified by name or extension first (SPEC §7.3). Common source
languages (for example `.go`, `.py`, `.ts`, `.mjs`, `.vue`, `.lua`, `.tf`,
`.proto`, plus `Makefile` and `Dockerfile`) index as code; prose and data
formats index as text; PDFs, images, audio and video go to the extractors below.

Audio is `.mp3`, `.wav`, `.m4a`, `.flac`, `.aac`, `.ogg` and `.opus`. Video is
`.mp4`, `.mov`, `.m4v`, `.mkv`, `.webm`, `.avi`, `.flv`, `.wmv`, `.mpg`, `.mpeg`,
`.mxf`, `.vob`, `.3gp` and `.m2ts` (any letter case). ffmpeg reads each of these
containers, so each one gets a transcript of its audio track, a duration and
time-span citations. Three extensions are shared with another format, so the
content decides:

- `.ts` and `.mts` are video when the file is an MPEG transport stream: the
  sync byte `0x47` starts each of the first five packets (three in a shorter
  file), with packets of 188 bytes, 192 bytes from offset 4 (the BDAV/M2TS
  variant) or 204 bytes (the variant with an error-correction trailer). The
  sync byte is the letter `G`, so the checked packets must also hold a byte
  that text never holds: a NUL byte, or a sequence that is not valid UTF-8.
  This check covers the whole of each checked packet, header and payload (a
  packet header alone can be plain ASCII). Any other `.ts` or `.mts` file is
  TypeScript code.
- `.mod` is video when the file starts with an MPEG program stream pack header
  (`00 00 01 BA`), as camcorder files do. Any other `.mod` file is sniffed like an
  unknown extension. `go.mod` is always data.

dir2mcp reads only the first 1 KiB of such a file to decide.

Any other file (an unknown extension, or a dotfile such as `.gitignore` or
`.editorconfig`) is sniffed: when its first 8 KiB is valid UTF-8 with no
NUL byte, it indexes as text. It stays skipped as binary when it looks binary,
when it is empty, when it holds a private key, and when it is a subtitle file
(a subtitle is read as the sidecar of its media).

After an upgrade that changes a classification, the next scan re-reads the
affected files. For example, a video in one of the containers above that an
older version stored as a binary skip, or a `.ts` transport stream that it
stored as code with an error, is indexed as video on the next incremental scan.
No reindex is necessary. That scan also retires the representations and chunks
that the old type indexed, so a file that is now video keeps no searchable code
chunk. This also holds for a camcorder `.mod` on an S3
corpus: a `.mod` object stored as binary is never skipped by the ETag fast
path, because only its first bytes can show a program stream. The cost is that
a `.mod` that is not video (a tracker music module, for example) is read again
on every scan, from the S3 object or the local file. Such files are rare and
small. One case waits: on an S3 corpus, an unchanged object with an unknown
extension that an older version stored as binary keeps that result until its
ETag changes. Only its bytes can show that it is text, and the S3 fast path
exists to avoid that read. Run `dir2mcp reindex` to re-sniff them.

### Secret patterns (`security.secret_patterns`, `security.secret_allow_patterns`)

A document whose content matches one of the `secret_patterns` regular
expressions is withheld as `secret_excluded`. For ingest, a list in your
config replaces the defaults, so copy the defaults into it when you only want
to add a rule. The tools that return text (`search`, `ask`, `related`,
`open_file`, `annotate`, `transcribe`) always apply the shipped defaults too,
also when your list leaves one out. So a tool can refuse text that ingest
indexed under your list.

```yaml
security:
  secret_patterns:
    - 'AKIA[0-9A-Z]{16}'
    - '(?i)(?:aws(?:[_\s.]{0,20})?secret(?:[_\s.]*(?:access[_\s.]*)?key)?|secret[_\s.]*access[_\s.]*key)\s*[:=]\s*[0-9A-Za-z/+=]{20,}'
    - '(?i)(?:authorization\s*[:=]\s*bearer\s+|(?:access|id|refresh)_token\s*[:=]\s*)[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}'
    - '(?i)token\s*[:=]\s*[A-Za-z0-9_.-]{20,}'
    - '(?:^|[^A-Za-z0-9_])(?:sk_[a-z0-9]{32}|api_[A-Za-z0-9]{32})'
    - '(?:^|[^A-Za-z0-9_-])sk-[A-Za-z0-9-]{20,}'
    - '[A-Z][A-Z0-9_]*API_KEY\s*[:=]\s*\S{16,}'
    - 'MYCORP-[A-Z0-9]{24}'   # your own rule
  secret_allow_patterns:
    - '(?i)(?:^|[\s"''<>(\[])https?://(?:www\.|m\.)?youtube\.com/redirect\?(?:[^\s&#<>"'']*&)*?(redir_token=[^\s&#;?=:<>"'']*)'
```

These are the spec 0.99.0 defaults. The generic token rule is broad on
purpose: it matches any key that ends in `token`, so it catches the
credential keys of every provider (`GITHUB_TOKEN`, `VERCEL_TOKEN`,
`DISCORD_TOKEN`, `id_token`). The `sk-`, `sk_` and `api_` rules require the key
to start a word, so a URL slug such as `krasnoyarsk-...` is not a key. Known
miss: a key that directly follows an underscore (`backup_sk_<32 characters>`,
`backup_sk-<20 characters>`) matches no default, because one left boundary
cannot tell `task_sk_` from `backup_sk_`. If you store keys under such names,
add a pattern for them to `security.secret_patterns`, together with the
defaults, for example `'backup_sk[_-][A-Za-z0-9-]{20,}'`.

`secret_allow_patterns` lists text that looks like a credential but is not
one. Each allow match has a cover: the text of the first capture group of the
pattern when it has one, and the whole match when it has none. The rest of the
match is context that must be present but cancels nothing. Use `(?:...)` for a
group that must not narrow the cover. A cover cancels a match of the generic
token rule that it covers (starts at or before it and ends at or after it). It
never cancels a match of any other rule, also when it covers it. In a
single-quoted YAML string, write a single quote twice (`''`), as the default
above does. A text is withheld when at least one
match is left. dir2mcp looks at every start position, so a match that starts
inside a cancelled match is judged on its own. The default allow pattern
releases only the `redir_token=` parameter of a YouTube redirect link
(`youtube.com/redirect`) that begins the text or follows a space, a quote, an
angle bracket, `(` or `[`: a parameter name alone does not show that its value
is not a credential, and a credential in another parameter of the link is not
covered. Add your own pattern, anchored to its host, for another
benign parameter. The default value stops at `&`, `#`, `;`, `?`, `=`, `:`, a
space, a single or double quote or an angle bracket, so a credential in the next parameter or in
a second assignment is still found. An empty list cancels nothing. An allow pattern that is not a valid
regular expression is a `CONFIG_INVALID` error, as a secret pattern is.

After a change to either list, the next scan applies it in both directions;
no reindex is necessary. A withheld document that the new lists do not match
is indexed again. When the change can match more (a new or edited secret
pattern, or a removed or edited allow pattern), the scan also reads every
indexed document again (OCR, transcription and translation come from their
caches), and withholds each one that the new lists match. Until the scan has
read a document again, no tool returns any part of it. A change that can only
match less reads only the withheld documents again and hides nothing. Only
three changes count as "can only match less": a removed secret pattern, an
added allow pattern, and the shipped narrowings of the `sk-`, `sk_` and `api_`
rules. Any other edit counts as a change that can match more, also one that
is stricter in fact (for example `MYCORP-[0-9]+` edited to `MYCORP-[0-9]{4}`).
The scan logs
`secret policy: security.secret_patterns or security.secret_allow_patterns changed since the last scan; ...`.

### Document extraction: modes & fallback

PDFs and images are converted to text by an **extractor**, selected with `ingest.extractor` (env `DIR2MCP_INGEST_EXTRACTOR`):

| Mode | Behavior |
|---|---|
| `auto` (default) | Prefer the local `docling` CLI; else a reachable `docling-serve`; else Mistral OCR; else a functional `pandoc` (born-digital formats only); else disabled. |
| `docling` | Local docling CLI only (fails if not on `PATH`). |
| `docling-serve` | docling-serve HTTP only; requires a reachable `serve_url` (no fallback). |
| `libreoffice` | The libreoffice engine only: legacy Word `.doc` (needs `soffice` and `pandoc`; no fallback, so every other extractable format is a coverage gap). HTML is not a gap: it keeps its unconditional `raw_text` baseline. See [legacy Word .doc](#legacy-word-doc-libreoffice-engine). |
| `mistral` | Mistral OCR only (requires `MISTRAL_API_KEY`). |
| `off` | No extraction (PDFs/images contribute no extracted text). |

Under `auto`, the fallback cascade is **docling CLI → docling-serve → Mistral OCR → pandoc → disabled**. `pandoc` is normally the *secondary* T2 engine, additive to whichever primary resolves; it becomes the **primary** only when none of the three resolve and a functional pandoc is on `PATH` (`OCR: pandoc (no docling/OCR; pandoc covers born-digital formats)`). That state still leaves PDFs and images uncovered, because pandoc reads born-digital formats only. The chosen extractor is reported at startup and by `dir2mcp doctor` (e.g. `OCR: mistral-ocr (fallback; docling not found on PATH)`), so the active path is visible rather than inferred per document. Under `auto` the banner also lists the `pandoc` engine on its own `Pandoc:` row whenever it is secondary, with the reason when it is unavailable (e.g. `Pandoc: unavailable (pandoc not found on PATH; T2 engine for .docx/.odt/.rtf/.epub)`), because a missing pandoc is what leaves those formats uncovered. The `libreoffice` engine for legacy `.doc` gets a `LibreOffice:` row the same way (e.g. `LibreOffice: unavailable (soffice (LibreOffice) not found on PATH or failed its functional check; T2 engine for legacy .doc)`).

**Best-available *per format* (§7.4.B.1).** Selection is capability-aware: for each format, `auto` picks the highest-fidelity *active* engine that can actually read it, so no document is silently handed to an engine that can't (e.g. `.docx`/`.tiff` go to docling but are never routed to Mistral OCR, which can't import them), and a higher-fidelity engine is never bypassed. HTML is a dual-path format: when a structured engine (docling) is active it is routed there to preserve headings/tables/links (`extracted_markdown` with structured spans); otherwise it falls back to flat `raw_text` — so HTML is never dropped and never regresses when docling is absent.

**When no active engine covers a format** (`ingest.on_unsupported`, env `DIR2MCP_INGEST_ON_UNSUPPORTED`): `lenient` (default) records the document as a durable `status=skipped` (`skip_reason=unsupported_format`) with a warning — the backward-compatible, honest-not-silent outcome; `strict` records it as a non-fatal per-document `UNSUPPORTED_FORMAT` error (for CI / correctness-sensitive corpora). Either way the gap is surfaced, never silent, and never reported as an indexed document. The same rule applies when no extractor is available at all (`OCR: disabled`): a PDF or an image is then recorded as skipped (or as an error under `strict`), never as `status=ok` with no text.

**Coverage report (§7.7).** Three surfaces name the uncovered formats and what to add. The `dir2mcp up` banner prints a `Coverage` section (`Uncovered: .odt, .tiff (2 document(s); ...)` plus a `Fix:` line) from the durable document record, so it names a gap found by an earlier run at the next start; `dir2mcp status` prints the per-reason `Coverage` block; `dir2mcp doctor` reports `extraction_coverage` as `warn` naming the same extensions. All three count every non-deleted extractable document regardless of its status: an uncovered document is recorded as skipped or error, so a count of `status=ok` rows alone cannot see it. On a first run the record is empty until the scan has recorded the corpus, so `status` and `doctor` are the surfaces to consult right after that run.

An extractor counts as *available* only when it can actually **run**, not merely when it is configured (spec 0.15.0 §7.4). The `docling` CLI is functional-checked (a quick `docling --version` probe, cached for the run); a binary that is present but broken — e.g. a venv with ABI-incompatible dependencies — is treated as **unavailable**, exactly as an unreachable `serve_url` makes `docling-serve` unavailable. Under `auto` a broken docling is skipped and the cascade continues; under explicit `docling` it disables extraction (no silent fallback). `dir2mcp doctor` reports the real state instead of a false "healthy".

**Troubleshooting:**
- *`OCR: disabled`* — no extractor is available, and no functional pandoc either: install docling (or use the `-full` track), point `serve_url` at a docling-serve container, or set `MISTRAL_API_KEY`. Until then, each PDF and image is a durable skip (`skip_reason=unsupported_format`), and the `Coverage` section names them. Plain text and code still index.
- *`OCR: pandoc (no docling/OCR; ...)`* — the cascade found no docling and no Mistral OCR, so pandoc became the primary. `.docx/.odt/.rtf/.epub` are covered; PDFs and images are not, and the `Coverage` section names them.
- *Legacy `.doc` files are skipped as `unsupported_format`*: no engine reads `.doc` until three conditions are true. Both `soffice` (LibreOffice) and `pandoc` are on `PATH`. `ingest.extractor` is `auto` or `libreoffice`: a pin to `mistral`, `pandoc` or another engine keeps the libreoffice engine off, even with both binaries installed. A work directory outside the corpus root is usable: the system temporary directory or the user cache directory (set `TMPDIR` when both are inside the root). The `doctor` and `up` coverage hint names each step that is still necessary. After you complete them, the next incremental run indexes the skipped `.doc` files; no `--force` or reindex is necessary.
- *docling-serve rejected at startup (`CONFIG_INVALID`)* — `extractor: docling-serve` needs a non-empty, reachable `serve_url`; it never silently falls back to the CLI.
- *Switching extractors across re-indexes* is safe — docling and Mistral OCR both produce the same `extracted_markdown` representation; only the richness of span provenance (structured `region` spans vs. `page` spans) differs.
- *docling import errors / "two versions" of a Python package* — the docling CLI subprocess runs with a sanitized environment (`PYTHONPATH`/`PYTHONHOME` removed, `PYTHONNOUSERSITE=1`), so a conda install or stray `PYTHONPATH` in your shell can't shadow the bundled venv's pinned packages. With the `-full` track the venv is fully version-locked.
- *Expected docling but the banner shows `mistral-ocr (fallback ...)`* — docling either isn't on `PATH` or is present-but-broken (it failed the `docling --version` functional check, e.g. an ABI-incompatible venv). Under `auto` a non-functional docling is skipped and the cascade continues to docling-serve/Mistral; fix the install (or use the `-full` track), or pin `extractor: docling` to turn the broken install into a loud error instead of a silent fallback.
- *Wrong host's docling chosen / pointing at a custom binary* — set `ingest.docling.command` (`DIR2MCP_DOCLING_COMMAND`) to the command template; the resolved path is redacted from diagnostics. Confirm via the `extractor` row of `dir2mcp doctor` or `routing.json` in a support bundle.

#### Per-format mode keys: validated, no runtime effect yet

The config template also carries one mode key per format:

```yaml
ingest:
  pdf:
    mode: ocr          # off|ocr|auto
  images:
    mode: ocr_auto     # off|ocr_auto|ocr_on
  audio:
    mode: auto         # off|auto|on
  archives:
    mode: deep         # off|shallow|deep
```

Each of the four is a closed set. A value outside its set is rejected at startup
with `CONFIG_INVALID`, so `ingest.archives.mode: shalow` fails instead of loading as
if it had been understood. The value is also case-normalized, and an absent key keeps
the default above.

**No accepted value changes behavior yet.** The canonical spec lists the members of
each set without defining what any member does, so dir2mcp validates them and waits
for that definition rather than inventing one (see `dirstral-spec`). Until then, use
the keys that do work:

| Goal | Setting that works today |
|---|---|
| Turn PDF/image text extraction off | `ingest.extractor: off` |
| Choose the PDF/image engine | `ingest.extractor` (table above) |
| Turn audio/video transcription off | `stt.provider: off` |
| Report a format nothing can read | `ingest.on_unsupported: strict` |

You do not have to remember this. A generated config carries the same retraction as a
comment directly above the four keys. A hand-written `.dir2mcp.yaml` that sets one of
them to `off` also prints a startup warning. `off` gets the warning because it is the
value that costs money or privacy when it is wrong: the key withholds nothing, and the
warning names the key that does. The other values load silently, so a generated config
stays warning-free.

##### `ingest.archives.mode: deep` promises more than dir2mcp does

The default is the sharp case (issue #843). Archive handling today expands the **top
level** of an archive and nothing more:

| Value | What the name claims | What dir2mcp does |
|---|---|---|
| `off` | archives are not expanded | expands the top level anyway |
| `shallow` | top level only | top level only (a coincidence, not a read value) |
| `deep` (default) | a nested archive is expanded too | **no recursion at all** |

An archive nested inside an archive is not expanded. It is stored as a skipped
`archive_member` document with `skip_reason=archive`, so the container never reports
coverage it does not have and the gap appears in the coverage report.

The default stays `deep`, and no member changes meaning, because both come from the
canonical SPEC §16.2 template. A real `deep` implementation needs a recursion bound, a
byte budget for the expansion, and a defined outcome at the bound and on a cycle. The
spec defines none of those today, so that decision belongs in `dirstral-spec` first.

### docling time limit per document

The docling CLI runs once for each document. Each run has a time limit, so one
slow document cannot stop indexing. The default limit is 3600 seconds (1
hour).

```yaml
ingest:
  docling:
    timeout_sec: 7200   # default: 3600; must be greater than 0
```

- Env equivalent: `DIR2MCP_DOCLING_TIMEOUT_SEC=7200`. The env value wins over the file.
- A value of `0` or less stops startup with a config error. An env value that is not an integer is ignored, and startup shows a warning.
- When the limit expires, dir2mcp stops the docling process and records an error for that document only. Indexing continues with the next document. The error names the document and the limit, for example `docling timed out on reports/annual.pdf after 1h0m0s (limit set by ingest.docling.timeout_sec)`.
- At the same moment, the daemon log gets one line for the timeout, for example `docling: timed out on reports/annual.pdf after 1h0m0s (ingest.docling.timeout_sec=3600); the document is recorded as failed`. Other extraction failures (docling, docling-serve, Mistral OCR, pandoc, libreoffice) also get one log line each, with the engine, the document path and a short reason. The line never carries document text.
- Large PDFs with many tables are slow on CPU. One 2.6 MB PDF of about 195 pages took about 13 minutes with docling on CPU on an idle 16-core host, and about 20 minutes on the same host under load. The first default of 900 seconds failed that document. On a slower or busier host, set a higher limit.
- The limit applies to the docling CLI only. `docling-serve` uses its own request limit.

### Legacy Word .doc (libreoffice engine)

No extraction engine reads the legacy binary Word format (`.doc`) directly. The
`libreoffice` engine fills that gap. It is a T2 engine, like pandoc, and it is
turned on by capability: it is active when a LibreOffice binary AND a `pandoc`
binary resolve and both pass a short probe (`--version`). The LibreOffice probe
has a time limit of 10 seconds; a probe that reaches the limit counts as
failed, and the engine is unavailable. The LibreOffice binary
is `ingest.libreoffice.command` when it is set, else `soffice` on `PATH`, else
`libreoffice` on `PATH`. On Windows, `soffice.exe --version` waits for a key
press, so the probe runs the console launcher `soffice.com` beside it when that
file exists. When
either is missing, the engine is off and no engine reads `.doc`, the same as a
missing pandoc for `.odt`. Each `.doc` is then a durable skip
(`skip_reason=unsupported_format`) under `ingest.on_unsupported: lenient` (the
default), or a per-document `UNSUPPORTED_FORMAT` error under `strict`.

For each `.doc`, the engine:

1. Copies the bytes into a new private temporary folder outside the corpus.
   Only the owner of the dir2mcp process can read or write this folder (mode
   `0700` on POSIX systems), because it holds the document text. The engine
   never writes into the corpus, so a read-only corpus mount works.
2. Runs `soffice --headless --norestore --convert-to docx` in that folder, with
   a LibreOffice profile and an output folder for that conversion only, so
   conversions can run in parallel and two files with the same name never
   share an output file.
3. Reads the `.docx` with pandoc (the same path as the pandoc engine), so the
   text and its provenance are the same as for a `.docx`: flat
   `extracted_markdown`, no pages and no boxes. The representation records
   `provider: libreoffice`.
4. Removes the temporary folder after the read, also after a failure or a
   timeout in either step.

The temporary folder is in the system temporary directory (`TMPDIR` on POSIX
systems). When that directory is inside the corpus root, the engine uses the
user cache directory (for example `~/.cache` on Linux or `~/Library/Caches` on
macOS). The engine also goes to the user cache directory when it cannot create
a folder in the system temporary directory. When neither directory can be used,
the engine is unavailable: each `.doc` is an `unsupported_format` skip (or an
`UNSUPPORTED_FORMAT` error under `ingest.on_unsupported: strict`), and
`dir2mcp doctor` tells you to set `TMPDIR` to a directory outside the corpus
root.

Under `ingest.extractor: auto` the engine runs beside the primary engine and
reads only `.doc`. `ingest.extractor: libreoffice` pins it: only `.doc` is
extracted, and there is no fallback to another engine. A pin of any other
engine (for example `pandoc`) does not turn it on.

Each `.doc` has one time limit for the conversion and the pandoc read
together:

```yaml
ingest:
  libreoffice:
    command: ""        # optional; one path, spaces allowed, no arguments; e.g. /usr/bin/soffice. Empty = soffice, then libreoffice, from PATH
    timeout_sec: 600   # default: 300; must be greater than 0
```

- Env equivalent: `DIR2MCP_LIBREOFFICE_TIMEOUT_SEC=600`. The env value wins over the file.
- When the limit expires, dir2mcp stops every process the engine started for the document (the whole LibreOffice process tree, with `taskkill /T` on Windows, or the pandoc process) and records an error for that document only. Indexing continues with the next document. The error names the document and the setting, for example `libreoffice extract old/notes.doc: libreoffice extraction timed out after 5m0s (ingest.libreoffice.timeout_sec=300)`.
- A conversion that fails (for example an encrypted or damaged `.doc`) is a per-document error under the usual rules. The daemon log gets one line that names the engine and the document.
- A `.doc` whose conversion failed or reached the time limit (`status=error`) is processed again on the next scan, also when its content is unchanged. Each scan makes one attempt, with the same `ingest.libreoffice.timeout_sec` limit. You do not need `--force` or a reindex.
- The engine does not keep the converted `.docx`. It keeps only the extracted text, in `<state>/cache/libreoffice`. Only the owner of the dir2mcp process can read that folder (mode `0700`) and its files (mode `0600`) on POSIX systems.
- A `.doc` that an earlier scan recorded as an `unsupported_format` skip or error is extracted on the first scan in which the engine is available, also when its content is unchanged. You do not need `--force` or a reindex.
- A `.doc` that is already indexed (`status=ok`) keeps its text while its content is unchanged. A new engine reads it again only on an explicit `dir2mcp reindex`, so a new engine never reads a corpus again without your request.

See [optional extraction binaries](install.md#optional-extraction-binaries) for the install commands.

### docling extraction over HTTP (docling-serve)

Instead of spawning the docling CLI per document, dir2mcp can call a long-running [**docling-serve**](https://github.com/docling-project/docling-serve) HTTP container. This is the same docling engine and produces **byte-identical** output (the same structured `DoclingDocument` → Markdown + region citations) — only the transport differs (spec 0.10.0 §7.4.B).

```yaml
ingest:
  extractor: docling-serve         # or: auto
  docling:
    serve_url: http://127.0.0.1:5001
```

- Run the container yourself, e.g.: `docker run --rm -p 5001:5001 ghcr.io/docling-project/docling-serve-cpu`. dir2mcp does **not** start or stop it — lifecycle is user-managed.
- `extractor: docling-serve` **requires** a non-empty, reachable `serve_url`: an empty or unreachable endpoint is rejected at startup (`CONFIG_INVALID`). It never silently falls back to the docling CLI.
- `dir2mcp doctor` reports the same availability decision, so a dead `docling-serve` endpoint shows up as an unavailable extractor instead of surfacing only later as per-document runtime failures.
- Under `extractor: auto`, docling-serve is used only when the docling CLI isn't on `PATH` (local CLI is preferred); an empty `serve_url` means the HTTP transport isn't considered, and an unreachable one is skipped in favor of another available extractor (for example Mistral OCR).
- Env equivalent: `DIR2MCP_DOCLING_SERVE_URL=http://127.0.0.1:5001`.

### Extractor observability: which provider ran, and why

The extractor decision (which engine was chosen, and whether it was a fallback)
is surfaced consistently on three diagnostic surfaces — they all read the same
resolution logic, so they never disagree:

| Surface | How to see it | What it shows |
|---|---|---|
| Startup banner | printed by `dir2mcp up` in the **Models** section | `OCR: <provider> (<reason>)`, e.g. `OCR: docling (auto-detected on PATH)` or `OCR: mistral-ocr (fallback; docling not found on PATH; falling back to Mistral OCR)` |
| `dir2mcp doctor` | run against the daemon | an `extractor` check whose detail is `<provider> (<reason>)`; status is `ok` normally, **`warn`** when the choice is a fallback or when extraction is disabled |
| Support bundle | `dir2mcp support-bundle` → `routing.json` inside the tarball | machine-readable routing decisions (the same `provider` + `reason` data the banner shows), so a maintainer can confirm the backend without re-running `up` |

The decision carries three fields internally:

- **provider name** — `docling`, `docling-serve`, `mistral-ocr`, or empty (disabled);
- **source** — `explicit` (you pinned `ingest.extractor`), `auto` (auto-detected as the preferred path), `fallback` (preferred path unavailable), or `disabled`;
- **reason** — a human-readable explanation (e.g. `docling not found on PATH; falling back to Mistral OCR`). User-supplied docling command templates and resolved paths are intentionally **redacted** from the reason so no secret-bearing flag leaks into the banner or `routing.json`.

**Per-document extraction errors** are recorded in the optional **batch run
manifest** (a JSONL file, one record per asset, enabled with
`media.batch.manifest: <path>`). Each error record carries a canonical
`error_code` — `EXTRACT_FAILED` for a representation/derivation failure (this
covers OCR/docling extraction failures) or `TRANSCRIBE_FAILED` for a transcript
provider failure — plus a redacted `error_message`. Aggregate the manifest to
count failures per run.

> **Gap (no per-provider counters yet):** dir2mcp does **not** currently expose
> numeric counters/metrics broken down by extractor provider, fallback events,
> or error type. The only running numeric counter is an **aggregate**
> document-level error count in indexing status (it does not distinguish
> extraction failures from other errors, nor which provider produced them). For
> per-provider / per-error breakdowns today, parse the batch manifest. Finer
> error classification (e.g. `OCR_FAILED`) is also a tracked follow-up rather
> than something emitted today.

### Migration & rollout: adopting docling in stages

You can move from a lean, docling-free setup to local structured extraction (or
to a shared `docling-serve`) without a flag day — switching extractors across
re-indexes is safe because every engine produces the same `extracted_markdown`
representation (only span-provenance richness differs: structured `region` spans
vs. flat `page` spans). Suggested phases:

1. **Baseline (lean, no extraction or Mistral OCR).** Install
   `dir2mcp` (lean). With no docling on `PATH`, `extractor: auto` resolves to
   Mistral OCR when `MISTRAL_API_KEY` is set, else `disabled`. Confirm the
   active path on the `dir2mcp up` banner / `dir2mcp doctor` `extractor` check
   before indexing. With a `disabled` extractor, each PDF or image is recorded
   as skipped (or as an error under `strict`) and named in the Coverage report;
   its text is not indexed.
2. **Pilot docling on one host.** Either `brew install dirstral/tap/dir2mcp-full`
   (bundled, version-locked runtime) **or** install your own `docling` on
   `PATH`. Leave `extractor: auto`: docling is now preferred automatically and
   the banner should read `OCR: docling (...)`. Re-index a sample and spot-check
   region citations.
3. **Centralize via `docling-serve` (optional).** Stand up a long-running
   [docling-serve](#docling-extraction-over-http-docling-serve) container and
   point clients at it with `ingest.docling.serve_url`
   (`DIR2MCP_DOCLING_SERVE_URL`). Under `auto`, a host without the docling CLI
   uses the endpoint; pin `extractor: docling-serve` to require it (no silent
   fallback). Output is byte-identical to the CLI.
4. **Pin once you are confident.** Replace `auto` with an explicit
   `extractor: docling` (or `docling-serve`) so a host that loses its docling
   install **fails loudly** (extraction disabled) instead of silently degrading
   to Mistral OCR. Keep `auto` if a graceful Mistral fallback is what you want.

**Staged-enablement checklist:**

- [ ] Decide the track per host: lean (`dir2mcp`) if you bring docling /
      docling-serve / Mistral yourself, full (`dir2mcp-full`) for batteries-included local docling.
- [ ] Set `MISTRAL_API_KEY` if (and only if) you want a Mistral OCR fallback or use it as the primary extractor.
- [ ] After each change, verify the chosen extractor on the `up` banner or via
      `dir2mcp doctor` (watch for `warn`/`disabled`).
- [ ] Re-index a representative sample and confirm citations resolve as expected.
- [ ] Enable `media.batch.manifest` during the rollout to capture per-asset
      `EXTRACT_FAILED` / `TRANSCRIBE_FAILED` records, then review the manifest.
- [ ] Once stable, consider pinning `ingest.extractor` (drop `auto`) so missing
      docling is a loud error rather than a silent fallback.

For a multi-host / GPU-VPS topology (self-hosted extractor + remote corpus), see
[docs/dual-machine-deployment.md](dual-machine-deployment.md).

### Subtitle sidecars: which file becomes a transcript (SPEC §8.6.4)

A subtitle file (`.vtt`, `.srt`, `.ttml`) next to an audio or video file is
ingested as that media's transcript **instead of** running STT. The transcript is
recorded as authored (`source: sidecar`), so an STT model change never re-derives
it. Set `media.sidecars.enabled: false` to disable this and always run STT.

Two filename shapes bind, for media `clip.mp4`:

| Sidecar | Result |
|---|---|
| `clip.vtt` | one transcript, no language recorded |
| `clip.en.vtt`, `clip.ru.vtt` | one transcript per language |

Rules:

- The single token before the subtitle extension must be a **real language tag**.
  `clip.HD.vtt` and `clip.2024.vtt` do not bind, so they cannot record a bogus
  language or silently suppress STT.
- An extra dotted segment does not bind (`clip.notes.en.vtt`), and neither does
  the media's own extension (`clip.mp4.vtt`).
- **A sidecar transcript lasts only as long as its sidecar.** Remove or rename
  a sidecar, and the next scan uses another matching sidecar or falls back to
  STT when configured. Without either source, the scan produces no replacement
  transcript. The transcript taken from the removed
  sidecar is retired with its chunks and its summary, also when STT then hears
  no speech and the media is recorded `no_speech`. If a discovered sidecar
  cannot be read, the scan keeps the previous transcripts and retries the
  document on the next scan. With `media.sidecars.enabled: false`, ordinary
  scans skip sidecar removal checks. The first scan after re-enabling checks
  retained transcripts even when the media bytes are unchanged. A forced STT
  reindex retires prior sidecar transcripts, their chunks and their summaries
  even when sidecar ingestion is disabled.

**Rendition-suffixed media** (`episode_1080p.mp4`, `episode_720p.mp4`) carries a
suffix the sidecar usually does not (`episode.ru.vtt`). Set
`media.variants.group: true` (SPEC §8.6.5) and a sidecar on the bare stem also
binds, because that flag is your statement that files sharing a normalized name
are renditions of one work. It is **off by default**: without it dir2mcp never
guesses across filenames, and only the exact shapes above bind.

```yaml
media:
  variants:
    group: true       # off by default; also dedups renditions to one document
    select: best      # which rendition is canonical
```

`select` picks from the renditions that fit `ingest.max_file_mb`, so an archive of large
renditions needs a cap that admits the quality you want. See [Ingest size cap](#ingest-size-cap).

An exact match always wins over a bare-stem match, so `episode_1080p.en.vtt`
beats `episode.en.vtt`. An untagged bare-stem sidecar (`episode.ttml`) binds only
when no language-tagged sidecar binds, so it never overwrites an authored
per-language transcript. Name it `episode.ru.ttml` to ingest it beside the VTTs.

**How a transcript is cut into chunks (SPEC §8.6.1).** Each authored cue of a
sidecar, like each STT segment, is one transcript segment. Consecutive segments
merge into one retrieval chunk under these rules:

- A chunk closes when the next segment would make it longer than
  `media.transcript_chunk_sec`.
- A chunk closes when the silence before the next segment is longer than
  `media.transcript_chunk_gap_sec`. This rule applies to sidecar cues and to STT
  transcripts that carry real per-segment end times. In a flat timestamped STT
  transcript, a segment ends where the next one starts, so the gap is always
  zero. Only the duration rule bounds such a transcript.
- A chunk closes at a speaker change.
- A sidecar chunk also closes before its text grows past 1200 characters.

One authored cue that is longer than the window, or longer than 1200
characters, still becomes its own chunk. Apart from that, a sidecar chunk never
spans more than `transcript_chunk_sec`. `chunking.max_tokens` does not apply to
transcripts.

```yaml
media:
  transcript_chunk_sec: 40       # default; 0 turns the merge off
  transcript_chunk_gap_sec: 6    # default; 0 turns the silence rule off
```

`transcript_chunk_sec: 0` restores the chunks from before the window existed: one
chunk per STT segment, and for a sidecar, cues packed to 1200 characters with no
time bound.

Subtitle export rebuilds its cues from the stored chunks. With the window on, a
merged chunk records the boundaries of its member segments, so export splits it
back into the authored cues (or the STT segments). With
`transcript_chunk_sec: 0`, a sidecar chunk is a block of cues packed to 1200
characters with no recorded boundaries, so export renders that block as one cue.

### Subtitle write-back: subtitles beside the media as it is indexed (SPEC §8.6.14)

`dir2mcp export` renders one document on demand. An archive whose editors,
players or downstream tools read subtitle files from the media's own folder
wants every document's subtitles **on disk**, kept current as the corpus grows,
without an operator exporting 140,000 documents one at a time. Write-back does
that. It is **off by default**.

```yaml
media:
  subtitles:
    ttml:
      enabled: true         # only needed when `ttml` is listed below
    emit:
      enabled: true         # default false
      formats: [vtt, ttml]  # subset of vtt|srt|ttml; default [vtt]
      languages: []         # [] => every language the document has a transcript for
      policy: if_missing    # if_missing (default) | refresh
      dir: ""               # "" => beside the media; else mirror the corpus tree under this root
```

Once a media document's transcripts exist (STT, sidecar, translation), dir2mcp
writes:

| Artifact | Name | When |
|---|---|---|
| VTT / SRT | `<stem>.<lang>.vtt` (the [sidecar shape](#subtitle-sidecars-which-file-becomes-a-transcript-spec-864)) | once per transcript language |
| TTML | `<stem>.ttml`, bilingual (source + first `media.translate.target_langs` entry the document has) | once per document |

With `media.variants.group: true` the stem is the **group** stem
(`episode_1080p.mp4` → `episode.ru.vtt`), so one set of files serves every
rendition. The cues are **identical to `dir2mcp export`** for the same document,
language and format: one renderer, one cue pipeline (`filter_words`, the
`media.subtitles.*` cleaning, `segmentation`). A written VTT or TTML also
carries a one-line provenance comment that export does not (see below). Write-back
never **creates** a SMIL. With `emit.smil` on it can add caption entries to the
SMIL that already sits beside the media; see
[Captions in an existing SMIL](#captions-in-an-existing-smil-spec-8614).

**A written file is dir2mcp's output, not a human's.** Every file written is
recorded in the state database (path, size, mtime, content hash). While it is
unchanged on disk it is **owned**: sidecar discovery skips it, so writing a VTT
beside a video never changes the video's identity, never re-ingests the VTT as
an "authored" transcript, never bypasses the quality gate, and never stops a
better STT model from re-transcribing the video later. Ownership belongs to the
record, not to the setting: turning write-back off later does not turn the files
it wrote into authored transcripts. A written file someone **edits** stops being
owned and becomes an authored sidecar from then on, with the usual precedence
over STT. Discovery decides that by size and mtime (a stat, since it runs over
every file on every scan); before a `refresh` rewrite dir2mcp also checks the
file's bytes against the recorded hash, so an edit that kept the same size and
timestamp is never overwritten either. Files dir2mcp did not write are **never
overwritten**: under `if_missing` an existing sidecar of that format and
language simply counts as present, and under `refresh` only owned files whose
render changed are rewritten (so a re-derived transcript reaches disk). Files
written under a separate `dir` are outputs only; discovery never looks there, so
they neither bind as sidecars nor need excluding. That root must lie outside the
corpus, and each ownership record remembers the root it was written under, so
changing `dir` later never lets an old record claim an in-corpus file.

**Ownership survives losing the state folder.** The ownership records live in
the state database, which can be deleted, reset for a fresh index, or lost with
a disk. So every written VTT and TTML also proves itself: right after the header
it carries a comment such as `NOTE dir2mcp-emitted v1 sha256=…`, holding the hash
of the rest of the file. When a scan finds a subtitle file with no record, it
checks that comment: an intact one means dir2mcp's own unedited output, which is
treated as owned and re-recorded; a mismatch means someone edited it, so it is
authored. Players ignore the comment. SRT has no comment syntax, so an SRT that
outlives its record reads as authored; still back up the state folder before
resetting it.

Each write is atomic. A failed write is a non-fatal per-document outcome,
recorded on the [batch manifest](#extractor-observability-which-provider-ran-and-why)
as `SUBTITLE_WRITE_FAILED`; the transcript stays indexed. Written artifacts
appear in the manifest's `outputs` as `vtt:ru`, `srt:en`, `ttml`. Under
`media.batch.two_phase` the files are written in the derivation pass and are the
same files single-pass writes. Enabling write-back on an already-indexed corpus
fills the files in on the next scan without a reindex. A `source.kind: s3`
corpus has no filesystem to write beside the media and requires `dir`.

#### Captions in an existing SMIL (SPEC §8.6.14)

A streaming server such as Wowza plays an archive video from a SMIL that lists
its renditions, and shows captions when that SMIL has a `<textstream>` entry
pointing at a subtitle file. These settings make write-back add that entry, the
way the retired livevtt archive transcriber did:

```yaml
media:
  subtitles:
    ttml:
      enabled: true
      segmentation: broadcast   # chunk (default) | broadcast: short TTML cues, like VTT/SRT
      layout: divs              # spans (default) | divs: one <div xml:lang> per language
      language_codes: iso639_2  # bcp47 (default, "ru") | iso639_2 ("rus") for every xml:lang
    emit:
      enabled: true
      formats: [vtt, ttml]
      smil: ttml                # off (default) | ttml | vtt
      smil_params:              # <param> children of each entry, name=value
        - isWowzaCaptionStream=true
      smil_language_codes: iso639_2   # bcp47 (default, "ru,en") | iso639_2 ("rus,eng")
      ttml_name: top_rendition  # group (default, <stem>.ttml) | top_rendition (<stem>_1080p.ttml)
```

What happens to `<stem>.smil` beside the video:

- **It is never created.** A missing or malformed SMIL, or one without a
  `<switch>` holding a `<video>`, is left alone and reported as `SMIL_INVALID`
  in the run manifest.
- **Only managed caption entries change.** Those are entries whose source is the
  video's own `<stem>.<lang>.vtt`, `<stem>.ttml` or `<stem>_<N>p.ttml`, named
  as a bare file beside the SMIL (`other/<stem>.ttml` is not one). Any other
  `<textstream>` is kept. `smil: ttml` adds one entry for the bilingual TTML;
  `smil: vtt` adds one per VTT. An entry is added only for a file that exists.
  When no caption file exists (for example, the write failed), entries whose
  file is present are kept and only entries pointing at a missing file go.
- **Entries for caption files dir2mcp did not write are kept as they are.** When
  the SMIL already lists a caption file that another tool wrote (livevtt's TTML,
  for example), that entry is never rewritten or removed, even if dir2mcp has
  fewer transcript languages for the video than the entry lists. A new entry
  names the languages the caption file itself carries (its `xml:lang` values),
  primary first, not the video's transcript languages.
- **Only the caption lines are edited.** Every other byte of the SMIL stays as it
  was, and a SMIL whose entries are already right is not touched, so re-scans
  cause no churn.
- **Every change is backed up first**, to a new `<stem>.smil.bak.<YYYYmmdd_HHMMSS>`
  (with a `.<n>` suffix if two changes fall in the same second), and
  the new SMIL replaces the old one atomically with the same file permissions. A
  failed write is `SMIL_PATCH_FAILED`; the document stays indexed.
- **Backups are never indexed.** Discovery skips every file whose name ends in
  `.smil.bak.<YYYYmmdd_HHMMSS>` (or that name plus `.<n>`), in every scan and in
  watch mode, whether or not write-back is on (SPEC §7.1). A backup that an
  older version indexed is removed from the index on the next scan. The SMIL
  itself is still indexed, at its new version after each change.

`ttml_name: top_rendition` names the TTML after the SMIL's highest rendition
(`<stem>_1080p.ttml`), because Wowza resolves the caption file against a
rendition name and serves empty captions for the group name. Without a usable
SMIL the TTML is named after the media file itself. `smil` requires write-back
beside the media (an empty `emit.dir`) and its format among `emit.formats`.

`ttml.layout: divs` matters for Wowza. Wowza makes one caption track per
`<div xml:lang>` in the TTML and matches it to the languages the SMIL entry
lists. The default layout (`spans`) puts both languages in each cue, so Wowza
shows them together in one track and leaves the other track empty. With
`divs`, each language is its own `<div>` with that transcript's own cue
timings, the way livevtt's TTML was. (Under `spans` the translation is aligned
onto the source cues; under `divs` it is not, because a translation that runs a
second behind would then land in the neighbouring cue.) Set `ttml.language_codes` to the same
value as `emit.smil_language_codes` (`iso639_2` for Wowza) so each `<div>`
matches a track. Both keys also apply to `dir2mcp export --format ttml` (SPEC §8.6.10).

The SMIL that `export --format ttml --out …` writes beside the TTML (with
`media.subtitles.smil.enabled`) names the caption languages in the
`<textstream>`'s `system-language` attribute: every language the TTML carries,
primary first, in the same code form (`system-language="rus,eng"` under
`iso639_2`). Earlier versions wrote `systemLanguage` with the primary language
only. `system-language` is the attribute Wowza matches caption tracks on;
`systemLanguage` on a `<video>` entry names the audio language.

### Translated broadcast cues follow the source speech (SPEC §8.6.3)

```yaml
media:
  subtitles:
    segmentation: broadcast
    source_pause_ms: 2000   # default; 0 turns the rule off; negative => CONFIG_INVALID
```

A chat translation has no word times of its own. Under `segmentation: broadcast`,
dir2mcp times its words against the source transcript's word timings. A gap of
at least `source_pause_ms` between two source words is a source pause. The
translated words of that segment are shared out over the spoken parts in
proportion to their source words, so no translated cue starts or ends in the
pause. A cue can stay on screen into the pause after it, but never past the
start of the next spoken part. A source without word timings, or `0`, gives the
old per-segment timing. The key changes VTT and SRT export timing, and TTML
timing under `media.subtitles.ttml.segmentation: broadcast`. It never changes
the index, the chunks or the citations.

### Source language pin (`media.language`)

By default dir2mcp detects the source language of each recording. When the
corpus has one known source language, pin it:

```yaml
media:
  language: uk          # BCP-47 tag; alias: media.stt.language
```

The pin fills the `stt_language` of every provider profile that does not set
one. So it reaches every place a profile's `stt_language` reaches: the language
sent with each transcription request, the `media.stt.language_providers` route,
the transcript's derivation identity, and the transcript record
(`language_source: configured`). A pin turns off the language identifiers
(`media.stt.language_identifier`, and per-window detection under
`language_scope: window`). A profile's own `stt_language` is more specific and
wins for that profile. `media.stt.language` is an alias, for operators who look
for the pin beside the other `media.stt.language_*` keys. If you set both keys,
the values must be equal (case does not matter); different values are
`CONFIG_INVALID`. A value that is not a BCP-47 tag (`ukrainian`, `fa_IR`) is
`CONFIG_INVALID`.

Setting or changing the pin changes the derivation identity, so the next run
transcribes the media again (spec 8.8, 0.85.0). A detected language is not part
of that identity. So on a corpus indexed without a pin, adding one re-transcribes
**every** media item whose STT profile sets no `stt_language` of its own. A
profile that sets its own `stt_language` keeps that language, so the pin does not
change its identity and its media is not transcribed again. Plan the STT (GPU)
time for a full pass before you pin a large indexed archive, or try the pin on a
small copy first.

### Editorial person ids (`annotations.name_folds`)

An editorial import (`dir2mcp annotate import`, SPEC §7.11) stores each person
under a person id: the name in Unicode NFC, lower case, with each run of white
space made one space. The `entities` filter of `dir2mcp_search` and
`dir2mcp_ask` normalizes a requested value the same way before it compares it
with an editorial hit, so `Пётр  Ёлкин` matches the id `пётр ёлкин`.

By default no character is folded, so `Пётр Ёлкин` and `Петр Елкин` are two
ids. A fold is a choice for one language and one corpus, so you set it:

```yaml
annotations:
  name_folds: ["ё=е"]   # default: [] (no fold)
```

Each entry is `"<from>=<to>"`, each side one code point, written in lower case.
These lists are `CONFIG_INVALID` at load:

- an entry that is not two single code points joined by `=`;
- a `<from>` that is in the list twice;
- a side that lower case or NFC changes (`"ё=Е"`);
- a side that is white space or a combining mark (`"x= "`);
- a `<to>` that is the `<from>` of another entry (`["a=b", "b=c"]`).

A change of the list builds the stored person ids again from the retained
records, with no new import. Recognition hits are not affected: their entity
ids are still compared literally.

### Recognition: how long one media file may take

The `recognize` capability (design 0004) hands each media file to a recognition
backend, which analyses frames across the whole file. Its cost therefore scales
with **duration**, so the bound on one call is the LARGER of a flat floor and a
per-second-of-media allowance:

```yaml
recognize:
  provider: serve                  # off by default
  base_url: http://127.0.0.1:8765
  timeout: 10m                     # flat floor; governs short media
  timeout_per_media_second: 2.0    # wall-clock seconds allowed per second of media
```

| Media | Effective bound with the defaults |
|---|---|
| a 30-second clip | 10m (the floor) |
| a 3h24m broadcast | 6h48m (12240s x 2.0) |

Rules:

- The bound is `max(timeout, duration x timeout_per_media_second)`, so the ratio
  can never make a call tighter than the floor.
- Set `timeout_per_media_second: 0` to disable the scaling and bound every call by
  `timeout` alone.
- The duration comes from `ffprobe`. When it cannot be read, the floor governs
  alone.
- A negative value for either key is `CONFIG_INVALID` at startup.

**When recognition runs out of that budget, a document that already has indexed
content is NOT failed.** Whatever the pipeline produced for it (a subtitle
transcript, a derived transcript, media chunks, annotations from an earlier run)
stays searchable, a warning names the file and the budget, the run's error count
includes it, and the document's done marker is withheld so the next scan retries
recognition. A document marked `status="error"` hides **all** of its chunks from
search, so failing it on a timeout would empty a corpus that was answering
questions a minute earlier.

A media file with **nothing** indexed is the exception: it has no chunks that the
stamp could hide and it genuinely is not searchable, so it is still recorded as
`status="error"` and retried. That keeps the gap durable and visible in
`dir2mcp_stats` rather than reported as an indexed document that answers nothing.

A backend that is unreachable, misconfigured, or answers with an error status is a
different case and still fails the document loudly. That is deliberate: a typo'd
`base_url` must not quietly index nothing. Only an expired deadline degrades, and
only when dir2mcp cannot prove the request never reached the backend (a route that
drops packets also hangs until the clock runs out, and that is a misconfiguration,
not a slow recognizer).

**When the backend answers with no annotation.** A successful answer with no
annotation is not a failure. If the media file changed since the earlier run,
its earlier annotations are retired, because they describe content that is gone.
If the file is the same, the earlier annotations stay and a warning names the
file: for unchanged media an empty answer is more probably a backend fault, and
a reindex against a faulty backend must not erase a whole corpus (SPEC §8.9.4).

### Shot detection and keyframes

Silent videos, including footage with no audio track, can still be searched.
Shot detection runs for a video skipped solely because of `no_speech`.
When captions or on-screen text produce searchable chunks, the document
becomes `ok`. The stored silence verdict still applies to transcript requests.
Shots and face boxes alone leave the video skipped. Other skipped videos and
withheld files stay out of these passes.

Shot detection (SPEC §8.10) finds where a video cuts from one camera take to the
next. It is off by default. Shots are structure, not text: they add no search
results of their own. Later per-shot steps (captions, on-screen text) read them.

```yaml
media:
  shots:
    detector: ffmpeg          # off (default) | ffmpeg | serve
    threshold: 0.2            # ffmpeg: scene score that starts a new shot
    min_shot_s: 0.5           # a cut nearer than this to the previous one is dropped
    max_keyframe_gap_s: 60    # a long shot gets one keyframe per 60 s
    # serve only:
    # base_url: http://127.0.0.1:8766   # POST /shots returns cut times
    # timeout: 10m
    # timeout_per_media_second: 1.0
```

- **`ffmpeg`** needs only the `ffmpeg` tool: no model, no GPU. On a 50-hour news
  sample it agreed with a learned detector at F1 0.947, but it misses cuts inside
  an inset or split-screen picture and between dark shots (design 0007).
- **`serve`** calls a backend that runs a learned detector (for example
  TransNetV2). Use it when those cuts matter.
- Detection runs at the end of each scan, as its own step. Turning it on for an
  indexed corpus detects the shots of every video without reprocessing anything
  else, and a failure never marks a document as an error: the next scan retries
  only the shot detection.
- The `ffmpeg` detector decodes several videos at once (a quarter of the CPUs;
  each decode is itself multi-threaded). It ran at about 133 times real time on 4
  threads, so the first scan of a large archive takes a long time: plan for it,
  or detect on a box with more cores. A served detector gets 4 requests at
  once: the reference TransNetV2 backend decodes them in parallel and shares
  one GPU for the model.

### Image input (`vision`)

The `vision` capability (SPEC §8.1.10) sends images with a prompt to a model
that reads images. Per-shot steps use it to describe keyframes. Shot captions
(below) are the first step that uses it.

Vision is **off** until you name a provider. It is never auto-selected, also
when a key for a vision-capable provider is present for another capability. The
images of a corpus (video frames, which can show faces) never leave the host for
a provider that you did not name.

```yaml
providers:
  local-vl:                       # an OpenAI-compatible server you run
    kind: openai
    base_url: http://127.0.0.1:8000/v1
    vision_model: Qwen/Qwen2.5-VL-7B-Instruct
model:
  vision:
    provider: local-vl            # unset = off
    # model: ...                  # overrides the profile's vision_model
```

- Kinds: `openai`, `anthropic` and `gemini`. Under `kind: openai` vision depends
  on the server and the model: a model that does not read images fails at first
  use as a provider error, not at startup.
- A vision model is required: `model.vision.model`, or the profile's
  `vision_model`. A chat model is not assumed to read images, and no built-in
  profile has a vision model. A provider with no known vision model, an unknown
  profile, or a kind that cannot read images is `CONFIG_INVALID`, with or
  without a credential.
- A valid binding to a profile with no credential (for example `anthropic`
  with no `ANTHROPIC_API_KEY`) leaves vision off. A step that needs vision then
  reports that it is unavailable.
- Each image goes inline (base64 JPEG or PNG), never by URL. One request holds
  at most 8 images of at most 4 MiB each after encoding.
- `dir2mcp doctor` lists `vision` in its egress row, so a hosted vision provider
  shows as third-party egress.

### Shot captions (`media.captions`)

Shot captions (SPEC §8.11) describe the picture of each shot with a vision
model. A question about what a video shows, not what it says, then finds the
shot and cites its time range. Captions are **off** by default.

They need shot detection (`media.shots.detector` is `ffmpeg` or `serve`) and an
explicit `model.vision` binding. Without either, `media.captions.enabled: true`
is `CONFIG_INVALID`. Captions send keyframe images to the vision provider. If
pixels must not leave the host, bind `vision` to a local endpoint or leave
captions off.

```yaml
providers:
  local-vl:                       # an OpenAI-compatible server you run
    kind: openai
    base_url: http://127.0.0.1:8000/v1
    vision_model: Qwen/Qwen2.5-VL-7B-Instruct
model:
  vision:
    provider: local-vl
media:
  shots:
    detector: ffmpeg
  captions:
    enabled: true                 # default false
    # prompt: "..."               # unset = the default prompt below
    image_height: 720             # keyframe height sent; a smaller video is never scaled up
    max_images: 1                 # keyframes in one request, 1 to 8
```

- **One request for each shot.** The request holds the prompt and up to
  `max_images` keyframes of the shot as JPEG images. With the default of 1, the
  middle keyframe is sent. A local Qwen-VL server often accepts only one image
  in a request: keep `max_images: 1` unless you configured the server to accept
  that many images of `image_height` pixels.
- **The default prompt** asks for one JSON object:

  ```text
  Describe one shot of a video. When there are several images, they are frames
  of the same shot: describe the shot as a whole. Describe only what is visible.
  Return only one JSON object with these keys:
  "caption": three to five English sentences: the setting, who and what is
  visible, what happens, the framing, and any on-screen text or graphics;
  "shot_type": one of "close-up", "medium", "wide", "no-person";
  "people_count": the number of people visible, as an integer;
  "on_screen_text": true when the frames show text or graphics, else false.
  ```

  The `caption` member is the searchable text. An `entities` array of names
  becomes the hit's entities, and each other string, number or boolean member
  becomes an attribute, so `entities` and `attributes` filters select caption
  hits. A prompt that asks for prose gives plain captions with no attributes.
  The prompt is sent unchanged: no file name, path or transcript text is added.
  In the YAML file write a custom prompt on one line, in double quotes, with
  `\n` for a line break. A prompt that is set but empty is `CONFIG_INVALID`.
- **Cost.** Each answer is stored under the caption identity: the vision
  provider, its `base_url` and model, the prompt, `image_height`, `max_images`
  and `media.shots.max_keyframe_gap_s`. A change to any of them requests every
  shot of the corpus again. On a large archive that is one vision request for
  each shot, so settle the prompt on a sample of the corpus first.
- **Its own step.** Captions run at the end of each scan, after shot detection.
  Turning them on for an indexed corpus captions the shots of every video
  without reprocessing anything else. A stored answer is never requested again,
  also on a forced reindex. A video gets its captions only when every shot has
  an answer, so a change of prompt or model replaces the captions of a video in
  one step.
- **Failures.** A failed shot logs a warning, counts in the run's error total
  and records `CAPTIONS_FAILED` in the run manifest. The document keeps its
  status, and the next scan requests only the failed shots. An authentication
  error or a 401, 403 or 404 response stops captions for the rest of the scan.
  So do 10 responses of 400 in a row.
- **Changed media.** When a video's content changes, its captions are retired,
  also while captions are off. Search never returns a caption of content that
  is gone.
- **Secrets.** Each answer passes `security.secret_patterns` before it is
  stored. A matching answer is stored empty and gives no caption.
- A vision binding with no credential is not an error: the daemon logs one
  warning and captions nothing.

### Shot on-screen text (`media.onscreen_text`)

Shot on-screen text (SPEC §8.12) reads the text that the picture of a video
shows: names, captions, tickers, scores and logos. An OCR backend reads sampled
frames of each shot, and the text of each shot becomes one search result with
the shot's time range. A question about a name or a number that the screen
shows, and that nobody says, then finds the shot. On-screen text is **off** by
default.

It needs shot detection (`media.shots.detector` is `ffmpeg` or `serve`).
Without it, `engine: serve` is `CONFIG_INVALID`.

```yaml
media:
  shots:
    detector: ffmpeg
  onscreen_text:
    engine: serve                     # off (default) | serve
    base_url: http://127.0.0.1:8766   # REQUIRED for serve: POST /ocr
    interval_s: 2.0                   # longest time between two sampled frames of a shot; at least 0.5
    image_height: 720                 # height the backend reads each frame at; at least 64
    min_score: 0.6                    # a line with a lower score is dropped; 0 to 1
    persistent_share: 0.5             # share of all sampled frames that makes a text persistent
    timeout: 10m                      # floor of the bound on one call
    timeout_per_media_second: 1.0     # seconds of bound for each second of media
```

- **One request for each video.** The daemon samples frames from each shot
  with the keyframe formula, with one frame for each `interval_s` seconds at
  most, and sends the times in one `POST {base_url}/ocr` request with the
  absolute media path and `image_height`. The backend decodes the frames and
  answers with the lines of text, each with a box, a score and an optional
  `role` (for example `ticker` or `logo`). The reference backend is
  `dirstral-annotator serve --ocr`; it can share its process and `base_url`
  with the served shot detector. At the default interval, one hour of video is
  about 1800 frames.
- **What becomes a chunk.** The daemon drops lines shorter than 2 characters,
  lines below `min_score` and lines with a bad box. A text that stays at the
  same place in at least `persistent_share` of all sampled frames of a video
  (a logo, a watermark) is persistent: it gets one chunk for the whole video,
  and it is left out of the shot chunks. The other lines of a shot are grouped
  by text, one line in the chunk for each text, in reading order.
- **Role.** A chunk carries the attribute `role` only when every text in it has
  the same role. The `attributes` filter then selects it, for example
  `{"role": ["lower_third"]}`. The `entities`, `events` and `sources` filters
  never select on-screen text. The role values come from the backend; dir2mcp
  defines none.
- **Its own step.** On-screen text runs at the end of each scan, after shot
  detection and captions. Turning it on for an indexed corpus reads every
  video without reprocessing anything else.
- **What requests a video again.** The response of each video is stored. A
  video is requested again when its content changes, when its shots change,
  when `interval_s` or `image_height` changes, after a failed request, and on
  a forced reindex. A change of `min_score`, `persistent_share` or
  `security.secret_patterns` rebuilds the text from the stored response, with
  no new request.
- **Failures.** A failed request logs a warning, counts in the run's error
  total and records `ONSCREEN_TEXT_FAILED` in the run manifest. The document
  keeps its status and its earlier on-screen text, and the next scan requests
  the video again.
- **Changed media.** When a video's content changes, its on-screen text is
  retired, also while the engine is off. Search never returns text of content
  that is gone.
- **Secrets.** Each text passes `security.secret_patterns` when the chunks are
  built. A matching text is left out of every chunk, and a chunk whose full text
  still matches is left out. The warning names the video and a time, never the
  match.

### Media synopsis (`media.synopsis`)

A media synopsis (SPEC §8.13) is a structured record that a text model writes
for each audio and video document: a header, the people with their roles, the
topics, the stories with their start times, and a short description. A
question about a story in a long recording then finds the synopsis and cites
the time range of the story. The synopsis is **off** by default.

A synopsis is model output, not authored data. Its hits have `rep_type:
synopsis`, every span has `derivation: generated`, and a citation reads
`[news.mp4@t=04:10-09:30 › generated synopsis]` (see
[the MCP tools guide](mcp-tools.md#synopsis-hits-in-results)).

```yaml
providers:
  long-ctx:                       # an OpenAI-compatible server you run
    kind: openai
    base_url: http://127.0.0.1:8001/v1
    chat_model: Qwen/Qwen2.5-14B-Instruct-1M
model:
  synopsis:
    provider: long-ctx            # unset = the chat binding (model.chat)
    # model: ...                  # unset = the profile's chat_model
media:
  synopsis:
    enabled: true                 # default false
    # prompt: "..."               # unset = the default prompt
    # final_prompt: "..."         # unset = the default final prompt
    max_input_chars: 200000       # largest input of one request, in code points; at least 4000
    max_output_tokens: 4096       # largest answer of one request; at least 256
    include_captions: false       # add the shot captions to the input
```

- **Binding.** The synopsis uses the `chat` capability. With
  `model.synopsis.provider` unset it uses the `chat` binding, its provider and
  its model, as `ask` does. A separate binding lets you use a long-context model
  for synopses and a small, fast model for `ask`. The synopsis sends transcript
  text to that provider: if text must not leave the host, bind it to a local
  endpoint or leave the step off.
- **CONFIG_INVALID.** `enabled: true` when no chat provider resolves; a
  `model.synopsis.provider` that names no profile, or a profile whose kind
  cannot chat; a `model.synopsis.provider` with no model (no
  `model.synopsis.model` and no `chat_model`); a prompt that is set but empty;
  `max_input_chars` below 4000; `max_output_tokens` below 256. A valid binding
  to a profile with no credential is not an error: the daemon logs one warning
  and writes no synopsis in that run.
- **Scope.** Each audio and video document with a source transcript: the
  transcript of the first audio track, not a translation. A sidecar transcript
  counts. A document with no transcript gets no synopsis.
- **The input.** One line `[HH:MM:SS] <text>` for each transcript chunk, the
  on-screen text of each shot (`media.onscreen_text`, without the persistent
  text such as a logo) and, with `include_captions: true`, the shot captions.
  The on-screen text is input only when it was read from the current content
  of the video. The step reads it with the shots that built it, also when the
  shots changed later and a refresh failed. For a video with one shot, the
  stored on-screen text response tells the persistent text from the text of
  the shot.
  A `Language:` line names the transcript language when it is known. The input
  holds no file name, path or duration.
- **Parts.** An input longer than `max_input_chars` is split into parts in time
  order. Each part is one request. A final request with `final_prompt` then
  writes the header and the description from the merged stories, people and
  topics. A document in `n` parts costs `n + 1` requests.
- **Answers.** Each request asks for one JSON object with `header`, `people`,
  `topics`, `segments` and `description`. Items of any answer, the final
  answer included, that do not have the expected shape are dropped and
  counted in the representation's `items_dropped`; an
  answer with no JSON object counts as `unparsed`. Neither is a failure.
  Every request sets the largest answer to `max_output_tokens`, for each chat
  kind (`openai`, `anthropic`, `gemini` and `cohere`). A chat client that
  cannot set that limit is refused: the daemon logs one warning and writes no
  synopsis.
- **Cost.** Each answer is stored under the synopsis identity (the provider,
  its `base_url` and model, both prompts, `max_input_chars`,
  `max_output_tokens` and `include_captions`) and the hash of the input. A
  change to any of them, or a changed transcript, on-screen text or included
  captions, requests a synopsis again. On a large corpus that is at least one
  request for each document, so settle the prompt on a sample first. A change
  of `annotations.name_folds`, of the media duration or of the answer rules
  rebuilds the synopsis from the stored answers, with no new request. So does a
  forced reindex.
- **Its own step.** The synopsis runs at the end of each scan, after shot
  detection, captions and on-screen text. Turning it on for an indexed corpus
  summarizes every recording without reprocessing anything else. A document
  gets its new synopsis only when every request has an answer, so a change of
  prompt or model replaces it in one step.
- **Failures.** A failed request logs a warning that names the document and the
  request, counts in the run's error total and records `SYNOPSIS_FAILED` in
  the run manifest. The document keeps its status and its earlier synopsis. The
  next scan sends only the failed request again; no later request of that
  document is sent in the same scan. An authentication error or a 401, 403 or
  404 response stops the step for the rest of the scan. So do 10 responses of
  400 in a row.
- **Changed media.** When a document's content changes, its synopsis is
  retired, also while the step is off. With the step off, the stored answers
  and the existing synopses stay searchable.
- **Secrets.** Each answer passes `security.secret_patterns` before it is
  stored: the answer as written, and every key and string value of its JSON
  object with the JSON escapes decoded, also in members that the synopsis
  does not use and in members that a later member of the same name
  overwrites. A matching answer is stored empty and gives no synopsis text. The
  warning names the document and the request, never the match.
- **Privacy.** A synopsis lists the people that a recording names, also
  private persons, and every client that can search the corpus can read it.

### Face detection (`media.faces`)

Face detection (SPEC §8.14) finds where faces are in the keyframes of each
shot. A detection backend returns a box and a score for each face, and dir2mcp
keeps three values for each shot: the number of faces, the share of the
keyframes that show a face, and the size of the largest face. These values
tell an interview from a crowd, and a close shot from a wide one. Face
detection is **off** by default.

The step is **detection only**. It finds that a face is in a frame and where.
It never finds whose face it is. dir2mcp does not store or return a face
embedding, an identity, a cluster of faces or an inferred attribute such as an
age, a gender or an emotion. A member of the response that the contract does
not define is dropped before the response is stored. Identity stays with
recognition (`recognize`), which is a separate step.

It needs shot detection (`media.shots.detector` is `ffmpeg` or `serve`).
Without it, `engine: serve` is `CONFIG_INVALID`.

```yaml
media:
  shots:
    detector: ffmpeg
  faces:
    engine: serve                     # off (default) | serve
    base_url: http://127.0.0.1:8766   # REQUIRED for serve: POST /faces
    image_height: 720                 # height the backend decodes each keyframe at; at least 64; never scaled up
    min_score: 0.6                    # a face with a lower score is not counted; 0 to 1
    min_face_px: 24                   # a face whose shorter side is smaller (in pixels of the decoded frame) is not counted; at least 8
    max_faces_per_frame: 32           # faces counted on one keyframe, highest scores first; at least 1
    timeout: 10m                      # floor of the bound on one call
    timeout_per_media_second: 1.0     # seconds of bound for each second of media
```

- **One request for each video.** The daemon sends the keyframe times of all
  shots in one `POST {base_url}/faces` request with the absolute media path and
  `image_height`. The keyframes are the ones of shot detection, so
  `media.shots.max_keyframe_gap_s` decides how many frames of a long shot the
  backend reads. The backend decodes the frames and answers with a box, a
  score and optional landmarks for each face. The daemon decodes no frame for
  this step. A served face detector can share its process and `base_url` with
  the served shot detector and the on-screen text backend.
- **Per-shot values.** For each shot the daemon stores `frames` (its
  keyframes), `face_frames` (keyframes with at least one face), `face_count`
  (the most faces on one keyframe), `face_frame_share` and
  `largest_face_share` (the area of the largest face divided by the frame
  area). Only the faces that pass `min_score`, `min_face_px` and
  `max_faces_per_frame` count. These three limits apply to the per-shot
  values only: the stored response keeps every valid face that the backend
  returned, so a change of a limit needs no new request. The two shares are
  rounded to four decimal places. The values are in
  the index (`media_shot_faces`). No `search`, `ask` or other tool returns them
  in this version, and no search result changes when the step is on.
- **Its own step.** Face detection runs at the end of each scan, after shot
  detection. Turning it on for an indexed corpus reads every video without
  reprocessing anything else.
- **What requests a video again.** The normalized response of each video is
  stored. A video is requested again when its content changes, when its shots
  change, when `image_height` changes, when a change of
  `media.shots.max_keyframe_gap_s` moves a keyframe, after a failed request,
  and on a forced reindex. A change of `min_score`, `min_face_px` or
  `max_faces_per_frame` rebuilds the per-shot values from the stored response,
  with no new request.
- **Failures.** A failed request logs a warning, counts in the run's error
  total and records `FACES_FAILED` in the run manifest. The document keeps its
  status, and the next scan requests the video again. The earlier per-shot
  values stay only when the content of the video did not change: changed
  content deletes them before the request (see **Changed media**).
- **Changed media.** When a video's content changes, its per-shot values are
  deleted, also while the engine is off. The stored response stays, unused,
  until a new response replaces it.
- **Privacy.** A face box tells where a person is in a frame, not who the
  person is. It can still be personal data. The request sends the media path,
  the keyframe times and `image_height` only to the host of `base_url`, and
  the boxes come back only from that host: the client follows no
  redirect and uses no HTTP proxy from the environment. Run the backend on the
  same host as the daemon, or on a host that you trust with the frames.

### Fully local / no-egress setup

The default quickstart (and `.env.example`) configures **cloud** providers, so a corpus is processed by third-party APIs (Mistral for embeddings/OCR/STT/generation, ElevenLabs for voice). If your data must **not leave the host** (data-residency / compliance / on-prem archives), configure every capability against endpoints you run — dir2mcp treats a self-hosted provider as first-class (SPEC §8.5) and needs no cloud key.

Provide **no** cloud credentials (do not set `MISTRAL_API_KEY`, `ELEVENLABS_API_KEY`, etc. — with none present, auto-selection has nothing cloud to pick) and bind each capability explicitly in `.dir2mcp.yaml`:

```yaml
# .dir2mcp.yaml — fully local, no egress
providers:
  local-llm:                              # OpenAI-compatible server you run
    kind: openai                          #   (Ollama, vLLM, llama.cpp, LM Studio, TEI, …)
    base_url: http://127.0.0.1:11434/v1   # e.g. Ollama's OpenAI-compatible endpoint
    embed_text_model: nomic-embed-text
    embed_code_model: nomic-embed-text
    chat_model: llama3.1                  # answers + translation stay local
  whisper:                                # self-hosted Whisper/WhisperX: overrides the built-in `whisper` profile
    kind: whisper                         # base_url is the host ROOT (/v1/audio/transcriptions is appended)
    base_url: http://127.0.0.1:9001
    stt_model: large-v3
model:
  embed:
    provider: local-llm                   # reindex-bound (the embed identity includes it)
  chat:
    provider: local-llm
# STT uses the legacy selector. It takes a built-in name (auto, whisper, ...),
# not a profile name, so the `whisper` profile above is overridden in place.
stt_provider: whisper
ingest:
  # Local structured extraction; do NOT fall back to cloud OCR.
  extractor: docling
```

Notes:
- **Transcription is optional.** A folder with no audio or video needs no speech server: drop the `whisper` profile and the `stt_provider` line, and transcription stays off (the default selector is `auto`, which turns STT on only when an eligible profile exists).
- **Document extraction:** use local `docling` (the `dir2mcp-full` track bundles it) or a self-hosted [docling-serve](#docling-extraction-over-http-docling-serve). Avoid `extractor: auto`, whose last fallback is cloud Mistral OCR — pin `extractor: docling` (or `docling-serve`, or `off`) so no page image is ever uploaded. For a self-hosted OCR endpoint instead, bind `model.ocr.provider` to a `kind: mistral` `/v1/ocr` profile (see below).
- **Verify, don't infer:** run `dir2mcp doctor` — its **egress** row must report `no third-party egress: all resolved providers target local/loopback or private/LAN endpoints`. If it names any public host, that capability is still leaving the machine.
- A trusted-LAN endpoint may be **credential-less** (omit `api_key`); loopback, private-range, `.local`/`.internal`, and single-label LAN hosts all count as no-egress.
- For a multi-machine topology (corpus over NFS/S3, a GPU box on the LAN, systemd units), see [docs/dual-machine-deployment.md](dual-machine-deployment.md) and the self-hosted provider contract below.

### Self-hosted / GPU-VPS provider endpoints (embed / OCR / STT)

A self-hosted model server (on a GPU VPS or a trusted LAN) is a first-class provider: declare it under `providers:` with a custom `base_url` and bind it per capability (spec §8.5). No new provider `kind` is introduced, and a trusted-network endpoint may be **credential-less** (no `api_key`).

```yaml
providers:
  gpu-embed:                 # OpenAI-compatible embed/chat (TEI, vLLM, Infinity, …)
    kind: openai
    base_url: http://gpu-vps:8080/v1
    embed_text_model: bge-m3
  whisper:                   # self-hosted STT (POST {base_url}/v1/audio/transcriptions)
    kind: whisper            # base_url is the host ROOT; /v1/audio/transcriptions is appended
    base_url: http://gpu-vps:9001
    stt_model: large-v3
  gpu-ocr:                   # self-hosted bespoke OCR (POST {base_url}/v1/ocr)
    kind: mistral            # base_url is the host ROOT; /v1/ocr is appended
    base_url: http://gpu-vps:9100
    ocr_model: my-ocr
model:
  embed:
    provider: gpu-embed      # reindex-bound (the embed identity includes it)
  ocr:
    provider: gpu-ocr        # omit to keep the hosted mistral-ocr default
# STT uses the legacy selector: a built-in name, not a profile name.
stt_provider: whisper
```

- **Capability mapping** (which route serves each capability, spec §8.5): embed → `POST {base_url}/v1/embeddings`; chat → `/v1/chat/completions`; STT → `/v1/audio/transcriptions` (endpoint-dependent, validated at first use). **OCR has no OpenAI analog** — bind it only to a `kind: mistral` `/v1/ocr` endpoint (or use [docling-serve](#docling-extraction-over-http-docling-serve)); binding `model.ocr.provider` to a `kind: openai` profile is rejected as `CONFIG_INVALID`.
- **`base_url` shape differs by kind:** a `kind: openai` `base_url` already includes `/v1`; a `kind: mistral` OCR `base_url` and a `kind: whisper` STT `base_url` are the **host root** (the client appends `/v1/ocr` and `/v1/audio/transcriptions` respectively). The whisper client tolerates a stray trailing `/v1` and will not double it.
- No shipped self-hosted defaults — you must declare the profile and bind it explicitly; nothing silently auto-selects a self-hosted endpoint.
- **Long recordings are transcribed in windows.** A recording that fits goes to STT in ONE request. When its extracted audio is over the provider's per-request payload cap, or the recording runs longer than 10 minutes, dir2mcp cuts the audio into overlapping ~10-minute windows with ffmpeg, transcribes each window, and merges them back into one transcript with absolute timestamps (a window is shortened further when a 10-minute slice would not fit the cap). A window that fails is skipped with a warning, so a 3-hour file loses a window instead of the whole document; the document fails only when every window fails. **A windowed transcript records what it covers.** Its representation carries a `coverage` object in `meta_json` (windows attempted, windows decoded, and the decoded millisecond ranges), so a recording that decoded one window of eight is no longer indistinguishable from a complete transcript, and a partial one is announced in the log rather than indexed in silence. `media.stt.min_coverage` (default `0`, the floor off) plus `media.stt.on_partial_transcript` (`warn|skip`, default `warn`) let an operator refuse a transcript that covers too little: under `skip` the transcript is dropped instead of answering "nothing found" for audio it never heard, and an item with no other searchable representation is recorded as `status=skipped` with `skip_reason=transcript_partial` (one that still has direct media chunks stays indexed through those). The cap is the client's: `media.stt.max_payload_mb` for a `kind: whisper` endpoint (default 50 MB), 20 MB for Voxtral on a `kind: mistral` endpoint. Each request gets a timeout sized to the audio it carries: 10x the audio duration, never below 120 s, so a 10-minute window is waited out for 100 minutes rather than cut off at a constant. A cut-off request is NOT retried, because the server keeps decoding after the client hangs up and a retry would only queue a second decode of the same audio. `media.stt.request_timeout_sec` overrides that rule outright, up or down. Windowing needs `ffmpeg` and `ffprobe` on PATH; without them a long file is still sent in one request, and a provider that refuses it says so in the log. **The corpus says how much it never heard.** `dir2mcp up` prints a Speech coverage section once the server reports ready (on the daemon path too, which is the default on a terminal; a run that returns while the daemon is still starting prints no coverage, because the record it would report on is not built yet), and `dir2mcp doctor` answers a `transcript_coverage` check, when the record holds transcripts whose coverage does not state completeness: how many, and how much audio of how much was decoded. The default matters here. `on_partial_transcript` defaults to `warn`, which keeps the partial transcript and leaves the document `status=ok`, so the shortfall reaches no other report: skip reasons see only the `skip` path, and the extraction verdict is about formats. A corpus can be 100% indexed, report no skips and no errors, and still be missing hours of speech. `doctor` states a clean corpus positively, because an omitted line and a clean corpus read the same. `doctor` also names how many transcripts say NOTHING about their coverage. A single-request decode records none, and neither does any transcript indexed before dir2mcp recorded coverage, so without that number a corpus with no records at all would read exactly like one that is whole. It stays an `ok`, because an unknown is not a known defect. That count is a `doctor` line only: the `up` banner prints a Speech coverage section when a transcript records an INCOMPLETE decode, and stays silent otherwise, so a corpus whose transcripts merely assert nothing produces no banner section. A permanent line on every start is one an operator learns to skip; `doctor` is the surface that is asked. The report names the STT provider and model recorded on the transcript, never an endpoint, because the record does not hold which endpoint served a window. It also names the action that repairs them: `dir2mcp reindex --redecode-partial-transcripts` ignores the cached transcript of exactly those recordings, so they reach the provider again. A plain reindex re-decodes nothing here, because the transcript cache is keyed on the media bytes and the provider/model and repairing an endpoint changes neither. The flag is scoped on purpose: clearing the whole cache would re-decode a corpus that is mostly fine, which on an archive is hours of GPU time.
- **Whisper translation of a long recording is windowed the same way** (spec 0.100.0, §8.6.2). Under `media.translate.engine: whisper` the English pass decodes the same audio as the transcription and on the same schedule: one request when the recording fits, otherwise the same overlapping ~10-minute windows, merged into one English track at absolute timestamps, each request with a timeout sized to its window. The log line is `windowed translate <path>: N/M windows decoded (window 600s, overlap 10s, duration …s)`. Before this, a recording whose audio was under the payload cap went to the translate task in ONE request however long it was, and a 70-minute broadcast timed out (`whisper-translate …: WHISPER_FAILED: transcription request timed out after 2m0s`) on every scan, leaving it with no English track. A window that fails is skipped with a warning, as in a transcription, and the partial English track is indexed for that run, but only a complete translation is cached: a track with a failed window is logged (`whisper-translate <path>: N of M windows failed; the partial English track is indexed but not cached, so the next run translates it again`), stored with `translation_incomplete: true` in its `meta_json`, and translated again on the next scan until every window decodes. When every window fails, the translation failed: nothing is cached or indexed and the next scan translates again. (The retry is the `media.batch.two_phase` derivation pass, which re-reads any recording without a complete English track; a single-pass run translates again when it next processes the document.) `media.translate.whisper_window_sec` can only narrow the window (to bound timestamp drift); a value over 600 no longer widens a request past the transcription window. A windowed English track records no `coverage` object; the source transcript's `coverage` is the record of what the recording's audio decoded.
- **Silence is an outcome, not an error** (spec 0.98.0, §8.6.6). When the STT provider answers and hears no speech (an empty transcript for the whole recording), or an audio or video file has no audio track, and the file has no other representation (no sidecar, no direct media chunks, no recognition annotations), it is recorded as `status=skipped` with `skip_reason=no_speech`, not as an error. The empty transcript is cached like any transcript (keyed on the media bytes and the STT identity), so a later scan does not send the file to STT. The file is transcribed anew when its bytes, the STT provider/model or the `media.stt.tracks` selection change, under `--force`, and, when the silence came from a route-fallback decode (`media.stt.language_providers`), whenever that fallback is due for a retry: under `media.stt.on_route_error: fail`, once `media.stt.route_retry_after` has elapsed, or when the default profile changed. A silent member of an unchanged archive follows the same rules. A provider failure (no answer, a timeout, a non-success response, an undecodable body) is still `status=error` and is retried on the next scan, and so is a windowed decode whose answering windows heard nothing while the others failed: that empty result is not cached. A windowed decode that missed or refused windows follows `media.stt.min_coverage` and the language rules below, not this one. With speech-to-text off nothing was asked, so a video with no other representation stays the `status=error` "no representation" diagnostic.
- **The details of a recording with no speech** (spec 0.99.0). A no-speech result is a well-formed STT response with empty text and no segment that holds text (`{"text":"","segments":[]}`): the `kind: whisper`, `kind: mistral` (Voxtral), `kind: gemini` and ElevenLabs adapters return it as an empty transcript. A body that names neither a text nor a segments field, or has one of the wrong type (a null text, a segments object), is malformed and stays an error. A segment that has a `start` or an `end` but no `text` key is malformed too. A segment with `"text":""`, and a segment with no time field and no text (`{"id":0}`), are well-formed. A response that carries timed words (a top-level `words` array, or a `words` array inside a segment, with at least one entry) but no text is malformed: `{"text":" ","words":[{"word":"hello","start":0,"end":1}]}` is a provider error, not a no-speech result. An empty `words` array is well-formed. A `words` field that is present and not an array is malformed; `"words": null` counts as an absent field. For Gemini (`kind: gemini`), empty or whitespace-only generated text is a no-speech result; a response with no candidate, or with a candidate that has no content, stays an error, and so does a candidate with no text, or with only whitespace, that did not finish (a `finishReason` other than `STOP`, or none). A decode window with no speech counts as decoded, and the quality gate's low-density check leaves it out of the duration. When one window failed (a transport or provider failure, or a split window that lost a piece) and every other window holds no speech, the recording is an error and is retried, because the failed window can hold speech. Under `language_scope: window`, a window that the quality gate refused counts as a failed window in this rule: when every window holds no speech or was refused by the gate, and at least one was refused, the recording is `TRANSCRIBE_FAILED`, not `no_speech`. A window with no speech is not gated. When a refusal is for the language (`on_uncovered_language: skip`), the recording is a `language_uncovered` skip. A failed window takes precedence over that skip: when at least one window failed and no window decoded to text, the recording is an error and is retried. `no_speech` applies only when every window holds no speech. Under `language_scope: window`, a no-speech window adds no language. With a pin (`media.language` or `stt_language`) the window records the pinned language. With no pin it has no language and does not change the continuity state: a following window with no confident language inherits the last language resolved before the no-speech window and stays on that route. The language identifier is not asked about a window that holds no speech. A fallback window with no speech in a recording that has transcript text keeps its `fallback_from` entry and follows the window retry. dir2mcp decodes only the selected audio tracks (`media.stt.tracks`), so `no_speech` says that no selected track holds speech. A no-speech track is not a failed track. When at least one selected track failed and every other selected track holds no speech, the document is an error and is retried. When every selected track holds no speech and the document has another searchable representation (direct media chunks, recognition), it stays `status=ok`; a change of the STT derivation identity makes the next scan decode such a track again. A track that failed with a transport or provider error, in a document that stays `ok` because another selected track produced a transcript, is retried on the next run: the document is processed again, also with an unchanged file, until that track produces a transcript or a no-speech result. The tracks that succeeded are read from the transcript cache. A track that the quality gate refused is not retried this way, because its decode is stored. Subtitle files that write-back (`media.subtitles.emit`) wrote for the recording in an earlier run stay on disk, and dir2mcp still owns them. When a no-speech result retires an earlier transcript, dir2mcp also retires its chunks, its translations and the summaries derived from it. `dir2mcp_open_file` on a document skipped as `no_speech` returns the non-retryable `MEDIA_NO_TEXT` for every span kind, never `OCR_NOT_READY` and never empty content. The same holds for a document that stays `ok` through another representation after every selected track held no speech: a call that would return the transcript returns `MEDIA_NO_TEXT`, and a call that another representation answers is answered from it. A language identifier (`media.stt.language_identifier`) that hears no speech and reports no language gives no identification: the item decodes on the default profile (an empty text that reports a language is still a signal).
- **One leading passage does not decide the language of a recording.** With no pin, a transcript records the language a text detector finds in it (`language_source: detected`, spec 8.8). A long text is not read from its start only: the detector reads up to five samples spread over the whole text, skips a sample with too few letters or a confidence below the floor, and takes a confidence-weighted vote. So a first decode window that holds a jingle, an intro or music in another language does not make the whole recording that language. The decoder can still write that first window in the wrong language, because each window is decoded without a language hint; when the corpus has one known source language, pin it (a profile's `stt_language`) so every window is decoded in it.
- **A window that opens in another language is decoded again.** With no pin, no identifier answer and the default `language_scope: item`, each decode window of a long recording is sent with no language hint, so the decoder picks the language from the start of the window. A window that opens with a jingle or an intro in another language can come out whole in that language, at a low confidence. After the recording's language is resolved (spec 8.8), a window that the decoder reported in another language below `media.stt.redecode_below` (default `0.5`), while another window reported the recording's language at or above that value, is decoded once more on the same profile and model with the recording's language as the request language (spec 8.6.13, 0.88.0). The second decode replaces the window only when it has text; when it fails or is empty, the first decode stays. A window is decoded again at most once. The transcript records each such window in `meta_json` as `redecoded_windows` (`start_ms`, `end_ms`, `first_language`, `first_confidence`, `language`, `replaced`), and records `redecode_rule: low-confidence` whenever the rule ran, so "checked, none qualified" differs from "not checked". The rule needs a decoder that reports a confidence (a `kind: whisper` server that returns `language_probability`) and a profile that takes a language hint; a window with no reported confidence does not qualify. `0` turns the rule off; a value outside `[0,1]` is `CONFIG_INVALID`. It does not apply under `language_scope: window`, where a language change between windows is the intended result. A pin (`media.language` or `stt_language`) still decodes every window in that one language, so a pinned corpus never needs the rule. The key does not join the derivation identity, so an upgrade does not decode stored transcripts again: a transcript indexed before this rule (it has no `redecode_rule`) is served as recorded. To repair an archive indexed before the rule, run `dir2mcp reindex --redecode-language-windows`. The rebuild then checks each cached transcript that has no `redecode_rule`. A stored transcript keeps no per-window decoder report, so the check reads the stored text: the spec 8.8 detector runs on the text of each window, and only a window whose text it assigns to another language than the recording's (at or above the detector's confidence floor) is a suspect. Text alone cannot tell a window the decoder wrote in the wrong language from a real passage in another language (questions in one language, answers in another), so the pass first probes a suspect window (spec 8.6.13, 0.89.0): it decodes one slice of at most `media.stt.language_probe_sec` (default 30 s) from the centre of the window, with no language hint. Only when the probe reports the recording's language at or above `redecode_below` is the window decoded again, with the recording's language as the request language, and its `redecoded_windows` entry names the probe result in `first_language` and `first_confidence`. A probe that reports another language or a lower confidence leaves the window as recorded. A probe that fails also leaves it as recorded, and the transcript gets no `redecode_rule`, so the next run checks it again. The other windows and the rest of the cache are not decoded again. Each checked transcript records `redecode_rule`, so a second run does no work. The flag refuses to run when no STT provider resolves, when that provider cannot take a language hint (only a `kind: whisper` profile can), when `redecode_below` is `0`, when `language_detection_enabled` is `false`, under `language_scope: window`, or with a pin, because such a run would repair nothing. `--redecode-partial-transcripts` does not reach these transcripts, because their coverage is complete.
- **A recording that changes language inside itself can be decoded per window.** By default the source language is resolved ONCE per recording and the whole recording is routed on it (`media.stt.language_scope: item`, spec 8.2.1). A decoder committed to the wrong language does not fail: it emits the nearest language it knows, so the minority passages of an interview conducted in Russian and answered in Ukrainian come out in the wrong script, and the coverage floor cannot see it because the recording's language IS covered. `media.stt.language_scope: window` (spec 8.2.2) applies the same three steps per decode window instead: the language the decoder reports for the window identifies it (falling back to the text detector when the provider reports none), `media.stt.language_providers` routes the window, and a window whose language moves to another profile is decoded again on that profile, so the extra request is paid only for windows that actually move. A window whose report is below the confidence floor inherits the preceding window's language, so one misread window cannot flap the route. The honest-coverage floor runs per window too: under `on_uncovered_language: warn` an uncovered window is indexed and recorded `covered: false`; under `skip` only that window is refused, and the recording is a `language_uncovered` skip only when no window produced transcript text, at least one window was refused for its language and no window failed (the other windows can hold no speech). The transcript records the result in `coverage.languages` (which stretch resolved to which language, how, on which profile, covered or not) and `coverage.refused`, its representation language is the largest covered language by duration, a segment in another language records `language` on its span and its chunk, a segment from a window whose language could not be resolved records `und` so it is never filtered or answered as the recording's language, and a retrieval chunk never spans a language change. The §8.6.6 quality checks run per window too: a window that decodes to a repetition loop, gibberish or text off the script of its own resolved language is refused as `quality_gate` instead of reaching the transcript, and a recording whose every gated window fails that way is `TRANSCRIBE_FAILED` as a failed document-level gate is. A window with no speech is not gated, so this also holds when the other windows hold no speech (silence is not a defect: the empty and density checks stay document-level). The scope and route table join the transcript's derivation identity, so switching a corpus to `window` re-decodes it on the next run. A decoder's own language report is not calibrated for a language it covers badly (a Whisper-class decoder has reported Kyrgyz as Macedonian at full confidence), so `media.stt.language_identifier` (spec 8.2.3) can name an STT-capable profile used only for the language it reports; its answer outranks the decoder's, and a failed or unsure answer changes nothing. A `language_providers` value may also be an ordered list of candidates: a window one candidate decodes into a repetition loop (with the quality gate on), or into a language outside its declared coverage (under `on_uncovered_language: skip`), is decoded again by the next. A profile may carry `stt_validation` records of the operator's own measurements, and `media.stt.require_validation: true` keeps a candidate without one for the language out of the route. No model is trained or shipped: which model covers which language stays the operator's `stt_languages` declaration and `language_providers` route.
- **A checkpoint per language, chosen before the recording is decoded.** A local whisper server selects its checkpoint by the `model` field of the request, so a per-language fine-tune is one `kind: whisper` profile per checkpoint (`stt_model` names it) and one `language_providers` entry per language; the default profile decodes every other language. Under the default `language_scope: item` the route needs the recording's language before transcription, which `media.stt.language_identifier` now gives it (spec 8.2.4): the identifier hears a centred probe of at most `language_probe_sec`, its answer selects the first eligible candidate for that language, and an answer that is empty, below the confidence floor, or an error leaves the recording on the default profile exactly as before. The transcript records `language_identifier`, `language_scope`, `language_routes` and, when the identifier answered, the language it heard (`language_source: detected`) and `route`, the profile that decoded; `provider`/`model` keep naming the default profile, and `language_routes` carries the model each route binds. `media.stt.on_route_error` (`fail|default`, default `fail`) says what a failing checkpoint does: `fail` keeps the failed window or recording; `default` decodes the same audio once more on the default profile and records the failed candidate (`route_fallback_from` on the transcript, `fallback_from` on the window's `coverage.languages` entry), never silently. A fallback transcript is provisional (spec 8.2.4, 0.82.0): it holds text from a model you did not choose for that language, so it is decoded again on its route. It records `route_fallback_at` (when the fallback text was decoded or last retried, RFC 3339 UTC) and `route_fallback_by` (the `<profile>|<model>` of the default profile that decoded it), and the transcript cache keeps both. Under `default` a fallback transcript is retried once it is older than `media.stt.route_retry_after` (a duration, default `24h`; `0` retries on every run; a negative value or one that is not a duration is `CONFIG_INVALID`; env `DIR2MCP_MEDIA_STT_ROUTE_RETRY_AFTER`). A retry decodes the recording once on its route (under `window` scope only the windows that fell back, spliced into the cached transcript in place; under `item` scope on the route for the recorded language, without asking the identifier again). When the route works, its text replaces the fallback text and the record goes. When it fails again, the cached fallback text stays, `route_fallback_at` moves to the retry time, and the default profile is not asked again. Under `fail` a cached fallback transcript is decoded again on every run: when the route still fails, the recording fails (`TRANSCRIBE_FAILED`) or the window becomes a failed window, and the fallback text leaves the index. The cache keeps that text, and a dropped window is recorded on the transcript (`route_fallback_dropped`), so the recording is decoded again on the next run: a repaired checkpoint takes over, and a return to `default` indexes the cached fallback text again. Under `fail` this has a cost: a route that stays broken decodes those windows (and fails those recordings) again on every run, and `dir2mcp doctor` counts the transcripts that hold such windows. A retry that cannot run because of the host (the audio cannot be extracted, staged or cut, or the decode schedule no longer matches the cached record, beyond a 1 second difference in length) is not a route failure. Under `default` the cached fallback text stays indexed, `route_fallback_at` moves to the time of the attempt so it waits one interval, and `route_fallback_skip_reason` records why as a short class (`audio_extract_failed`, `no_audio_track`, `stage_failed`, `probe_failed`, `cut_failed`, `schedule_mismatch`; the full error goes to the log); `doctor` counts these. Under `fail` the fallback text may not be served, so the recording or window is treated as when the route fails. A cancelled run changes nothing. After a producer change, a window whose route and new default profile both fail has no valid text left: it is recorded as dropped and retried on its route when due. A `route_fallback_at` more than 5 minutes in the future is treated as due. A fallback transcript whose `route_fallback_by` is absent or names another default profile is decoded again on the next run under both policies. A transcript with no fallback record is never decoded again for this reason, so a change of policy re-derives only fallback transcripts. To retry every fallback transcript now, run `DIR2MCP_MEDIA_STT_ROUTE_RETRY_AFTER=0 dir2mcp reindex`. A pinned corpus keeps the failed recording: the pin asserts the route. A `language_providers` key must be a BCP-47 language tag (`fa`, `pt-BR`): a primary subtag of 2 to 8 letters, so `fa_IR` or `f` is `CONFIG_INVALID`. `dir2mcp doctor` lists the resolved table as `stt_routes`: the identifier, each language's candidates with the model each binds and whether `require_validation` keeps it eligible, the `on_route_error` policy and `route_retry_after`, and how many transcripts hold a route-fallback result with the time the next one is due ("due on the next run" when one has no time or names another default profile, the interval is `0`, or the policy is `fail`; "no route-fallback transcripts" when there are none); a language whose candidates are all ineligible is a warning naming the default profile that decodes it. Example:

  ```yaml
  # The default checkpoint: the built-in `whisper` profile, overridden below.
  stt_provider: whisper
  providers:
    whisper: {kind: whisper, base_url: http://gpu:9001, stt_model: large-v3}
    lid:     {kind: whisper, base_url: http://gpu:9001, stt_model: large-v3}   # identifier: only its language report is used
    ckpt-fa:
      kind: whisper
      base_url: http://gpu:9001
      stt_model: my-org/whisper-fa
      stt_languages: [fa]
      stt_validation:
        - {language: fa, method: wer, sample: 100 read sentences, score: "13.3", date: 2026-10-06}
  media:
    stt:
      language_identifier: lid
      language_providers: {fa: ckpt-fa}
      # A failing checkpoint falls back once to large-v3, recorded.
      on_route_error: default
      # The checkpoint decodes a fallback transcript again after a day.
      route_retry_after: 24h
  ```

### Reasoning models: thinking effort and answer budget

A reasoning model (a "thinking" model) can write reasoning before its answer.
Behind an OpenAI-compatible endpoint, those reasoning tokens count against the
cap of the completion. When the reasoning uses the whole cap, the answer is
empty. A step with a short cap then fails on every call: HyDE writes its
hypothetical answer in 256 tokens and falls back to the raw query. A long
`ask` answer can also come back empty, and `ask` then prints its extractive
fallback.

Three optional keys on a `kind: openai` profile control this (SPEC §8.1.11):

| Key | Default | Effect |
|---|---|---|
| `chat_reasoning_effort` | unset | dir2mcp sends this value as `reasoning_effort` on every chat completion of the profile. Unset: dir2mcp does not send the field. |
| `chat_max_tokens` | `4096` | The budget of a completion that has no cap of its own (for example the `ask` answer). |
| `chat_reasoning_tokens` | `0` | An allowance for the reasoning. dir2mcp adds it to the cap of every chat completion of the profile. |

First find the effort values that your server accepts. Servers accept
different values, and dir2mcp sends the value as you write it. When a value
turns the reasoning off (often `none`), set it. The caps then work as before:

```yaml
providers:
  thinker:                        # an OpenAI-compatible endpoint
    kind: openai
    base_url: http://127.0.0.1:8000/v1
    chat_model: my-reasoning-model
    chat_reasoning_effort: none
model:
  chat:
    provider: thinker
```

When the server can only reduce the reasoning (for example `low`), set that
effort and an allowance. With `chat_reasoning_tokens: 4096`, the HyDE cap is
4352 and the `ask` cap is 8192:

```yaml
providers:
  thinker:
    kind: openai
    base_url: http://127.0.0.1:8000/v1
    chat_model: my-reasoning-model
    chat_reasoning_effort: low
    chat_reasoning_tokens: 4096
model:
  chat:
    provider: thinker
```

- **Scope.** The keys apply to every chat completion of the profile: the `ask`
  answer, HyDE, contextual retrieval, summaries, translation, and the synopsis
  when `model.synopsis.provider` names the profile. They do not apply to
  `vision`. They have no environment variable and no flag.
- **No key, no change.** With none of the keys set, a request is the same as in
  earlier versions.
- **Set the allowance only for a model that reasons.** On another model, the
  allowance lets an answer run past the cap of its step.
- **A server that refuses the field or the value.** When the server answers
  HTTP 400 and names `reasoning_effort`, dir2mcp sends the request again
  without the field. It does not send that value to that endpoint and model
  again until the process restarts, and it logs one warning that names the
  profile and the value. Another value on the same endpoint and model is still
  sent. A 400 that does not name the field stays an error: change the value.
- **A budget that ran out.** When the cap runs out before any answer text, the
  error names the cap that dir2mcp sent and the two keys to change. It never
  shows the reasoning text.
- **Validation.** Each of these is `CONFIG_INVALID`, and the message names the
  profile and the key: a key on a profile whose kind is not `openai`; an empty
  effort; an effort that is not 1 to 32 characters from `A`-`Z`, `a`-`z`,
  `0`-`9`, `_` and `-`; a `chat_max_tokens` or a `chat_reasoning_tokens`
  that is not a YAML integer (`1.5`, `"4096"`, a list); a `chat_max_tokens`
  less than 1; a negative `chat_reasoning_tokens`. An integer effort (`50`) is
  the same as `"50"`.
- **Re-embedding.** `chat_reasoning_effort` changes the text that the model
  writes, and `chat_reasoning_tokens` changes the cap that dir2mcp sends. When
  contextual retrieval uses the profile, a new effort or a new allowance
  changes the embed identity and the corpus re-embeds. A new effort or a new
  allowance also asks for each synopsis again. Setting neither key changes no
  identity. `chat_max_tokens` never causes a re-embed.

### Late chunking with a self-hosted TEI server (`kind: tei`)

Late chunking (spec §8.1.9) embeds a whole document once through a long-context model, then mean-pools each chunk's token vectors, so every chunk vector carries document context. It needs an embedder that returns **token-level** embeddings with offsets. The only kind that does is `tei`: a self-hosted [Hugging Face Text Embeddings Inference](https://github.com/huggingface/text-embeddings-inference) server on its **native** surface (`/embed`, `/embed_all`, `/tokenize`, `/info`). A `kind: openai` profile pointed at the same server keeps working but returns pooled vectors only, so it cannot serve this mode.

```yaml
providers:
  tei:
    kind: tei
    base_url: http://gpu-box:8080                       # host ROOT (native surface, not /v1)
    embed_text_model: sentence-transformers/all-MiniLM-L6-v2   # the served model id, so the embed identity names it
    embed_code_model: sentence-transformers/all-MiniLM-L6-v2
model:
  embed:
    provider: tei              # reindex-bound (the embed identity includes it)
ingest:
  late_chunking: true          # reindex-bound too; run `dir2mcp reindex` after turning it on
```

Notes:

- The served model must use **mean** pooling (`GET /info` reports it). The adapter checks it once per run, before any document is embedded; with any other pooling it refuses token embeddings and the whole corpus embeds chunk-then-embed, logged once with the served pooling named. A TEI model that pools with `cls` (many `bge` models) is not a late-chunking model.
- A document longer than the server's `max_input_length` is split into consecutive token windows and embedded window by window; the split is deterministic. Small models (256 tokens) work, but a long-context model gives each chunk more context.
- `ingest.late_chunking` and `retrieval.contextual.enabled` are mutually exclusive (`CONFIG_INVALID`): both put document context into a chunk vector, by incompatible means.
- Every other embedder (Mistral, OpenAI, Cohere, Gemini, `kind: openai`, `omniembed`) falls back to chunk-then-embed with the flag on; the fallback and its reason are logged once per run.
- A remote `tei` endpoint (not loopback or a private network) must be `https`; a Bearer token is sent only to the configured scheme and host. The `TEI_BASE_URL` environment variable fills the built-in `tei` profile's `base_url`.
- For a full GPU-VPS topology (corpus over NFS/S3, vector backend, systemd), see [docs/dual-machine-deployment.md](dual-machine-deployment.md).

### Continuous incremental indexing (optional)

By default `dir2mcp up` scans the directory once at startup. Enable the **filesystem watcher** to keep the index continuously in sync with on-disk changes for the life of the process — added files are indexed, edited files are re-indexed, and removed files are tombstoned (evicted from retrieval).

```yaml
ingest:
  watch: true            # default: false
  watch_debounce: 500ms  # coalesce editor write bursts before re-indexing
```

Notes:

- The watcher runs alongside the existing embedding worker, so newly indexed files become searchable automatically without a manual `reindex`.
- It is **best-effort, not a correctness guarantee**: a low-frequency safety rescan reconciles anything missed (kernel event coalescing, OS watch limits on very large trees), so the index converges even if individual events are dropped.
- A **directory** that is removed, or renamed out of the corpus, retires every document below it at once. A filesystem reports one event for the directory, not one per file, so the watcher reconciles the descendants itself instead of leaving them searchable until the next safety rescan.
- A **large burst** can fill the watcher's internal job queue while one document is being indexed. A change the queue cannot take is dropped on purpose, because blocking there is what makes the kernel drop events, so the drop asks for an immediate reconcile instead and is written to the log. The corpus converges on that reconcile, not on the next periodic rescan.
- Excluded paths, `.gitignore` rules, and size/type limits apply to watched changes exactly as they do to the initial scan.
- A file that **stops** being eligible is retired at once. If it grows past `ingest.max_file_mb` it keeps a visible `skipped` row with the reason, and its chunks leave retrieval. If it becomes gitignored it is tombstoned, exactly as a full rescan would tombstone it. An edit to a `.gitignore` file triggers a reconcile of the tree, because one rule can change the eligibility of many paths at once.
- **The watcher needs a filesystem.** `source.kind: local` and `source.kind: nfs` are ordinary directory trees, so both use it. A remote corpus (`source.kind: s3`) has no filesystem to watch, so the watcher does not start for it. The index reconciles on a periodic rescan of the remote source instead, and `dir2mcp up` prints a warning at startup. `watch_debounce` and the `watch_overflows` stat apply only to the filesystem watcher; a remote corpus reports neither.
- Env equivalents: `DIR2MCP_INGEST_WATCH=true`, `DIR2MCP_INGEST_WATCH_DEBOUNCE=500ms`.
- **What a rescan reads.** A text document is confirmed by its content hash on
  every scan (an in-place edit that keeps size and timestamp is still caught). A
  local or NFS **media** file whose size and mtime match the recorded document is
  skipped without being read (SPEC §7.8's cheap pre-check), and so is an S3 object
  whose ETag and size match. On a large video archive this is the difference
  between a rescan that stats files and one that reads terabytes; the first scan
  still reads each selected rendition once.

### Gemini embeddings (`gemini-embedding-001`)

dir2mcp can use Google's [Gemini Embedding model](https://deepmind.google/models/gemini/embedding/) (`gemini-embedding-001`) at full parity via Gemini's **native** embed API. Set `GEMINI_API_KEY` and bind embeddings to the `gemini` provider (auto-selection still prefers Mistral, so the binding is explicit):

```yaml
model:
  embed:                       # reindex-bound — see note below
    provider: gemini
    text_model: gemini-embedding-001
    code_model: gemini-embedding-001
    # Optional Matryoshka output dimensionality (native 3072; truncatable
    # to 1536 / 768). Omit for the native dimension. Truncated vectors are
    # re-normalized automatically.
    text_dim: 3072
    code_dim: 3072
```

- **Asymmetric `taskType`** (better retrieval quality): the document/query role is mapped automatically — corpus content embeds as `RETRIEVAL_DOCUMENT`, search queries as `RETRIEVAL_QUERY`, and a query against the configured `code_model` as `CODE_RETRIEVAL_QUERY`. No configuration needed; the role is set by the call site.
- **Matryoshka dimensions** (`text_dim`/`code_dim`): request a smaller vector to shrink the index. dir2mcp sends Gemini's `outputDimensionality` and L2-normalizes the truncated vectors. The knob is Gemini-only — setting it on a provider that can't honor it is rejected at startup (`CONFIG_INVALID`).
- **Reindex-bound (spec §8.1.4/§8.1.6):** the embed provider, model, **and requested dimension** form the corpus-lifetime embed identity. Switching to Gemini, or changing the dimension later, requires a `dir2mcp reindex` (the server refuses to mix vector spaces and tells you to reindex).

#### Multimodal embeddings (`gemini-embedding-2`, preview — implemented, default-off)

Spec §8.1.7 (0.14.0) defines an opt-in `model.embed.multimodal` mode (`off` default | `augment` | `replace`) that embeds media directly into the same vector space via the multimodal `gemini-embedding-2` model. It is being implemented in phases against a **Public Preview** model:

```yaml
model:
  embed:
    provider: gemini
    text_model: gemini-embedding-2
    code_model: gemini-embedding-2
    multimodal: augment      # off (default) | augment | replace
```

- **Images**, **PDFs**, **audio**, and **video** are supported today. Under `augment` the document is indexed *both* as text (image OCR / docling PDF text / audio transcript, if configured) *and* as direct media embeddings; under `replace` it is embedded directly *instead of* text. A PDF is embedded **per page** (each page is its own vector with a page citation); audio and video are embedded **per time window** (each window is its own vector with a `start_ms`/`end_ms` citation). A text query then retrieves images, PDF pages, and media windows from the shared space.
- **Audio/video duration probing and window extraction** use the external `ffprobe`/`ffmpeg` binaries. When they are absent, audio/video are skipped for direct embedding and the file keeps its text path (audio transcript) — a graceful fallback, not an error. Direct audio embedding covers MP3/WAV; video covers MP4/MOV (the formats the preview model accepts). Other audio formats, and video in any other container (`.mkv`, `.ts`, `.mpg`, ...), keep only their transcript.
- `augment`/`replace` require `provider: gemini` with `text_model` and `code_model` both `gemini-embedding-2` (validated at startup; otherwise `CONFIG_INVALID`), and the mode is reindex-bound (§8.1.4). `off` (default) is fully behavior-preserving. The mode is **YAML-only** (`model.embed.multimodal`); there is no environment-variable override, since it is a deploy-time, reindex-bound choice.
- **Retrieval & citations.** Media hits surface in `search`/`ask` results with their `modality` and `media_ref`. To avoid double-counting, a coarse page-image candidate is dropped when a text/region candidate survives for the same `(rel_path, page)`. `ask` grounds on available text (an `augment` hit's OCR/transcript); a `replace`-mode media-only hit is cited without quoted context. `open_file` on a media-only chunk returns the non-retryable `MEDIA_NO_TEXT` (never raw bytes), distinct from the retryable `OCR_NOT_READY` when text is merely pending.

See [Design 0003](https://github.com/dirstral/dirstral-spec/blob/main/docs/design/0003-multimodal-embeddings.md).

### Server identity

Each `dir2mcp up` instance reports a unique MCP server name derived from the indexed directory, so running multiple corpora side-by-side (e.g., `dir2mcp-stas-legal-a1b2c3` and `dir2mcp-research-notes-9f44ee`) keeps them distinguishable in your MCP client list.

- Default shape: `dir2mcp-<slug>-<6-hex>`, where `<slug>` is the slugified basename of the indexed directory and `<6-hex>` hashes its absolute path (so the name is stable across re-runs from the same location).
- Developer builds (binaries built locally without a release tag — `dir2mcp version` reports `v0.0.0-dev` or `vdev-<sha>`, optionally with `+dirty`) use a `dir2mcp-dev-<slug>-<6-hex>` prefix instead, so a dev build run from your repo shows up as a distinct entry alongside the brew-installed release in `claude mcp list`.
- Override via YAML (`server.name: my-alias`) or env (`DIR2MCP_SERVER_NAME=my-alias`). Overrides apply verbatim and bypass the default generated name, including the `dir2mcp-dev-...` prefix used by dev builds.
- The `dir2mcp up` banner prints a ready-to-paste `claude mcp add --transport http <name> <url> ...` line using this name; the client-side alias you register with is yours to choose.

### TLS (`server.tls`)

dir2mcp terminates TLS itself when you give it a certificate and a key: the `--tls-cert` and `--tls-key` flags, or `server.tls.cert_file` and `server.tls.key_file`. The connection URL then starts with `https://`.

```yaml
server:
  tls:
    cert_file: /etc/dir2mcp/server.crt
    key_file: /etc/dir2mcp/server.key
    key_exchange: hybrid      # hybrid (default) | hybrid_only
```

- The listener accepts **TLS 1.3 only**. A client that offers only TLS 1.2 or an earlier version fails the handshake. TLS 1.2 has no post-quantum key exchange, so an attacker could record the traffic now and decrypt it later with a quantum computer.
- `server.tls.key_exchange` selects the key exchange groups:
  - `hybrid` (the default): the listener prefers the hybrid post-quantum group `X25519MLKEM768` (ML-KEM-768 with X25519). A client that does not offer it gets a classical group, `X25519` or `P-256`, so a client restricted to FIPS-approved groups can connect. Go picks the classical group the client sent a key share for, to save a round trip, and otherwise `X25519`. The listener offers these three groups and no other.
  - `hybrid_only`: the listener accepts `X25519MLKEM768` only. A client that does not offer it fails the handshake. The connection keeps the X25519 half, so it is never weaker than `hybrid`.
  - No value selects a pure post-quantum group.
  - Another value stops `dir2mcp up` with `TLS_CONFIG_INVALID`. The value is checked also when no certificate is set.
- The flat spellings `server_tls_key_exchange` and `tls_key_exchange` work too, as for the certificate keys.
- Only an `X25519MLKEM768` connection resists a later quantum attack on its key exchange. An `X25519` connection, which `hybrid` still accepts, does not. Chrome, Firefox, curl with OpenSSL 3.5 or later, and Go 1.24 or later offer `X25519MLKEM768`. Use `hybrid_only` only when you know that every client offers it.
- `GODEBUG=tlsmlkem=0` removes `X25519MLKEM768` from Go's TLS library. `dir2mcp up` then writes a warning at startup: the `hybrid` listener falls back to `X25519` or `P-256`, outbound HTTPS falls back to a classical group from Go's defaults, and a `hybrid_only` listener refuses every handshake.
- The certificate and its signature algorithm (RSA, ECDSA) are your choice. Move to an ML-DSA certificate when Go's TLS library and your CA support one.
- When a reverse proxy or a tunnel terminates TLS in front of dir2mcp, these settings do not apply to that hop. See [TLS at a proxy or tunnel](deployment.md#tls-at-a-proxy-or-tunnel).

### Reranking (optional)

An optional post-fusion **reranking** stage can re-score retrieval candidates with a cross-encoder for higher answer quality. It is **capability-driven** — it activates automatically when a rerank provider credential is present (the same way the Mistral key gates embedding/OCR). A missing credential is a startup condition, not a query failure: in auto mode reranking simply stays off (silent); if you explicitly set `rerank.enabled: true` without a credential the server warns at startup and runs without reranking. Once active it is **fail-open** — any *runtime* provider error (network, rate limit, non-2xx) silently falls back to the normal fused order, so a query never fails because reranking failed. Spec: `dirstral-spec/docs/SPEC.md` §9.1.1.

- Provider: **Cohere** (`POST /v2/rerank`, default model `rerank-v3.5`).
- **Auto-enable**: just provide the credential — `COHERE_API_KEY=...` (or `rerank.cohere.api_key` in YAML). No enable flag required.
- Optional YAML (every field optional; shown with defaults):

  ```yaml
  rerank:
    # `enabled` is an optional override:
    #   omitted -> auto (on iff a credential is present)
    #   false   -> force off even when a credential is present
    #   true    -> require it (warns + falls back if no credential)
    provider: cohere
    candidate_pool: 50      # fused candidates re-scored before truncation to k
    cohere:
      api_key: ${COHERE_API_KEY}
      model: rerank-v3.5
  ```

- Env overrides: `COHERE_API_KEY=...` auto-enables; `DIR2MCP_RERANK_ENABLED=false` opts out even with a credential; `DIR2MCP_RERANK_MODEL=...` overrides the model. Env wins over YAML for the key; the key is a secret and is never written to the config snapshot.
- For `index=both`, reranking is applied once to the merged candidate pool. Ordering is deterministic (relevance desc, then `chunk_id`).

### Relevance floor and insufficient-evidence abstention

Two separate controls decide what counts as evidence (SPEC §9.4.3). Both are **server-side**: neither is an MCP tool parameter, so neither changes a tool input/output schema.

**1. The relevance floor (`retrieval.min_score`) is a RELATIVE pruning control.** It drops low-scoring candidate hits before they reach the model, so a query with no strongly-relevant chunks returns fewer results instead of diluting the answer with weak context.

- The floor is applied after scoring/fusion, reranking, the fusion's own dedup/truncation, and recency decay, and compares each hit's final score as a **ratio to the best-scoring hit of the same result set**. It runs on the candidate pool **before** the final truncation to the caller's `k`, deliberately, so a survivor that pure relevance ranked at `k+1..k+n` can still surface (#427). A consequence worth knowing when reading query logs: while the pool is larger than `k`, pruning a hit changes nothing the caller sees, because truncation would have cut that hit anyway. The floor becomes visible exactly when the surviving pool is at or below `k`, which is the narrow or filtered query. Raw scores are incommensurable across retrieval modes (cosine ≈ `0..1`, RRF max ≈ `0.033`, a provider-specific rerank scale), so a ratio is what makes one configured number mean the same thing in every mode: it is unchanged when the whole set is rescaled. A hit whose ratio equals the floor is **kept** (strict less-than drops).
- It **ships enabled** at `0.05`, i.e. "drop a hit that scores below 5% of the best hit". A set of near-equal candidates therefore survives in full, and a hit reaches `0` only when its own score is `0`. Set `0` to disable it explicitly. Values outside `[0,1]` are rejected as invalid config.
- When the result set has no finite positive best score (every score is `0`, all of them are negative, all of them are `NaN`, or the best one is `+Inf`), no ratio is defined and the floor keeps the set intact rather than pruning on a meaningless comparison. A single unreadable hit (`NaN`) beside readable ones is the opposite case, and it drops.
- Being relative, this floor **cannot** express "the best hit is too weak": the top hit is `1.0` by construction, so some hit always clears any floor. That is the job of the second control.

  ```yaml
  retrieval:
    min_score: 0.05   # ships enabled; 0 disables; 1 keeps only the top-scoring hit(s)
  ```

**2. Abstention uses an ABSOLUTE evidence threshold.** When retrieval returns candidates but none of them is strong enough on an absolute scale, `ask` does not generate an answer from them: it returns an explicit *insufficient evidence* answer with an **empty `citations` array** (a normal result, not an error), and keeps the rejected candidates in `hits` so you can see what was turned down. Its wording differs from the empty-corpus answer, so a caller can tell "I found nothing" apart from "I found material and judged it too weak".

- **Signal and scale:** the hit's own `(query, chunk)` score, tagged with the scale it is on. `cosine` is the vector index's query/chunk cosine similarity; `rerank` is the reranker's relevance score for the pair. A candidate that reached the result set only through lexical BM25 carries no absolute signal (an FTS5 `bm25()` score is corpus-relative, and an RRF score encodes rank rather than relevance).
- **Thresholds in effect:** `rerank ≥ 0.02`, a server constant. `cosine ≥ max(0.05, null baseline p90)`: the fixed floor `0.05` or, when higher, a value **calibrated for your embedder and corpus** (next paragraph). `retrieval.min_score` configures the pruning floor only.
- **Aggregation:** the eligible set clears the threshold when its **strongest** hit does, each hit measured against the threshold for its **own** scale (one response may legitimately carry several scales at once).
- **Blind spot:** when no eligible hit carries an absolute signal at all, the guard fails **open** and the answer is generated. Suppressing answers on a corpus whose vector index is simply unavailable would be the worse failure.

**The null baseline (SPEC §9.4.3, spec 0.80.0).** One fixed cosine value cannot fit every embedding family. With `nomic-embed-text` the top cosine of a question about a subject the corpus does not hold is `0.42` to `0.62`, so a floor of `0.05` never fires and `ask` answers questions the corpus cannot answer (#1081). dir2mcp therefore measures where unrelated questions land for the embedder and corpus in use: it embeds a fixed, shipped set of 32 probe questions about everyday subjects (boiling an egg, the next bus, a flat tire), takes the top cosine of each against the index, and uses the **90th percentile** as the cosine threshold, never below the floor. The p90 is stable: a corpus that happens to cover three of the probes does not move it, while the maximum would jump to an on-topic score and refuse answerable questions.

- **Measured** on the end-to-end benchmark corpus (`bench/`, 10 SQuAD 2.0 articles) with `nomic-embed-text`, on 344 questions that do not overlap the published 120:

  | Rule | cosine threshold | refuses answerable / on-topic unanswerable / off-corpus |
  | --- | --- | --- |
  | fixed `0.05` (before) | 0.050 | 0.0% / 0.0% / 0.0% |
  | null baseline p90 (default) | 0.519 | 1.5% / 0.0% / 26.6% |
  | null baseline max (for comparison, not shipped) | 0.548 | 5.0% / 1.2% / 65.6% |

  An on-topic unanswered question scores like an answerable one (AUC about 0.6 against about 0.9 for off-corpus questions); the grounding check above is the control for that class. Cloud embedders were not measured; for them the rule keeps the floor wherever their baseline sits below it.
- **When it is computed:** once indexing stops (`dir2mcp up` warms it in the background) or on the first `ask`, in one embed call of the 32 probes plus one search per probe. It is cached in `<state_dir>/evidence_baseline.json`, keyed by the text embedding model, the probe set version and the indexed chunk count, so a restart reuses it and a reindex or a model change recomputes it. While it is unavailable (not computed yet, or the embedder could not be reached) the floor applies and no request is refused for that reason.
- **Where to read it:** `dir2mcp doctor` (check `evidence_threshold`) and the `evidence` object of `dir2mcp_stats`, which carries `cosine_threshold`, `cosine_threshold_source` (`auto`, `config` or `floor`), `rerank_threshold` and `null_baseline` (`probes`, `probe_set`, `p50`, `p90`, `max`, `chunks`, `embed_model`, `computed_at`).
- **Pinning it:** `rag.evidence_threshold` (env `DIR2MCP_RAG_EVIDENCE_THRESHOLD`) is `auto` by default. A number in `(0,1]` sets the cosine threshold directly; the baseline is still computed and reported so you can pick a value from it. `0.05` restores the behaviour of before. Any other value is rejected as invalid config.

  ```yaml
  rag:
    evidence_threshold: auto   # auto (default) or a number in (0,1], e.g. 0.55
  ```

An optional **recency time-decay** boosts newer content for dated corpora (news, logs, changelogs, meeting notes). It is **server-side and config-only** — not an MCP tool parameter, so it changes no tool input/output schema.

- When configured, each hit's final score is multiplied by an exponential decay `exp(-ln2 * age / half_life)`, where `age` is the hit's source-document mtime relative to a fixed "now" captured at query start. The decay is applied just **before** the relevance floor; re-scored hits are re-sorted deterministically.
- A hit whose date cannot be resolved is **never boosted nor penalized**, and a future-dated hit (clock skew) is clamped so it cannot be amplified above its raw score.
- **Default empty/`0` = disabled** (pass-through): behavior is unchanged unless you configure it. A negative half-life is rejected as invalid config.

  ```yaml
  retrieval:
    recency_half_life: 0   # 0/empty disables; e.g. 720h halves a 30-day-old hit's score
  ```

### HyDE query transform (optional)

**HyDE** (Hypothetical Document Embeddings) generates a short hypothetical answer to the query, embeds *that*, and retrieves with it — often improving recall for terse or keyword-style queries by closing the query↔document style gap. It is **server-side and config-only** (not an MCP tool parameter), so it changes no tool input/output schema.

- **Default off**: behavior is unchanged unless you enable it. Enabling it adds one generation call per search to produce the hypothetical answer.
- **Graceful degradation**: a generation failure (or no configured generator) falls back to the raw query — HyDE is an optimization, never a hard dependency.
- **Reasoning models**: HyDE caps its hypothetical answer at 256 tokens. A reasoning model can spend all of them on reasoning. Set the effort or a reasoning allowance on the chat profile: see [Reasoning models: thinking effort and answer budget](#reasoning-models-thinking-effort-and-answer-budget).
- **Modes**:
  - `fuse` (default): RRF-fuses the hypothetical-document hits with the raw-query hits.
  - `replace`: retrieves with the hypothetical-document embedding alone.

  ```yaml
  retrieval:
    hyde:
      enabled: false   # set true to opt in
      mode: fuse       # fuse (default) | replace
  ```

### Hierarchical (coarse-to-fine) retrieval (optional)

For long documents and long media the answer often needs document-level context that no single chunk carries. **Hierarchical retrieval** (the RAPTOR / parent-document technique) derives a short model-generated **`summary` representation** per document, embeds it alongside that document's fine chunks, and — when a summary matches the query — **expands it to the fine chunks beneath it** before dedup/rerank. It is **server-side and config-only** (not an MCP tool parameter), so it changes no tool input/output schema.

- **Summaries retrieve, chunks cite.** A summary is a routing device: it is never returned as a hit, never a citation snippet, and never an answer quote. Every citation still points at a real source span in a fine chunk.
- **Default off**, and **not a reindex**: a summary is an *additive* vector in the same embedding space as its document's chunks, so toggling this adds/removes summary vectors and never re-embeds the corpus.
- **Capability-driven and fail-open**: summaries are generated by the configured chat provider (one call per document). With no chat provider — or on a per-document generation failure — that document simply has no summary and falls back to flat retrieval; the next scan retries.
- **Cost**: one bounded generation call per document, cached by derivation identity, so an unchanged document is not re-summarized.
- **Scope today**: document-level summaries only. Section/event-level windowed summaries (`levels: [section]`, `section_units` / `section_seconds`) are a follow-up: configuring `section` logs a warning and derives no section windows. Document-level summaries need `document` in `levels`, so `levels: [section]` on its own derives no summaries at all. Keep the default `[document]`, or use `[document, section]`.

  ```yaml
  retrieval:
    hierarchical:
      enabled: false        # set true to opt in
      source_reps: auto     # auto (default) = the document's primary retrievable text
                            #   representation; or an explicit list, e.g.
                            #   [extracted_markdown, transcript]
      levels: [document]    # document (default) | section (not implemented yet)
      provider: ""          # optional generator profile; empty => the configured chat provider
      max_tokens: 512       # per-summary generation bound
      prompt_version: v1    # names the built-in, domain-free template
      # prompt: ""          # optional override; the effective prompt is hashed into the
                            #   summary derivation identity, so an edit re-derives summaries
  ```

### Auth token behavior

`dir2mcp` bearer auth can come from:

1. `--auth file:<path>` (explicit file source)
2. `DIR2MCP_AUTH_TOKEN` (environment)
3. auto-generated `secret.token` in the state directory (`auth=auto` default)

Operational guidance:
- Do not pass bearer tokens directly on command lines in shared environments.
- Prefer token files (`--auth file:<path>`) or environment variables.

### ElevenLabs bridge

`elevenlabs-bridge` is a separate Go helper that forwards ElevenLabs webhook
calls to a running `dir2mcp` MCP endpoint. It reads its configuration from the
current environment and falls back to sensible defaults:

| Variable | Required | Description |
|---|---|---|
| `MCP_URL` | No | `dir2mcp` MCP endpoint URL. When unset, the bridge first tries `$STATE_DIR/connection.json`, then falls back to `http://127.0.0.1:8087/mcp` |
| `MCP_TOKEN` | No | Explicit bearer token for `dir2mcp`. When set, overrides all other token sources. When unset, the bridge resolves credentials in order: first checks `connection.json.token_file` (inside `$STATE_DIR/connection.json` written by `dir2mcp` when using `--auth file:<path>`), then `$STATE_DIR/secret.token`, and finally falls back to no-auth if none exist |
| `STATE_DIR` | No | `dir2mcp` state directory used to locate `connection.json` and token files. Default: `.dir2mcp` in the bridge working directory |
| `PORT` | No | Bridge listen port. Default: `8088` |

Usage:

```bash
dir2mcp bridge elevenlabs

# Override defaults when needed.
MCP_URL="http://127.0.0.1:8087/mcp" \
STATE_DIR="/path/to/corpus/.dir2mcp" \
PORT=8088 \
dir2mcp bridge elevenlabs

# Legacy wrapper binary still works and forwards to the same integrated command.
make build-elevenlabs-bridge
./elevenlabs-bridge --state-dir /path/to/corpus/.dir2mcp
```

If your `dir2mcp` server already uses `--auth none`, you can omit `MCP_TOKEN`
and `STATE_DIR`.

## Search shares v1

The optional share endpoint gives each named consumer access to excerpts of
explicitly approved assets. It only supports the `dirstral_search_share` tool.
The ordinary MCP server still has its own credential and complete tool set.

Set `DIR2MCP_SHARES_FILE` to an absolute JSON file outside the corpus. Set
distinct, random bearer credentials (at least 16 printable non-space ASCII
characters) in the named environment variables on the server. Keep these out
of the JSON, your source tree and shell history. Use a protected state
directory. For example, with `PRODUCER_TOKEN` provided by your secret manager:

```json
{
  "publisher": "wire",
  "shares": [{
    "id": "public",
    "revision": "v1",
    "path_prefix": "shared/",
    "assets": {
      "shared/bulletin.txt": {
        "id": "bulletin",
        "title": "Winter construction pause",
        "owner": "North Sea Wire",
        "license": "Editorial review"
      }
    },
    "consumers": [{
      "id": "producer",
      "scopes": ["search"],
      "token_env": "PRODUCER_TOKEN",
      "expires_at": "2030-01-01T00:00:00Z",
      "per_minute": 15,
      "monthly": 500,
      "monthly_chars": 60000
    }]
  }]
}
```

```sh
export DIR2MCP_SHARES_FILE=/etc/dir2mcp/shares.json
dir2mcp share check
dir2mcp up
dir2mcp share usage
```

The share URL on the server is `/shares/public/mcp` for this example. Use
HTTPS for remote access. Restrict the partner-facing proxy to the share
endpoint. This profile requires ordinary server authentication and x402 off.
A search grant allows no file browsing, raw tool access or clip download.

Only exact relative paths under the declared prefix are eligible. Each match
returns up to 480 Unicode characters plus approved metadata and source
coordinates. Review all representations of an asset before granting access,
including transcripts and annotations. Paths describe live files. Replacing
a file at an allowed path can publish new material. Advance the revision
when content or licensing changes. The owner and license are descriptive.

Replace the JSON atomically to withdraw a consumer or asset. For example,
set `consumers` to an empty array, then rename the replacement over the old
policy. The server rechecks the grant before returning search results.
Already released excerpts cannot be recalled. To rotate credentials without
a restart, provision a second environment variable at startup and change
the grant to reference it. Otherwise restart with a new environment.

Use the same global root and state flags for `share usage` as for `up`.
The private `share-usage.sqlite` ledger records successful searches, results
and disclosed snippet characters per publisher, share, consumer and UTC
month, with a separate fixed UTC minute counter. Quotas survive restarts.
Repeated excerpts count again. Exhaustion returns 429. Changing the share
revision does not reset a budget. Keep a single authoritative ledger per
publisher, including across deployments. Each selected archive sees the
query and its configured model providers may process it. Use local models
where the query or corpus must stay on the publisher's infrastructure.
