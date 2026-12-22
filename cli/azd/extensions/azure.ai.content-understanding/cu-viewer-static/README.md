# Bundled CU Viewer files

This directory contains the complete production browser page used by the Go
extension. It is not an npm consumer, a separate Go module, or a runtime cache.
Only the page, assets and licenses are embedded; this README and Go source are
not served to the browser.

## Current source

- Repository: cu-viewer.
- Source: `64c95d2cef62ded64199f46e659b451dea53b263` on `feature/cu-analyze-view`.
- Included changes: Batch sessions have a collapsible, compact Files list with file-type icons using the ZIP contents palette, name and directory search, match counts, and a Reused badge for previously saved results. The Viewer loads one document and result at a time. Single-document sessions keep their previous layout.
  Filenames use regular weight, including the selected file. Both Files layouts hide the scrollbar and show a page-down button when more files are below. The expanded button spans the file rows. The collapsed rail keeps the file icons clickable, with full filenames on hover and a Theme popup at the bottom.
  In an interactive batch or an on-demand session, Viewer previews the selected pending PDF or supported image locally before showing the analyzer choice. If the preview is unavailable, the user can still choose an analyzer. Previewing and switching files do not submit analysis; choose Analyze file to analyze that file.
  Empty on-demand sessions accept local files through the picker or drag and drop, then offer a full JSON download for each completed analysis. A completed file's More actions button and context menu open the same compact Change analyzer menu beside the row. The previous result stays available until a replacement succeeds.
  The empty workspace uses 14 px Segoe UI text, primary actions use the Fields selection palette, and the Files footer shares the 44 px height, surface, and divider of the source toolbar in light and dark themes.
  Pending files show their status in Files without duplicating it in the analysis card. API version and Analyzer labels use regular weight; text buttons on the empty and analysis screens use 5 px vertical and 12 px horizontal padding.
  A confirmed first failure keeps the staged file and analyzer card for an explicit retry. If the result is uncertain, Check analysis status can continue polling the original operation without resubmitting.
  Keyboard focus stays with file intake while files are added and returns to a file-list control before the analysis form changes. Enter on a pane divider restores its default width.
  A disconnected local session shows a short notice above the main workspace instead of in the Files list.
  New files do not inherit an analyzer from a previous file. Viewer does not infer a choice from document content or submit separate OCR. The analyzer picker and Change analyzer both support local, case-insensitive ID search and keyboard selection. Clear Include custom analyzers to show only prebuilt IDs in either picker without changing the current selection. Selecting an analyzer does not submit analysis, and keyboard focus changes only the existing border.
  The Viewer reads `2027-01-01` document results without dropping support for earlier versions.
  The API version selector loads the matching analyzer catalog and pins the version on submission. An explicit CLI version is locked. Files can show each result's recorded version below the file name, without widening the sidebar or changing old results.
  The `contents` button opens a keyboard-accessible file tree with names, icons, and original zero-based indices. Folder groups are not selectable; the active or hovered entry's full path appears below the tree.
  When the selected content has no source preview, its Markdown appears under an orange-on-dark-gray `Source preview unavailable. Showing Markdown.` banner, without the source toolbar or a duplicate Markdown tab. If no Markdown was returned, the banner only reports that the source preview is unavailable. For ZIP sessions the Viewer loads only the preview URL matching the selected content path, when present.
  Markdown retains safe table captions and wraps ordinary tables to the pane width. Tables that do not fit remain horizontally scrollable.
  Inline LaTeX in prose and table cells renders as MathML in the bundled Markdown worker. Copying a formula keeps single-line LaTeX in plain text and complete MathML in rich text. Ordinary dollar amounts, escaped dollars, and code remain literal.
  Markdown can show soft line breaks and remembers the preference across Viewer sessions and extension reinstallations. Hover and text selection highlight the corresponding source words without moving the source; the locator pins both sides and only moves the source when needed. Search follows the active match without changing source zoom and expands only the disclosures hiding that match.
  With the Markdown tab open, hovering the document preview marks the source region and highlights the matching Markdown. The Show line breaks setting selects paragraph or OCR line highlighting in both panes. The current Markdown page scrolls only when its match is outside the visible area; the source, pages, tabs, and pinned selections do not change. Dark mode retains the purple hover palette with stronger contrast.
  The Theme icon opens the same menu at the bottom left of the source area or the Files footer. The current choice is checked and appears in the icon tooltip. The setting is not repeated in Source settings or per file. Dark mode uses muted field, preview, and legend fills and a light violet selection bar on the selected field name. Light mode field highlights and rendered document colors are unchanged.
  When the Markdown locator is visible, Tab from the content viewport focuses it before links and disclosures without scrolling. Enter or Space activates it.
  Result JSON locates descendant source groups and section/style spans within the selected content. Their locators keep the current page when it has a match, or jump to the first previewable page with highlights. A locator scrolls an offscreen match into view without changing zoom or moving a visible match. Selections persist during manual paging. For a pinned span, the `Continues on page N` button uses a solid purple background with white text and arrow. It stays at the lower right of the PDF viewport through zoom and pan, and jumps to the next highlighted page without clearing the selection.
  The `sections` and `styles` array locators highlight matching words once. Only the `sections` array draws an independent padded dashed frame per entry. The `styles` array and individual style locators do not draw enclosing frames.
  Dragging either native PDF scrollbar does not clear a pinned location. Activate the selected locator again to clear its highlight without moving the PDF.
  Result previews single `span` objects as well as `spans` arrays and entries throughout each content.
  Selecting a field in Fields and switching to Result reveals its original JSON node. Result and View Full Text can jump directly to a match number. Result source regions use filled highlights. Hovering can temporarily scroll to an offscreen source or preview another page; clicking pins the location.
  Config appears after Result when the host provides analyzer definitions. Extract schema, or Get Analyzer Configuration for results without fields, reads the complete definition on demand. Config reuses the JSON tree and search toolbar and links fields across the definition, original JSON, field list, and source preview. Escape also clears highlights and notices for definitions without an extracted instance.
  Field Name whitespace in the label and comparison views previews the same source as the field name; value columns still preview their own sources.
  The result tabs and Fields table start at the divider without an extra outer gutter. Field indentation, the resize target, and bottom toolbars retain their existing layout.
  Legend is hidden when the selected content has no Fields tab. Switching views does not hide it for content with Fields.
  Source flyouts flip above their anchor when there is not enough room below. Result previews `source` regions on hover and locates them on row click.
  Result and full-text search show the count between the arrows; the full-text arrows do not select the body.
