// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCUTimingCommandScopeAndOfflineSchema(t *testing.T) {
	root := NewRootCommand()
	for _, path := range []string{
		"analyze", "view", "analyzer list", "analyzer show", "analyzer create", "analyzer delete", "analyzer copy",
		"analyzer test", "analyzer schema create", "defaults show", "defaults set", "doctor",
		"infra _models", "infra _postprovision-v1",
	} {
		cmd, args, err := root.Find(strings.Fields(path))
		require.NoError(t, err)
		require.Empty(t, args)
		assert.NotNil(t, cmd.Flags().Lookup("time"), path)
	}
	for _, path := range []string{"config list", "env-var list", "version", "analyzer validate", "infra generate"} {
		cmd, args, err := root.Find(strings.Fields(path))
		require.NoError(t, err)
		require.Empty(t, args)
		assert.Nil(t, cmd.Flags().Lookup("time"), path)
	}
	t.Setenv("AZD_SERVER", "")
	t.Setenv("AZD_ACCESS_TOKEN", "")
	stdout, stderr, err := executeRoot(t, "analyzer", "schema", "create", "--from-template", "--time", "--output", "json")
	require.NoError(t, err)
	assert.True(t, json.Valid([]byte(stdout)))
	assert.Empty(t, stderr)
}

func TestCUTimingRoundsAndDoesNotColorRedirectedOutput(t *testing.T) {
	const call = 416 * time.Millisecond
	const polling = 5184 * time.Millisecond
	assert.Equal(t, "CU timing: analyze call=0.42s polling=5.18s total=5.60s",
		formatCUTiming(cuclient.Timing{Operation: "analyze", Call: call, Polling: polling, Polled: true}))
	assert.Equal(t, "CU timing: input 3: call=0.18s",
		formatCUTiming(cuclient.Timing{Input: 3, Call: 184 * time.Millisecond}))
	var redirected bytes.Buffer
	assert.Equal(t, "CU timing: call=0.18s", terminalActionColor(&redirected)("CU timing: call=0.18s"))
}

func TestViewShortcutServiceTiming(t *testing.T) {
	const endpoint = "https://timing.test"
	const completed = `{"id":"op1","status":"Succeeded","result":{"analyzerId":"prebuilt-image",` +
		`"apiVersion":"2025-11-01","contents":[{"kind":"document","markdown":"Example"}]}}`

	for _, test := range []struct {
		name       string
		command    string
		flags      []string
		saved      bool
		wantTiming bool
	}{
		{name: "view defaults to timing", command: "view", wantTiming: true},
		{name: "view explicitly enables timing", command: "view", flags: []string{"--time"}, wantTiming: true},
		{name: "view disables timing", command: "view", flags: []string{"--time=false"}},
		{name: "analyze remains opt-in", command: "analyze"},
		{name: "reopening a result makes no service call", command: "view", saved: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("NO_COLOR", "1")
			t.Setenv("AZD_CONFIG_DIR", testutil.TempDir(t))
			fixture := newAnalyzeFixture(t)
			client, err := cuclient.NewRESTTransportWithKeyCredential(
				endpoint, azcore.NewKeyCredential("synthetic-key"), &cuclient.TransportOptions{
					Transport: &http.Client{Transport: serviceHTTPTransport(func(request *http.Request) (*http.Response, error) {
						header := http.Header{"Content-Type": {"application/json"}}
						status, body := http.StatusOK, completed
						if request.Method == http.MethodPost {
							status, body = http.StatusAccepted, `{"id":"op1","status":"NotStarted"}`
							header.Set("Operation-Location", endpoint+"/contentunderstanding/analyzerResults/op1")
						} else {
							assert.Equal(t, http.MethodGet, request.Method)
						}
						return &http.Response{
							StatusCode: status, Header: header,
							Body: io.NopCloser(strings.NewReader(body)), Request: request,
						}, nil
					})},
				})
			require.NoError(t, err)
			fixture.client.call = client.Analyze

			input := filepath.Join(testutil.TempDir(t), "invoice.pdf")
			require.NoError(t, os.WriteFile(input, []byte("%PDF-1.7\n"), 0o600))
			output := input + ".result.json"
			if test.saved {
				require.NoError(t, os.WriteFile(output, []byte(completed), 0o600))
			}
			args := []string{input}
			if test.command == "analyze" {
				args = append(args, "--view", "--output", "json", "--output-file", output)
			}
			args = append(args, test.flags...)
			view := &fakeAnalyzeViewer{}
			stdout, stderr, err := fixture.executeNamedWithViewer(t.Context(), test.command, view.prepare, args...)
			require.NoError(t, err)
			assert.True(t, json.Valid([]byte(stdout)))
			assert.NotContains(t, stdout, "CU timing:")
			assert.Contains(t, stderr, "Viewer status.")
			if test.wantTiming {
				assert.Regexp(t, `(?m)^CU timing: analyze call=[0-9]+\.[0-9]{2}s `+
					`polling=[0-9]+\.[0-9]{2}s total=[0-9]+\.[0-9]{2}s$`, stderr)
			} else {
				assert.NotContains(t, stderr, "CU timing:")
			}
			if test.saved {
				assert.Zero(t, fixture.client.calls.Load())
				assert.Contains(t, stdout, `"status": "skipped"`)
			} else {
				assert.EqualValues(t, 1, fixture.client.calls.Load())
				assert.Contains(t, stdout, `"status": "succeeded"`)
			}
			// #nosec G304 -- Reads the result created in this test's private directory.
			body, err := os.ReadFile(output)
			require.NoError(t, err)
			assert.JSONEq(t, completed, string(body))
			assert.NotContains(t, string(body), "CU timing:")
		})
	}
}

