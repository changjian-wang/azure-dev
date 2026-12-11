# Bundled CU Viewer

The Go extension embeds the complete production page from
[cu-viewer-static](../../cu-viewer-static). It needs no Node.js, npm or Python
to build or run after those files are supplied. There is no Release resolver,
downloader, resource archive, cache, daily update check or `viewer update`
command. Old user caches are neither used nor automatically removed.

## Responsibilities

- `assets.go` checks that the embedded entry page and licenses are available.
- `source.go` detects preview support from the local source contents, not the extension.
- `viewer.go` owns preparation, the local HTTP session, response delivery and shutdown.
- `batch.go` maps prepared inputs to per-file saved results and serves the file index.
- `batch_analysis.go` tracks explicit per-file submissions in an interactive batch.
- `on_demand.go` stages browser-selected files, tracks their analysis, and serves completed downloads.
- `browser.go` opens the system browser using a fixed platform launcher.

`Prepare` checks the readable local source, bundled resources and loopback port
before authentication or analysis. Unsupported preview formats do not block
analysis. `Show` receives the complete original response,
checks that the source has not changed, verifies server readiness, opens the
browser and waits for cancellation. `Close` releases the listener, connections
and source handle. Existing CLI output formats and the analysis flow are unchanged.

## Serving contract

Each session binds `127.0.0.1` on a dynamic port and uses an unpredictable path.
Only embedded files, the previewable source (if any), `session.json`, and optional preference routes are served; no
directory listings, working-directory files, Go source, credentials or profiles
are exposed. Source byte ranges and HEAD requests remain supported.

The page-relative session JSON contains `source` (a same-session source URL or
`null` when the viewer cannot preview the file), `name` and, for analysis
viewing, `result` (the original CU JSON, including unknown fields and exact
numbers). If `source` is `null`, `result` is required and the original source
is not served. For ZIP files, `contentSources` may map exact returned paths to
session-relative `archive-source/` routes. The host indexes the outer ZIP and
only nested ZIPs referenced by eligible PDF paths, under bounded byte and entry
budgets. It opens at most one nested level, reads file members on demand, validates
their bytes before serving them and does not create extracted files. When the
standalone source is a PDF, `Prepare` safely checks for
the adjacent `<PDF>.labels.json` and includes valid labels in the same analysis
session. Missing labels are ignored; unreadable or invalid labels populate
`warnings` and do not block viewing. The browser runs React; the Go process
only provides files and data.

For multiple explicit local inputs, `session.json` instead lists input-order
file IDs, names, directories and result availability. An available file's
`documents/<id>/session.json` uses the single-document shape with source, ZIP
and preference routes scoped to that ID. The list does not carry document
bodies, and a file with no viewable result has no data route. The host reads
the exact planned JSON output (or a private copy of the complete response for
Markdown output), verifies it has not changed since the session was prepared,
and serves it only when that file is opened. Private copies are removed when
the command exits.

The batch index advertises its shared `themeUrl` in `session.json`. The Files
footer reads and writes the same user preference as the single-document
theme control, regardless of the active file.

For interactive sessions, the batch index also advertises ready `analyzers`,
`pending` and `analyzing` file states, and any per-file `suggestedAnalyzer`.
`POST documents/<id>/analyze` accepts a listed analyzer ID as a JSON string
only while the file is pending. The CLI rechecks the source and planned
output, reserves the file before dispatch, and uses its own context for the
analysis. Browsing and reloading never submit files. Finished results use
the same document routes as saved results.

