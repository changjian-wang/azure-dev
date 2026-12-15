# Content Understanding CLI usage guide

This guide covers `azd ai cu` commands, configuration, automation, and local
development. Start with the [README](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/README.md) for concepts and first use.
For resource creation, permissions, model deployment, and service defaults, use
the separate [Microsoft Foundry provisioning guide](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/docs/provisioning.md).

## Check the installed extension version

Run `azd ai cu version` to display the installed extension version and name.
For scripts, use `azd ai cu version --output json`, which returns
the extension ID as `name` and the installed version as `version`.

## Connect to Microsoft Foundry and check setup

You need a Microsoft Foundry resource endpoint and an identity with access to
Content Understanding, or a resource API key for data-plane commands.
LLM-based prebuilt analyzers and custom analyzers also
require supported language and embeddings model deployments plus Content
Understanding defaults.

Sign in, set the resource endpoint for use without a project, and check
readiness:

```bash
azd auth login
export CU_ENDPOINT="https://<resource-name>.services.ai.azure.com/"
azd ai cu doctor
```

These examples use Bash. In PowerShell, set the endpoint with
`$env:CU_ENDPOINT = "https://<resource-name>.services.ai.azure.com/"`.
Endpoint-only use delegates tenant selection to azd authentication unless you
configure a tenant or subscription. To select a tenant explicitly, set
`AZURE_TENANT_ID` (`export AZURE_TENANT_ID="<tenant-id>"` in Bash or
`$env:AZURE_TENANT_ID = "<tenant-id>"` in PowerShell). An endpoint and tenant ID
do not replace `azd auth login` or supported noninteractive azd authentication
when using Entra ID.

To persist a global CU user default without creating an azd project using
`azd init`:

```bash
azd ai cu config set CU_ENDPOINT "https://<resource-name>.services.ai.azure.com/"
azd ai cu config get CU_ENDPOINT
azd ai cu config list
```

These commands use azd user configuration, not another store. For `azd ai cu`,
`azd config set extensions.ai-content-understanding.CU_ENDPOINT <endpoint>`
writes the same setting as the CU shortcut. Both work from any directory without
`azd init`; managing defaults does not require sign-in.

Analysis uses `prebuilt-layout` when no analyzer is specified or configured.
For a resource with the required model deployments and defaults, you can
optionally save a different analyzer and remove that preference later:

```bash
# Use the invoice analyzer by default instead of prebuilt-layout.
azd ai cu config set CU_DEFAULT_ANALYZER prebuilt-invoice
# Remove only the global preference; other configuration sources still apply.
azd ai cu config unset CU_DEFAULT_ANALYZER
```

In an existing azd project, you can instead save project-specific settings in an environment:

```bash
azd env select dev
azd env set CU_ENDPOINT "https://<resource-name>.services.ai.azure.com/"
azd env set AZURE_SUBSCRIPTION_ID "<subscription-id>"
azd env set CU_DEFAULT_ANALYZER prebuilt-layout
azd ai cu doctor --environment dev
```

The selected environment can supply `AZURE_TENANT_ID` directly; otherwise its
resolved subscription is used to look up the user-access tenant.

Use `azd env new dev` if the project does not yet have that environment.
Explicit options and process inputs take precedence over saved settings; clear
process overrides when switching resources.

Microsoft Entra ID through azd is the default authentication method.
Use `azd auth login` or supported noninteractive azd authentication.

For testing or automation, CU data-plane commands also accept a resource API
key from the **process environment only**. Inject `CU_API_KEY` through a CI
secret, or enter it without putting its value in shell history:

```bash
export CU_ENDPOINT="https://<resource-name>.services.ai.azure.com/"
read -r -s -p "CU resource API key: " CU_API_KEY
printf '\n'
export CU_API_KEY
azd ai cu doctor
# Remove the key to return to azd / Entra authentication.
unset CU_API_KEY
```

In PowerShell, inject the secret as `$env:CU_API_KEY`; remove it with
`Remove-Item Env:CU_API_KEY`. Key mode does not request an Entra token or resolve
a tenant. It does not require azd sign-in, but commands still run through the
azd extension host. `doctor` reports the selected authentication method without
printing the key.

An explicitly present empty `CU_API_KEY`, or one containing whitespace or
control characters, is an error, not a request to fall back to Entra ID.
A failed key request does not retry through Entra.

Do not save keys with `azd env set`, `azd config`, or `azd ai cu config`.
Persisted `CU_API_KEY` and API-key configuration entries are rejected, including
empty entries. The CU config shortcut still supports only `CU_ENDPOINT`,
`CU_DEFAULT_ANALYZER`, and `CU_API_VERSION`; there is no `--api-key` flag.
The key is restricted to the configured CU endpoint. Same-resource analyzer
copy without resource selectors works with a key; copy resource discovery
and cross-resource copy require Entra ID. Infrastructure provisioning and
postprovision setup also continue to use Entra ID, not `CU_API_KEY`.

`doctor` shows human-readable checks for configuration, authentication, service
access, and model defaults, with effective `CU_*` settings and their sources.
Use `azd ai cu doctor --output json` for the structured report in scripts and CI;
its `sources` object identifies each setting's source:
`flag: --<name>`, `process`, `azd environment: <name>`, `user config`, or `built-in`.
A readiness warning (`ready: false` in JSON) with missing model requirements can still exit
successfully: non-generative analyzers may remain usable. Authentication,
configuration, and service failures return nonzero. Inspect the report rather
than using the exit code alone as a generative-readiness gate.
For scripts that parse `doctor` output, pass `--output json`.

## Analyze content

Download the public sample invoice and start with `prebuilt-layout`, which does
not require language or embeddings model deployments:

```bash
curl --fail --location --output invoice.pdf \
  https://raw.githubusercontent.com/Azure-Samples/azure-ai-content-understanding-assets/main/document/invoice.pdf

azd ai cu analyze invoice.pdf
```

When no analyzer is specified or configured, analysis defaults to
`prebuilt-layout`. Use `--analyzer` (or `-a`) to override a configured default.

By default, a single analysis displays YAML front matter and Markdown in the
console with pretty presentation. `--output default` and `--output markdown`
select this same content format.
Save the original Markdown with `--output-file`:

```bash
azd ai cu analyze \
  --file invoice.pdf \
  --analyzer prebuilt-layout \
  --output markdown \
  --output-file invoice.result.md
```

### Pretty-print results in the terminal

Pretty presentation is enabled by default for a single terminal result.
Use `--pretty` (or `-p`) to enable it explicitly:

```bash
azd ai cu analyze invoice.pdf --pretty
```

Omitting `--pretty` produces the same presentation.

Pretty-printing formats Markdown for terminal reading. The preview includes
document metadata with `---` delimiters and page comments, and keeps source line
breaks. Reference-style links work across tables.

HTML tables display all columns and switch to labeled cards when they are too wide
for the terminal.

Pretty-printed output uses syntax highlighting when color is enabled. Colors may
change in future versions.

Analysis previews require one resolved input. Pretty also supports JSON, usage,
and dry-run plans; JSON uses indentation and optional syntax coloring rather than
tables.

JSON uses theme-adaptive syntax highlighting. Colors distinguish JSON syntax,
not success or failure; actual shades depend on the terminal color scheme.

Use `--pretty=false` (or `-p=false`) to display original Markdown and HTML tables
without pretty presentation:

```bash
azd ai cu analyze invoice.pdf --pretty=false
```

Piping or redirecting stdout disables color, but not pretty presentation.
To save original Markdown and HTML tables through stdout, disable pretty:

```bash
azd ai cu analyze invoice.pdf --pretty=false > invoice.result.md
```

Alternatively, use `--output-file` to save original results directly.
When saving results, including local batches without an output directory, pretty
is automatically disabled when omitted, and the terminal prints the existing JSON
execution summary. Saved results retain original Markdown and HTML tables, or the
complete response for `--output json`; pretty affects only terminal presentation.
Do not explicitly specify `--pretty` in result-file mode, even as `--pretty=false`:
both true and false are rejected. `--report-file` remains compatible with terminal
previews.

Keep these limitations in mind:

- Unsupported tables, such as those with merged cells or complex headers, display
  an explanatory notice followed by their source HTML.
- Long values can overflow, and some Unicode text or emoji may not align correctly.
  Right-to-left text display depends on your terminal. Markdown tables may shorten
  long links.
- Pretty-printed terminal output removes terminal control characters. Links and
  images are not fetched.