- Frontend package version: `0.0.0` (local preview source, not a published npm dependency).
- Build command: `npm run build:viewer`, using Node.js 22.24.0 and the existing npm lockfile.
- Imported on: 2026-12-22.
- Payload: 229 plain files, including the root licenses.
- Payload index SHA-256: `fe20c47cf8433354741072373488a5f686e74bc42fd5efbdebc8ad594577aa3f`.
- Index format: UTF-8 entries sorted by relative POSIX path, each containing the path, NUL, lowercase file SHA-256 and LF. Only served payload files are included, not this README or Go source.

This local preview includes the header-free shell, pointer-transparent temporary
field/source previews, shared typography/colors, independent object expansion and the optional
azd field-order bridge. With a source preview, fieldless results default to
nonempty Markdown without an empty Fields tab. Object previews show their value summary and the union
bounds of current-page descendant sources. Preview field names use regular
weight, Legend switches use compact visuals with unchanged hit areas, and
Fields Settings has a Confidence switch plus full-width highlighted actions
including Reset Field Order. This is a local development build, not an official
extension release.

Paragraphs now provides collapsible page groups, search, cyclic navigation and
page expansion settings. Info replaces Metadata with a read-only hierarchy of
returned metadata, usage, infos and warnings, including group expansion settings
and compact token-count summaries. Message values wrap after semicolons and
keep the separators and original JSON.

Signatures has no static instructional footer. Signature previews, source page
numbers, click-to-locate navigation and the `No source region` status remain.

