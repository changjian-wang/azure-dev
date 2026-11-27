// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/testutil"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAnalyzeViewer struct {
	prepares, shows, closes       int
	input                         analysis.Input
	response                      json.RawMessage
	fieldOrders                   viewer.FieldOrderStore
	writer                        io.Writer
	prepareErr, showErr, closeErr error
	onShow                        func()
}

func (v *fakeAnalyzeViewer) prepare(
	_ context.Context, input analysis.Input, writer io.Writer,
) (analyzeViewer, error) {
	v.prepares++
	v.input, v.writer = input, writer
	if v.prepareErr != nil {
		return nil, v.prepareErr
	}
	return v, nil
}

func (v *fakeAnalyzeViewer) Show(_ context.Context, response json.RawMessage, fieldOrders viewer.FieldOrderStore) error {
	v.shows++
	v.response = bytes.Clone(response)
	v.fieldOrders = fieldOrders
	if v.onShow != nil {
		v.onShow()
	}
	if v.showErr != nil {
		return v.showErr
	}
	_, err := fmt.Fprintln(v.writer, "Viewer status.")
	return err
}

func (v *fakeAnalyzeViewer) ValidateSavedSource(ctx context.Context, expected [sha256.Size]byte) error {
	file, err := v.input.Open()
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	if err := errors.Join(err, file.Close(), ctx.Err()); err != nil {
		return err
	}
	if !bytes.Equal(hash.Sum(nil), expected[:]) {
		return commandError(exterrors.CodeViewerSourceInvalid, "The source does not match --source-sha256.",
			"Select the unchanged original source.")
	}
	return nil
}

func (v *fakeAnalyzeViewer) Close() error {
	v.closes++
	return v.closeErr
}

func (f *analyzeFixture) executeWithViewer(
	ctx context.Context, openViewer viewerFactory, args ...string,
) (string, string, error) {
	root := f.rootWithViewer(openViewer)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"analyze"}, args...))
	err := root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func TestViewOpensUnchangedSavedResponseWithoutService(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", testutil.TempDir(t))
	fixture := newAnalyzeFixture(t)
	view := &fakeAnalyzeViewer{}
	pdf := []byte("%PDF-1.7\n")
	result := []byte(`{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2026-06-01-preview",` +
		`"contents":[{"kind":"document","confidentValue":9007199254740993}]}}` + "\n")
	sourcePath := schemaFile(t, string(pdf))
	resultPath := schemaFile(t, string(result))
	root := fixture.rootWithViewer(view.prepare)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{"view", sourcePath, "--result-file", resultPath,
		"--source-sha256", fmt.Sprintf("%x", sha256.Sum256(pdf)),
		"--result-sha256", fmt.Sprintf("%x", sha256.Sum256(result))})
	require.NoError(t, root.ExecuteContext(t.Context()))
	assert.Empty(t, stdout.String())
	assert.Equal(t, "Viewer status.\n", stderr.String())
	assert.Zero(t, fixture.opens)
	assert.Zero(t, fixture.client.calls.Load())
	assert.Equal(t, 1, view.shows)
	assert.Equal(t, 1, view.closes)
	assert.Equal(t, result, []byte(view.response))
	assert.NotNil(t, view.fieldOrders)
}

