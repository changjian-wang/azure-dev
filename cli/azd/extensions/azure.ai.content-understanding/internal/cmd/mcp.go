// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
)

const (
	maxMCPDocuments        = 8
	maxMCPEvidence         = 5000
	maxMCPResults          = 25
	mcpHighlightAckTimeout = 10 * time.Second
)

type mcpDocument struct {
	mu        sync.RWMutex
	id        string
	name      string
	analyzer  string
	createdAt time.Time
	response  json.RawMessage
	evidence  []mcpEvidence
	byID      map[string]mcpEvidence
	viewer    *viewer.Session
}

type mcpEvidence struct {
	id         string
	kind       string
	label      string
	location   string
	value      string
	viewerKind string
	target     string
}

type mcpDocumentState struct {
	mu       sync.RWMutex
	ctx      context.Context
	extCtx   *azdext.ExtensionContext
	open     sessionFactory
	docs     map[string]*mcpDocument
	inflight int
}

type mcpEvidenceResult struct {
	ID       string `json:"evidenceId"`
	Kind     string `json:"kind"`
	Label    string `json:"label"`
	Location string `json:"location"`
	Value    string `json:"value"`
}

func newMcpCommand(extCtx *azdext.ExtensionContext, open sessionFactory) *cobra.Command {
	mcpCmd := &cobra.Command{
		Use:   "mcp",
		Short: "MCP server commands for Content Understanding",
	}
	mcpCmd.AddCommand(&cobra.Command{
		Use:   "start",
		Short: "Start the Content Understanding MCP server over stdio",
		Example: "azd ai cu mcp start\n" +
			"  Start the Content Understanding MCP server for coding agents.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMcpServer(cmd.Context(), extCtx, open)
		},
	})
	return mcpCmd
}

func runMcpServer(ctx context.Context, extCtx *azdext.ExtensionContext, open sessionFactory) error {
	state := &mcpDocumentState{
		ctx: ctx, extCtx: extCtx, open: open, docs: make(map[string]*mcpDocument),
	}
	builder := azdext.NewMCPServerBuilder("Azure Content Understanding", Version).
		WithRateLimit(8, 2).
		WithInstructions("Analyze one local PDF or image at a time. Inputs must be relative to the current workspace. " +
			"After analyze_document, open viewer_url in your built-in browser or side panel, never inside chat. " +
			"If you have no built-in browser, call open_viewer with open_external=true to use the system default browser. " +
			"Use query_result to retrieve bounded evidence; use highlight_evidence to navigate that Viewer. " +
			"viewer_url is a local loopback capability for this user; do not share it outside this session. " +
			"Do not request the complete service response.")
	builder.AddTool("analyze_document", state.analyzeDocument, azdext.MCPToolOptions{
		Title: "Analyze a local document",
		Description: "Analyze exactly one workspace-local PDF or image with the configured Content Understanding analyzer. " +
			"May incur Azure charges; invoke only after the user confirms. Returns a session ID and a local viewer_url " +
			"to open in the agent's built-in browser; query_result retrieves specific values and evidence.",
	}, mcp.WithString("file_path", mcp.Description("Path to one PDF or image relative to the current workspace."), mcp.Required()),
		mcp.WithString("analyzer_id", mcp.Description("Optional analyzer ID; defaults to the configured analyzer.")),
		mcp.WithBoolean("open_external", mcp.Description(
			"Also open the Viewer in the system default browser. Use only when the agent has no built-in browser.")))
	builder.AddTool("open_viewer", state.openViewer, azdext.MCPToolOptions{
		Title: "Open analysis Viewer", Idempotent: true,
		Description: "Return the local viewer_url for an analysis session so it can be reopened in the agent's built-in browser, " +
			"or open it in the system default browser with open_external=true.",
	}, mcp.WithString("session_id", mcp.Description("Session ID returned by analyze_document."), mcp.Required()),
		mcp.WithBoolean("open_external", mcp.Description(
			"Open the Viewer in the system default browser instead of returning it for a built-in browser.")))
	builder.AddTool("query_result", state.queryResult, azdext.MCPToolOptions{
		Title: "Query analysis evidence", ReadOnly: true, Idempotent: true,
		Description: "Retrieve bounded field values, paragraphs, table cells, or matching Markdown from an analysis session. " +
			"Returns opaque evidence IDs that can be passed to highlight_evidence.",
	}, mcp.WithString("session_id", mcp.Description("Session ID returned by analyze_document."), mcp.Required()),
		mcp.WithString("kind", mcp.Description("Evidence type: all, fields, paragraphs, tables, or text."),
			mcp.Enum("all", "fields", "paragraphs", "tables", "text")),
		mcp.WithString("search", mcp.Description("Optional case-insensitive text filter; required for Markdown text matches.")))
	builder.AddTool("highlight_evidence", state.highlightEvidence, azdext.MCPToolOptions{
		Title: "Highlight evidence in Viewer",
		Description: "Navigate the local Viewer to one evidence ID, or highlight matching evidence by kind and optional search. " +
			"Waits for a Viewer tab to acknowledge the highlight and fails if none responds within 10 seconds. " +
			"Use kind=paragraphs with no search to navigate all returned paragraphs. This never changes the analysis result.",
	}, mcp.WithString("session_id", mcp.Description("Session ID returned by analyze_document."), mcp.Required()),
		mcp.WithString("evidence_id", mcp.Description("One evidence ID returned by query_result.")),
		mcp.WithString("kind", mcp.Description("Evidence type to highlight when evidence_id is omitted."),
			mcp.Enum("fields", "paragraphs", "tables", "text")),
		mcp.WithString("search", mcp.Description("Optional case-insensitive filter when highlighting by kind.")))
	err := server.ServeStdio(builder.Build())
	closeErr := state.close()
	return errors.Join(err, closeErr)
}