With no CLI files, `session.json` sets `onDemand: true` and starts with an empty
`files` array. `POST files` accepts one bounded multipart `file` and stages it
under the local session directory. Repeated SHA-256 digests are rejected before
analysis. `GET analyzers` lazily loads only the analyzer catalog after a file
has been staged; `fixedAnalyzer` pins an explicitly supplied analyzer instead.
The usual per-file `POST .../analyze` starts work. A completed file adds
`GET documents/<id>/result.json` for the exact saved JSON, as an attachment.
The original file is not modified; the session directory is cleaned on exit.
After a confirmed first failure, the file remains staged with `status: "failed"`.
An explicit retry posts to `.../analyze` with the quoted `analysisAttempt.token`
in `If-Match`. An uncertain outcome instead uses `status: "unconfirmed"`.
When an accepted operation can still be checked, `POST .../check-analysis`
uses the recorded analyzer ID and attempt token and resumes polling only that
operation. The token is consumed on acceptance and is never an Azure identifier.
For eligible pending or failed files, the index advertises `recommendation`. The browser
can read a staged PDF from the loopback source route and check its page count and
text layers with PDF.js. `POST documents/<id>/recommend` accepts at most 20
page texts and 64 KiB of text per batch, and returns a page type in input order
(an empty string means unknown). The browser discards each text batch after
checking it and uses the combined evidence to suggest a ready analyzer.
An individually oversized page is treated as unknown, not as evidence for a
specialized analyzer. These local checks never submit to Azure.
For a supported scan or image, `POST documents/<id>/recommend-ocr` reserves a
single explicit `prebuilt-read` job, with PDF analysis limited to page 1. Its
status and optional recommendation are kept in the index while the file remains
pending; it never creates an analysis result or writes the file. The browser
does not offer OCR for multi-page PDFs. With a fixed analyzer these routes are
unavailable.

`resultState` records the displayed analyzer and version. If a different
analyzer is available, `POST documents/<id>/reanalyze` accepts its ID with
the quoted `resultState.changeToken` in `If-Match`. The token is consumed at
acceptance, and the displayed version changes only after successful replacement.
An optional `resultState.recommendedAnalyzer` identifies an available alternative
inferred locally from the displayed result's OCR or Markdown, without another service request.

The bundled renderer also aligns unlabeled PDF Fields with the label palette and
compact value/preview style, using field/array blues plus independent confidence
outlines without adding comparison columns or statistics. Image sources and
non-Fields details retain their existing visuals. This is a frontend-only change;
the Go session contract and preference behavior are unchanged.

The Markdown preference capability is advertised as `showLineBreaksUrl` in
`session.json`. It uses GET/HEAD to read and PUT with a JSON boolean to save, scoped
to the same session. Off is the default. The setting is shared across the build's
analyzers and stored under the CU user configuration's `Viewer.showLineBreaks`,
outside of `extension.installed` so uninstalling and reinstalling does not clear
it. It does not write to the document, analysis result, or analyzer field order.

Host/Origin checks, GET/HEAD-only handling for data and assets, CSP, correct JS/Worker/WASM MIME,
`no-store`, `nosniff`, `no-referrer` and same-origin resource policy are retained.
The command remains in the foreground until Ctrl+C; closing a tab is not a
shutdown signal. Viewing saved results makes no Azure calls. In interactive
mode the CLI obtains analyzer metadata as needed and submits a file only on
explicit request.

Missing resources fail explicitly before analysis or browser startup. Failure
after analysis preserves completed results and never triggers a second analysis.
Source/result data and capability URLs are not part of the compiled payload.

## Refresh and validation

Use the reviewed producer revision and manual procedure in
[the static directory](../../cu-viewer-static/README.md). Keep all fonts,
codecs, workers, lazy JS/CSS chunks and licenses together. Updating the page
requires rebuilding the extension, not clearing or updating a user cache.
Use trusted build inputs; runtime ZIP/hash-manifest validation no longer applies.

From the extension directory:

```powershell name="Validate the local Viewer"
go test .\internal\viewer .\internal\cmd .\internal\exterrors .\cu-viewer-static
go vet .\internal\viewer .\internal\cmd .\internal\exterrors .\cu-viewer-static
go build .
```

An opt-in bounded browser fixture uses the compiled static page and saved local
data without authentication or analysis:

```powershell name="Serve a saved browser fixture"
$env:CU_VIEWER_TEST_SOURCE = 'C:\path\sample.pdf'
$env:CU_VIEWER_TEST_RESULT = 'C:\path\sample.result.json'
go test .\internal\viewer -run '^TestStaticViewerBrowserFixture$' -v -count=1
```

Set `CU_VIEWER_TEST_SECOND_SOURCE` and `CU_VIEWER_TEST_SECOND_RESULT` to a
second paired file to inspect the bundled batch interface.

With `CU_VIEWER_TEST_STOP` set to a nonexistent local file, the fixture logs
its ready URL and remains available for browser automation until that file is
created, with a two-minute limit. Without it, HTTP/session assertions complete
and the fixture shuts down immediately. This is test tooling, not a new CLI
command, runtime downloader or installed-extension replacement.
