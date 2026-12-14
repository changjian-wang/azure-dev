// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/testutil"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/azure/azure-dev/cli/azd/pkg/extensions"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAnalyzeViewer struct {
	prepares, shows, closes       int
	input                         analysis.Input
	response                      json.RawMessage
	batch                         []viewer.BatchResult
	batchBodies                   [][]byte
	fieldOrders                   viewer.FieldOrderStore
	loadDefinition                viewer.AnalyzerDefinitionLoader
	writer                        io.Writer
	prepareErr, showErr, closeErr error
	onShow                        func()
	noBrowser                     bool
	onFileAnalysis                func(
		context.Context, analysis.Plan, viewer.AnalyzerCatalog, viewer.BatchAnalysisRunner,
	) error
	onDemand func(context.Context, viewer.OnDemandOptions) error
}

func (v *fakeAnalyzeViewer) prepare(
	_ context.Context, inputs []analysis.Input, writer io.Writer, noBrowser bool,
) (analyzeViewer, error) {
	v.prepares++
	v.writer = writer
	v.noBrowser = noBrowser
	if len(inputs) != 0 {
		v.input = inputs[0]
	}
	if v.prepareErr != nil {
		return nil, v.prepareErr
	}
	return v, nil
}

func (v *fakeAnalyzeViewer) ShowBatch(
	_ context.Context, results []viewer.BatchResult, load viewer.AnalyzerDefinitionLoader,
) error {
	v.shows++
	v.batch, v.loadDefinition = results, load
	for _, result := range results {
		if result.Path != "" {
			body, err := os.ReadFile(result.Path)
			if err != nil {
				return err
			}
			v.batchBodies = append(v.batchBodies, body)
		}
	}
	return v.showErr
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

func (v *fakeAnalyzeViewer) ShowFileAnalysis(
	ctx context.Context, plan analysis.Plan, catalog viewer.AnalyzerCatalog, _ viewer.AnalyzerDefinitionLoader,
	run viewer.BatchAnalysisRunner,
) error {
	return v.onFileAnalysis(ctx, plan, catalog, run)
}

func (v *fakeAnalyzeViewer) ShowOnDemand(ctx context.Context, options viewer.OnDemandOptions) error {
	return v.onDemand(ctx, options)
}

func (v *fakeAnalyzeViewer) SetAnalyzerDefinitionLoader(_, _ string, load viewer.AnalyzerDefinitionLoader) {
	v.loadDefinition = load
}

func (v *fakeAnalyzeViewer) Close() error {
	v.closes++
	return v.closeErr
}

func (f *analyzeFixture) executeWithViewer(
	ctx context.Context, openViewer viewerFactory, args ...string,
) (string, string, error) {
	return f.executeNamedWithViewer(ctx, "analyze", openViewer, args...)
}

func (f *analyzeFixture) executeNamedWithViewer(
	ctx context.Context, name string, openViewer viewerFactory, args ...string,
) (string, string, error) {
	root := f.rootWithViewer(openViewer)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{name}, args...))
	err := root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func TestViewShortcutDefaultsAndOverrides(t *testing.T) {
	for _, test := range []struct {
		name         string
		fileFlag     bool
		relative     bool
		format       string
		customOutput bool
		extraOptions bool
	}{
		{name: "positional"},
		{name: "file flag and other options", fileFlag: true, extraOptions: true},
		{name: "relative path", relative: true},
		{name: "explicit markdown", format: "markdown"},
		{name: "explicit default format", format: "default"},
		{name: "custom output", format: "json", customOutput: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			directory := testutil.TempDir(t)
			physicalInput := filepath.Join(directory, "invoice with spaces.pdf")
			require.NoError(t, os.WriteFile(physicalInput, []byte("%PDF-1.7\n"), 0o600))
			input := physicalInput
			if test.relative {
				t.Chdir(directory)
				input = "invoice with spaces.pdf"
			}
			output := input + ".result.json"
			args := []string{input}
			if test.fileFlag {
				args = []string{"--file", input}
			}
			if test.format != "" {
				args = append(args, "-o", test.format)
			}
			if test.customOutput {
				output = filepath.Join(directory, "custom-result.json")
				args = append(args, "--output-file", output)
			}
			if test.extraOptions {
				args = append(args, "--analyzer", "custom_invoice", "--api-version", "2027-01-01",
					"--reuse", "--usage", "--view=true", "--no-prompt")
			}
			var request cuclient.AnalyzeRequest
			f.client.call = func(_ context.Context, actual cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
				request = actual
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(analyzeEnvelope)}, nil
			}
			stdout, stderr, err := f.executeNamedWithViewer(t.Context(), "view", view.prepare, args...)
			require.NoError(t, err)
			var records []analysis.Record
			require.NoError(t, json.Unmarshal([]byte(stdout), &records))
			require.Len(t, records, 1)
			require.NotNil(t, records[0].Output)
			assert.Equal(t, output, *records[0].Output)
			assert.Equal(t, "succeeded", records[0].Status)
			assert.Contains(t, stderr, "Viewer status.")
			assert.EqualValues(t, 1, f.client.calls.Load())
			assert.Equal(t, 1, f.opens)
			assert.Equal(t, 1, view.prepares)
			assert.Equal(t, 1, view.shows)
			assert.Equal(t, 1, view.closes)
			assert.Equal(t, physicalInput, view.input.Path)
			assert.JSONEq(t, analyzeEnvelope, string(view.response))
			if test.extraOptions {
				assert.Equal(t, "custom_invoice", request.AnalyzerID)
				assert.Equal(t, "2027-01-01", f.options.APIVersion)
				assert.True(t, request.Reuse)
			}
			// #nosec G304 -- Reads only the result created in this test's private directory.
			body, err := os.ReadFile(output)
			require.NoError(t, err)
			if test.format == "" || test.format == "json" {
				assert.JSONEq(t, analyzeEnvelope, string(body))
			} else {
				assert.Contains(t, string(body), "Picture")
				assert.False(t, json.Valid(body))
			}
			if test.customOutput {
				require.NoFileExists(t, input+".result.json")
			}
		})
	}
}

