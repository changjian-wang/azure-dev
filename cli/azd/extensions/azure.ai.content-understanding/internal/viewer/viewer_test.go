// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	viewerstatic "azure.ai.content-understanding/cu-viewer-static"
	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const viewerResponse = `{"status":"Succeeded","result":{"contents":[]},"future":9007199254740993}`

func TestMCPViewerKeepsControlSessionScopedAndSameOrigin(t *testing.T) {
	input := localInput(t, "invoice.pdf", []byte("%PDF-1.7\nsynthetic"))
	session, err := prepare(t.Context(), input, io.Discard, viewerstatic.Files)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, session.PublishMCP(ctx, json.RawMessage(viewerResponse)))
	response, body := viewerRequest(t, http.DefaultClient, http.MethodGet, session.MCPAddress(), nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Contains(t, string(body), `mcp-control-bridge.js`)
	response, body = viewerRequest(t, http.DefaultClient, http.MethodGet,
		session.MCPAddress()+"assets/mcp-control-bridge.js", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Contains(t, string(body), `client_id`)
	assert.Contains(t, string(body), `pathname += "/ack"`)
	base, err := url.Parse(session.MCPAddress())
	require.NoError(t, err)
	controlURL, err := url.JoinPath(session.MCPAddress(), "mcp-control")
	require.NoError(t, err)

	highlightCtx, stopHighlight := context.WithCancel(ctx)
	highlightDone := make(chan error, 1)
	go func() {
		highlightDone <- session.HighlightMCP(highlightCtx, "field", "/contents/0/fields/Amount")
	}()

	commands := make([]MCPControlCommand, 2)
	for index, clientID := range []string{"viewer-tab-client-0001", "viewer-tab-client-0002"} {
		requestURL, err := url.Parse(controlURL)
		require.NoError(t, err)
		query := requestURL.Query()
		query.Set("client_id", clientID)
		query.Set("after", "0")
		requestURL.RawQuery = query.Encode()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
		require.NoError(t, err)
		request.Header.Set("Origin", base.Scheme+"://"+base.Host)
		response, err = http.DefaultClient.Do(request)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.NoError(t, json.NewDecoder(response.Body).Decode(&commands[index]))
		require.NoError(t, response.Body.Close())
	}
	require.Equal(t, commands[0], commands[1], "each open Viewer tab should receive the command")
	require.Equal(t, MCPControlCommand{
		Sequence: 1, Kind: "field", Target: "/contents/0/fields/Amount",
	}, commands[0])

	ackURL, err := url.JoinPath(controlURL, "ack")
	require.NoError(t, err)
	ackRequestURL, err := url.Parse(ackURL)
	require.NoError(t, err)
	query := ackRequestURL.Query()
	query.Set("client_id", "viewer-tab-client-0001")
	ackRequestURL.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, ackRequestURL.String(),
		strings.NewReader(`{"sequence":1}`))
	require.NoError(t, err)
	request.Header.Set("Origin", base.Scheme+"://"+base.Host)
	request.Header.Set("Content-Type", "application/json")
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, response.StatusCode)
	require.NoError(t, response.Body.Close())
	require.NoError(t, <-highlightDone)
	stopHighlight()

	timeoutCtx, stopTimeout := context.WithTimeout(ctx, 50*time.Millisecond)
	defer stopTimeout()
	require.ErrorIs(t,
		session.HighlightMCP(timeoutCtx, "field", "/contents/0/fields/AmountDue"),
		context.DeadlineExceeded)
	requestURL, err := url.Parse(controlURL)
	require.NoError(t, err)
	query = requestURL.Query()
	query.Set("client_id", "viewer-tab-client-0002")
	query.Set("after", "1")
	requestURL.RawQuery = query.Encode()
	request, err = http.NewRequestWithContext(ctx, http.MethodGet, requestURL.String(), nil)
	require.NoError(t, err)
	request.Header.Set("Origin", base.Scheme+"://"+base.Host)
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, response.StatusCode)
	var replayed MCPControlCommand
	require.NoError(t, json.NewDecoder(response.Body).Decode(&replayed))
	require.NoError(t, response.Body.Close())
	require.Equal(t, MCPControlCommand{
		Sequence: 2, Kind: "field", Target: "/contents/0/fields/AmountDue",
	}, replayed, "a reconnecting tab should receive an unacknowledged command")

	request, err = http.NewRequestWithContext(ctx, http.MethodGet, controlURL+"?client_id=viewer-tab-client-0001&after=2", nil)
	require.NoError(t, err)
	request.Header.Set("Origin", "https://attacker.example")
	response, err = http.DefaultClient.Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusForbidden, response.StatusCode)
}