Result uses one paged JSON tree for all input sizes, retaining node expansion,
collection pages and scroll across Tab/content changes in the same response.
Replacing source/result/labels resets these in-memory choices. After a selection
in Fields, switching directly to Result opens the matching path and page for the
current content, scrolls to the field, and highlights it. The field's immediate
properties are shown without recursively expanding children such as `spans`.
This one-time jump preserves search, other branches, and the PDF position. In
comparison mode it uses the extracted field; label-only fields do not jump.
The Result toolbar
searches across collapsed nodes and collection pages. An editable match number
and read-only total appear between the Previous match and Next match buttons,
following the PDF page controls. Enter jumps directly to a valid match number
without changing the PDF page. The buttons wrap at either end. The toolbar also
provides bulk expand and collapse controls. Hovering over a `source` row fills
each current-page region with light purple and a dashed outline. If a region
is offscreen on the current page, the PDF scrolls it into view temporarily.
If the source is on a different page, hovering for about 300 ms opens a
temporary preview. Moving away restores the original page, zoom, scroll
position and pinned highlight. Keyboard focus alone does not scroll or change
pages. Clicking the row,
including its coordinates and trailing space, or pressing Enter on its locate
button pins the target page and regions with a darker fill, solid outlines and
a checkmark. Selecting text or choosing **View Full Text** does not pin the row.
The fill leaves source text visible. This works for fields, OCR lines, table cells and other
`source` rows without changing the saved JSON. Single `span` objects, `spans`
arrays and entries preview the containing content's raw Markdown on hover or
focus, including OCR words and spans under `styles`. The Fields-style pointed
popups omit offset, length and encoding labels. They use
codePoint/utf16/utf8 offsets (codePoint when omitted), retain explicit invalid-range
and missing-content text, stay inside the viewport, and dismiss on Escape or scroll.
The popup prefers the right of the span and places itself above or below the
expanded entry when needed, clear of offset and length. Adjacent span fragments
use one newline without an extra blank line; original line breaks remain unchanged.
The full-string modal searches the complete displayed JSON literal. It uses
the same match-number input and arrows to jump or cycle through case-insensitive
matches without selecting the body. Enter/Shift+Enter in the search field and local Ctrl/Command+F remain
available. Cancellable sparse indexing and visible-only merged
highlights preserve virtualization and syntax colors; Copy still uses the
original value. These Result changes do not alter PDF/labels/Fields/Legend.

When the analyze command opens `--view` for a PDF, the host discovers an
adjacent `<PDF>.labels.json` and passes it alongside the current analysis result.
The existing Fields tab shows Field Name, Label Value and Extracted Value,
including side-by-side array tables by default and whole-array status filtering.
The per-array Side by side / Stacked controls temporarily change the layout;
refreshing or replacing inputs restores side by side without writing preferences.

Comparison fields support reordering, and mixed matching and differing object
summaries use pastel orange `#FBE2C1`, shared with their Legend swatch. Up and Down
follow the same order as the footer navigation and focus the value cell with a
rounded blue outline; Alt+Up/Down still reorders siblings. Paired monetary amount
and currency sources use a shared
interaction frame and, when either has low confidence, one shared red outline.
The outline is hidden while that amount is hovered or selected. Info shows
analyzer ID, API version and creation time first when returned.
Returned values with no direct equivalent in the field spans or the same
content's Markdown use a pale blue `#CBEAF1` marker and value fill without
recoloring the field name. This is a review hint, not an analyzer `generate`
marker or a confidence judgment. Missing values use gray italic `Not labelled`
on the label side and `Not returned` on the extraction side without changing
comparison status or confidence. Value hover hints use short lines for
confidence and source review, with a comparison status only in comparison mode.

Escape clears a mouse-selected field without adding a focus outline to its
still-focused name or value, including label, extracted and array values.
Subsequent keyboard input restores the visible outline; an existing keyboard
focus outline stays visible when clearing a selection.

Paired array tables share bidirectional horizontal scrolling and restore one
column position within the available range after tab switches or collapse.
Both layouts show draggable horizontal scrollbars when the columns overflow
and reserve no scrollbar space when the tables fit.
Side-by-side tables also synchronize vertical scrolling to align rows; stacked
tables retain independent vertical scrolling. Other array groups remain
independent. The fixed `#` corner stays visible above scrolling column headers
and row numbers.

The palette restores the pre-MUI cu-viewer values: `#ECF3FC` for default
scalar/object values, `#DEE9FA` for arrays, `#DCFBD7` for matches, `#FFDADD` for
differences/extras and `#F8C0C8` for label-only values. Actual extracted values
can carry the exact old `#B43C4B99` outline at 60% opacity, explicitly chosen by
the user despite its lower contrast; it no longer claims the previous 3:1
outline guarantee. Both-missing slots are transparent, never receive confidence
outlines and do not change statistics. Zero, false, empty strings and explicit
null remain valid values.