func TestViewShortcutExistingResultPolicy(t *testing.T) {
	const saved = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2027-01-01",` +
		`"contents":[{"kind":"document","markdown":"Saved"}]}}`
	for _, test := range []struct {
		name         string
		flags        []string
		customOutput bool
		invalidSaved bool
		noBrowser    bool
		calls        int32
		wantErr      string
	}{
		{name: "default skip overrides environment"},
		{name: "explicit skip", flags: []string{"--on-existing", "skip"}},
		{
			name: "saved result handoff", flags: []string{"--on-existing", "skip", "--no-browser", "--no-prompt"},
			noBrowser: true,
		},
		{name: "custom output skips", customOutput: true},
		{name: "explicit error", flags: []string{"--on-existing", "error"}, wantErr: "already exists"},
		{name: "explicit reanalysis", flags: []string{"--on-existing", "reanalyze"}, calls: 1},
		{name: "invalid saved result", invalidSaved: true, wantErr: "not a complete successful analysis"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			t.Setenv("CU_ON_EXISTS", "reanalyze")
			t.Setenv("AZD_CONFIG_DIR", testutil.TempDir(t))
			view := &fakeAnalyzeViewer{}
			directory := testutil.TempDir(t)
			input := filepath.Join(directory, "invoice.pdf")
			require.NoError(t, os.WriteFile(input, []byte("%PDF-1.7\n"), 0o600))
			output := input + ".result.json"
			args := append([]string{input}, test.flags...)
			if test.customOutput {
				output = filepath.Join(directory, "custom.json")
				args = append(args, "--output-file", output)
			}
			original := saved
			if test.invalidSaved {
				original = "not a JSON result"
			}
			require.NoError(t, os.WriteFile(output, []byte(original), 0o600))
			stdout, stderr, err := f.executeNamedWithViewer(t.Context(), "view", view.prepare, args...)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				assert.Empty(t, stdout)
				assert.Empty(t, stderr)
				assert.Zero(t, view.prepares)
			} else {
				require.NoError(t, err)
				assert.Contains(t, stderr, "Viewer status.")
				assert.Equal(t, 1, view.shows)
				assert.Equal(t, 1, view.closes)
				assert.Equal(t, test.noBrowser, view.noBrowser)
				if test.calls == 0 {
					assert.Contains(t, stdout, `"status": "skipped"`)
					assert.Equal(t, saved, string(view.response))
				} else {
					assert.Contains(t, stdout, `"status": "succeeded"`)
					assert.JSONEq(t, analyzeEnvelope, string(view.response))
				}
			}
			assert.Equal(t, test.calls, f.client.calls.Load())
			assert.Equal(t, int(test.calls), f.opens)
			// #nosec G304 -- Reads only the result created in this test's private directory.
			body, err := os.ReadFile(output)
			require.NoError(t, err)
			if test.calls == 0 {
				assert.Equal(t, original, string(body))
			} else {
				assert.JSONEq(t, analyzeEnvelope, string(body))
			}
			if test.customOutput {
				require.NoFileExists(t, input+".result.json")
			}
		})
	}
}