func TestBatchViewerKeepsDocumentsAndFailuresSeparate(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	first := localInput(t, "same.pdf", []byte("%PDF-1.7\nfirst document"))
	second := localInput(t, "same.pdf", []byte("%PDF-1.7\nsecond document"))
	third := localInput(t, "damaged.pdf", []byte("%PDF-1.7"))
	preferences := &markdownPreferencesStore{path: filepath.Join(t.TempDir(), "config.json")}
	batch, err := prepareBatch(t.Context(), []analysis.Input{first, second, third}, io.Discard, testAssets(), preferences)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, batch.Close()) })
	const body1 = `{"status":"Succeeded","result":{"apiVersion":"2027-01-01","analyzerId":"prebuilt-invoice",` +
		`"contents":[{"kind":"document","sample":"first"}]}}`
	const body2 = `{"status":"Succeeded","result":{"apiVersion":"2027-01-01","analyzerId":"prebuilt-layout",` +
		`"contents":[{"kind":"document","sample":"second"}]}}`
	results := t.TempDir()
	path1 := filepath.Join(results, "1.json")
	path2 := filepath.Join(results, "2.json")
	path3 := filepath.Join(results, "3.json")
	require.NoError(t, os.WriteFile(path1, []byte(body1), 0o600))
	require.NoError(t, os.WriteFile(path2, []byte(body2), 0o600))
	require.NoError(t, os.WriteFile(path3, []byte(`{"status":"Failed"}`), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	batch.open = func(_ context.Context, address string, _ io.Writer) error {
		client := &http.Client{Timeout: 5 * time.Second}
		response, body := viewerRequest(t, client, http.MethodGet, address+"session.json", nil)
		require.Equal(t, http.StatusOK, response.StatusCode)
		require.NotContains(t, string(body), `"sample"`)
		var index struct {
			Files    []batchEntry
			ThemeURL string
		}
		require.NoError(t, json.Unmarshal(body, &index))
		require.Equal(t, "./theme", index.ThemeURL)
		themeURL, err := url.JoinPath(address, index.ThemeURL)
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(ctx, http.MethodPut, themeURL, strings.NewReader(`"dark"`))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		themeResponse, err := client.Do(request)
		require.NoError(t, err)
		require.NoError(t, themeResponse.Body.Close())
		assert.Equal(t, http.StatusNoContent, themeResponse.StatusCode)
		response, body = viewerRequest(t, client, http.MethodGet, address+"documents/2/theme", nil)
		assert.Equal(t, http.StatusOK, response.StatusCode)
		assert.JSONEq(t, `"dark"`, string(body))
		require.Len(t, index.Files, 3)
		assert.Equal(t, "ready", index.Files[0].Status)
		assert.Equal(t, "reused", index.Files[1].Status)
		assert.Equal(t, "same.pdf", index.Files[0].Name)
		assert.Equal(t, "same.pdf", index.Files[1].Name)
		assert.NotEqual(t, index.Files[0].Directory, index.Files[1].Directory)
		assert.Equal(t, "unavailable", index.Files[2].Status)
		assert.Contains(t, index.Files[2].Message, "not a complete successful analysis")
		for i, want := range []struct{ result, source string }{{body1, "first document"}, {body2, "second document"}} {
			document := address + "documents/" + strconv.Itoa(i+1) + "/"
			response, body = viewerRequest(t, client, http.MethodGet, document+"session.json", nil)
			require.Equal(t, http.StatusOK, response.StatusCode)
			var detail documentSession
			require.NoError(t, json.Unmarshal(body, &detail))
			require.NotNil(t, detail.Source)
			assert.JSONEq(t, want.result, string(detail.Result))
			response, body = viewerRequest(t, client, http.MethodGet, document+strings.TrimPrefix(*detail.Source, "./"), nil)
			assert.Equal(t, http.StatusOK, response.StatusCode)
			assert.Equal(t, "%PDF-1.7\n"+want.source, string(body))
		}
		response, _ = viewerRequest(t, client, http.MethodGet, address+"documents/3/session.json", nil)
		assert.Equal(t, http.StatusNotFound, response.StatusCode)
		require.NoError(t, os.WriteFile(path1, []byte(body2), 0o600))
		response, _ = viewerRequest(t, client, http.MethodGet, address+"documents/1/session.json", nil)
		assert.Equal(t, http.StatusGone, response.StatusCode)
		cancel()
		return nil
	}
	require.ErrorIs(t, batch.ShowBatch(ctx, []BatchResult{
		{Path: path1, Analyzer: "prebuilt-invoice"},
		{Path: path2, Reused: true},
		{Path: path3, Reused: true},
	}, nil), context.Canceled)
}

func TestFileAnalysisPreviewsSourcesAndRejectsRepeatedSubmissions(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	inputs := []analysis.Input{
		localInput(t, "saved.pdf", []byte("%PDF-1.7\nsaved")),
		localInput(t, "first.pdf", []byte("%PDF-1.7\nfirst")),
		localInput(t, "next.pdf", []byte("%PDF-1.7\nnext")),
		localInput(t, "other.png", []byte{137, 80, 78, 71, 13, 10, 26, 10}),
	}
	batch, err := prepareBatch(ctx, inputs, io.Discard, testAssets(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, batch.Close()) })
	dir := t.TempDir()
	plan := analysis.Plan{Existing: "skip"}
	for i, input := range inputs {
		plan.Outputs = append(plan.Outputs,
			analysis.Output{Input: input, Path: new(filepath.Join(dir, strconv.Itoa(i)+".json")), Skipped: i == 0})
	}
	const saved = `{"status":"Succeeded","result":{"apiVersion":"2027-01-01",` +
		`"analyzerId":"custom","contents":[{"kind":"document"}]}}`
	require.NoError(t, os.WriteFile(*plan.Outputs[0].Path, []byte(saved), 0o600))

	opened, started := make(chan string, 1), make(chan analysis.SelectedInput, len(inputs))
	allowFinish, published := make(chan struct{}), make(chan struct{}, 1)
	batch.open = func(_ context.Context, address string, _ io.Writer) error {
		opened <- address
		return nil
	}
	done := make(chan error, 1)
	go func() {
		done <- batch.ShowFileAnalysis(ctx, plan, AnalyzerCatalog{
			Versions: []string{cuclient.DefaultAPIVersion}, DefaultVersion: cuclient.DefaultAPIVersion,
			List: func(_ context.Context, version string) (string, []string, error) {
				return version, []string{"custom", "prebuilt-layout"}, nil
			},
		}, nil,
			func(ctx context.Context, selected <-chan analysis.SelectedInput, publish func(int, BatchResult)) error {
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case job, ok := <-selected:
						if !ok {
							return nil
						}
						started <- job
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-allowFinish:
						}
						path := *plan.Outputs[job.Index].Path
						if err := os.WriteFile(path, []byte(saved), 0o600); err != nil {
							return err
						}
						publish(job.Index, BatchResult{Path: path, Analyzer: job.Analyzer})
						published <- struct{}{}
					}
				}
			})
	}()
	var address string
	select {
	case address = <-opened:
	case err := <-done:
		t.Fatalf("Viewer stopped before opening: %v", err)
	case <-ctx.Done():
		t.Fatal("Viewer did not open")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	loadFiles := func() []batchEntry {
		t.Helper()
		response, body := viewerRequest(t, client, http.MethodGet, address+"session.json", nil)
		require.Equal(t, http.StatusOK, response.StatusCode)
		assert.NotContains(t, string(body), `"suggestedAnalyzer":`)
		var index struct{ Files []batchEntry }
		require.NoError(t, json.Unmarshal(body, &index))
		require.Len(t, index.Files, len(inputs))
		return index.Files
	}
	post := func(file, analyzer, origin string, expected int) {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, address+"documents/"+file+"/analyze",
			strings.NewReader(strconv.Quote(analyzer)))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", origin)
		response, err := client.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, expected, response.StatusCode)
	}
	files := loadFiles()
	require.Equal(t, "reused", files[0].Status)
	assert.Equal(t, "2027-01-01", files[0].APIVersion)
	require.Equal(t, "pending", files[1].Status)
	require.Equal(t, "pending", files[2].Status)
	assert.Empty(t, files[0].PreviewURL)
	assert.Equal(t, "./source/first.pdf", files[1].PreviewURL)
	assert.Equal(t, "./source/other.png", files[3].PreviewURL)
	response, _ := viewerRequest(t, client, http.MethodGet, address+"documents/2/session.json", nil)
	assert.Equal(t, http.StatusNotFound, response.StatusCode)
	response, source := viewerRequest(t, client, http.MethodGet, address+"documents/2/source/first.pdf",
		map[string]string{"Range": "bytes=0-4"})
	require.Equal(t, http.StatusPartialContent, response.StatusCode)
	assert.Equal(t, "%PDF-", string(source))
	response, source = viewerRequest(t, client, http.MethodGet, address+"documents/4/source/other.png", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, "image/png", response.Header.Get("Content-Type"))
	assert.Equal(t, []byte{137, 80, 78, 71, 13, 10, 26, 10}, source)
	assert.Empty(t, started, "viewing pending files does not schedule analysis")
	response, _ = viewerRequest(t, client, http.MethodGet, address+"analyzers?api-version=2026-06-01-preview", nil)
	assert.Equal(t, http.StatusBadRequest, response.StatusCode, "an explicit version is locked")
	response, _ = viewerRequest(t, client, http.MethodGet, address+"analyzers", nil)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	post("1", "custom", "", http.StatusConflict)
	post("2", "unlisted", "", http.StatusBadRequest)
	post("2", "custom", "https://unrelated.example", http.StatusForbidden)
	post("2", "custom", "", http.StatusAccepted)
	post("2", "prebuilt-layout", "", http.StatusConflict)
	select {
	case job := <-started:
		assert.Equal(t, analysis.SelectedInput{Index: 1, Analyzer: "custom", APIVersion: cuclient.DefaultAPIVersion}, job)
	case <-ctx.Done():
		t.Fatal("the selected job was not received")
	}
	assert.Equal(t, "analyzing", loadFiles()[1].Status)
	close(allowFinish)
	select {
	case <-published:
	case <-ctx.Done():
		t.Fatal("the selected result was not published")
	}
	files = loadFiles()
	assert.Equal(t, "ready", files[1].Status)
	assert.Equal(t, "pending", files[2].Status)
	assert.Equal(t, "pending", files[3].Status)
	post("2", "custom", "", http.StatusConflict)
	require.NoError(t, os.WriteFile(*plan.Outputs[2].Path, []byte(saved), 0o600))
	post("3", "custom", "", http.StatusConflict)
	assert.Contains(t, loadFiles()[2].Message, "A result now exists")
	response, _ = viewerRequest(t, client, http.MethodGet, address+"documents/2/session.json", nil)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Empty(t, started, "rejected requests do not enqueue additional analysis")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