func TestViewRejectsInvalidSavedInputBeforeShowingAnything(t *testing.T) {
	pdf := []byte("%PDF-1.7\n")
	result := `{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2026-06-01-preview",` +
		`"contents":[{"kind":"document"}]}}`
	goodSource := fmt.Sprintf("%x", sha256.Sum256(pdf))
	goodResult := fmt.Sprintf("%x", sha256.Sum256([]byte(result)))
	badDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("mismatched material")))
	for _, tt := range []struct {
		name        string
		sourceHash  string
		resultHash  string
		result      string
		remote      bool
		prepared    int
		wantMessage string
	}{
		{"missing required hash", goodSource, "", result, false, 0, "64 hexadecimal digits"},
		{"mismatched PDF", badDigest, goodResult, result, false, 1, "does not match --source-sha256"},
		{"mismatched JSON", goodSource, badDigest, result, false, 0, "does not match --result-sha256"},
		{"missing result file", goodSource, goodResult, "", false, 0, "readable local JSON file"},
		{"remote result file", goodSource, goodResult, "", true, 0, "readable local JSON file"},
		{"incomplete result", goodSource, fmt.Sprintf("%x", sha256.Sum256([]byte(`{"status":"Failed"}`))),
			`{"status":"Failed"}`, false, 0, "not a complete successful analysis"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			source := schemaFile(t, string(pdf))
			resultPath := source + ".missing"
			if tt.remote {
				remote := url.URL{
					Scheme: "https", Host: "example.com", Path: "/doc.json",
					User: url.UserPassword("private-user", "private-password"), RawQuery: "sig=private-signature",
				}
				resultPath = remote.String()
			} else if tt.result != "" {
				resultPath = schemaFile(t, tt.result)
			}
			root := fixture.rootWithViewer(view.prepare)
			var stdout, stderr bytes.Buffer
			root.SetOut(&stdout)
			root.SetErr(&stderr)
			root.SetArgs([]string{"view", source, "--result-file", resultPath,
				"--source-sha256", tt.sourceHash, "--result-sha256", tt.resultHash})
			err := root.ExecuteContext(t.Context())
			require.ErrorContains(t, err, tt.wantMessage)
			assert.NotContains(t, err.Error(), "private")
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String())
			assert.Zero(t, fixture.opens)
			assert.Zero(t, fixture.client.calls.Load())
			assert.Zero(t, view.shows)
			assert.Equal(t, tt.prepared, view.prepares)
			assert.Equal(t, tt.prepared, view.closes)
		})
	}
}

func TestAnalyzeViewUsesOneCompleteResponseWithoutChangingOutput(t *testing.T) {
	for _, test := range []struct {
		name       string
		flags      []string
		save, full bool
		usage      bool
	}{
		{name: "default"},
		{name: "json", flags: []string{"--output", "json"}, full: true},
		{name: "explicit original markdown", flags: []string{"--output", "markdown", "--pretty=false"}},
		{name: "usage", flags: []string{"--usage"}, usage: true},
		{name: "saved Markdown", flags: []string{"--output", "markdown"}, save: true},
		{name: "saved JSON", flags: []string{"--output", "json"}, save: true, full: true},
		{name: "no prompt", flags: []string{"--no-prompt"}},
		{name: "skip policy without existing result", flags: []string{"--on-existing", "skip", "--output", "json"},
			save: true, full: true},
		{name: "preview inline", flags: []string{"--inline", "--api-version", cuclient.PreviewAPIVersion}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			path := filepath.Join(testutil.TempDir(t), "invoice.pdf")
			require.NoError(t, os.WriteFile(path, []byte("%PDF-1.7\n"), 0o600))
			args := append([]string{path, "--analyzer", "prebuilt-invoice", "--view"}, test.flags...)
			output := filepath.Join(testutil.TempDir(t), "result")
			if test.save {
				args = append(args, "--output-file", output)
			}
			stdout, stderr, err := f.executeWithViewer(t.Context(), view.prepare, args...)
			require.NoError(t, err)
			assert.EqualValues(t, 1, f.client.calls.Load())
			assert.Equal(t, 1, f.opens)
			assert.Equal(t, 1, f.closes)
			assert.Equal(t, 1, view.prepares)
			assert.Equal(t, 1, view.shows)
			assert.NotNil(t, view.fieldOrders)
			assert.Equal(t, 1, view.closes)
			assert.Equal(t, path, view.input.Path)
			assert.JSONEq(t, analyzeEnvelope, string(view.response))
			assert.Contains(t, string(view.response), "9007199254740993")
			assert.Equal(t, "Viewer status.\n", stderr)
			switch {
			case test.save:
				assert.Contains(t, stdout, `"succeeded"`)
			case test.full:
				assert.JSONEq(t, analyzeEnvelope, stdout)
			case test.usage:
				assert.Contains(t, stdout, "usage:")
				assert.Contains(t, stdout, "9007199254740993")
				assert.Contains(t, stdout, "Picture")
				assert.False(t, json.Valid([]byte(stdout)))
			default:
				assert.Contains(t, stdout, "Picture")
				assert.False(t, json.Valid([]byte(stdout)))
			}
			if test.save {
				// #nosec G304 -- Reads only the output created in this test's private directory.
				body, err := os.ReadFile(output)
				require.NoError(t, err)
				if test.full {
					assert.JSONEq(t, analyzeEnvelope, string(body))
				} else {
					assert.Contains(t, string(body), "Picture")
					assert.False(t, json.Valid(body))
				}
			}
		})
	}
}