func TestViewShortcutRejectsUnsupportedOptionsBeforeService(t *testing.T) {
	directory := testutil.TempDir(t)
	input := filepath.Join(directory, "invoice.pdf")
	other := filepath.Join(directory, "other.pdf")
	require.NoError(t, os.WriteFile(input, []byte("%PDF-1.7\n"), 0o600))
	require.NoError(t, os.WriteFile(other, []byte("%PDF-1.7\n"), 0o600))
	for _, test := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "no input in no-prompt mode", args: []string{"--no-prompt"}, wantErr: "requires interaction"},
		{
			name: "no input with a CLI destination", args: []string{"--output-file", input + ".result.json"},
			wantErr: "--output-file",
		},
		{name: "multiple inputs", args: []string{input, other}},
		{name: "multiple file flags", args: []string{"--file", input, "--file", other}},
		{name: "directory", args: []string{directory}},
		{name: "source", args: []string{"--source", directory}},
		{name: "URL", args: []string{"--url", "https://example.com/input.pdf"}},
		{name: "pattern", args: []string{input, "--pattern", "*.pdf"}},
		{name: "recursive", args: []string{input, "--recursive"}},
		{name: "disable viewer", args: []string{input, "--view=false"}, wantErr: "--view=false"},
		{name: "dry run", args: []string{input, "--dry-run"}, wantErr: "--dry-run"},
		{name: "pretty", args: []string{input, "--pretty=false"}, wantErr: "--pretty"},
		{name: "output directory", args: []string{input, "--output-dir", directory}, wantErr: "--output-file"},
		{name: "empty output file", args: []string{input, "--output-file="}},
		{name: "empty existing policy", args: []string{input, "--on-existing="}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			stdout, stderr, err := f.executeNamedWithViewer(t.Context(), "view", view.prepare, test.args...)
			require.Error(t, err)
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			}
			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, f.opens)
			assert.Zero(t, f.client.calls.Load())
			assert.Zero(t, view.prepares)
			require.NoFileExists(t, input+".result.json")
		})
	}
}

func TestViewCommandsOpenEmptyWithoutConnecting(t *testing.T) {
	for _, sample := range []struct {
		name      string
		flags     []string
		fixed     string
		noBrowser bool
	}{
		{name: "view"},
		{
			name: "analyze", flags: []string{"--view", "--no-browser", "--analyzer", "prebuilt-layout"},
			fixed: "prebuilt-layout", noBrowser: true,
		},
	} {
		t.Run(sample.name, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{onDemand: func(_ context.Context, options viewer.OnDemandOptions) error {
				assert.Equal(t, sample.fixed, options.FixedAnalyzer)
				assert.NotNil(t, options.Analyze)
				return nil
			}}
			stdout, stderr, err := f.executeNamedWithViewer(t.Context(), sample.name, view.prepare, sample.flags...)
			require.NoError(t, err)
			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, f.opens)
			assert.Zero(t, f.client.calls.Load())
			assert.Equal(t, 1, view.prepares)
			assert.Equal(t, 1, view.closes)
			assert.Equal(t, sample.noBrowser, view.noBrowser)
		})
	}
}

