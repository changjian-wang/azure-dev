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
	"strconv"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const viewerResponse = `{"status":"Succeeded","result":{"contents":[]},"future":9007199254740993}`

func testSession(t *testing.T, output io.Writer) *Session {
	t.Helper()
	input := localInput(t, "invoice with spaces.pdf", []byte("%PDF-1.7\nsource bytes"))
	session, err := prepare(t.Context(), input, output, testAssets())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	return session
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