func testSession(t *testing.T, output io.Writer) *Session {
	t.Helper()
	input := localInput(t, "invoice with spaces.pdf", []byte("%PDF-1.7\nsource bytes"))
	session, err := prepare(t.Context(), input, output, testAssets())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
}

type viewerStatusChannel chan string

func (status viewerStatusChannel) Write(body []byte) (int, error) {
	status <- string(body)
	return len(body), nil
}

func TestViewerHandoffPublishesReadyURLWithoutOpeningBrowser(t *testing.T) {
	status := make(viewerStatusChannel, 2)
	session := testSession(t, status)
	session.SkipBrowserLaunch()
	session.open = func(context.Context, string, io.Writer) error {
		return errors.New("unexpected system browser launch")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- session.Show(ctx, json.RawMessage(viewerResponse), nil) }()
	select {
	case line := <-status:
		assert.Equal(t, "CU Viewer: "+session.address+"\nPress Ctrl+C to stop the local viewer.\n", line)
	case err := <-done:
		t.Fatalf("Viewer stopped before publishing its URL: %v", err)
	case <-ctx.Done():
		t.Fatal("Viewer did not publish its URL")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, _ := viewerRequest(t, client, http.MethodGet, session.address, nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	response, body := viewerRequest(t, client, http.MethodGet, session.address+"session.json", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Contains(t, string(body), `"result":`+viewerResponse)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	_, err := client.Get(session.address)
	require.Error(t, err, "cancellation releases the local listener")
}

func viewerRequest(
	t *testing.T, client *http.Client, method, address string, headers map[string]string,
) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, address, nil)
	require.NoError(t, err)
	for name, value := range headers {
		if name == "Host" {
			request.Host = value
		} else {
			request.Header.Set(name, value)
		}
	}
	response, err := client.Do(request)
	require.NoError(t, err)
	body, err := io.ReadAll(response.Body)
	require.NoError(t, errors.Join(err, response.Body.Close()))
	return response, body
}

func TestViewerServesResultsWithoutSourcePreview(t *testing.T) {
	for _, sample := range []struct{ name, header string }{
		{"files.zip", "PK\x03\x04%PDF-1.7\n"},
		{"notes.txt", "Example text"},
	} {
		t.Run(sample.name, func(t *testing.T) {
			var output bytes.Buffer
			input := localInput(t, sample.name, []byte(sample.header))
			session, err := prepare(t.Context(), input, &output, testAssets())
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
				if sample.name == "files.zip" {
					assert.Contains(t, string(body), `"source":null`)
					assert.Contains(t, string(body), "ZIP member index is invalid")
					assert.NotContains(t, string(body), `"contentSources"`)
				} else {
					assert.JSONEq(t, `{"source":null,"name":"`+sample.name+`","result":`+viewerResponse+`}`, string(body))
				}
				response, _ = viewerRequest(t, client, http.MethodGet, address+"source/"+sample.name, nil)
				assert.Equal(t, http.StatusNotFound, response.StatusCode)
				cancel()
				return nil
			}
			require.ErrorIs(t, session.Show(ctx, json.RawMessage(viewerResponse), nil), context.Canceled)
			assert.Contains(t, output.String(), "Warning:")
			assert.Contains(t, output.String(), "Analysis results are still available.")
			assert.Contains(t, output.String(), "CU Viewer:")
		})
	}
}