func TestAnalyzeNoBrowserRequiresView(t *testing.T) {
	for _, flag := range []string{"--no-browser", "--no-browser=false"} {
		t.Run(flag, func(t *testing.T) {
			f := newAnalyzeFixture(t)
			view := &fakeAnalyzeViewer{}
			stdout, stderr, err := f.executeWithViewer(t.Context(), view.prepare, "unused.pdf", flag)
			require.ErrorContains(t, err, "--no-browser requires --view.")
			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Zero(t, f.opens)
			assert.Zero(t, view.prepares)
		})
	}
}

func TestOnDemandAnalyzesOnlyTheStagedDestinationOnRequest(t *testing.T) {
	f := newAnalyzeFixture(t)
	directory := testutil.TempDir(t)
	source, destination := filepath.Join(directory, "report.pdf"), filepath.Join(directory, "download.json")
	require.NoError(t, os.WriteFile(source, []byte("%PDF-1.7\n"), 0o600))
	f.client.call = func(_ context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		assert.Equal(t, "prebuilt-layout", request.AnalyzerID)
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(analyzeEnvelope)}, nil
	}
	view := &fakeAnalyzeViewer{onDemand: func(ctx context.Context, options viewer.OnDemandOptions) error {
		assert.Zero(t, f.opens)
		input, err := analysis.DiscoverFile(ctx, source)
		require.NoError(t, err)
		return options.Analyze(ctx, analysis.Output{Input: input, Path: new(destination)}, options.FixedAnalyzer, "", nil)
	}}
	_, _, err := f.executeNamedWithViewer(t.Context(), "view", view.prepare, "--analyzer", "prebuilt-layout")
	require.NoError(t, err)
	assert.Equal(t, 1, f.opens)
	assert.Equal(t, 1, f.closes)
	assert.EqualValues(t, 1, f.client.calls.Load())
	// #nosec G304 -- The destination is a fixed name in the test's private directory.
	body, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.JSONEq(t, analyzeEnvelope, string(body))
	assert.NoFileExists(t, source+".result.json")
}

func TestOnDemandRecoverySavesTheOriginalOperationWithoutResubmitting(t *testing.T) {
	f := newAnalyzeFixture(t)
	directory := testutil.TempDir(t)
	source, destination := filepath.Join(directory, "report.pdf"), filepath.Join(directory, "download.json")
	require.NoError(t, os.WriteFile(source, []byte("%PDF-1.7\n"), 0o600))
	var checks int
	f.client.call = func(_ context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		assert.Equal(t, "prebuilt-layout", request.AnalyzerID)
		return cuclient.AnalyzeResponse{}, &cuclient.AnalysisFailure{Err: context.DeadlineExceeded,
			Resume: func(context.Context) (cuclient.AnalyzeResponse, error) {
				checks++
				return cuclient.AnalyzeResponse{JSON: json.RawMessage(analyzeEnvelope)}, nil
			}}
	}
	view := &fakeAnalyzeViewer{onDemand: func(ctx context.Context, options viewer.OnDemandOptions) error {
		input, err := analysis.DiscoverFile(ctx, source)
		require.NoError(t, err)
		output := analysis.Output{Input: input, Path: new(destination)}
		err = options.Analyze(ctx, output, options.FixedAnalyzer, "", nil)
		failure, known := errors.AsType[*cuclient.AnalysisFailure](err)
		require.True(t, known)
		require.NotNil(t, failure.Resume)
		assert.False(t, failure.Retryable)
		require.NoFileExists(t, destination)
		return options.Analyze(ctx, output, options.FixedAnalyzer, "", failure.Resume)
	}}
	_, _, err := f.executeNamedWithViewer(t.Context(), "view", view.prepare, "--analyzer", "prebuilt-layout")
	require.NoError(t, err)
	assert.EqualValues(t, 1, f.client.calls.Load())
	assert.Equal(t, 1, checks)
	// #nosec G304 -- The destination is a fixed name in the test's private directory.
	body, err := os.ReadFile(destination)
	require.NoError(t, err)
	assert.JSONEq(t, analyzeEnvelope, string(body))
}