func (s *mcpDocumentState) analyzeDocument(ctx context.Context, args azdext.ToolArgs) (*mcp.CallToolResult, error) {
	value, err := args.RequireString("file_path")
	if err != nil || strings.TrimSpace(value) == "" {
		return azdext.MCPErrorResult("file_path must be a non-empty workspace-relative path"), nil
	}
	openExternal, err := optionalMCPBool(args, "open_external")
	if err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	analyzer := args.OptionalString("analyzer_id", "")
	if analyzer != "" {
		if err := cuclient.ValidateAnalyzerID(analyzer); err != nil {
			return azdext.MCPErrorResult("analyzer_id is invalid"), nil
		}
	}
	input, err := mcpInput(ctx, value)
	if err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	if err := viewer.ValidateMCPSource(ctx, input); err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	if err := s.reserve(); err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	reserved := true
	defer func() {
		if reserved {
			s.release()
		}
	}()

	request := &cobra.Command{}
	request.SetContext(ctx)
	request.SetErr(io.Discard)
	options := config.Options{DefaultAnalyzer: analyzer}
	service, err := s.open(request, s.extCtx, options)
	if err != nil {
		return azdext.MCPErrorResult("Content Understanding service configuration could not be opened"), nil
	}
	defer service.close()
	if service.analyzer == "" {
		return azdext.MCPErrorResult("No analyzer is configured; pass analyzer_id or configure a default analyzer"), nil
	}
	if err := cuclient.ValidateAnalyzerID(service.analyzer); err != nil {
		return azdext.MCPErrorResult("The configured analyzer ID is invalid"), nil
	}
	plan := analysis.Plan{Outputs: []analysis.Output{{Input: input}}}
	execution, err := analysis.Execute(ctx, service.client, plan, analysis.RunOptions{
		Analyzer: service.analyzer, Mode: cuclient.AnalysisModeAsync, Concurrency: 1, CaptureResponse: true,
	})
	if err != nil {
		return azdext.MCPErrorResult("Content Understanding analysis failed: %s", safeMCPError(err)), nil
	}
	if len(execution.Response) == 0 || !json.Valid(execution.Response) {
		return azdext.MCPErrorResult("Content Understanding returned an invalid result"), nil
	}
	evidence, byID := indexMCPEvidence(execution.Response)
	document := &mcpDocument{
		id: randomSessionID(), name: filepath.Base(input.Path), analyzer: service.analyzer,
		createdAt: time.Now(), response: execution.Response, evidence: evidence, byID: byID,
	}
	viewerSession, err := viewer.Prepare(s.ctx, input, io.Discard)
	if err != nil {
		s.add(document)
		reserved = false
		return azdext.MCPJSONResult(map[string]any{
			"session_id": document.id, "analyzer_id": document.analyzer, "document": document.name,
			"evidence_count": len(evidence), "viewer": "unavailable",
			"viewer_error": "Analysis succeeded, but the local Viewer could not be prepared.",
		}), nil
	}
	if err := viewerSession.PublishMCP(s.ctx, execution.Response); err != nil {
		_ = viewerSession.Close()
		s.add(document)
		reserved = false
		return azdext.MCPJSONResult(map[string]any{
			"session_id": document.id, "analyzer_id": document.analyzer, "document": document.name,
			"evidence_count": len(evidence), "viewer": "unavailable",
			"viewer_error": "Analysis succeeded, but the local Viewer could not be started.",
		}), nil
	}
	document.viewer = viewerSession
	s.add(document)
	reserved = false
	result := viewerResult(s.ctx, document, openExternal)
	result["analyzer_id"] = document.analyzer
	result["document"] = document.name
	result["evidence_count"] = len(evidence)
	return azdext.MCPJSONResult(result), nil
}