func TestViewerSessionServesOnlyItsResourcesAndStops(t *testing.T) {
	var output bytes.Buffer
	session := testSession(t, &output)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opened := make(chan string, 1)
	session.open = func(_ context.Context, address string, _ io.Writer) error {
		opened <- address
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- session.Show(ctx, json.RawMessage(viewerResponse), nil) }()
	var address string
	select {
	case address = <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the viewer did not become ready")
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, body := viewerRequest(t, client, http.MethodGet, address, nil)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Contains(t, string(body), `<div id="root"></div>`)
	assert.Equal(t, "no-store", response.Header.Get("Cache-Control"))
	assert.Contains(t, response.Header.Get("Content-Security-Policy"), "'wasm-unsafe-eval'")

	response, body = viewerRequest(t, client, http.MethodGet, address+"session.json", nil)
	require.Equal(t, http.StatusOK, response.StatusCode)
	var document struct {
		Source string          `json:"source"`
		Name   string          `json:"name"`
		Result json.RawMessage `json:"result"`
	}
	require.NoError(t, json.Unmarshal(body, &document))
	assert.Equal(t, "invoice with spaces.pdf", document.Name)
	assert.JSONEq(t, viewerResponse, string(document.Result))
	assert.Contains(t, string(document.Result), "9007199254740993")
	assert.NotContains(t, string(body), session.source.Name())
	base, err := url.Parse(address)
	require.NoError(t, err)
	source, err := base.Parse(document.Source)
	require.NoError(t, err)
	assert.Equal(t, base.Host, source.Host)
	assert.True(t, strings.HasPrefix(source.Path, base.Path))
	response, body = viewerRequest(t, client, http.MethodGet, source.String(), nil)
	assert.Equal(t, "application/pdf", response.Header.Get("Content-Type"))
	assert.Equal(t, "%PDF-1.7\nsource bytes", string(body))
	response, body = viewerRequest(t, client, http.MethodGet, source.String(), map[string]string{"Range": "bytes=0-4"})
	assert.Equal(t, http.StatusPartialContent, response.StatusCode)
	assert.Equal(t, "%PDF-", string(body))
	response, body = viewerRequest(t, client, http.MethodHead, source.String(), nil)
	assert.Equal(t, http.StatusOK, response.StatusCode)
	assert.Equal(t, "21", response.Header.Get("Content-Length"))
	assert.Empty(t, body)

	require.NoError(t, fs.WalkDir(session.assets, ".", func(name string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasSuffix(name, ".wasm") {
			response, _ := viewerRequest(t, client, http.MethodGet, address+name, nil)
			assert.Equal(t, http.StatusOK, response.StatusCode)
			assert.Equal(t, "application/wasm", response.Header.Get("Content-Type"))
		}
		return nil
	}))
	for _, path := range []string{"assets/", "assets", "../outside", "%2e%2e/outside",
		"source/another.pdf", "missing", "embed.go", "README.md"} {
		response, body := viewerRequest(t, client, http.MethodGet, address+path, nil)
		assert.Equal(t, http.StatusNotFound, response.StatusCode, path)
		assert.NotContains(t, string(body), "source bytes")
	}

	for _, headers := range []map[string]string{
		{"Host": "untrusted.example"},
		{"Origin": "https://untrusted.example"},
		{"Sec-Fetch-Site": "cross-site"},
		{"Sec-Fetch-Site": "same-site"},
	} {
		response, _ := viewerRequest(t, client, http.MethodGet, address+"session.json", headers)
		assert.Equal(t, http.StatusForbidden, response.StatusCode)
	}
	response, _ = viewerRequest(t, client, http.MethodGet, address+"session.json",
		map[string]string{"Origin": "http://" + base.Host, "Sec-Fetch-Site": "same-origin"})
	assert.Equal(t, http.StatusOK, response.StatusCode)
	response, _ = viewerRequest(t, client, http.MethodPost, address+"session.json", nil)
	assert.Equal(t, http.StatusMethodNotAllowed, response.StatusCode)
	assert.Equal(t, "GET, HEAD", response.Header.Get("Allow"))

	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(10 * time.Second):
		t.Fatal("the viewer did not stop after cancellation")
	}
	assert.Contains(t, output.String(), address)
	assert.Contains(t, output.String(), "Ctrl+C")
	_, err = client.Get(address)
	require.Error(t, err)
	_, err = session.source.Stat()
	require.Error(t, err)
	require.NoError(t, session.Close())
}