func TestViewShortcutUsesTheSpecifiedSymlinkPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks may require additional Windows privileges")
	}
	f := newAnalyzeFixture(t)
	view := &fakeAnalyzeViewer{}
	directory := testutil.TempDir(t)
	input := filepath.Join(directory, "original.pdf")
	link := filepath.Join(directory, "linked.pdf")
	require.NoError(t, os.WriteFile(input, []byte("%PDF-1.7\n"), 0o600))
	require.NoError(t, os.Symlink(input, link))
	_, _, err := f.executeNamedWithViewer(t.Context(), "view", view.prepare, link)
	require.NoError(t, err)
	require.FileExists(t, link+".result.json")
	require.NoFileExists(t, input+".result.json")
	assert.Equal(t, input, view.input.Path)
}

func TestViewShortcutHelpAndMetadata(t *testing.T) {
	setHelpColor(t, false)
	help, stderr, err := executeRoot(t, "view", "--help")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Contains(t, help, "view [FILE]")
	assert.Contains(t, help, "<FILE>.result.json")
	assert.Contains(t, help, `(default "json")`)
	assert.Contains(t, help, `(default "skip")`)
	assert.Regexp(t, `(?m)--time\s+: Print CU service-call timing to stderr \(default true\)`, help)
	assert.Contains(t, help, "default: CU_POLLING_MS or 300")
	assert.Contains(t, help, "--view=false is not supported")

	stdout, stderr, err := executeRoot(t, "metadata")
	require.NoError(t, err)
	assert.Empty(t, stderr)
	var metadata extensions.ExtensionCommandMetadata
	require.NoError(t, json.Unmarshal([]byte(stdout), &metadata))
	command := extensions.ResolveCommand(&metadata, []string{"view", "--file", "invoice.pdf"})
	require.NotNil(t, command)
	require.NotNil(t, command.Launch)
	assert.True(t, command.Launch.NoAzdEnvironment)
	flags := map[string]extensions.Flag{}
	for _, flag := range command.Flags {
		flags[flag.Name] = flag
	}
	assert.Equal(t, "json", flags["output"].Default)
	assert.Equal(t, "skip", flags["on-existing"].Default)
	assert.Equal(t, "true", flags["time"].Default)
	assert.Equal(t, "true", flags["view"].Default)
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

func TestAnalyzeViewPreservesServiceRejectionWithoutPreview(t *testing.T) {
	f := newAnalyzeFixture(t)
	t.Setenv("AZD_CONFIG_DIR", testutil.TempDir(t))
	f.client.call = func(context.Context, cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		return cuclient.AnalyzeResponse{}, &cuclient.Error{
			Kind: cuclient.ErrorService, Code: "UnsupportedContent", Message: "Unsupported input content.",
		}
	}
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "files.zip")
	require.NoError(t, os.WriteFile(path, []byte("PK\x03\x04"), 0o600))
	output := filepath.Join(dir, "result.json")
	stdout, stderr, err := f.execute(t.Context(), path, "--view", "--output", "json", "--output-file", output)
	require.ErrorContains(t, err, "Unsupported input content.")
	assert.EqualValues(t, 1, f.client.calls.Load())
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
	require.NoFileExists(t, output)
}

func TestAnalyzeViewOpensSkippedOutputWithoutService(t *testing.T) {
	const saved = `{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2027-01-01",` +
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
				append(args, "--view", "--time", "--report-file", viewReport)...)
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
			assert.NotNil(t, v.loadDefinition)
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

