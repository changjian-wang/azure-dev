// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

type analyzeViewer interface {
	Show(context.Context, json.RawMessage, viewer.FieldOrderStore) error
	ShowBatch(context.Context, []viewer.BatchResult, viewer.AnalyzerDefinitionLoader) error
	ShowFileAnalysis(
		context.Context, analysis.Plan, viewer.AnalyzerCatalog, viewer.AnalyzerDefinitionLoader, viewer.BatchAnalysisRunner,
	) error
	ShowOnDemand(context.Context, viewer.OnDemandOptions) error
	SetAnalyzerDefinitionLoader(id, version string, load viewer.AnalyzerDefinitionLoader)
	Close() error
}

type viewerFactory func(context.Context, []analysis.Input, io.Writer, bool) (analyzeViewer, error)

func prepareViewer(ctx context.Context, inputs []analysis.Input, output io.Writer, noBrowser bool) (analyzeViewer, error) {
	var session *viewer.Session
	var err error
	switch len(inputs) {
	case 0:
		session, err = viewer.PrepareOnDemand(ctx, output)
	case 1:
		session, err = viewer.Prepare(ctx, inputs[0], output)
	default:
		session, err = viewer.PrepareBatch(ctx, inputs, output)
	}
	if err != nil {
		return nil, err
	}
	if noBrowser {
		session.SkipBrowserLaunch()
	}
	return session, nil
}