- Piped or redirected previews are uncolored and use an 80-column layout.
  `NO_COLOR` also disables color, not pretty presentation.

### Complete JSON response

For the complete JSON response envelope, including the result, service warnings,
and usage when present, use `--output json`. These examples display the JSON
in the console and save it to a file, respectively:

```bash
# Display the complete response as JSON.
azd ai cu analyze invoice.pdf --output json
# Save the complete response as JSON.
azd ai cu analyze invoice.pdf --output json --output-file invoice.result.json
```

`--output json` selects the complete response for both console and saved results.
The view determines the result content, not the filename extension: naming a
file `.json` alone does not change its content.
In Markdown mode, `--usage` adds operation-level usage to YAML front matter,
once per analysis result, for both stdout and saved Markdown. It does not add
a document-body section or wrap the Markdown in JSON. Without the flag, Markdown
contains no additional CLI usage metadata. JSON stdout with `--usage` retains
the existing `{result, usage}` wrapper; saved JSON retains the complete service
response, including any service-provided usage regardless of the flag.
Execution summaries and requested outcome reports also retain usage when requested.

To extract only the first content's Markdown body, without YAML front matter,
install `jq` and use:

```bash
azd ai cu analyze invoice.pdf --output json --pretty=false \
  | jq -r '.result.contents[0].markdown'
```

This extracts only the first content, not all segments of a multi-content result.

### Request analysis reuse

With an API version and endpoint that support reuse, use `azd ai cu-pr analyze
--reuse` to opt in to service-side reuse. The CLI sends
`x-ms-analysis-reuse: true` on each async analysis submission. This is best
effort: a miss runs a normal analysis and can incur charges. `--inline` cannot
be combined with `--reuse`.

```powershell
azd ai cu-pr analyze invoice.pdf --api-version 2027-01-01 --reuse --usage --report-file reuse-report.json
```

For each completed analysis, stderr and the report's per-input `reuse` field
show `reused (no charge)` or `not reused`, based on `usage.analysisReused`. If
the field is absent, the CLI shows `reuse status not reported` rather than
assuming a hit or miss. With `--usage`, stderr and the report's `billed_usage`
sum the supported usage counters from completed responses, excluding only
confirmed hits. The totals reflect the counters returned by the service, not
an invoice amount. Original JSON responses and per-input usage stay intact.

`--on-existing skip` only skips a local output that already exists. Skips
neither request service reuse nor contribute to billed usage.

### Show CU service timing

Add `--time` to `analyze`, analyzer management and testing, `analyzer schema
create`, `defaults`, or `doctor` to show client-observed service time in
seconds. The `view` shortcut enables it by default; use `--time=false` to turn
it off. For example:

```bash
azd ai cu-pr analyze invoice.pdf --time --output json > result.json
# stderr: CU timing: analyze call=0.42s polling=5.18s total=5.60s

azd ai cu-pr analyzer show prebuilt-layout --time --output json > analyzer.json
# stderr: CU timing: call=0.18s
```

For polling operations, `call` is the submission and its response transfer;
`polling` runs from submission completion through the terminal response and
includes waiting, server-directed delays, retries, and response transfer.
`total` adds those two phases. Without polling, only `call` is shown. Analysis
and test batches report each attempted input separately. Authentication,
Azure management, local preparation and formatting, and the Viewer session
are not included.

Timing goes to stderr even when stdout is redirected or `--output-file` is used.
It is printed in bright blue only on interactive stderr with `NO_COLOR` unset.
Failures and cancellations report time for requests already dispatched,
without changing the command's status, request behavior, or result format.
Commands that make no CU requests (for example, dry runs, reopening a saved
analysis, or building a schema template) produce no timing. Purely local
commands such as `config` and `analyzer validate` do not accept `--time`.

### Tune async polling

Async analysis, analyzer creation, and analyzer copy poll the service every
300 ms unless the service sends a `retry-after-ms`, `x-ms-retry-after-ms`, or
`Retry-After` header, which always takes precedence. For `analyze` and `view`,
use `--polling-ms` or the process variable `CU_POLLING_MS` to choose another
interval from 50 to 60000 milliseconds; the flag takes precedence. Longer
intervals send fewer status requests but can add up to one interval of latency.

```bash
azd ai cu-pr view invoice.pdf --polling-ms 1000
CU_POLLING_MS=500 azd ai cu-pr analyze invoice.pdf --output json
```

### Migration from earlier preview versions

`--llm-input` and analyze's `--output none` are removed immediately, without a
deprecation period. Replace `--llm-input=true` with `--output markdown` and
`--llm-input=false` with `--output json`. There is no equivalent CLI replacement
for `none`'s stdout suppression. Use `--pretty=false` when consuming original
stdout content; omit the pretty flag entirely with result-file destinations.
`--no-prompt` does not disable pretty.

Local batches without an output directory continue to save original results beside
their inputs, with pretty automatically disabled. Omit the pretty flag when saving
batch results, whether beside the inputs or under `--output-dir`.

Analyze an HTTPS or Azure Blob SAS URL without downloading it first:

```bash
azd ai cu analyze \
  --url "https://<storage-account>.blob.core.windows.net/<container>/<blob>?<sas-token>" \
  --analyzer prebuilt-layout
```

Analyze a batch while preserving source-relative paths under an output directory:

```bash
azd ai cu analyze \
  --source ./documents \
  --pattern "*.pdf" \
  --recursive \
  --output-dir ./results \
  --report-file ./report.json \
  --analyzer prebuilt-layout \
  --yes
```

| Argument | Meaning |
| --- | --- |
| `--source ./documents` | Select files from this directory. |
| `--pattern "*.pdf"` | Match source-relative paths using this pattern. Quoting keeps the shell from expanding it. |
| `--recursive` | Include nested directories, excluding hidden directories. |
| `--output-dir ./results` | Save results here, preserving source-relative paths. The default suffix is `.result.md`; use `--output json` for `.result.json`. |
| `--report-file ./report.json` | Write a new JSON report of per-input outcomes, separate from extracted results. |
| `--analyzer prebuilt-layout` | Explicitly select the analyzer instead of a configured default. |
| `--yes` | Confirm the cost of batches larger than 50 inputs without prompting. |

Use `--dry-run` without `--yes` to inspect the execution plan before CU calls or
writes. Analysis dry runs still require resolved endpoint and analyzer
configuration. Select inputs using one mode: positional inputs, `--file`,
`--source`, or `--url`.

Analysis failures include safe reasons and guidance for the first failed inputs
in discovery order, identified by input number without echoing file paths or URLs.
Long diagnostics are shortened; use `--report-file` on the original run to retain
all per-input outcomes. Diagnosing a failure does not issue another analysis request.
Missing-resource errors suggest checking the endpoint and available analyzers;
creation conflicts suggest inspecting the existing analyzer and choosing an unused ID.

In an interactive terminal, analysis shows an animated `Analyzing <target>...`
status in the action color (`NO_COLOR` disables color). Concurrent inputs share
one status line that cycles through active targets. Local targets show the file
name; URL targets omit credentials, query parameters, and fragments. The status
clears before results or errors appear and is omitted for redirected or piped
stdout, JSON output, and dry runs. It is never saved in result or report files.

- Batch concurrency defaults to 4; `--concurrency` accepts 1-32.
- More than 50 selected inputs require confirmation or explicit `--yes`.
- Existing results fail by default. Use `--on-existing skip` to keep them or
  `--on-existing reanalyze` to replace them.
- Without an output directory, local batches write beside their inputs with
  pretty automatically disabled. Batches containing URLs require an output directory.
- A requested report records successes, failures, and skipped inputs. Partial
  failures or cancellation return nonzero while retaining completed result
  files and the requested report. Reports never overwrite existing files.

```bash
# Save original results beside each local input.
azd ai cu analyze first.pdf second.pdf

# Save original results under an explicit directory; omit the pretty flag.
azd ai cu analyze first.pdf second.pdf --output-dir ./results
```

### Compare adjacent labels in the Viewer

The `analyze --view` command automatically checks beside a local PDF for
`<PDF>.labels.json` (for example, `invoice.pdf.labels.json`) and compares valid
labels with the analysis. The `view` shortcut uses the same comparison, including
when a saved JSON result is reopened. No sidecar means the regular Viewer; an
unreadable or invalid sidecar produces a warning and the analysis remains viewable.

- Provide exactly one local PDF with `--view`. URLs, directories and unsupported
  source types are rejected before authentication or service calls. Images
  remain supported for ordinary `--view` but do not load labels.