func TestAnalyzerDefinitionIsFetchedOnlyFromItsSessionAndContent(t *testing.T) {
	var output bytes.Buffer
	session := testSession(t, &output)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const raw = `{"status":"Succeeded","result":{"apiVersion":"2027-01-01","analyzerId":"saved-analyzer","contents":[` +
		`{"kind":"document"},{"kind":"document","analyzerId":"member-analyzer"},{"kind":"document","analyzerId":"removed-analyzer"}]}}`
	const definition = `{"description":"Complete analyzer definition","fieldSchema":{"fields":{}},"number":9007199254740993}`
	calls := make(chan analyzerDefinitionTarget, 10)
	session.SetAnalyzerDefinitionLoader("default-analyzer", "2025-11-01",
		func(ctx context.Context, id, version string) (json.RawMessage, error) {
			calls <- analyzerDefinitionTarget{id: id, version: version}
			if _, ok := ctx.Deadline(); !ok {
				return nil, errors.New("the analyzer lookup has no deadline")
			}
			if id == "removed-analyzer" {
				return nil, &cuclient.Error{Kind: cuclient.ErrorNotFound, StatusCode: http.StatusNotFound,
					Message: "https://private-user:private-password@host.example/analyzers?sig=private-signature"}
			}
			return json.RawMessage(definition), nil
		})
	session.open = func(_ context.Context, address string, _ io.Writer) error {
		transport := &http.Transport{}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
		response, body := viewerRequest(t, client, http.MethodGet, address+"session.json", nil)
		require.Equal(t, http.StatusOK, response.StatusCode)
		assert.Contains(t, string(body), `"schemaUrl":"./schema/"`)
		for _, request := range []struct {
			method, path string
			headers      map[string]string
			status       int
		}{
			{http.MethodHead, "schema/0", nil, http.StatusMethodNotAllowed},
			{http.MethodPost, "schema/1", nil, http.StatusMethodNotAllowed},
			{http.MethodGet, "schema/9", nil, http.StatusNotFound},
			{http.MethodGet, "schema/0?analyzer=override", nil, http.StatusNotFound},
			{http.MethodGet, "schema/1", map[string]string{"Origin": "https://untrusted.example"}, http.StatusForbidden},
		} {
			response, _ = viewerRequest(t, client, request.method, address+request.path, request.headers)
			assert.Equal(t, request.status, response.StatusCode, request.path)
		}
		require.Empty(t, calls)
		for index, id := range []string{"saved-analyzer", "member-analyzer"} {
			response, body = viewerRequest(t, client, http.MethodGet, address+"schema/"+strconv.Itoa(index), nil)
			require.Equal(t, http.StatusOK, response.StatusCode)
			assert.Equal(t, "application/json; charset=utf-8", response.Header.Get("Content-Type"))
			assert.Equal(t, "no-store", response.Header.Get("Cache-Control"))
			assert.Equal(t, definition, string(body))
			require.Len(t, calls, 1)
			assert.Equal(t, analyzerDefinitionTarget{id, "2027-01-01"}, <-calls)
		}
		response, body = viewerRequest(t, client, http.MethodGet, address+"schema/2", nil)
		assert.Equal(t, http.StatusNotFound, response.StatusCode)
		assert.Contains(t, string(body), "configured CU resource")
		assert.NotContains(t, string(body), "private-")
		cancel()
		return nil
	}
	require.ErrorIs(t, session.Show(ctx, json.RawMessage(raw), nil), context.Canceled)
	assert.NotContains(t, output.String(), "private-")
}