The low-confidence Legend example shows a value with its matching fill plus
the red border, not an empty white state. PDF Fields interaction strokes restore
`#8063B5`/`#5B21B6` and leave 3 CSS px around confidence edges, including their
antialiasing. Raw source geometry and hit targets are unchanged. Flyout headings
and their adjacent arrows use purple `#E5DAFF` with `#4C1D95` heading text,
independent of value state. A flyout that cannot fit below its source appears
above it when there is enough room. Its arrow follows the bottom edge and
matches the body. Hovering does not move the document. In comparison previews,
returned extraction values use the same
fill as their Fields values, including object summaries and cells. Unlabeled
PDF previews, label values, and missing placeholders stay plain, and preview
values do not receive confidence outlines.
Single-value previews retain their adaptive width, 12.5px text and spacing.
Low-score badges retain `#FFDADD`/`#9B1C1C`, and returned confidence stays visible
when outlines are disabled. No UI dependency is added.

Confidence source strokes are painted after every opaque source fill so
pixel-snapped polygons cannot hide their edges. Normal color edges keep their
previous order; the confidence layer is pointer-transparent and retains the
old 60% color, 1.5 CSS px width, source points and original hit targets.

Unlabeled PDF Fields use green `#DCFBD7` for ordinary scalar and array values
without implying a label match. The optional Confidence column, single array
table and stored layout/order remain available. Images and non-Fields details
retain their existing visuals. The PDF Fields Legend shares one layout across
value-only, reference and comparison modes. Value-only uses one combined
green swatch; comparison explains matches, differences and partial matches,
without default or label-only swatches. Low-confidence outlines remain visible
even with both source-fill switches off; reference mode has no extraction
confidence control. Continuous multi-line source fragments share one interaction
frame without expanding hit targets.

Unsaved comparison layouts use a 45% Source / 55% results split; stored layouts
remain authoritative, and ordinary/reference defaults are unchanged.

Comparison search accepts readable names and parent paths, including literal
slashes and tildes. Both array summaries preview their own grounded descendants;
missing sources are explicitly identified rather than borrowed from the other
side. Paired tables retain shared columns and synchronized horizontal scrolling.

Label-only missing regions use the label's own PDF dimensions; extraction pixels
and label inches are not mixed. Optional session warnings explain unreadable or
invalid adjacent labels while keeping the current analysis viewable. Label
comparison saves field order to the same analyzer preferences as extracted-only
Fields. It restores order from the active field tree after label validation and
preserves the ordering of fields not present in the current content. The Go host
and these complete assets must be updated together; input documents and results
are not part of this payload.

Label source frames additionally merge adjacent word/punctuation fragments and
use a thin, outward-offset decoration at small zoom. This does not change raw
source polygons, hit targets or PDF text.
The same comparison field's extracted region does not block the label's own
fragments from merging. Different fields still block unsafe unions; label frames
never borrow the extraction's coordinates.

The complete page and assets were imported together. License and third-party
notice files retain the producer files' bytes and line endings; generated
assets, codecs and workers are copied byte-for-byte.

The Go host keys saved field orders only by the full analyzer ID. Preference
keys do not contain endpoints; legacy endpoint-prefixed keys migrate while
preserving customized order and unrelated settings.

## Manual updates

1. Select a reviewed cu-viewer source revision and build its production page.
2. Copy the complete contents of `dist-app` here, including all JS/CSS chunks,
   PDF workers/fonts/CMaps/ICC/WASM and HEIF workers/decoder files.
3. Copy that source revision's `LICENSE` as `LICENSE.txt`, and its
   `THIRD-PARTY-NOTICES.txt` unchanged.
4. Preserve `embed.go` and this README. Replace the generated `assets` subtree
   as a complete set rather than leaving obsolete hashed chunks behind.
5. Update the source revision above, run the extension's tests and rebuild it.

Node/npm are needed only for the producer's frontend build. The extension
needs neither Node, npm nor Python to build or run after these files are supplied.
There is no downloader, ZIP extraction, resource cache or automatic update.

The extension's [Git ignore rules](../.gitignore) explicitly include this static
directory's `assets/pdfjs/build` runtime files. Other build outputs remain
ignored. Include `assets/pdfjs/build/pdf.worker.mjs` with normal `git add`
when updating the static page; no forced add is needed.

The extension's [Git attributes](../.gitattributes) preserve the compiled
payload byte-for-byte, including vendor notices. The Go wrapper and this README
remain normal LF text files with standard whitespace checks.