func (s *mcpDocumentState) openViewer(_ context.Context, args azdext.ToolArgs) (*mcp.CallToolResult, error) {
	sessionID, err := args.RequireString("session_id")
	if err != nil {
		return azdext.MCPErrorResult("session_id is required"), nil
	}
	openExternal, err := optionalMCPBool(args, "open_external")
	if err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	document := s.get(sessionID)
	if document == nil {
		return azdext.MCPErrorResult("analysis session was not found or has expired"), nil
	}
	if document.viewer == nil {
		return azdext.MCPErrorResult("the Viewer is not available for this analysis session"), nil
	}
	return azdext.MCPJSONResult(viewerResult(s.ctx, document, openExternal)), nil
}

// viewerResult hands the loopback Viewer address to the agent so it can open it in its
// own built-in browser, which works across agent hosts. External launch is opt-in for
// agents (such as terminal CLIs) that have no browser surface.
func viewerResult(ctx context.Context, document *mcpDocument, openExternal bool) map[string]any {
	result := map[string]any{
		"session_id": document.id,
		"viewer_url": document.viewer.MCPAddress(),
		"viewer":     "ready",
		"next_step":  "Open viewer_url in the built-in browser or side panel; do not embed it in chat.",
	}
	if !openExternal {
		return result
	}
	openCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := document.viewer.OpenMCPBrowser(openCtx); err != nil {
		result["viewer_error"] = "The default browser could not be opened; open viewer_url manually."
		return result
	}
	result["viewer"] = "opened in default browser"
	delete(result, "next_step")
	return result
}

func (s *mcpDocumentState) queryResult(_ context.Context, args azdext.ToolArgs) (*mcp.CallToolResult, error) {
	sessionID, err := args.RequireString("session_id")
	if err != nil {
		return azdext.MCPErrorResult("session_id is required"), nil
	}
	kind, err := optionalMCPString(args, "kind")
	if err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	if kind == "" {
		kind = "all"
	}
	search, err := optionalMCPString(args, "search")
	if err != nil || len(search) > 2000 {
		return azdext.MCPErrorResult("search must be a string of at most 2000 characters"), nil
	}
	document := s.get(sessionID)
	if document == nil {
		return azdext.MCPErrorResult("analysis session was not found or has expired"), nil
	}
	items := filterMCPEvidence(document.evidence, kind, search)
	truncated := len(items) > maxMCPResults
	if truncated {
		items = items[:maxMCPResults]
	}
	results := make([]mcpEvidenceResult, 0, len(items))
	for _, item := range items {
		if item.kind == "text" {
			item.id = randomSessionID()
			item.target = search
			document.storeEvidence(item)
		}
		results = append(results, mcpEvidenceResult{
			ID: item.id, Kind: item.kind, Label: item.label, Location: item.location, Value: mcpEvidenceValue(item, search),
		})
	}
	return azdext.MCPJSONResult(map[string]any{
		"session_id": document.id, "kind": kind, "count": len(results), "truncated": truncated, "items": results,
	}), nil
}