func TestCUTimingReportsBatchItemsIndividuallyEvenWhenOneFails(t *testing.T) {
	startUserConfigHost(t, &userConfigServer{})
	t.Setenv("CU_API_KEY", "synthetic-timing-key")
	const endpoint = "https://timing.services.ai.azure.com"
	const completed = `{"id":"op2","status":"Succeeded","result":{"contents":[]}}`
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = serviceHTTPTransport(func(request *http.Request) (*http.Response, error) {
		assert.Equal(t, "timing.services.ai.azure.com", request.URL.Host)
		status, body := http.StatusOK, completed
		header := http.Header{"Content-Type": {"application/json"}}
		if request.Method == http.MethodPost {
			raw, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			switch string(raw) {
			case "input 1":
				status, body = http.StatusBadRequest, `{"error":{"code":"InvalidInput"}}`
			case "input 2":
				status, body = http.StatusAccepted, `{"id":"op2","status":"NotStarted"}`
				header.Set("Operation-Location", endpoint+"/contentunderstanding/analyzerResults/op2")
			default:
				t.Error("unexpected submission")
				status = http.StatusNotFound
			}
		} else {
			assert.Equal(t, "/contentunderstanding/analyzerResults/op2", request.URL.Path)
		}
		return &http.Response{
			StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: request,
		}, nil
	})
	inputDir, outputDir := testutil.TempDir(t), testutil.TempDir(t)
	first, second := filepath.Join(inputDir, "first.pdf"), filepath.Join(inputDir, "second.pdf")
	require.NoError(t, os.WriteFile(first, []byte("input 1"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("input 2"), 0o600))
	reportFile := filepath.Join(outputDir, "report.json")
	stdout, stderr, err := executeRoot(t, "analyze", first, second, "--endpoint", endpoint, "--time",
		"--output", "json", "--output-dir", outputDir, "--report-file", reportFile)
	require.ErrorContains(t, err, "1 analysis input(s) failed")
	assert.Empty(t, stdout)
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	require.Len(t, lines, 2)
	const seconds = `[0-9]+\.[0-9]{2}s`
	assert.Regexp(t, `^CU timing: input 1: call=`+seconds+`$`, lines[0])
	assert.Regexp(t, `^CU timing: input 2: analyze call=`+seconds+` polling=`+seconds+` total=`+seconds+`$`, lines[1])
	// #nosec G304 -- Both output paths are confined to the test's private directory.
	saved, err := os.ReadFile(filepath.Join(outputDir, "second.pdf.result.json"))
	require.NoError(t, err)
	assert.JSONEq(t, completed, string(saved))
	report, err := os.ReadFile(reportFile) // #nosec G304 -- Reads the report in the test's private directory.
	require.NoError(t, err)
	assert.NotContains(t, string(report), "timing")
	assert.Contains(t, string(report), `"schema": "cu-cli/analyze-report/v1"`)
}
