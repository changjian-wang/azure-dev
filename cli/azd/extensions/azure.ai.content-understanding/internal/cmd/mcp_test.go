// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
)

func TestMCPInputStaysInsideCurrentWorkspace(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.Mkdir("documents", 0o700))
	require.NoError(t, os.WriteFile(filepath.Join("documents", "invoice.pdf"), []byte("%PDF-1.7\n"), 0o600))

	input, err := mcpInput(t.Context(), filepath.Join("documents", "invoice.pdf"))
	require.NoError(t, err)
	require.Equal(t, filepath.Join(root, "documents", "invoice.pdf"), input.Path)

	outside := filepath.Join(t.TempDir(), "outside.pdf")
	require.NoError(t, os.WriteFile(outside, []byte("%PDF-1.7\n"), 0o600))
	require.NoError(t, os.Symlink(outside, "documents/escape.pdf"))

	for _, path := range []string{"../outside.pdf", outside, "documents/escape.pdf"} {
		t.Run(path, func(t *testing.T) {
			_, err := mcpInput(t.Context(), path)
			require.Error(t, err)
		})
	}
}

func TestMCPIndexReturnsBoundedFieldAndDocumentEvidence(t *testing.T) {
	response := json.RawMessage(`{"result":{"contents":[{"fields":{"Total":{"type":"number","valueNumber":42},"Invoice":{"type":"object","valueObject":{"Number":{"type":"string","valueString":"INV-7"}}}},"paragraphs":[{"content":"Payment due on Friday"}],"tables":[{"cells":[{"content":"Subtotal"}]}],"markdown":"` +
		strings.Repeat("x", 700) + `Needle text near the end"}]}}`)
	evidence, byID := indexMCPEvidence(response)
	require.NotEmpty(t, evidence)
	require.Len(t, byID, len(evidence))

	fields := filterMCPEvidence(evidence, "fields", "inv-7")
	require.Len(t, fields, 1)
	require.Equal(t, "/contents/0/fields/Invoice/valueObject/Number", fields[0].location)
	require.Equal(t, "INV-7", fields[0].value)

	paragraphs := filterMCPEvidence(evidence, "paragraphs", "friday")
	require.Len(t, paragraphs, 1)
	require.Equal(t, "/contents/0/paragraphs/0", paragraphs[0].target)

	tables := filterMCPEvidence(evidence, "tables", "subtotal")
	require.Len(t, tables, 1)
	require.Equal(t, "/contents/0/tables/0/cells/0", tables[0].target)

	text := filterMCPEvidence(evidence, "text", "needle")
	require.Len(t, text, 1)
	require.Contains(t, mcpEvidenceValue(text[0], "needle"), "Needle text near the end")
	require.LessOrEqual(t, len([]rune(mcpEvidenceValue(text[0], "needle"))), 520)
}

func TestMCPInputRejectsUnsupportedSourceTypes(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.WriteFile("notes.txt", []byte("not a document"), 0o600))
	input, err := mcpInput(t.Context(), "notes.txt")
	require.NoError(t, err)
	require.Error(t, viewer.ValidateMCPSource(t.Context(), input))
}

func TestMCPOpenViewerReturnsLoopbackURLForBuiltInBrowser(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.WriteFile("invoice.pdf", []byte("%PDF-1.7\n"), 0o600))
	input, err := mcpInput(t.Context(), "invoice.pdf")
	require.NoError(t, err)
	session, err := viewer.Prepare(t.Context(), input, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close() })
	require.NoError(t, session.PublishMCP(t.Context(), json.RawMessage(`{"result":{"contents":[]}}`)))

	state := &mcpDocumentState{ctx: t.Context(), docs: map[string]*mcpDocument{}}
	state.add(&mcpDocument{id: "doc", viewer: session})
	call := func(arguments map[string]any) *mcp.CallToolResult {
		result, err := state.openViewer(context.Background(),
			azdext.ParseToolArgs(mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: arguments}}))
		require.NoError(t, err)
		return result
	}

	result := call(map[string]any{"session_id": "doc"})
	require.False(t, result.IsError)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(result.Content[0].(mcp.TextContent).Text), &body))
	require.Equal(t, session.MCPAddress(), body["viewer_url"])
	require.Regexp(t, `^http://127\.0\.0\.1:\d+/[A-Z2-7]{26}/$`, body["viewer_url"])
	require.Equal(t, "ready", body["viewer"])

	require.True(t, call(map[string]any{"session_id": "doc", "open_external": "yes"}).IsError)
	require.True(t, call(map[string]any{"session_id": "missing"}).IsError)
}

func TestMCPHighlightReportsTimeoutWhenViewerDoesNotAcknowledge(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	require.NoError(t, os.WriteFile("invoice.pdf", []byte("%PDF-1.7\n"), 0o600))
	input, err := mcpInput(t.Context(), "invoice.pdf")
	require.NoError(t, err)
	session, err := viewer.Prepare(t.Context(), input, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	require.NoError(t, session.PublishMCP(t.Context(), json.RawMessage(`{"result":{"contents":[]}}`)))

	document := &mcpDocument{
		id: "doc", viewer: session,
		evidence: []mcpEvidence{{id: "e1", viewerKind: "field", target: "/contents/0/fields/Amount"}},
		byID:     map[string]mcpEvidence{"e1": {id: "e1", viewerKind: "field", target: "/contents/0/fields/Amount"}},
	}
	state := &mcpDocumentState{docs: map[string]*mcpDocument{"doc": document}}
	callCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	result, err := state.highlightEvidence(callCtx, azdext.ParseToolArgs(
		mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
			"session_id": "doc", "evidence_id": "e1",
		}}},
	))
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.Contains(t, result.Content[0].(mcp.TextContent).Text, "did not acknowledge")
}