func (s *mcpDocumentState) highlightEvidence(ctx context.Context, args azdext.ToolArgs) (*mcp.CallToolResult, error) {
	sessionID, err := args.RequireString("session_id")
	if err != nil {
		return azdext.MCPErrorResult("session_id is required"), nil
	}
	evidenceID, err := optionalMCPString(args, "evidence_id")
	if err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	kind, err := optionalMCPString(args, "kind")
	if err != nil {
		return azdext.MCPErrorResult("%s", err.Error()), nil
	}
	search, err := optionalMCPString(args, "search")
	if err != nil || len(search) > 2000 {
		return azdext.MCPErrorResult("search must be a string of at most 2000 characters"), nil
	}
	document := s.get(sessionID)
	if document == nil {
		return azdext.MCPErrorResult("analysis session was not found or has expired"), nil
	}
	if document.viewer == nil {
		return azdext.MCPErrorResult("the Viewer is not available for this analysis session"), nil
	}
	var selected []mcpEvidence
	if evidenceID != "" {
		if kind != "" || search != "" {
			return azdext.MCPErrorResult("provide evidence_id or kind/search, not both"), nil
		}
		item, ok := document.getEvidence(evidenceID)
		if !ok {
			return azdext.MCPErrorResult("evidence_id was not found in this analysis session"), nil
		}
		selected = []mcpEvidence{item}
	} else {
		if kind == "" {
			return azdext.MCPErrorResult("provide evidence_id or kind"), nil
		}
		selected = filterMCPEvidence(document.evidence, kind, search)
		if len(selected) > 100 {
			return azdext.MCPErrorResult("more than 100 evidence items matched; narrow the search before highlighting"), nil
		}
	}
	if len(selected) == 0 {
		return azdext.MCPErrorResult("no evidence matched the requested highlight"), nil
	}
	ackCtx, cancel := context.WithTimeout(ctx, mcpHighlightAckTimeout)
	defer cancel()
	for _, item := range selected {
		target := item.target
		if item.kind == "text" && search != "" {
			target = search
		}
		if err := document.viewer.HighlightMCP(ackCtx, item.viewerKind, target); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return azdext.MCPErrorResult(
					"Viewer did not acknowledge the highlight before timeout; keep it open and retry.",
				), nil
			}
			return nil, err
		}
	}
	return azdext.MCPJSONResult(map[string]any{
		"session_id": document.id, "applied": len(selected), "viewer": "highlight applied",
	}), nil
}

func mcpInput(ctx context.Context, value string) (analysis.Input, error) {
	if filepath.IsAbs(value) || !filepath.IsLocal(value) {
		return analysis.Input{}, errors.New("file_path must stay within the current workspace")
	}
	root, err := os.Getwd()
	if err != nil {
		return analysis.Input{}, errors.New("the current workspace could not be resolved")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return analysis.Input{}, errors.New("the current workspace could not be resolved")
	}
	input, err := analysis.DiscoverFile(ctx, value)
	if err != nil {
		return analysis.Input{}, errors.New("the selected file could not be opened")
	}
	relative, err := filepath.Rel(root, input.Path)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return analysis.Input{}, errors.New("file_path must resolve to a file inside the current workspace")
	}
	return input, nil
}

func (s *mcpDocumentState) reserve() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.docs)+s.inflight >= maxMCPDocuments {
		return fmt.Errorf("at most %d analysis sessions can be active; restart the MCP server to clear them", maxMCPDocuments)
	}
	s.inflight++
	return nil
}

func (s *mcpDocumentState) release() {
	s.mu.Lock()
	s.inflight--
	s.mu.Unlock()
}

func (s *mcpDocumentState) add(document *mcpDocument) {
	s.mu.Lock()
	s.inflight--
	s.docs[document.id] = document
	s.mu.Unlock()
}