func TestAnalyzeBatchViewPreservesPlannedPairsAndDoesNotConnectForSkippedResults(t *testing.T) {
	dir := testutil.TempDir(t)
	sources := []string{filepath.Join(dir, "one", "invoice.pdf"), filepath.Join(dir, "two", "invoice.pdf")}
	f := newAnalyzeFixture(t)
	inputs := make([]analysis.Input, 0, len(sources))
	for _, source := range sources {
		require.NoError(t, os.Mkdir(filepath.Dir(source), 0o700))
		require.NoError(t, os.WriteFile(source, []byte("%PDF-1.7\n"), 0o600))
		input, err := analysis.DiscoverFile(t.Context(), source)
		require.NoError(t, err)
		inputs = append(inputs, input)
	}
	dest := filepath.Join(dir, "outputs")
	require.NoError(t, os.Mkdir(dest, 0o700))
	plan, err := analysis.PlanOutputs(inputs, analysis.OutputOptions{Directory: dest, Existing: "skip"})
	require.NoError(t, err)
	for index, output := range plan.Outputs {
		raw := fmt.Sprintf(`{"status":"Succeeded","result":{"analyzerId":"prebuilt-invoice","apiVersion":"2027-01-01",`+
			`"contents":[{"kind":"document","sample":%d}]}}`, index+1)
		require.NoError(t, os.WriteFile(*output.Path, []byte(raw), 0o600))
	}
	v := &fakeAnalyzeViewer{}
	stdout, _, err := f.executeWithViewer(t.Context(), v.prepare, "--view", "--output", "json", "--on-existing", "skip",
		"--output-dir", dest, "--file", sources[0], "--file", sources[1])
	require.NoError(t, err)
	assert.Zero(t, f.opens)
	assert.Zero(t, f.client.calls.Load())
	require.Len(t, v.batch, 2)
	require.Len(t, v.batchBodies, 2)
	for index, item := range v.batch {
		assert.Equal(t, *plan.Outputs[index].Path, item.Path)
		assert.True(t, item.Reused)
		assert.Contains(t, string(v.batchBodies[index]), fmt.Sprintf(`"sample":%d`, index+1))
	}
	assert.Contains(t, stdout, `"skipped"`)
}

func TestAnalyzeBatchViewKeepsCompleteMarkdownResultAndPartialFailure(t *testing.T) {
	dir := testutil.TempDir(t)
	first, second := filepath.Join(dir, "first.pdf"), filepath.Join(dir, "second.pdf")
	require.NoError(t, os.WriteFile(first, []byte("%PDF-1.7\nfirst"), 0o600))
	require.NoError(t, os.WriteFile(second, []byte("%PDF-1.7\nsecond"), 0o600))
	f := newAnalyzeFixture(t)
	const raw = `{"status":"Succeeded","result":{"apiVersion":"2027-01-01","analyzerId":"prebuilt-invoice",` +
		`"contents":[{"kind":"document","markdown":"Text from first document."}]}}`
	f.client.call = func(_ context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
		body, err := io.ReadAll(request.Input.Body)
		if err != nil {
			return cuclient.AnalyzeResponse{}, err
		}
		if bytes.Contains(body, []byte("second")) {
			return cuclient.AnalyzeResponse{}, &cuclient.Error{
				Code: "UnsupportedContent", Message: "Unsupported input content.",
			}
		}
		return cuclient.AnalyzeResponse{JSON: json.RawMessage(raw)}, nil
	}
	v := &fakeAnalyzeViewer{}
	_, _, err := f.executeWithViewer(t.Context(), v.prepare, first, second, "--view", "--output", "markdown")
	require.ErrorContains(t, err, "1 analysis input(s) failed")
	require.Len(t, v.batch, 2)
	require.Len(t, v.batchBodies, 1)
	assert.JSONEq(t, raw, string(v.batchBodies[0]))
	assert.Contains(t, v.batch[1].Message, "Unsupported input content.")
	assert.Equal(t, 1, v.shows)
	assert.Equal(t, 1, v.closes)
	require.NoFileExists(t, v.batch[0].Path)
	// #nosec G304 -- The Markdown result is a fixed name in the test's private directory.
	markdown, err := os.ReadFile(first + ".result.md")
	require.NoError(t, err)
	assert.Contains(t, string(markdown), "Text from first document.")
	require.NoFileExists(t, first+".result.json")
	require.NoFileExists(t, second+".result.md")
}