type unreadableAssets struct{}

func (unreadableAssets) Open(string) (fs.File, error) {
	return nil, fs.ErrPermission
}

func TestStaticResourceReadFailureIsExplicit(t *testing.T) {
	var output bytes.Buffer
	session := testSession(t, &output)
	session.assets = unreadableAssets{}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, session.address+"assets/main.js", nil)
	require.NoError(t, err)
	response := httptest.NewRecorder()
	session.ServeHTTP(response, request)
	assert.Equal(t, http.StatusInternalServerError, response.Code)
	assert.Contains(t, response.Body.String(), "could not be read")
	assert.Contains(t, output.String(), "could not be read")
}

type brokenViewerWriter struct{}

func (brokenViewerWriter) Write([]byte) (int, error) {
	return 0, errors.New("private writer failure")
}

func TestViewerFailuresAreExplicitAndReleaseResources(t *testing.T) {
	for _, mode := range []string{"browser", "writer", "listener"} {
		t.Run(mode, func(t *testing.T) {
			var output bytes.Buffer
			session := testSession(t, &output)
			session.open = func(context.Context, string, io.Writer) error { return nil }
			want := exterrors.CodeViewerServeFailed
			switch mode {
			case "browser":
				want = exterrors.CodeViewerBrowserFailed
				session.open = func(context.Context, string, io.Writer) error {
					return errors.New("https://private-user:private-pass@host/path?sig=private-sig#private-fragment")
				}
			case "writer":
				want = exterrors.CodeViewerOutputFailed
				session.output = brokenViewerWriter{}
			case "listener":
				require.NoError(t, session.listener.Close())
			}
			err := session.Show(t.Context(), json.RawMessage(viewerResponse), nil)
			local, ok := errors.AsType[*azdext.LocalError](err)
			require.True(t, ok)
			assert.Equal(t, want, local.Code)
			assert.NotContains(t, err.Error(), "private")
			assert.NotContains(t, output.String(), "private")
			assert.Empty(t, output.String())
			_, err = session.source.Stat()
			require.Error(t, err)
		})
	}
}

func TestViewerRejectsInvalidResultsAndChangedSources(t *testing.T) {
	for _, result := range []string{"", "{", "null", "[]"} {
		session := testSession(t, io.Discard)
		called := false
		session.open = func(context.Context, string, io.Writer) error { called = true; return nil }
		err := session.Show(t.Context(), json.RawMessage(result), nil)
		require.Error(t, err)
		assert.False(t, called)
	}
	session := testSession(t, io.Discard)
	require.NoError(t, os.WriteFile(session.source.Name(), []byte("changed"), 0o600))
	err := session.Show(t.Context(), json.RawMessage(viewerResponse), nil)
	require.Error(t, err)
	local, ok := errors.AsType[*azdext.LocalError](err)
	require.True(t, ok)
	assert.Equal(t, exterrors.CodeViewerSourceInvalid, local.Code)
}