func readyViewerAnalyzers(ctx context.Context, client cuclient.Client) ([]string, error) {
	items, err := client.ListAnalyzers(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, item := range items {
		if strings.EqualFold(item.Status, "ready") && cuclient.ValidateAnalyzerID(item.ID) == nil {
			ids = append(ids, item.ID)
		}
	}
	if len(ids) == 0 {
		return nil, commandError("no_viewer_analyzers", "No ready analyzers were returned for CU Viewer.",
			"Choose a CU resource with a ready analyzer, or pass --analyzer with a known analyzer ID.")
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

type viewerServiceForVersion func(context.Context, string) (*serviceSession, error)

func viewerServicePool(
	extCtx *azdext.ExtensionContext, open sessionFactory, options config.Options, output io.Writer, initial *serviceSession,
) (viewerServiceForVersion, func()) {
	var mu sync.Mutex
	sessions := make(map[string]*serviceSession)
	var opened []*serviceSession
	closed := false
	if initial != nil {
		sessions[""], sessions[initial.apiVersion] = initial, initial
		options.Endpoint = initial.endpoint
	}
	connect := func(ctx context.Context, version string) (*serviceSession, error) {
		mu.Lock()
		defer mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if closed {
			return nil, context.Canceled
		}
		if session := sessions[version]; session != nil {
			return session, nil
		}
		request := &cobra.Command{}
		request.SetContext(ctx)
		request.SetErr(output)
		selected := options
		if version != "" {
			selected.APIVersion = version
		}
		session, err := open(request, extCtx, selected)
		if err != nil {
			return nil, err
		}
		if existing := sessions[session.apiVersion]; existing != nil {
			session.close()
			sessions[version] = existing
			return existing, nil
		}
		options.Endpoint = session.endpoint
		opened = append(opened, session)
		sessions[version], sessions[session.apiVersion] = session, session
		return session, nil
	}
	return connect, func() {
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for _, session := range opened {
			session.close()
		}
	}
}

func viewerCatalog(connect viewerServiceForVersion, defaultVersion string, fixed, inline bool) viewer.AnalyzerCatalog {
	versions := cuclient.KnownAPIVersions()
	if fixed {
		versions = []string{defaultVersion}
	} else {
		if inline {
			versions = slices.DeleteFunc(versions, func(version string) bool {
				return version == cuclient.DefaultAPIVersion
			})
		}
		if defaultVersion != "" && !slices.Contains(versions, defaultVersion) {
			versions = append(versions, defaultVersion)
		}
	}
	return viewer.AnalyzerCatalog{
		Versions: versions, DefaultVersion: defaultVersion,
		List: func(ctx context.Context, version string) (string, []string, error) {
			session, err := connect(ctx, version)
			if err != nil {
				return "", nil, err
			}
			if _, err := analysisMode(inline, session.apiVersion); err != nil {
				return "", nil, err
			}
			ids, err := readyViewerAnalyzers(ctx, session.client)
			return session.apiVersion, ids, err
		},
	}
}

func viewerDefinitionLoader(connect viewerServiceForVersion) viewer.AnalyzerDefinitionLoader {
	return func(ctx context.Context, id, version string) (json.RawMessage, error) {
		session, err := connect(ctx, version)
		if err != nil {
			return nil, err
		}
		return getAnalyzerDefinition(ctx, session.client, id)
	}
}

func viewerAnalyzerDefinitions(
	extCtx *azdext.ExtensionContext, open sessionFactory, options config.Options, output io.Writer, live *serviceSession,
) viewer.AnalyzerDefinitionLoader {
	return func(ctx context.Context, id, version string) (json.RawMessage, error) {
		if live != nil && live.apiVersion == version {
			return getAnalyzerDefinition(ctx, live.client, id)
		}
		request := &cobra.Command{}
		request.SetContext(ctx)
		request.SetErr(output)
		selected := options
		selected.APIVersion = version
		selected.DefaultAnalyzer = id
		session, err := open(request, extCtx, selected)
		if err != nil {
			return nil, err
		}
		defer session.close()
		return getAnalyzerDefinition(ctx, session.client, id)
	}
}

func newViewCommand(
	extCtx *azdext.ExtensionContext, open sessionFactory, openViewer viewerFactory,
) *cobra.Command {
	cmd := newAnalyzeCommand(extCtx, open, openViewer, true)
	cmd.Use = "view [FILE]"
	cmd.Short = "Open CU Viewer or view one local file"
	cmd.Long = "Open CU Viewer with no inputs, or analyze one local file and view its result.\n\n" +
		"With no inputs, add files in the browser and download completed JSON results there.\n" +
		"With a file, equivalent to analyze with --view, --output json, --output-file <FILE>.result.json, " +
		"--on-existing skip, and --time.\n" +
		"Override --output, --output-file, or --on-existing; use --time=false to disable timing. " +
		"Other analyze options also apply, but --view cannot be disabled.\n" +
		"At most one CLI file is supported; --source, --url, --pattern, and --recursive cannot be used.\n" +
		"--dry-run, --pretty, and --output-dir also cannot be used.\n" +
		"A skipped result must be complete successful JSON; if no result exists, analysis may incur charges.\n" +
		"Use --no-browser to print the ready Viewer URL to stderr without opening the default browser.\n" +
		"The local viewer runs until Ctrl+C."
	cmd.Example = `  azd ai cu view
    Open an empty Viewer and add local files from the browser.

  azd ai cu view invoice.pdf
    Analyze and view one file, or reopen invoice.pdf.result.json if it already exists.

  azd ai cu view --file invoice.pdf --analyzer prebuilt-invoice --on-existing reanalyze
    Analyze again with the selected analyzer and replace an existing result.

  azd ai cu view invoice.pdf --output markdown --output-file invoice.result.md
    View the complete response while saving Markdown to a custom path.`

	flags := cmd.Flags()
	flags.Lookup("file").Usage = "Select one local file instead of a positional argument"
	flags.Lookup("view").Usage = "View the result; --view=false is not supported by this command"
	flags.Lookup("output-file").Usage = "Save one result (default: <FILE>.result.json)"
	flags.Lookup("on-existing").Usage = "Existing results: error, skip, reanalyze; overrides CU_ON_EXISTS"
	runAnalyze := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		flags := cmd.Flags()
		enabled, err := flags.GetBool("view")
		if err != nil {
			return fmt.Errorf("read --view: %w", err)
		}
		if !enabled {
			return commandError(exterrors.CodeConflictingArguments,
				"--view=false cannot be used with the view command.",
				"Omit --view or use analyze without --view.")
		}
		if !flags.Changed("output-file") {
			files, err := flags.GetStringArray("file")
			if err != nil {
				return fmt.Errorf("read --file: %w", err)
			}
			var target string
			switch {
			case len(args) == 1 && len(files) == 0:
				target = args[0]
			case len(args) == 0 && len(files) == 1:
				target = files[0]
			}
			if target != "" {
				if err := flags.Set("output-file", target+".result.json"); err != nil {
					return fmt.Errorf("set default --output-file: %w", err)
				}
			}
		}
		return runAnalyze(cmd, args)
	}
	return cmd
}

func discoverViewerInputs(ctx context.Context, options analysis.InputOptions, shortcut bool) ([]analysis.Input, error) {
	count := len(options.Positional) + len(options.Files)
	if shortcut && count != 1 {
		return nil, commandError(exterrors.CodeConflictingArguments,
			"--view requires one local file when used with the view shortcut.",
			"Use analyze --view with explicit local files to view a batch.")
	}
	if len(options.Sources) != 0 || len(options.URLs) != 0 ||
		options.Pattern != nil || options.Recursive || count == 0 ||
		(len(options.Positional) != 0 && len(options.Files) != 0) {
		return nil, commandError(exterrors.CodeConflictingArguments,
			"--view requires explicit local file inputs and cannot be combined with "+
				"--source, --url, --pattern, or --recursive.",
			"Use positional files or repeat --file with analyze --view. The view shortcut accepts only one local file.")
	}
	selected := options.Positional
	if len(options.Files) != 0 {
		selected = options.Files
	}
	inputs := make([]analysis.Input, 0, count)
	seen := make(map[string]bool, count)
	for _, path := range selected {
		input, err := analysis.DiscoverFile(ctx, path)
		if err != nil {
			return nil, err
		}
		if seen[input.Path] {
			return nil, commandError("duplicate_input", "The same local file was selected more than once.",
				"Specify each source file once.")
		}
		seen[input.Path] = true
		inputs = append(inputs, input)
	}
	return inputs, nil
}

func viewSkippedAnalysis(
	cmd *cobra.Command, extCtx *azdext.ExtensionContext, open sessionFactory,
	plan analysis.Plan, options *analyzeOptions, openViewer viewerFactory,
) (resultErr error) {
	ctx := cmd.Context()
	output := plan.Outputs[0]
	response, analyzer, err := viewer.ReadSavedResult(*output.Path)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	if _, ok := interactiveTerminal(cmd.ErrOrStderr()); ok {
		path, err := filepath.Abs(*output.Path)
		if err != nil {
			path = *output.Path
		}
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(),
			actionText("default", "Reusing existing result: "+path)); err != nil {
			return fmt.Errorf("write reused result status: %w", err)
		}
	}
	session, err := openViewer(ctx, []analysis.Input{output.Input}, cmd.ErrOrStderr(), options.noBrowser)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, session.Close()) }()
	fieldOrders, err := viewer.NewFieldOrderStore(analyzer)
	if err != nil {
		return err
	}
	reportAnalyzer := options.service.DefaultAnalyzer
	if reportAnalyzer == "" {
		reportAnalyzer = analyzer
	}
	// The only output is skipped, so no client is needed to emit the normal skip record and report.
	execution, err := analysis.Execute(ctx, nil, plan, analysis.RunOptions{
		Analyzer: reportAnalyzer, Mode: cuclient.AnalysisModeAsync, Concurrency: options.concurrency, Usage: options.usage,
	})
	if err != nil {
		return err
	}
	if err := writeAnalyzeResult(cmd, extCtx.OutputFormat, execution, options.pretty); err != nil {
		return err
	}
	session.SetAnalyzerDefinitionLoader(analyzer, "", viewerAnalyzerDefinitions(extCtx, open, options.service, cmd.ErrOrStderr(), nil))
	return session.Show(ctx, response, fieldOrders)
}

