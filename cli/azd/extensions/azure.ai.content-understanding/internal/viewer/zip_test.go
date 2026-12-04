// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type zipTestEntry struct{ name, body string }

func testZIP(t *testing.T, entries ...zipTestEntry) []byte {
	t.Helper()
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	for _, entry := range entries {
		stream, err := writer.Create(entry.name)
		require.NoError(t, err)
		_, err = io.WriteString(stream, entry.body)
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return archive.Bytes()
}

func TestViewerServesOnlyExactSupportedZIPMembers(t *testing.T) {
	const selected = "%PDF-1.7\nSelected document"
	const innerPDF = "%PDF-1.7\nNested document"
	const secondPDF = "%PDF-1.7\nOther nested document"
	const pngHeader = "\x89PNG\r\n\x1a\n"
	deep := testZIP(t, zipTestEntry{"report.pdf", "%PDF-1.7\nToo deep"})
	inner := testZIP(t,
		zipTestEntry{"report.pdf", innerPDF},
		zipTestEntry{"folder/report.pdf", secondPDF},
		zipTestEntry{"shadow.pdf", selected},
		zipTestEntry{"repeated.pdf", innerPDF},
		zipTestEntry{"repeated.pdf", secondPDF},
		zipTestEntry{"picture.png", pngHeader},
		zipTestEntry{"deep.zip", string(deep)},
	)
	archive := testZIP(t, []zipTestEntry{
		{"other/report.pdf", "%PDF-1.7\nNot selected"},
		{"folder/report.pdf", selected},
		{"space & percent/file %1.pdf", "%PDF-1.7\nEscaped name"},
		{"folder/nested.ZIP", string(inner)},
		{"folder/nested.ZIP/shadow.pdf", "%PDF-1.7\nAmbiguous nested path"},
		{"invalid.zip", "not an archive"},
		{"duplicate.pdf", selected},
		{"duplicate.pdf", selected},
		{"text.txt", "not a preview format"},
		{"unexpected.pdf", "not a PDF or image"},
		{"folder/picture.PNG", pngHeader},
	}...)
	result := json.RawMessage(`{"status":"Succeeded","result":{"apiVersion":"2027-01-01","contents":[
		{"path":"input1"},{"path":"input1/folder/report.pdf"},{"path":"input1/folder/nested.ZIP"},
		{"path":"input1/folder/nested.ZIP/report.pdf"},{"path":"input1/folder/nested.ZIP/folder/report.pdf"},
		{"path":"input1/folder/nested.ZIP/shadow.pdf"},{"path":"input1/folder/nested.ZIP/repeated.pdf"},
		{"path":"input1/folder/nested.ZIP/deep.zip/report.pdf"},{"path":"input1/folder/nested.ZIP/not-found.pdf"},
		{"path":"input1/folder/nested.ZIP/picture.png"},{"path":"input1/invalid.zip/report.pdf"},
		{"path":"input1/duplicate.pdf"},{"path":"input1/text.txt"},{"path":"input1/unexpected.pdf"},
		{"path":"input1/space & percent/file %1.pdf"},{"path":"input2/other/report.pdf"},{"path":"input1/missing.pdf"},
		{"path":"input1/folder/picture.PNG"}
	]}}`)
	input := localInput(t, "files.zip", archive)
	session, err := prepare(t.Context(), input, io.Discard, testAssets())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session.open = func(_ context.Context, address string, _ io.Writer) error {
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		response, body := viewerRequest(t, client, http.MethodGet, address+"session.json", nil)
		require.Equal(t, http.StatusOK, response.StatusCode)
		var data struct {
			Source         *string           `json:"source"`
			ContentSources map[string]string `json:"contentSources"`
			Result         json.RawMessage   `json:"result"`
			Warnings       []string          `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal(body, &data))
		assert.Nil(t, data.Source)
		assert.JSONEq(t, string(result), string(data.Result))
		assert.Len(t, data.ContentSources, 6)
		assert.Len(t, data.Warnings, 1)
		assert.Contains(t, strings.Join(data.Warnings, " "), "nested ZIP archives could not be indexed")
		for _, name := range []string{
			"folder/nested.ZIP", "folder/nested.ZIP/shadow.pdf", "folder/nested.ZIP/repeated.pdf",
			"folder/nested.ZIP/deep.zip/report.pdf", "folder/nested.ZIP/not-found.pdf", "folder/nested.ZIP/picture.png",
			"invalid.zip/report.pdf",
		} {
			assert.NotContains(t, data.ContentSources, "input1/"+name)
		}
		member := func(name string) string {
			t.Helper()
			source := data.ContentSources[name]
			require.True(t, strings.HasPrefix(source, "./archive-source/"))
			return address + strings.TrimPrefix(source, "./")
		}
		selectedURL := member("input1/folder/report.pdf")
		response, body = viewerRequest(t, client, http.MethodGet, selectedURL, nil)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, "application/pdf", response.Header.Get("Content-Type"))
		assert.Equal(t, selected, string(body))
		innerURL := member("input1/folder/nested.ZIP/report.pdf")
		assert.NotEqual(t, selectedURL, innerURL)
		response, body = viewerRequest(t, client, http.MethodGet, innerURL, nil)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, "application/pdf", response.Header.Get("Content-Type"))
		assert.Equal(t, innerPDF, string(body))
		response, body = viewerRequest(t, client, http.MethodGet, member("input1/folder/nested.ZIP/folder/report.pdf"), nil)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, secondPDF, string(body))
		response, body = viewerRequest(t, client, http.MethodGet, innerURL, map[string]string{"Range": "bytes=0-4"})
		assert.Equal(t, http.StatusPartialContent, response.StatusCode)
		assert.Equal(t, "%PDF-", string(body))
		response, body = viewerRequest(t, client, http.MethodGet, selectedURL, map[string]string{"Range": "bytes=0-4"})
		assert.Equal(t, http.StatusPartialContent, response.StatusCode)
		assert.Equal(t, "%PDF-", string(body))
		response, body = viewerRequest(t, client, http.MethodGet, member("input1/space & percent/file %1.pdf"), nil)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Contains(t, string(body), "Escaped name")
		response, _ = viewerRequest(t, client, http.MethodGet, member("input1/unexpected.pdf"), nil)
		assert.Equal(t, http.StatusUnsupportedMediaType, response.StatusCode)
		response, body = viewerRequest(t, client, http.MethodGet, member("input1/folder/picture.PNG"), nil)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.Equal(t, "image/png", response.Header.Get("Content-Type"))
		assert.Equal(t, pngHeader, string(body))
		response, _ = viewerRequest(t, client, http.MethodGet, address+"source/files.zip", nil)
		assert.Equal(t, http.StatusNotFound, response.StatusCode)
		cancel()
		return nil
	}
	require.ErrorIs(t, session.Show(ctx, result, nil), context.Canceled)
}

func TestZIPPreviewRejectsOversizeInputsBeforeReadingMembers(t *testing.T) {
	_, err := newZIPPreviews(t.Context(), bytes.NewReader(nil), maxZIPPreviewBytes+1, nil)
	require.ErrorIs(t, err, errZIPPreviewLimit)
	file := &zip.File{FileHeader: zip.FileHeader{Name: "oversize.pdf", UncompressedSize64: maxZIPPreviewBytes + 1}}
	assert.False(t, zipPreviewEligible(file))
}

func TestNestedZIPIndexSharesByteAndEntryBudgets(t *testing.T) {
	inner := testZIP(t, zipTestEntry{"report.pdf", "%PDF-1.7\nDocument"})
	outer := testZIP(t, zipTestEntry{"first.zip", string(inner)}, zipTestEntry{"second.zip", string(inner)})
	outerEntriesLeft := maxZIPEntries
	entries, err := indexZIP(bytes.NewReader(outer), int64(len(outer)), &outerEntriesLeft)
	require.NoError(t, err)
	for _, test := range []struct {
		name        string
		bytesLeft   uint64
		entriesLeft int
	}{
		{"expanded bytes", uint64(len(inner)), 2},
		{"entry count", 2 * uint64(len(inner)), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			members, err := indexNestedZIP(t.Context(), entries["first.zip"], &test.bytesLeft, &test.entriesLeft)
			require.NoError(t, err)
			require.Contains(t, members, "report.pdf")
			_, err = indexNestedZIP(t.Context(), entries["second.zip"], &test.bytesLeft, &test.entriesLeft)
			require.ErrorIs(t, err, errZIPPreviewLimit)
		})
	}
}