func (s *mcpDocumentState) get(id string) *mcpDocument {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.docs[id]
}

func (d *mcpDocument) storeEvidence(item mcpEvidence) {
	d.mu.Lock()
	d.byID[item.id] = item
	d.mu.Unlock()
}

func (d *mcpDocument) getEvidence(id string) (mcpEvidence, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	item, ok := d.byID[id]
	return item, ok
}

func (s *mcpDocumentState) close() error {
	s.mu.Lock()
	documents := make([]*mcpDocument, 0, len(s.docs))
	for _, document := range s.docs {
		documents = append(documents, document)
	}
	s.docs = make(map[string]*mcpDocument)
	s.mu.Unlock()
	var err error
	for _, document := range documents {
		if document.viewer != nil {
			err = errors.Join(err, document.viewer.Close())
		}
	}
	return err
}

func optionalMCPString(args azdext.ToolArgs, key string) (string, error) {
	if !args.Has(key) {
		return "", nil
	}
	value, ok := args.Raw()[key].(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string", key)
	}
	return value, nil
}

func optionalMCPBool(args azdext.ToolArgs, key string) (bool, error) {
	if !args.Has(key) {
		return false, nil
	}
	flag, ok := args.Raw()[key].(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean", key)
	}
	return flag, nil
}

func safeMCPError(err error) string {
	return truncateMCPValue(strings.TrimSpace(analysis.SafeDiagnostic(err)))
}

func randomSessionID() string {
	return "cu-" + strings.ToLower(rand.Text())
}