func TestAnalyzeBatchViewSubmitsOnlySelectedFilesAndTheirAnalyzers(t *testing.T) {
	directory := testutil.TempDir(t)
	files := []string{filepath.Join(directory, "saved.pdf"), filepath.Join(directory, "pending.pdf"),
		filepath.Join(directory, "other.pdf"), filepath.Join(directory, "not-analyzed.pdf")}
	for _, file := range files {
		require.NoError(t, os.WriteFile(file, []byte("%PDF-1.7\n"+filepath.Base(file)), 0o600))
	}
	require.NoError(t, os.WriteFile(files[0]+".result.json", []byte(analyzeEnvelope), 0o600))
	client := &analyzeFake{
		list: func(context.Context) ([]cuclient.Analyzer, error) {
			return []cuclient.Analyzer{
				{ID: "custom", Status: "ready"},
				{ID: "prebuilt-layout", Status: "Ready"},
				{ID: "pending", Status: "creating"},
			}, nil
		},
		call: func(_ context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
			body, err := io.ReadAll(request.Input.Body)
			if err != nil {
				return cuclient.AnalyzeResponse{}, err
			}
			switch {
			case bytes.Contains(body, []byte("pending.pdf")):
				assert.Equal(t, "custom", request.AnalyzerID)
			case bytes.Contains(body, []byte("other.pdf")):
				assert.Equal(t, "prebuilt-layout", request.AnalyzerID)
			default:
				t.Errorf("unexpected analysis: %s", body)
			}
			return cuclient.AnalyzeResponse{JSON: json.RawMessage(analyzeEnvelope)}, nil
		},
	}
	preview := &analyzeFake{
		list: func(context.Context) ([]cuclient.Analyzer, error) {
			return []cuclient.Analyzer{{ID: "prebuilt-layout", Status: "ready"}}, nil
		},
		call: func(ctx context.Context, request cuclient.AnalyzeRequest) (cuclient.AnalyzeResponse, error) {
			assert.Equal(t, "prebuilt-layout", request.AnalyzerID, "only the preview selection uses the preview client")
			return client.call(ctx, request)
		},
	}
	open := func(_ *cobra.Command, _ *azdext.ExtensionContext, options config.Options) (*serviceSession, error) {
		selected, version := client, cuclient.DefaultAPIVersion
		if options.APIVersion == cuclient.PreviewAPIVersion {
			selected, version = preview, options.APIVersion
		}
		return &serviceSession{client: selected, analyzer: "prebuilt-layout", apiVersion: version,
			endpoint: "https://test.services.ai.azure.com/contentunderstanding", close: func() {}}, nil
	}
	view := &fakeAnalyzeViewer{onFileAnalysis: func(
		ctx context.Context, plan analysis.Plan, catalog viewer.AnalyzerCatalog, run viewer.BatchAnalysisRunner,
	) error {
		assert.Zero(t, client.calls.Load())
		assert.True(t, plan.Outputs[0].Skipped)
		version, analyzers, err := catalog.List(ctx, catalog.DefaultVersion)
		require.NoError(t, err)
		assert.Equal(t, cuclient.DefaultAPIVersion, version)
		assert.Equal(t, []string{"custom", "prebuilt-layout"}, analyzers)
		previewVersion, previewAnalyzers, err := catalog.List(ctx, cuclient.PreviewAPIVersion)
		require.NoError(t, err)
		assert.Equal(t, []string{"prebuilt-layout"}, previewAnalyzers)
		selected := make(chan analysis.SelectedInput, 2)
		selected <- analysis.SelectedInput{Index: 2, Analyzer: "prebuilt-layout", APIVersion: previewVersion}
		selected <- analysis.SelectedInput{Index: 1, Analyzer: "custom", APIVersion: version}
		close(selected)
		published := map[int]string{}
		err = run(ctx, selected, func(index int, result viewer.BatchResult) {
			assert.FileExists(t, result.Path, "publish happens after saving")
			published[index] = result.Analyzer
		})
		assert.Equal(t, map[int]string{1: "custom", 2: "prebuilt-layout"}, published)
		return err
	}}
	options := &analyzeOptions{view: true, concurrency: 2, output: analysis.OutputOptions{Existing: "skip"}}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	require.NoError(t, runAnalyzeCommand(cmd, &azdext.ExtensionContext{OutputFormat: "json"}, open,
		view.prepare, options, files, true))
	assert.EqualValues(t, 1, client.calls.Load())
	assert.EqualValues(t, 1, preview.calls.Load())
	assert.Contains(t, stdout.String(), "not analyzed in Viewer")
	assert.NoFileExists(t, files[3]+".result.json")
	saved, err := os.ReadFile(files[0] + ".result.json")
	require.NoError(t, err)
	assert.Equal(t, analyzeEnvelope, string(saved))
}