- The optional sidecar must be a regular UTF-8 JSON file, contain a
  `fieldLabels` object, and fit within 500,000 bytes. When the PDF path is a
  symbolic link, lookup uses the resolved PDF path; the sidecar itself must
  not be a symbolic link.
- Fields reads typed `value*`, preserving dates, numbers, objects and array rows.
  When the first content declares fields, it shows Field Name, Label Value and
  Extracted Value. `fields: {}` still enables comparison. The complete current
  analysis response is used; label comparison never changes either input.
- Exact typed paths and array indexes determine matching. Scalar/object defaults
  are light blue, array defaults slightly darker blue, matching values green,
  different or extra extractions light red, and missing extractions darker red.
  Low extracted confidence adds a translucent red outline without replacing the
  matching background or inheriting label confidence. The comparison Legend explains all five.
- Arrays default to labels beside extracted values with shared columns and a
  temporary Stacked option. Both layouts synchronize horizontal scrolling within
  each pair. Side-by-side tables also synchronize vertical scrolling; stacked
  tables retain independent vertical scrolling. Tab switches and collapse restore
  one column position, and other arrays stay independent. Search covers
  names and both values. Correct/incorrect count buttons use leaf-value counts;
  error filtering retains complete arrays with at least one incorrect cell.
- Hovering and selection work in both directions. Flyout banners use the status
  color and show label above extraction, with extracted confidence when present.
  Label geometry comes from the actual PDF; extraction geometry comes from its
  own result page metadata. Missing-extraction highlights use the true label
  region and never invent an extraction.
- Label hover/selection frames use a one-CSS-pixel stroke with approximately
  one pixel of outside clearance. Adjacent words and narrow punctuation on the
  same line share a display frame; aligned wrapped lines may also share one.
  Separate columns, distant sources and intervening fields prevent merging.
  Raw source polygons, hit targets and PDF text stay unchanged.
- Comparison leaves the PDF, labels, and result unchanged. Reordering fields
  can save a Viewer preference separately.
- Select the **Theme** icon at the bottom left of the Viewer and choose
  **Follow system**, **Light**, or **Dark**. The menu marks the current choice.
  Use the **Files** footer for batches or the source area
  for single files, including labels-only and result-only sessions. Follow
  system is the default and responds to changes in system appearance while
  the Viewer is open. A manual choice is saved in the extension's Viewer user
  preferences and restored in later sessions. Dark mode
  uses muted field fills in the field table, previews, and legend. A light
  violet bar marks the selected field name without changing field fills or
  the document.
- The bundled viewer runs on loopback until `Ctrl+C`. In file-based workflows,
  `--no-prompt` still starts an explicitly requested Viewer. Use
  `--no-browser` to let a host open the ready URL instead of launching the
  default browser. `--output default`, `--output markdown`, and `--output json`
  retain their normal Analyze behavior; Viewer diagnostics are written to stderr.

Updating the extension is required for installed binaries to gain sidecar
detection.

### View a local analysis in the browser

#### Add files after opening Viewer

```powershell name="Open an empty CU Viewer"
azd ai cu-pr view
# Equivalent browser workflow:
azd ai cu-pr analyze --view
```

On macOS or Linux, if Viewer cannot create private session storage, run it
with `TMPDIR` set to a writable directory on a supported local filesystem. For
example, use the resolved path to your local home directory:

```bash name="Open Viewer with a private temporary directory"
(cu_tmp=$(cd -P && pwd -P) && TMPDIR=$cu_tmp azd ai cu-pr view)
```

This sets `TMPDIR` for this invocation only. Viewer creates a private staging
directory under it and removes the staging directory on exit.

Choose **Add files** or drop one or more local files into Viewer. Adding a file
stages it on this computer; it does not submit analysis. For a PDF or a
supported image, Viewer displays the selected file locally before offering
the analyzer choice. If the preview is unavailable, you can still choose an
analyzer. The CLI lists available analyzers when needed. Select **Analyze file**
to send only that file to the configured CU resource.
An explicit `--analyzer` preselects and locks the choice.
Open **Analyzer** or **New analyzer** to search the available IDs without
regard to case. Clear **Include custom analyzers** to show only prebuilt
analyzers. The filter is shared in the current Viewer session and does not
change the current selection. Choose a match by clicking it or pressing
Enter after navigating with the arrow keys. Escape closes the list without
changing the selection. Searching, filtering, and selecting do not submit
analysis.
Use **API version** to choose the version for the next analysis. The
analyzer list follows that version, and a choice that is no longer available
must be selected again. The initial setting follows CLI configuration.
Passing `--api-version` explicitly locks the setting. Each submitted
operation, including status checks, continues to use its original version.
In **Files**, enable **Show API version** to see the version recorded by each
result. The column is hidden by default, and missing versions are shown as
an em dash.
Viewer doesn't infer an analyzer from the document or a previous file and
doesn't submit a separate OCR request before analysis.

If the first analysis definitively fails, the file stays in **Files** as
**Failed**. Keep or change the analyzer and explicitly choose **Retry analysis**
to submit again. Retrying may incur charges. If the outcome is uncertain, the
file shows **Status unknown** instead. **Check analysis status**, when available,
continues polling the original operation without resubmitting the document.

If the local Viewer session disconnects, a short notice above the main area
asks you to reopen Viewer from the CLI. The file list keeps its status badges,
and individual analysis errors remain in the file's analysis card.

The session keeps just one copy of identical file contents, even when the names
differ, and never resubmits a file automatically. Select
**Download JSON** after completion to keep `<filename>.result.json`. Files
added in the browser have no original directory available to the CLI. The
command does not write results alongside them and deletes its temporary
copies on exit. The session accepts up to 50 files, 200 MiB per file and
512 MiB total. Service and analyzer input limits still apply.

To correct an analyzer choice, open **More actions** (**⋯**) beside a completed
file in **Files** and select **Change analyzer…**. You can also right-click the
file or press `Shift+F10`, including in the collapsed rail. Choose a different
analyzer and select **Reanalyze file** to submit. This may incur charges. The
previous result remains viewable and downloadable until the replacement
succeeds. This action is unavailable with an explicit `--analyzer`.

This mode requires browser interaction and does not accept `--no-prompt` or
CLI output paths and policies (`--output-file`, `--output-dir`, `--report-file`,
`--on-existing`, `--pretty`, or `--yes`). Results in Viewer are full JSON.

#### Supply local files on the command line

Use `--view` to display the complete responses for explicit local files in the
bundled CU Viewer. A source preview is shown when supported:

```powershell name="Analyze and view an invoice"
azd ai cu analyze sample_invoice.pdf --analyzer prebuilt-invoice --view
```

```powershell name="Analyze and view a batch in cu-pr"
azd ai cu-pr analyze first.pdf second.pdf --view --output json
```

- Select local files positionally or repeat `--file`; do not mix the two modes.
  Multiple files open one Viewer tab with a collapsible **Files** list. Single
  files keep the original layout; the `view` shortcut still takes one file.
  The list follows input order and distinguishes same-named files by directory.
  Select a file to load its exact source and result without submitting another analysis.
- Collapsing **Files** leaves a scrollable rail of file-type icons. Select an
  icon without expanding the rail; hover for the full filename and, for
  duplicate names, its directory. Expanding the rail restores the file search.
- Both **Files** layouts hide the scrollbar but retain wheel and touchpad
  scrolling. When more files are below the list, the button above **Theme**
  scrolls down about one page, keeping a row in view and leaving the selected
  file unchanged.
- In an interactive terminal with multiple local files and no `--analyzer` or
  `--no-prompt`, the Viewer opens first if any files still need analysis. Select
  a pending file to preview it locally if supported, then choose the API
  version and analyzer and select **Analyze file** to submit only that file. An unavailable preview
  does not prevent analyzer selection. Each new file requires an explicit choice.
  Switching files never submits an analysis.
- An in-flight, completed, or reused file cannot be submitted again from the
  same Viewer session. A failed attempt shows its reason and is not retried
  automatically. To reuse complete results on a later run, use
  `--output json --on-existing skip`. An explicit `--analyzer`, `--no-prompt`,
  redirected standard input, and the single-file shortcut retain their existing flow.
  If using `--report-file`, unprocessed entries are marked skipped and the
  per-file records identify the selected analyzers.
- In a batch, **Theme** stays at the bottom of the **Files** pane and applies
  to the entire Viewer as you switch documents. When **Files** is collapsed,
  select the theme icon to open **Follow system**, **Light**, and **Dark**.
  Single-file theme controls and saved preferences are unchanged.