func indexMCPEvidence(response json.RawMessage) ([]mcpEvidence, map[string]mcpEvidence) {
	var envelope struct {
		Result struct {
			Contents []struct {
				Fields     map[string]json.RawMessage `json:"fields"`
				Markdown   string                     `json:"markdown"`
				Paragraphs []struct {
					Content string `json:"content"`
				} `json:"paragraphs"`
				Tables []struct {
					Cells []struct {
						Content string `json:"content"`
					} `json:"cells"`
				} `json:"tables"`
			} `json:"contents"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &envelope) != nil {
		return nil, map[string]mcpEvidence{}
	}
	var evidence []mcpEvidence
	appendEvidence := func(item mcpEvidence) {
		if len(evidence) >= maxMCPEvidence {
			return
		}
		item.id = fmt.Sprintf("e%d", len(evidence)+1)
		if item.kind != "text" {
			item.value = truncateMCPValue(item.value)
		}
		evidence = append(evidence, item)
	}
	for contentIndex, content := range envelope.Result.Contents {
		root := fmt.Sprintf("/contents/%d", contentIndex)
		fieldNames := make([]string, 0, len(content.Fields))
		for name := range content.Fields {
			fieldNames = append(fieldNames, name)
		}
		sort.Strings(fieldNames)
		for _, name := range fieldNames {
			appendMCPFieldEvidence(&evidence, content.Fields[name], root+"/fields/"+escapeJSONPointer(name), name)
		}
		for index, paragraph := range content.Paragraphs {
			id := fmt.Sprintf("%s/paragraphs/%d", root, index)
			appendEvidence(mcpEvidence{
				kind: "paragraphs", label: fmt.Sprintf("Paragraph %d", index+1), location: id, value: paragraph.Content,
				viewerKind: "field", target: id,
			})
		}
		for tableIndex, table := range content.Tables {
			tableID := fmt.Sprintf("%s/tables/%d", root, tableIndex)
			appendEvidence(mcpEvidence{
				kind: "tables", label: fmt.Sprintf("Table %d", tableIndex+1), location: tableID,
				value: fmt.Sprintf("%d cells", len(table.Cells)), viewerKind: "field", target: tableID,
			})
			for cellIndex, cell := range table.Cells {
				cellID := fmt.Sprintf("%s/cells/%d", tableID, cellIndex)
				appendEvidence(mcpEvidence{
					kind: "tables", label: fmt.Sprintf("Table %d cell %d", tableIndex+1, cellIndex+1),
					location: cellID, value: cell.Content, viewerKind: "field", target: cellID,
				})
			}
		}
		if content.Markdown != "" {
			appendEvidence(mcpEvidence{
				kind: "text", label: "Markdown", location: root + "/markdown", value: content.Markdown,
				viewerKind: "markdown", target: content.Markdown,
			})
		}
	}
	byID := make(map[string]mcpEvidence, len(evidence))
	for _, item := range evidence {
		byID[item.id] = item
	}
	return evidence, byID
}

func appendMCPFieldEvidence(evidence *[]mcpEvidence, raw json.RawMessage, path, name string) {
	if len(*evidence) >= maxMCPEvidence {
		return
	}
	var object map[string]json.RawMessage
	if json.Unmarshal(raw, &object) != nil || object == nil {
		return
	}
	for _, key := range []string{
		"valueString", "valueNumber", "valueInteger", "valueBoolean", "valueDate", "valueTime",
		"valueCurrency", "valueCountryRegion", "valueAddress", "valuePhoneNumber", "valueSelectionMark",
		"valueSignature", "value",
	} {
		value, ok := object[key]
		if !ok || string(value) == "null" {
			continue
		}
		var decoded any
		if json.Unmarshal(value, &decoded) == nil {
			switch decoded.(type) {
			case map[string]any, []any:
				continue
			}
		}
		*evidence = append(*evidence, mcpEvidence{
			id: fmt.Sprintf("e%d", len(*evidence)+1), kind: "fields", label: name, location: path,
			value: truncateMCPValue(displayMCPValue(value)), viewerKind: "field", target: path,
		})
		break
	}
	if child, ok := object["valueObject"]; ok {
		var fields map[string]json.RawMessage
		if json.Unmarshal(child, &fields) == nil {
			names := make([]string, 0, len(fields))
			for key := range fields {
				names = append(names, key)
			}
			sort.Strings(names)
			for _, key := range names {
				appendMCPFieldEvidence(evidence, fields[key], path+"/valueObject/"+escapeJSONPointer(key), key)
			}
		}
	}
	if child, ok := object["valueArray"]; ok {
		var values []json.RawMessage
		if json.Unmarshal(child, &values) == nil {
			for index, value := range values {
				appendMCPFieldEvidence(evidence, value, fmt.Sprintf("%s/valueArray/%d", path, index), fmt.Sprintf("Item %d", index+1))
			}
		}
	}
}

func filterMCPEvidence(items []mcpEvidence, kind, search string) []mcpEvidence {
	if kind != "all" && kind != "fields" && kind != "paragraphs" && kind != "tables" && kind != "text" {
		return nil
	}
	var matches []mcpEvidence
	needle := strings.ToLower(search)
	for _, item := range items {
		if kind != "all" && item.kind != kind {
			continue
		}
		if item.kind == "text" && search == "" {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(item.label), needle) &&
			!strings.Contains(strings.ToLower(item.value), needle) {
			continue
		}
		matches = append(matches, item)
	}
	return matches
}

func mcpEvidenceValue(item mcpEvidence, search string) string {
	if item.kind != "text" || search == "" {
		return truncateMCPValue(item.value)
	}
	lowerValue, lowerSearch := strings.ToLower(item.value), strings.ToLower(search)
	position := strings.Index(lowerValue, lowerSearch)
	if position < 0 {
		return truncateMCPValue(item.value)
	}
	start := min(max(0, position-180), len(item.value))
	end := min(len(item.value), max(start, position+len(search)+320))
	for start > 0 && !isUTF8Boundary(item.value, start) {
		start--
	}
	for end < len(item.value) && !isUTF8Boundary(item.value, end) {
		end++
	}
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(item.value) {
		suffix = "…"
	}
	return prefix + item.value[start:end] + suffix
}

func isUTF8Boundary(value string, index int) bool {
	return index == 0 || index == len(value) || value[index]&0xc0 != 0x80
}

func displayMCPValue(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	return string(raw)
}

func truncateMCPValue(value string) string {
	const maxChars = 500
	runes := []rune(value)
	if len(runes) <= maxChars {
		return value
	}
	return string(runes[:maxChars]) + "…"
}

func escapeJSONPointer(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "~", "~0"), "/", "~1")
}