func batchViewerResults(execution analysis.Execution, captured []viewer.BatchResult) []viewer.BatchResult {
	results := make([]viewer.BatchResult, len(execution.Records))
	for index, record := range execution.Records {
		results[index] = batchViewerResult(index, record, captured)
	}
	return results
}

func batchViewerResult(index int, record analysis.Record, captured []viewer.BatchResult) viewer.BatchResult {
	switch record.Status {
	case "succeeded":
		item := viewer.BatchResult{Analyzer: record.Analyzer}
		if captured != nil {
			item.Path, item.Message = captured[index].Path, captured[index].Message
		} else if record.Output != nil {
			item.Path = *record.Output
		}
		if item.Path == "" && item.Message == "" {
			item.Message = "No complete response is available for this file."
		}
		return item
	case "skipped":
		return viewer.BatchResult{Path: *record.Output, Reused: true}
	default:
		return viewer.BatchResult{Message: record.Error}
	}
}

func viewSkippedBatch(cmd *cobra.Command, extCtx *azdext.ExtensionContext, plan analysis.Plan, options *analyzeOptions,
	session analyzeViewer, load viewer.AnalyzerDefinitionLoader,
) error {
	analyzer := options.service.DefaultAnalyzer
	if analyzer == "" {
		var invalidResult error
		for _, output := range plan.Outputs {
			if err := cmd.Context().Err(); err != nil {
				return err
			}
			_, savedAnalyzer, err := viewer.ReadSavedResult(*output.Path)
			if err != nil {
				if invalidResult == nil {
					invalidResult = err
				}
				continue
			}
			analyzer = savedAnalyzer
			break
		}
		if analyzer == "" {
			return invalidResult
		}
	}
	execution, err := analysis.Execute(cmd.Context(), nil, plan, analysis.RunOptions{
		Analyzer: analyzer, Mode: cuclient.AnalysisModeAsync, Concurrency: options.concurrency, Usage: options.usage,
	})
	if err != nil {
		return err
	}
	if err := writeAnalyzeResult(cmd, extCtx.OutputFormat, execution, options.pretty); err != nil {
		return err
	}
	return session.ShowBatch(cmd.Context(), batchViewerResults(execution, nil), load)
}

func captureBatchResponse(directory string, captured []viewer.BatchResult) func(int, json.RawMessage) {
	return func(index int, response json.RawMessage) {
		// Markdown output remains unchanged; keep its original response only for this Viewer session.
		path := filepath.Join(directory, strconv.Itoa(index+1)+".json")
		if err := localio.Write(path, response, false); err != nil {
			captured[index].Message = "The complete response could not be staged for CU Viewer."
			return
		}
		captured[index].Path = path
	}
}