- If a batch has partial analysis failures, successful results remain viewable
  and failed files show their reasons. The CLI still reports an analysis failure.
- The selected analyzer
  and API version determine whether it can be analyzed; see the service's
  [supported formats and limits](https://learn.microsoft.com/azure/ai-services/content-understanding/service-limits).
  `--view` does not apply a separate analysis format allowlist.
- The Viewer previews PDF, PNG, JPEG, BMP, and supported HEIF/HEIC still
  images. Other analyzable files still open the results. For a ZIP input,
  such as `azd ai cu analyze my-files.zip --view`, select a member in `contents`
  to preview it if its full returned path matches a supported outer member
  or a PDF in one nested ZIP. Ordinary directory prefixes are allowed; deeper
  ZIP levels are not opened. A missing, unsupported or oversized member
  still displays its result. When a file has no source preview, the left pane
  shows `Source preview unavailable` above the extracted Markdown or its empty
  state, without the source toolbar. Other result tabs remain available on
  the right, but Markdown is not duplicated there. Failed analysis still
  returns an error.
- ZIP preview does not write extracted files to disk. The outer archive is
  limited to 64 MiB and 4,096 entries. Referenced nested ZIPs have a separate
  shared budget of 64 MiB expanded and 4,096 entries. Each archive uses at
  most 4 MiB of index reads, and each previewable file is limited to 64 MiB
  uncompressed. These limits apply to preview, not to analysis.
- `--view` does not require `--output json`. It always receives the complete
  response, including unknown fields and exact JSON numbers, while console and
  saved-file output continue to follow their existing options.
- The local address and exit instructions go to diagnostic output, not result
  JSON. `--no-prompt` does not disable an explicit `--view`.
- Directory, URL, `--source`, `--pattern`, `--recursive`, and `--dry-run`
  combinations are rejected before authentication or CU calls.
- `--view` uses the ordinary output path and `--on-existing` policy. If the
  planned output exists and the policy is `skip`, it opens that file in the
  Viewer without signing in or submitting an analysis. The file must contain a
  complete successful JSON response for the given source (at most 64 MiB).
  An unreadable or invalid result, including Markdown, is unavailable in the
  Viewer rather than triggering another analysis. When all batch results are
  skipped, opening the list does not authenticate. With no planned output path, `--view` does not
  look for a JSON file beside the source.
- Open **Config** after **Result** and choose **Extract schema** to read the
  selected content's complete analyzer definition, the same data as
  `analyzer show`. For results without fields, such as `prebuilt-layout`, the
  button is **Get Analyzer Configuration**. Opening Viewer or switching tabs
  does not request the definition.
  With a saved result, this read uses the saved analyzer ID and API version
  and the currently configured CU resource; it does not rerun analysis.
  Config uses the Result JSON search and expansion controls. Select a field
  in **Fields** or use the link beside its value in **Result**, then switch to
  **Config** to see its definition. Selecting a schema field keeps Config
  open and locates its source where available. Switch to **Fields** or
  **Result** to see the corresponding extracted instance. Press Escape to
  clear the field highlight and notice without leaving the tab.
- **Legend** is available when the selected content has a **Fields** tab, even
  while viewing another tab. Results without **Fields**, such as a fieldless
  `prebuilt-layout` result, do not show **Legend**.
- The Markdown preview renders single-line `$...$` inline LaTeX in prose and
  table cells. Dollar amounts, escaped delimiters, and code remain literal.
  Copying a selection preserves complete formulas as single-line LaTeX in
  plain text and MathML in rich text.
  The preview does not change the Markdown or JSON saved by Analyze.
- The source, bundled resources, and loopback port are checked before
  analysis. After success, the default browser opens an isolated session on
  `127.0.0.1` using a system-assigned port. It serves the embedded resources,
  the analysis response, a standalone previewable source, or the supported
  ZIP member routes advertised for that result. The original ZIP and working
  directory are not exposed.
- The command stays in the foreground until `Ctrl+C`. Closing a tab does not
  stop the service. Cancellation releases the listener, connections, and source
  handle. Viewer startup failures return an error without reanalyzing or removing
  completed result files.

The complete production page is copied into
[cu-viewer-static](../cu-viewer-static) during development and embedded in the
Go executable. There is no resource download, ZIP extraction, cache, update
check or separate Viewer update command. Changing the static files requires a
new extension build. Node/npm are only needed by the separate frontend producer,
not by Go builds or installed viewing.

Preparation failures are written to diagnostic output, not result JSON, and
stop before analysis or browser startup. Source documents and analysis results remain read-only.
**Extract schema** and **Get Analyzer Configuration** make a read-only request
for the analyzer definition. Omit
`--view` (or use `--view=false`) to retain ordinary analysis without resource
preparation or the local service.

#### View shortcut

The private preview provides a shortcut for one local file:

```bash
azd ai cu-pr view "invoice.pdf" --analyzer prebuilt-invoice
```

This is equivalent to:

```bash
azd ai cu-pr analyze "invoice.pdf" --analyzer prebuilt-invoice --view \
  --output json --output-file "invoice.pdf.result.json" --on-existing skip --time
```

The default result path is the supplied file path with `.result.json` appended.
The file may also be selected with `--file`. Override `--output`, `--output-file`,
or `--on-existing` explicitly, or use `--time=false` to disable timing; other
`analyze` options are forwarded subject to the same Viewer and output restrictions.
`--view=false` is rejected. In particular,
`--dry-run`, `--pretty`, and `--output-dir` cannot be used with the shortcut.
The default `skip` policy takes precedence over `CU_ON_EXISTS`; an explicit
`--on-existing` takes precedence over the default.

If the output already exists, `skip` opens it without authentication or another
analysis, and the file must contain a complete successful JSON response. If it
does not exist, the command analyzes the input and may incur charges. Changing
`--output` to Markdown does not change the default `.result.json` filename, and
saved Markdown cannot be reopened with `skip`; choose another `--output-file`
and use `--on-existing reanalyze` when appropriate.

#### Start Viewer without opening a browser

Use `view --no-browser` or `analyze --view --no-browser` when another local
application will open the Viewer. With an existing saved result:

```powershell name="Start CU Viewer for a local host"
azd ai cu-pr view "invoice.pdf" --on-existing skip --time=false --no-prompt --no-browser
```

Confirm `invoice.pdf.result.json` already exists to avoid a new analysis.
Once the loopback server is ready, the command writes `CU Viewer: <URL>` to
stderr and keeps serving until `Ctrl+C`. Use the full address, including its
session path, in the local host. The flag does not open or focus a Canvas by
itself. Without it, Viewer continues to open the default system browser.

#### Open a saved analysis

Use `analyze --view` with the original source, its saved JSON output path, and
`--on-existing skip`. When the file already exists, the Viewer opens it without
signing in or sending another CU request.

```bash
azd ai cu analyze "invoice.pdf" --view --output json \
  --output-file "invoice.pdf.result.json" --on-existing skip
```

Use the complete successful JSON saved for that exact source, at most 64 MiB,
in a trusted local directory. Check that the output file exists before running
the command if you only want offline viewing: `skip` does not prevent analysis
when no output exists. Press `Ctrl+C` to stop the local session.

#### Viewer preferences

The app title bar is removed; the document toolbar still includes its filename,
page navigation and zoom. PDF Fields without labels use the same Material style
as label viewing: blue 50 for scalar/object values, blue 100 for arrays, compact
28px rows and 24px value boxes. Low confidence adds an independent translucent
red outline rather than replacing the fill. Missing confidence is not fabricated.

PDF field-preview titles and arrows use the field/array fill, or the matching
status fill when labels are compared. Names remain regular-weight and values
semibold; extracted-value previews and confidence badges use compact 11px text.
Low-score badges remain visible when outlines are disabled. The unlabeled Legend
shows the two blue categories and a blue low-confidence example, not red/green
matching categories. Source settings describe the threshold as an outline.
The existing optional Confidence column, single array tables and saved
layout/order remain unchanged; no label columns or matching counters are added.
Images and non-Fields detail views retain their existing visuals.

Fields is shown only when the current content has structured fields. Without
fields, including table-only layout results, it is hidden and nonempty Markdown
becomes the default; other available views remain valid fallbacks. Source-table
requests do not select a hidden Fields tab or create extracted fields.

Markdown preserves HTML table captions. Ordinary tables wrap within the
viewer pane, with horizontal scrolling available for tables that do not fit.
With the Markdown tab open, hovering a source paragraph or OCR line highlights
both sides. A matching passage on the current Markdown page scrolls into view
only if it is outside the viewport. The source does not move, and hover does
not change pages, switch tabs, open disclosures, or pin the match.

Field/source previews are transparent to mouse hits and dismiss immediately when
the pointer leaves the actual field/source region. They appear below the source
when possible and above it if there is not enough room below, without scrolling
the document. Clicking keeps selection, not a persistent popup; keyboard focus
previews and Escape remain available.

In the label and comparison views, hovering the whitespace in the **Field Name**
cell previews the same source as hovering the name itself. The reorder handle
and expand button do not trigger this preview. The value columns continue to
preview their own sources.

Use results or full-value details to scroll and copy long values. Objects start
collapsed and nonempty tables expanded. Fields Settings includes **Collapse all
object fields** and **Expand all object values**, including nested objects.
These do not collapse tables or create order customizations; clear search before
using them because search temporarily expands matching groups.

Object hover and focus previews reuse the Fields summary without adding a group
confidence score. Their display-only frame covers the union bounds of all
current-page descendant sources; it does not enlarge hit areas, expand objects,
replace selection or move the document. Fields Settings uses a compact
**Show Confidence** switch with native label/Space activation. **Reset Field
Order** and both object actions highlight their full rows on hover or keyboard
focus when enabled. Existing order and expansion restrictions remain unchanged.

Paragraphs groups returned paragraphs by consecutive source-page sets while
preserving their order. Its toolbar supports search, cyclic paragraph navigation
and settings to collapse or expand page groups.

Info replaces Metadata and shows metadata from all contents, usage, infos and
warnings in a read-only hierarchy. It appears when any of these properties is
returned, preserves explicit empty values, and provides settings to collapse or
expand groups. The original response remains unchanged in Result.

Select a field in **Fields**, such as `BillingAddress`, and switch directly to
**Result** to scroll to and highlight its original JSON node in the current
content. The node opens to show its immediate properties, without expanding
children such as `spans`. In comparisons the Viewer opens the extracted field;
if only a label exists, it keeps the previous Result position. The jump happens
once and leaves the PDF page, zoom, and scroll position unchanged.

In Result, search finds matches in collapsed nodes and across collection pages.
The current match number is editable between **Previous match** and **Next
match**; the total is read-only. Enter a match number and press **Enter** to
jump to it without changing the PDF page. Invalid input shows the valid range
and leaves the current match selected. Use the buttons, or press **Shift+Enter**
or **Enter** in the search field, to cycle through matches.

**View Full Text** uses the same match-number input and arrow controls. Jumping
between matches does not select the body; text can still be selected manually.

Hover over a `source` row in Result to preview each valid region with light
purple fill and dashed outlines. If the region is offscreen on the current
page, only the PDF pane scrolls it into view. If the current page has no source region,
hovering for about 300 ms opens the first available source page temporarily.
Move away to restore the previous page, zoom, scroll position, and pinned
highlight. Keyboard focus alone does not scroll or change pages.

Click the row, or press **Enter** on its locate button, to pin the page and its
regions with a darker fill and solid outlines. Press **Escape** to clear the
highlight. The fill leaves source text visible. Selecting coordinate text or
choosing **View Full Text** does not pin the row. This works for fields, OCR
lines, table cells, and other source rows. Invalid coordinates and missing
pages do not trigger navigation. Dragging either PDF scrollbar moves the
viewport without clearing the selected Result location or its highlights.

Activate the selected locator again (**Clear location**) to remove its
highlight and any continuation button without moving the PDF. An unselected
locator switches directly to its source.

Descendant-source groups and individual or whole-array span locators keep the
current page if it has a match. Otherwise, they jump to the first previewable
page with highlights. If none of the matches can be previewed, the Viewer
shows a notice without turning the page. Locating an offscreen match scrolls
only the PDF viewport, keeping the zoom and the Result scroll position. If a
group will not fit, the Viewer keeps an already visible match or brings the
nearest one into view.

After locating a `sections` or `styles` entry in a PDF, use **Continues on
page N** to jump to the next page with highlights and keep the same entry
selected. The button stays in the lower-right corner of the source viewport
while you zoom or pan. It is not shown on the last highlighted page.

Use **Locate all spans** on a `sections` or `styles` array to highlight all its
matching words on the current page. Each matching section or style entry gets
its own padded dashed outline; overlapping entries do not darken the word
highlights. Individual entry locators still show word highlights without the
group outlines.

Result span previews use Fields-style pointed popups instead of native browser
tooltips. Hover a single `span`, a `spans` array or one of its entries, or focus
its expand button, to see the Markdown text from the same content. This works
for OCR words and spans under `styles` as well. The popup stays inside the viewport, supports
Escape and scroll dismissal, and does not change the original offsets, lengths
or JSON. Unicode encodings and invalid-range warnings remain supported.

Only an actual reorder writes an analyzer override. The partial configuration
below omits installation metadata that must be preserved:

```json
{
  "extension": {
    "installed": {
      "azure.ai.content-understanding": {
        "Viewer": {
          "fieldOrderByAnalyzer": {
            "prebuilt-invoice": {
              "$root": ["/InvoiceId", "/VendorName", "/LineItems"]
            }
          }
        }
      }
    }
  }
}
```

Only the full analyzer ID is used as the key. The same ID shares its order across
resources; endpoints, file paths and API versions are not stored in preference
keys. Nested sibling orders use escaped, content-relative JSON Pointer
paths. Stale paths are ignored for display and new fields remain visible.
Reset Field Order removes only the current analyzer's override, not other preferences
or CU user defaults.

Legacy `endpoint#analyzerId` keys migrate on the first preference read or save.
Existing order and other settings are retained; identical overrides merge.
Conflicting overrides for the same analyzer stop migration with an explicit
error and leave the file unchanged. Choose one order before retrying.
Migration does not create an uncustomized analyzer's default order or modify
the CU endpoint setting used for service connections.

The optional session-local `fieldOrderUrl` supports GET/HEAD and PUT JSON
(maximum 1 MiB). It has the same host, origin and session-prefix checks as
source/result serving; other routes remain read-only. Writes reload the raw
azd settings after locking, merge only this override and atomically replace
the file. Read/write failures are explicit; failed reads disable reordering
without hiding valid results, and failed writes restore the last confirmed
order. The frontend serializes rapid changes.

The paired Viewer/extension enables this bridge. An azd build containing opaque
`Viewer` preservation is needed to retain it through installation metadata
updates and extension replacement; older azd versions may discard the unknown
field. This local source change does not replace installed CLI binaries.

## Create a custom analyzer

Custom analyzers require supported model deployments and configured Content
Understanding defaults. Inspect the current resource mappings first:

```bash
# Read the resource's model-to-deployment defaults without changing them.
azd ai cu defaults show
```

Generate a starter schema from the sample invoice:

```bash
# --name sets the analyzer ID; --from-sample asks the service to suggest fields.
# --output-file saves the suggested definition for review and editing.
azd ai cu analyzer schema create \
  --name invoice_v1 \
  --from-sample invoice.pdf \
  --output-file invoice-schema.json
```

Schema suggestion calls the service and can incur charges. For an offline
starter instead, replace `--from-sample invoice.pdf` with `--from-template`.
Template mode also supports `--modality document|image|audio|video` and
`--type extraction|classification`.

Review and edit the generated fields, descriptions, and model mappings, then
validate the definition locally:

```bash
# --schema selects the local definition; --spec adds bundled service-contract checks.
# --strict treats authoring warnings as validation failures.
azd ai cu analyzer validate \
  --schema invoice-schema.json \
  --spec \
  --strict
```

Validation is offline and does not require an azd project, endpoint, or sign-in.
Errors in valid JSON identify the property by its one-based source line and column,
without displaying authored field names or rejected values. Columns count Unicode
characters; tabs count as one character. Missing properties point to their
containing object when available. Ambiguous dotted paths list all matching source
locations.

Create a new analyzer from the reviewed definition:

```bash
# --name sets the new analyzer ID; --schema supplies its definition.
azd ai cu analyzer create \
  --name invoice_v1 \
  --schema invoice-schema.json
```

Custom analyzer IDs use 1-64 ASCII letters, numbers, or underscores, such as
`invoice_v1`. Create never replaces an existing analyzer.

Test the analyzer against a local sample:

```bash
# --name selects the analyzer; --file supplies the local document.
# --output-file saves the report; --yes confirms billed batches larger than 50 samples.
azd ai cu analyzer test \
  --name invoice_v1 \
  --file invoice.pdf \
  --output-file test-report.json \
  --yes
```

An analyzer test sends local samples to the service and reports
field population and confidence, not extraction accuracy. Its concurrency
defaults to 4 and accepts 1-16. Its `--dry-run` mode is fully offline.

## Manage analyzers and defaults

List custom analyzers ordered by creation time:

```bash
# --kind custom excludes service-provided analyzers; --sort-by chooses the ordering field.
azd ai cu analyzer list --kind custom --sort-by createdAt
```

Inspect an analyzer definition:

```bash
# invoice_v1 identifies the analyzer to inspect.
azd ai cu analyzer show invoice_v1
```

Copy an existing custom analyzer to a new ID:

```bash
# Copy the definition from invoice_v1 to a new analyzer named invoice_v2.
azd ai cu analyzer copy invoice_v1 invoice_v2
```

Without resource selectors, copy stays on the configured resource.
Cross-resource copy accepts `--source-resource` and `--destination-resource`
as account names, ARM resource IDs, or HTTPS endpoints. Use the corresponding
subscription and resource-group flags to narrow discovery. Missing custom
analyzer dependencies must be copied explicitly. Copy never replaces an
existing destination.

Delete the copied analyzer when it is no longer needed:

```bash
# invoice_v2 identifies the analyzer to delete; --yes confirms deletion without prompting.
azd ai cu analyzer delete invoice_v2 --yes
```

Without `--yes`, deletion requires interactive confirmation.

Inspect the resource's current model-to-deployment defaults:

```bash
# Read service defaults without changing them.
azd ai cu defaults show
```

Apply mappings from the selected azd environment:

```bash
# --from-environment loads cu.modelDeployments from the selected azd environment.
azd ai cu defaults set --from-environment
```

Defaults are model-to-deployment settings on the CU resource, not local CLI
settings. `--from-environment` uses `cu.modelDeployments`; repeatable
`--model MODEL=DEPLOYMENT` arguments override those mappings. Updates merge
with existing service mappings unless `--replace` skips the client-side merge.
The service still uses merge-patch semantics, so omitted mappings are not
guaranteed to be deleted.

`doctor --fix-defaults` explicitly updates defaults from environment model
mappings. It does not deploy models or provision resources.

## Configuration and API versions

The default API version is `2025-11-01`. `--api-version` also accepts
`2027-01-01` and any valid calendar date in `YYYY-MM-DD-preview` format,
including `2026-06-01-preview`. The service determines version and operation
availability. Other unlisted versions, malformed dates, and extra suffixes are
rejected.

Inline analysis requires a preview version and does not fall back to
asynchronous analysis:

```bash
azd ai cu analyze \
  --file invoice.pdf \
  --analyzer prebuilt-layout \
  --inline \
  --api-version 2026-06-01-preview
```

Offline authoring checks accept the same versions, but `analyzer validate
--spec` requires a bundled contract. Contracts are available only for
`2025-11-01` and `2026-06-01-preview`. For other versions, omit `--spec`;
the CLI reports a clear error rather than silently substituting a contract.

Successful inline responses can omit detected MIME metadata. Full JSON output
preserves that response as returned; the readable LLM-input view uses
`mimeType: unknown` when the service supplies no MIME type. Inline success does
not trigger asynchronous polling or fallback.

Endpoint, default analyzer, and API version use the exact, case-sensitive names
`CU_ENDPOINT`, `CU_DEFAULT_ANALYZER`, and `CU_API_VERSION` across process
variables, azd environment values, and CU user defaults. There are no alternate
setting names: `FOUNDRY_ENDPOINT`,
`cu.defaultAnalyzer`, and `cu.apiVersion` are not read as substitutes.

Service commands use one shared resolver, in this order:

1. Explicit command flags.
2. Process environment variables.
3. Applicable azd project-environment values.
4. CU user defaults in azd user configuration: `extensions.ai-content-understanding`
   for `cu`. For `cu-pr`, use `extensions.ai-content-understanding-pr` first
   and inherit missing CU keys from the `cu` namespace.
5. Built-in defaults, or an actionable missing-setting error.

| Setting | Highest to lowest priority |
| --- | --- |
| Endpoint | `--endpoint`; process `CU_ENDPOINT`; applicable environment `CU_ENDPOINT`; user default `CU_ENDPOINT`; missing-setting error. |
| API version | `--api-version`; process `CU_API_VERSION`; applicable environment `CU_API_VERSION`; user default `CU_API_VERSION`; `2025-11-01`. |
| Default analyzer | `--analyzer`; process `CU_DEFAULT_ANALYZER`; applicable environment `CU_DEFAULT_ANALYZER`; user default `CU_DEFAULT_ANALYZER`; `prebuilt-layout`. |
| Extra request headers | Process `CU_EXTRA_HEADERS`; applicable environment `CU_EXTRA_HEADERS`; shared user default `CU_EXTRA_HEADERS`; none. |
| Model mappings | Explicit mappings; environment config `cu.modelDeployments`; empty mapping. |
| Tenant | Process `AZURE_TENANT_ID`; selected environment `AZURE_TENANT_ID`; default deployment context for the default environment, or resolved subscription lookup for explicitly selected environments and endpoint-only use. Endpoint-only use without a tenant or subscription delegates to azd authentication. |
| Subscription/resource group | Explicit resource selectors; process `AZURE_SUBSCRIPTION_ID` / `AZURE_RESOURCE_GROUP`; selected environment values; default deployment scope when applicable. |

With no explicit `--environment` or process `AZD_ENVIRONMENT`, a process or command-line
endpoint selects endpoint-only mode: project-environment settings are not loaded,
even inside a project. User defaults can still supply the analyzer and API version.
Otherwise the current project environment is used when available. If there is
no project or no current environment, user defaults allow the command to run without one.
An explicitly selected missing environment always fails; it never silently
falls back to user defaults. Other environment-loading failures also fail.
Explicitly selected environments do not borrow tenant or scope from an unrelated environment.

Invalid effective values fail instead of falling back to a lower-priority source.
Public-cloud resource endpoints must use HTTPS with a resource hostname under
`services.ai.azure.com` or `cognitiveservices.azure.com`, on the default port or
explicit port `443`. Arbitrary hosts, IP addresses, and other ports are rejected
before service authentication to prevent sending credentials to an untrusted server.
This applies to endpoints supplied through flags, process variables, azd environments,
user defaults, and Azure resource discovery.
Explicitly empty command flags are rejected; empty process/environment values
are treated as unset, except that an explicitly present empty `CU_API_KEY` or
`CU_EXTRA_HEADERS` is rejected. `config set` rejects empty values; use `config unset` to
remove a user default.

`config get` and `config list` show stored CU user defaults, including values
inherited by `cu-pr`, without applying flag, shell, or project-environment
overrides. Unsupported setting names are rejected by the shortcut.
`config set` and `config unset` change only the calling build's namespace;
unsetting a `cu-pr` override reveals the corresponding `cu` value if present.
The shared `CU_EXTRA_HEADERS` setting is the exception: either build changes the
same value. These commands do not accept `--environment`.
Direct `azd config` writes are validated when their values are used.
Use `doctor` for effective values and sources. These CLI preferences are separate
from resource-level model defaults managed by `azd ai cu defaults`.

Offline schema templates and validation remain independent of resource settings
and user defaults; they use their existing explicit/API-version process inputs.

The following tenant rules apply to Entra ID, not API-key authentication.
When tenant selection is delegated to azd, `azd auth token` uses its normal
resolution: the current project's subscription, process `AZURE_SUBSCRIPTION_ID`,
then the signed-in identity's home tenant. Being inside a project can therefore
affect authentication even though the extension does not load project settings
for endpoint-only operation.

| Scenario | Tenant behavior |
|---|---|
| Default project environment with a tenant or deployment context | Uses the configured tenant, or the default deployment context. |
| Explicitly selected environment with a configured tenant | Uses that tenant; process `AZURE_TENANT_ID` takes precedence over saved values. |
| Explicitly selected environment without a tenant | Looks up the user-access tenant for the resolved subscription. If neither can be resolved, reports an error instead of using another environment. |
| Endpoint without an environment selection, with a configured tenant | Uses the configured tenant. |
| Endpoint without an environment selection, no configured tenant | Looks up the resolved subscription if present; otherwise delegates tenant selection to azd authentication. |
| No valid azd authentication, even with endpoint and tenant | Authentication is still required; sign in through azd. |
| Help or version | No authentication or tenant configuration is required. |

For guest or cross-tenant access, the signed-in identity must have access through
the appropriate tenant. A tenant ID does not grant resource permissions, and the
extension does not infer a tenant from the endpoint.

### Send extra CU request headers

Set `CU_EXTRA_HEADERS` to a JSON object whose values are strings. For example,
to opt in to Test in Production (TiP) and add a diagnostic tag:

```bash
azd ai cu-pr config set CU_EXTRA_HEADERS '{"x-ms-mmi-test-in-prod":"true","x-client-tag":"bug bash; path=%2F"}'
azd ai cu-pr config get CU_EXTRA_HEADERS
azd ai cu-pr analyzer show prebuilt-layout --output json > analyzer.json
azd ai cu-pr config unset CU_EXTRA_HEADERS
```

`cu` and `cu-pr` share `extensions.ai-content-understanding.CU_EXTRA_HEADERS`.
The same JSON text can be set with `azd env set CU_EXTRA_HEADERS` or in the
process environment. The process value wins over an applicable azd environment,
which wins over the shared user default. The first present value replaces the
whole map; use `{}` to suppress inherited headers. JSON escapes are decoded
once and text such as `%2F` is sent literally. Invalid JSON, non-string values,
duplicate names (regardless of case), invalid HTTP names or values (including
CR/LF), and overrides of authentication, transport, or CLI-managed headers are
rejected.

Headers apply to CU data-plane requests, including analyzer management,
analysis, polling, retries, and explicitly selected CU endpoints. They are
never added to input URLs, Azure management or authentication requests, or
cross-origin redirects. The CLI reports applied names in lowercase and their
unchanged values once on stderr, separately from stdout and `--output-file`.
For `analyze`, the notice uses the action color in a terminal and appears
before the analysis animation starts. The notice is not part of result data or telemetry.
**Do not put secrets in these headers.** Values are visible in console notices,
saved configuration, and potentially shell history.

### Environment-variable reference

Use `azd ai cu env-var` or `azd ai cu env-var --help` to list **all** supported
process variables, including unset variables, with descriptions, accepted
values, defaults, scopes, and precedence. This help is offline and never reads
or prints credential values.

Use `azd ai cu env-var list` to inspect currently set supported process inputs with sensitive
values redacted. It does not dump saved azd environment settings or unrelated
variables. `CU_ON_EXISTS` supplies the `analyze` existing-result policy when
`--on-existing` is absent. The `view` shortcut instead defaults to `skip` unless
`--on-existing` is explicit. Legacy `FOUNDRY_ENDPOINT` values are not an alias for
`CU_ENDPOINT` in service-command configuration. Infrastructure choices are
generated from flags into Bicep parameters and azd environment config; see
[provisioning settings](provisioning.md#generated-post-provision-behavior).

The table below covers CU runtime settings and shared azd context inputs.
Provisioning state and controls are documented separately as
[deployment outputs](provisioning.md#deployment-outputs),
the [postprovision-only override](provisioning.md#postprovision-only-override),
and [compatibility inputs](provisioning.md#compatibility-with-existing-generated-projects).
`_CU_PROVISIONED_*` values are saved deployment metadata, not runtime process
inputs. Postprovision setup writes the runtime `CU_ENDPOINT` separately;
`_CU_PROVISIONED_ENDPOINT` is not an alias for it. Saved provisioned subscription
and resource-group values supply scope hints without overriding explicit flags
or process scope inputs.

| Variable | Purpose and default |
| --- | --- |
| `CU_ENDPOINT` | CU HTTPS resource endpoint; required unless supplied by another configuration source. |
| `CU_API_VERSION` | Service API version; defaults to `2025-11-01`. |
| `CU_DEFAULT_ANALYZER` | Analysis default; `prebuilt-layout` when no override is configured. |
| `CU_API_KEY` | Optional process-only resource key for CU data-plane requests; unset means Entra ID. Always redacted. |
| `CU_EXTRA_HEADERS` | [Extra CU request headers](#send-extra-cu-request-headers) as a JSON object of string values; unset sends no extra headers unless inherited. Do not use secrets. |
| `CU_ON_EXISTS` | `analyze` existing-result policy: `error` (default), `skip`, or `reanalyze`; `--on-existing` takes precedence. The `view` shortcut defaults to `skip` instead. |
| `CU_POLLING_MS` | [Async polling interval](#tune-async-polling) for `analyze` and `view` when the service sends no retry-after header: 50-60000 milliseconds, default `300`; `--polling-ms` takes precedence. |
| `AZD_ENVIRONMENT` | Project-environment selection; `--environment` takes precedence. |
| `AZURE_TENANT_ID` | Entra user-access tenant; not looked up in API-key mode. |
| `AZURE_SUBSCRIPTION_ID` | Azure resource scope and Entra tenant lookup. |
| `AZURE_RESOURCE_GROUP` | Azure resource scope for discovery. |

The azd extension SDK also reads these inherited process inputs. Corresponding
explicit flags take precedence over the SDK environment defaults:

| Variable | Purpose | Default when unset |
| --- | --- | --- |
| `AZD_DEBUG` | Enables debug and diagnostics logging; use `true` or `false`. Corresponds to `--debug`. | `false` |
| `AZD_NO_PROMPT` | Disables interactive prompts; use `true` or `false`. Corresponds to `--no-prompt` and does not imply `--yes`. | `false` |
| `AZD_CWD` | Sets the working directory for command execution. Corresponds to `--cwd` / `-C`. | Inherits the process working directory. |

## Command overview

| Command | Purpose |
| --- | --- |
| `azd ai cu analyze` | Analyze local files, directories, or HTTPS URLs. |
| `azd ai cu-pr view [FILE]` | Open an empty Viewer or analyze or reopen one local file. |
| `azd ai cu analyzer` | List, show, create, copy, delete, validate, and test analyzers. |
| `azd ai cu analyzer schema create` | Generate an offline starter or suggest fields from a sample. |
| `azd ai cu defaults` | Read or configure model-to-deployment defaults. |
| `azd ai cu config` | Set, get, list, or unset CU user defaults in azd configuration. |
| `azd ai cu infra generate` | Generate an azd/Bicep project and its postprovision hooks. |
| `azd ai cu doctor` | Show readable connectivity and readiness checks; use `--output json` for automation. |
| `azd ai cu env-var list` | Inspect supported process inputs with secrets redacted. |
| `azd ai cu version` | Show the installed extension version. |

Run `azd ai cu <command> --help` for command-specific options and common-use
examples with descriptions. Help uses azd-style headings and colors when enabled;
set `NO_COLOR=1` for plain text.
Human-readable diagnostics follow azd conventions: warnings are yellow and
errors are red. This includes provisioning guidance, retry validation, schema
suggestion warnings, and doctor readiness warnings. Follow-up action lines in
infrastructure generation and doctor reports use azd's bright-blue highlight.
Inline comments beside infrastructure next-step commands are gray, not blue.
Blank lines separate infrastructure prompts, execution summaries, and next steps.
Command failures and their suggestions are reported by azd.
Explicit JSON/none modes leave diagnostic text uncolored,
and structured result fields never contain added color escapes.

## Usage guidance

- Analyze supports `default`, `markdown`, and `json`; default and markdown
  select YAML front matter and Markdown, with pretty presentation enabled.
  Other commands retain their existing `default`, `json`, and `none` options.
  `doctor` defaults to readable diagnostics, and
  `infra generate` defaults to a readable project summary.
  Other commands, analysis summaries, dry runs, and
  JSON-mode `--usage` wrappers use JSON. Use `--output json` for complete analysis JSON.
- For commands other than analyze, `--output none` suppresses successful stdout, not service operations, requested
  file writes, confirmations, or errors. Always check the exit code before parsing
  output: the azd host can render extension errors on stdout.
- `--no-prompt` disables interactive confirmation; it does not imply `--yes`.
  For unattended infrastructure generation, pass `--subscription "<name-or-id>"`
  to select an accessible subscription without changing azd defaults.
  IDs and names match case-insensitively; duplicate names require an ID.
  An explicit selection overrides defaults and never falls back to another
  subscription. Without it, provide an unambiguous azd default subscription.
  Also set `--models none`, `recommended`, or explicit
  comma-separated `model@version` selectors.
- Write extracted content only to trusted private directories. Output safety
  checks reject symlinks, unsafe shared directories, and unsupported filesystems
  without changing existing permissions. Network output volumes are not supported.
- Diagnostics redact sensitive details, but intentional result stdout and saved
  files can contain document content. Do not share credentials, SAS URLs, or
  extracted customer data in logs, issues, or source control.

## Local development

### MCP prototype (local only)

The private preview extension exposes Content Understanding tools through the
extension's stdio server. For least privilege, launch only the CU server from
the workspace MCP configuration. Build and install this branch as described in
[Build a private preview bundle](#build-a-private-preview-bundle), then add a
workspace MCP server configuration such as `.vscode/mcp.json`:

```json
{
  "servers": {
    "azd": {
      "type": "stdio",
      "command": "azd",
      "args": ["ai", "cu-pr", "mcp", "start"],
      "cwd": "${workspaceFolder}"
    }
  }
}
```

The prototype currently provides:

- `analyze_document`: analyze one PDF or supported image inside the current
  workspace. Supply a relative path and, optionally, an analyzer ID.
- `query_result`: retrieve bounded field values, paragraphs, table cells, or
  matching document text from that analysis.
- `open_viewer`: return the local `viewer_url` for an analysis session again,
  or open it in the system default browser with `open_external: true`.
- `highlight_evidence`: navigate to returned evidence in the separate local
  CU Viewer, without embedding the result in chat.

The analyzer must already be configured or supplied. Analysis sends the chosen
file to the configured Content Understanding resource and may incur charges;
have the agent obtain your confirmation before invoking it. MCP client
permission modes (including automatic approval) are controlled by the client
and are not overridden by this extension. The confirmation wording is an
instruction to the agent, not a server-enforced approval gate.

Input paths are constrained to the current workspace, including after resolving
symlinks, and only PDF/image content is accepted. Results and the Viewer control
channel are held by the local MCP process; the Viewer uses loopback with an
unpredictable session path, which is returned to the agent as `viewer_url` so
it can open the Viewer in its built-in browser. Restarting
the MCP process clears its analysis sessions. Set `cwd` to the project workspace
so the file boundary matches the workspace you intend to use.

`azd mcp start` is also supported as the azd MCP aggregator. It adds built-in
azd tools and tools from every installed extension that declares the MCP
capability, not only CU tools. Prefer the direct command above when the agent
should receive only these CU tools; review the client's tool list and
permission mode before approving additional servers or choosing automatic
approval.

This prototype does not yet support URLs, directories, analyzer listing or
deletion, provisioning, or non-stdio MCP app hosting. Built-in browser
handoff depends on the agent following the returned `viewer_url`; host-specific
paths still need end-to-end validation.

#### Open CU Viewer in the agent's built-in browser

`analyze_document` and `open_viewer` return `viewer_url`, a loopback address
with an unpredictable session path. Agents that have a built-in browser or
browser side panel (for example, the VS Code integrated browser) should open
that address there, never inside chat. Agents without a browser surface, such
as terminal-based CLIs, can pass `open_external: true` to open the Viewer in the
system default browser instead.

Each Viewer tab receives `highlight_evidence` requests independently. The MCP
tool reports success only after a Viewer acknowledges applying the requested
evidence. If no tab acknowledges within 10 seconds, keep the Viewer open and
retry. Polling reconnects after transient network failures, and tabs replay any
highlight that was not acknowledged before disconnecting. Keep the MCP server
running; restarting it clears the result, highlight state, and URL.

In a narrow browser pane, drag the divider left to give the **Fields** and
**Value** columns more room. The source preview can shrink to 160 px.

`viewer_url` grants local, read-only access to the analysis result and source
document for as long as the MCP server runs. It is returned only to the
connected agent; do not paste it into shared chats, issues, or logs.

### Build a private preview bundle

This branch installs as `azure.ai.content-understanding-pr` and runs as
`azd ai cu-pr`. It can coexist with `azure.ai.content-understanding` (`azd ai cu`)
in the same azd configuration. Installing or uninstalling either does not
replace the other. Viewer field order and stored CU user defaults, except
`CU_EXTRA_HEADERS`, are separate by build. `cu-pr` reads missing endpoint, analyzer, and API version defaults
from `cu` without copying them or reading credentials. Save a private override
with `azd ai cu-pr config set` to take precedence over an inherited value.
Process and project environment variables still override user defaults in
either build. Substitute `cu-pr` for `cu`
in this guide's command examples when using the private build.

From the azure-dev repository root in PowerShell, with the Go version in
[go.mod](../go.mod):

```powershell
azd ext install microsoft.azd.extensions
Set-Location .\cli\azd\extensions\azure.ai.content-understanding
go generate .
azd x build --skip-install
azd x pack --bundle --output .\bin\azure-ai-content-understanding-pr.zip
azd ext install .\bin\azure-ai-content-understanding-pr.zip
azd ai cu-pr --help
```

For CU Viewer development, save an endpoint that supports `2027-01-01` without
changing the public CLI's defaults. Clear any conflicting process or project
environment overrides before verifying the effective configuration.

```powershell
azd ai cu-pr config set CU_ENDPOINT "https://<dev-resource>.services.ai.azure.com/"
azd ai cu-pr config set CU_API_VERSION 2027-01-01
azd ai cu-pr config list
azd ai cu-pr analyze .\sample.pdf --view --output json --output-file .\sample.pdf.result.json
```

In the Viewer, check that **Info** reports `apiVersion` as `2027-01-01`. Use a
non-sensitive test PDF for this live analysis.

To restore the public identity before merging, change `Name` to `cu` in
[identity.go](../internal/extensionidentity/identity.go) and run `go generate .`
before rebuilding. This updates the manifest ID, namespace, and usage together;
do not edit those fields separately. No public registry changes are needed for
the private bundle.

### Register a local build

To build from source, use the Go version declared in [go.mod](../go.mod) and
install the azd extension developer kit. From the azure-dev repository root:

```bash
azd ext install microsoft.azd.extensions
cd cli/azd/extensions/azure.ai.content-understanding
go generate .
azd x build
azd x pack
azd x publish
azd ext install azure.ai.content-understanding-pr --source local
azd ai cu-pr --help
```

`azd x publish` without a GitHub repository publishes to the local extension
registry, not the public registry. Subsequent `azd x build` or `azd x watch`
runs rebuild and reinstall the extension without repeating the initial
packaging and registration steps.

The bundled Viewer, local serving contract and validation commands are
described in [the Viewer package](../internal/viewer/README.md). The source
revision and manual refresh procedure are recorded with
[the static files](../cu-viewer-static/README.md). Only compiled frontend files
and their licenses are copied; no npm dependencies or resource archives are needed.

Tests live
beside their Go packages under [internal/](../internal/), including command,
REST-client adapter, generated-project, and recorded-playback tests:

```bash
go test -race ./... -count=1
go fix ./...
golangci-lint run ./...

cd cu-rest-client
go test -race ./... -count=1
go fix ./...
golangci-lint run ./...
cd ..

cspell lint '**/*.go' '**/*.md' --config ./cspell.yaml --no-progress
```

The extension uses a [Content Understanding client](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/cu-rest-client/README.md)
maintained for this extension. It is an extension-internal dependency, not a
separately published package.
CI tests and lints both modules. Ordinary tests use fakes, local
servers, and strict recordings; they do not call Azure.
Reused assets retain their [fixture provenance](../testdata/parity/fixtures.yaml).
Extension-local LF rules keep byte-level fixture and embedded-asset hashes stable
across platforms.

[ci-test.ps1](../ci-test.ps1) is the shared release pipeline's test entry point.
Its Windows and Mac jobs also run [ci-smoke.ps1](../ci-smoke.ps1), which verifies
an official azd 1.37.0 archive and exercises local-registry installation, help,
version, offline validation, and cleanup against the built extension binary.
Generated-project tests execute the Bash and PowerShell launchers; PowerShell
is required on Windows and is tested elsewhere when `pwsh` is available.
Offline tests do not establish live authentication/RBAC, deployment success,
or release signing and publication.

## More information

- [Getting started](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/README.md)
- [Microsoft Foundry provisioning](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/docs/provisioning.md)
- [Release history](https://github.com/Azure/azure-dev/blob/main/cli/azd/extensions/azure.ai.content-understanding/CHANGELOG.md)
- [Azure Content Understanding documentation](https://learn.microsoft.com/azure/ai-services/content-understanding/)
- [Prebuilt analyzers](https://learn.microsoft.com/azure/ai-services/content-understanding/concepts/prebuilt-analyzers)
- [Azure Developer CLI documentation](https://learn.microsoft.com/azure/developer/azure-developer-cli/)
- [Extension development guidelines](https://github.com/Azure/azure-dev/blob/main/cli/azd/docs/extensions/extensions-style-guide.md)