func TestAnalyzeViewUnsupportedInputsFailBeforeAuthenticationOrWrites(t *testing.T) {
	directory := testutil.TempDir(t)
	pdf := filepath.Join(directory, "invoice.pdf")
	require.NoError(t, os.WriteFile(pdf, []byte("%PDF-1.7\n"), 0o600))
	unsupported := schemaFile(t, "not a supported source")
	for _, test := range []struct {
		name string
		args []string
	}{
		{"no input", nil},
		{"multiple", []string{pdf, unsupported}},
		{"source", []string{"--source", directory}},
		{"directory", []string{directory}},
		{"url flag", []string{"--url", "https://example.com/input.pdf?sig=private"}},
		{"url positional", []string{"https://user:private@example.com/input.pdf?sig=private#private"}},
		{"dry run", []string{pdf, "--dry-run"}},
		{"removed output format", []string{pdf, "--output", "none"}},
		{"pattern", []string{pdf, "--pattern", "*.pdf"}},
		{"empty pattern", []string{pdf, "--pattern="}},
		{"recursive", []string{pdf, "--recursive"}},
		{"unsupported source", []string{unsupported}},
		{"missing source", []string{pdf + ".missing"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			outputDirectory := filepath.Join(testutil.TempDir(t), "not-created")
			args := append([]string{"--view", "--output-file", filepath.Join(outputDirectory, "result")}, test.args...)
			stdout, stderr, err := f.executeWithViewer(t.Context(), prepareViewer, args...)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "private")
			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, f.opens)
			assert.Zero(t, f.client.calls.Load())
			_, err = os.Stat(outputDirectory)
			require.ErrorIs(t, err, fs.ErrNotExist)
		})
	}
}

func TestAnalyzeViewOpensSkippedOutputWithoutService(t *testing.T) {
	const saved = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2026-06-01-preview",` +
		`"contents":[{"kind":"document","customValue":9007199254740993}]}}` + "\n"
	for _, outputFlag := range []string{"--output-file", "--output-dir"} {
		t.Run(outputFlag, func(t *testing.T) {
			dir := testutil.TempDir(t)
			t.Setenv("AZD_CONFIG_DIR", testutil.TempDir(t))
			source := filepath.Join(dir, "invoice.pdf")
			require.NoError(t, os.WriteFile(source, []byte("%PDF-1.7\n"), 0o600))
			output := filepath.Join(dir, "custom.json")
			destination := output
			plain, replay := newAnalyzeFixture(t), newAnalyzeFixture(t)
			args := []string{source, "--analyzer", "prebuilt-invoice", "--output", "json"}
			if outputFlag == "--output-dir" {
				destination = dir
				output = filepath.Join(dir, "invoice.pdf.result.json")
				t.Setenv("CU_ON_EXISTS", "skip")
			} else {
				args = append(args, "--on-existing", "skip")
			}
			require.NoError(t, os.WriteFile(output, []byte(saved), 0o600))
			args = append(args, outputFlag, destination)
			plainReport := filepath.Join(dir, "plain-report.json")
			viewReport := filepath.Join(dir, "view-report.json")
			want, _, err := plain.execute(t.Context(), append(args, "--report-file", plainReport)...)
			require.NoError(t, err)
			require.Contains(t, want, `"status": "skipped"`)
			assert.Zero(t, plain.client.calls.Load())

			v := &fakeAnalyzeViewer{}
			got, stderr, err := replay.executeWithViewer(t.Context(), v.prepare,
				append(args, "--view", "--report-file", viewReport)...)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, "Viewer status.\n", stderr)
			assert.Zero(t, replay.opens)
			assert.Zero(t, replay.client.calls.Load())
			assert.Equal(t, 1, v.shows)
			assert.Equal(t, 1, v.closes)
			assert.Equal(t, source, v.input.Path)
			assert.Equal(t, saved, string(v.response))
			assert.NotNil(t, v.fieldOrders)
			// #nosec G304 G703 -- Files are created in this test's private directory.
			actual, err := os.ReadFile(output)
			require.NoError(t, err)
			assert.Equal(t, saved, string(actual))
			// #nosec G304 G703 -- Files are created in this test's private directory.
			wantReport, err := os.ReadFile(plainReport)
			require.NoError(t, err)
			// #nosec G304 G703 -- Files are created in this test's private directory.
			gotReport, err := os.ReadFile(viewReport)
			require.NoError(t, err)
			assert.Equal(t, wantReport, gotReport)
		})
	}
}