func TestViewerAnalyzerDefinitionUsesSelectedAnalyzerAndAPIVersion(t *testing.T) {
	const raw = `{"description":"Full analyzer definition","fieldSchema":{"fields":{}}}`
	client := &analyzerFake{analyzer: analyzerWithJSON("member-analyzer", raw)}
	extCtx := &azdext.ExtensionContext{}
	requestCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var opens, closes int
	const endpoint = "https://resource.services.ai.azure.com"
	open := func(cmd *cobra.Command, gotContext *azdext.ExtensionContext, opts config.Options) (*serviceSession, error) {
		opens++
		assert.Equal(t, requestCtx, cmd.Context())
		assert.Same(t, extCtx, gotContext)
		assert.Equal(t, endpoint, opts.Endpoint)
		assert.Equal(t, "member-analyzer", opts.DefaultAnalyzer)
		assert.Equal(t, "2027-01-01", opts.APIVersion)
		return &serviceSession{client: client, close: func() { closes++ }}, nil
	}
	options := config.Options{Endpoint: endpoint, DefaultAnalyzer: "unrelated", APIVersion: "2025-11-01"}
	load := viewerAnalyzerDefinitions(extCtx, open, options, io.Discard, nil)
	assert.Zero(t, opens)
	assert.Empty(t, client.calls)
	body, err := load(requestCtx, "member-analyzer", "2027-01-01")
	require.NoError(t, err)
	assert.Equal(t, raw, string(body))
	assert.Equal(t, []string{"get:member-analyzer"}, client.calls)
	assert.Equal(t, 1, opens)
	assert.Equal(t, 1, closes)

	live := &serviceSession{client: client, apiVersion: "2027-01-01"}
	body, err = viewerAnalyzerDefinitions(extCtx, open, options, io.Discard, live)(requestCtx, "member-analyzer", "2027-01-01")
	require.NoError(t, err)
	assert.Equal(t, raw, string(body))
	assert.Equal(t, []string{"get:member-analyzer", "get:member-analyzer"}, client.calls)
	assert.Equal(t, 1, opens)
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

func TestAnalyzePollingIntervalPrecedenceAndValidation(t *testing.T) {
	for _, test := range []struct {
		name, env string
		args      []string
		want      time.Duration
		err       string
	}{
		{name: "default", want: 300 * time.Millisecond},
		{name: "environment", env: "750", want: 750 * time.Millisecond},
		{name: "flag overrides environment", env: "750", args: []string{"--polling-ms", "1000"}, want: time.Second},
		{name: "invalid environment", env: "fast", err: "CU_POLLING_MS must be an integer from 50 to 60000"},
		{name: "flag below range", args: []string{"--polling-ms", "10"}, err: "--polling-ms must be an integer"},
		{name: "flag above range", args: []string{"--polling-ms", "60001"}, err: "--polling-ms must be an integer"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.env != "" {
				t.Setenv("CU_POLLING_MS", test.env)
			} else {
				t.Setenv("CU_POLLING_MS", "")
				require.NoError(t, os.Unsetenv("CU_POLLING_MS"))
			}
			f := newAnalyzeFixture(t)
			input := filepath.Join(testutil.TempDir(t), "invoice.pdf")
			require.NoError(t, os.WriteFile(input, []byte("%PDF-1.7\n"), 0o600))
			args := append([]string{input}, test.args...)
			_, _, err := f.executeNamedWithViewer(t.Context(), "view", (&fakeAnalyzeViewer{}).prepare, args...)
			if test.err != "" {
				require.ErrorContains(t, err, test.err)
				assert.Equal(t, 0, f.opens)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, f.options.PollInterval)
		})
	}
}