func TestAnalyzeViewRejectsInvalidSkippedOutputWithoutService(t *testing.T) {
	for _, tt := range []struct{ name, result string }{
		{"markdown", "# Existing Markdown"},
		{"failed analysis", `{"status":"Failed"}`},
		{"invalid JSON", `{"status":`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			path := schemaFile(t, "%PDF-1.7\n")
			output := schemaFile(t, tt.result)
			stdout, stderr, err := f.executeWithViewer(t.Context(), view.prepare,
				path, "--view", "--output", "json", "--output-file", output, "--on-existing", "skip")
			require.ErrorContains(t, err, "not a complete successful analysis")
			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, f.opens)
			assert.Zero(t, f.client.calls.Load())
			assert.Zero(t, view.prepares)
		})
	}
}

func TestAnalyzeViewIsOptIn(t *testing.T) {
	for _, flags := range [][]string{nil, {"--view=false"}, {"--view=false", "--dry-run"}} {
		f := newAnalyzeFixture(t)
		view := &fakeAnalyzeViewer{}
		path := schemaFile(t, "ordinary analysis is not limited to viewer formats")
		_, stderr, err := f.executeWithViewer(t.Context(), view.prepare, append([]string{path}, flags...)...)
		require.NoError(t, err)
		assert.Empty(t, stderr)
		assert.Zero(t, view.prepares)
		assert.Zero(t, view.shows)
		assert.Zero(t, view.closes)
	}
}

func TestAnalyzeViewClosesOnFailuresAndRetainsCompletedResults(t *testing.T) {
	for _, stage := range []string{"prepare", "host", "analysis", "show", "close", "cancel"} {
		t.Run(stage, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			failure := &azdext.LocalError{
				Code: "viewer_test_failure", Category: azdext.LocalErrorCategoryDependency,
				Message: "A local viewer operation failed.",
			}
			switch stage {
			case "prepare":
				view.prepareErr = failure
			case "host":
				f.openErr = failure
			case "analysis":
				f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
					return cuclient.AnalyzeResponse{}, failure
				}
			case "show":
				view.showErr = failure
			case "close":
				view.closeErr = failure
			case "cancel":
				view.onShow = cancel
				view.showErr = context.Canceled
			}
			path := schemaFile(t, "%PDF-1.7\n")
			output := filepath.Join(testutil.TempDir(t), "invoice.result.json")
			_, stderr, err := f.executeWithViewer(ctx, view.prepare,
				path, "--view", "--output", "json", "--output-file", output)
			require.Error(t, err)
			if stage == "prepare" {
				assert.Zero(t, f.opens)
				assert.Zero(t, view.closes)
			} else {
				assert.Equal(t, 1, view.closes)
			}
			if stage == "show" || stage == "close" || stage == "cancel" {
				assert.Equal(t, 1, view.shows)
				assert.EqualValues(t, 1, f.client.calls.Load())
				// #nosec G304 -- Reads only this test's requested result output.
				body, readErr := os.ReadFile(output)
				require.NoError(t, readErr)
				assert.JSONEq(t, analyzeEnvelope, string(body))
			} else {
				assert.Zero(t, view.shows)
				_, readErr := os.Stat(output)
				require.ErrorIs(t, readErr, fs.ErrNotExist)
			}
			if stage == "cancel" {
				local, ok := errors.AsType[*azdext.LocalError](err)
				require.True(t, ok)
				assert.Equal(t, exterrors.CodeCancelled, local.Code)
			}
			if stage == "show" {
				assert.Contains(t, stderr, "Analysis completed, but CU Viewer could not be opened.")
				assert.Contains(t, stderr, "saved files were retained")
			} else if stage != "close" {
				assert.Empty(t, stderr)
			}
		})
	}
}
