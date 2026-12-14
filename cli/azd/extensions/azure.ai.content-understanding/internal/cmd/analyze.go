// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/preview"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/fatih/color"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

type analyzeOptions struct {
	service      config.Options
	input        analysis.InputOptions
	output       analysis.OutputOptions
	pattern      string
	concurrency  int
	pollingMS    int
	inline       bool
	reuse        bool
	usage        bool
	dryRun       bool
	yes          bool
	pretty       bool
	view         bool
	noBrowser    bool
	viewShortcut bool
	timing       bool
}

func newAnalyzeCommand(
	extCtx *azdext.ExtensionContext, open sessionFactory, openViewer viewerFactory, viewShortcut bool,
) *cobra.Command {
	options := &analyzeOptions{viewShortcut: viewShortcut}
	existingDefault, outputDefault := "", ""
	if viewShortcut {
		existingDefault, outputDefault = "skip", "json"
	}
	cmd := &cobra.Command{
		Use: "analyze [INPUTS...]", Short: "Analyze local files, directories, or HTTPS URLs",
		Long: "Analyze local files, directories, or HTTPS URLs using Microsoft Entra authentication.\n\n" +
			"Uses prebuilt-layout when no analyzer is specified or configured.\n" +
			"Results use YAML front matter and Markdown by default. Batches save source-relative result files.\n" +
			"Single-result terminal output is pretty by default, including when redirected.\n" +
			"Use --pretty=false for original content. Do not specify --pretty when saving results.\n" +
			"--llm-input is removed: use --output markdown or json. --output none is no longer supported.\n" +
			"Use --output json for complete JSON, or --dry-run to inspect the plan without service calls.\n" +
			"Use --reuse to request best-effort service-side reuse with async analysis. " +
			"Use --usage to also show billed usage, excluding confirmed reused results.\n" +
			"Use --view for explicit local files supported by the selected analysis API and analyzer, including ZIP. " +
			"The browser uses the complete response, independently of output format. " +
			"For a batch, the Viewer opens a collapsible file list alongside the source and result. " +
			"In a terminal without --analyzer or --no-prompt, choose an analyzer and start each pending file in Viewer. " +
			"Without inputs, --view opens an empty Viewer where you can add files and download their JSON results. " +
			"Formats without a preview still show analysis results. For PDFs, an adjacent <PDF>.labels.json is loaded automatically. " +
			"Use --no-browser with --view to print the ready Viewer URL to stderr without opening the default browser. " +
			"The local viewer runs until Ctrl+C.\n" +
			"When an existing result is skipped, --view opens the saved JSON at the planned output path " +
			"without reanalyzing.\n" +
			"The Viewer page is bundled with this extension; no resource download or update check is needed.",
		Example: `  azd ai cu analyze invoice.pdf
    Analyze one file using the configured analyzer, or prebuilt-layout if unset.

  azd ai cu analyze invoice.pdf --analyzer prebuilt-invoice --output json
    Extract invoice fields and return the complete response as JSON.

  azd ai cu analyze --url "https://example.com/document.pdf" --analyzer prebuilt-layout
    Analyze an HTTPS URL without downloading the file locally.

  azd ai cu analyze --source ./documents --output-dir ./results
    Analyze immediate files in a directory and save results under ./results.

  azd ai cu analyze --source ./documents --pattern '*.pdf' --recursive --output-dir ./results
    Analyze matching PDF files recursively and preserve their relative paths.

  azd ai cu analyze invoice.pdf --output markdown --output-file invoice.md
    Save YAML front matter and Markdown for generative AI model input.

  azd ai cu analyze invoice.pdf --pretty
    Pretty-print Markdown and tables in the terminal; wide tables use labeled cards.

  azd ai cu analyze invoice.pdf --analyzer prebuilt-invoice --view
    Analyze and view a local file; compare an adjacent invoice.pdf.labels.json when present.

  azd ai cu analyze first.pdf second.pdf --view --output json
    Analyze local files and switch between their results in one Viewer session.

  azd ai cu analyze --view
    Open the Viewer, add local files, and analyze them individually.

  azd ai cu analyze my-files.zip --view
    Analyze one ZIP and preview supported outer members or PDFs in one nested ZIP.

  azd ai cu analyze invoice.pdf --analyzer prebuilt-invoice --view \
    --output json --output-file invoice.pdf.result.json --on-existing skip
    Open existing JSON without reanalyzing, or analyze once and save the result if the file is absent.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			stdin, _ := cmd.InOrStdin().(*os.File)
			return exterrors.FromError(runAnalyzeCommand(cmd, extCtx, open, openViewer, options, args,
				azdext.IsInteractiveTerminal(stdin)))
		},
	}
	flags := cmd.Flags()
	flags.StringArrayVar(&options.input.Files, "file", nil, "Local file (repeatable; cannot mix input modes)")
	flags.StringArrayVar(&options.input.Sources, "source", nil, "Directory (repeatable; cannot mix input modes)")
	flags.StringArrayVar(&options.input.URLs, "url", nil, "HTTPS input URL (repeatable; cannot mix input modes)")
	flags.StringVar(&options.pattern, "pattern", "", "Source-relative fnmatch pattern; requires --source")
	flags.BoolVarP(&options.input.Recursive, "recursive", "r", false,
		"Discover files recursively, excluding hidden directories")
	flags.StringVarP(&options.service.DefaultAnalyzer, "analyzer", "a", "",
		"Analyzer ID (default: configured analyzer or prebuilt-layout)")
	flags.StringVar(&options.service.Endpoint, "endpoint", "", "Microsoft Foundry resource endpoint")
	flags.StringVar(&options.service.APIVersion, "api-version", "",
		"CU API version (default: resolved setting or 2025-11-01)")
	flags.BoolVarP(&options.inline, "inline", "i", false, "Use preview inline analysis; never falls back to async")
	flags.BoolVar(&options.reuse, "reuse", false, "Request best-effort service-side reuse of previous analysis (async only)")
	flags.BoolVar(&options.usage, "usage", false,
		"Include usage in Markdown front matter, JSON output, summaries, and reports")
	flags.BoolVar(&options.timing, "time", viewShortcut, timingHelp)
	flags.BoolVarP(&options.pretty, "pretty", "p", true,
		"Pretty-print terminal output; false keeps original content; do not specify when saving results")
	flags.StringVar(&options.output.File, "output-file", "", "Save one result to this file")
	flags.StringVarP(&options.output.Directory, "output-dir", "d", "", "Save source-relative result files in this directory")
	flags.StringVar(&options.output.Existing, "on-existing", existingDefault,
		"Existing results: error, skip, reanalyze (default: CU_ON_EXISTS or error)")
	flags.BoolVar(&options.dryRun, "dry-run", false,
		"Plan without analyzing, prompting, creating directories, or writing files")
	flags.BoolVarP(&options.yes, "yes", "y", false, "Confirm batches larger than 50 inputs without prompting")
	flags.StringVar(&options.output.Report, "report-file", "", "Save a new cu-cli/analyze-report/v1 report; never overwrite")
	flags.IntVarP(&options.concurrency, "concurrency", "j", 4, "Concurrent analyses (1-32)")
	flags.IntVar(&options.pollingMS, "polling-ms", 0, fmt.Sprintf(
		"Async polling interval in milliseconds (%d-%d) without a service retry-after header (default: CU_POLLING_MS or %d)",
		minPollingMS, maxPollingMS, cuclient.DefaultPollInterval.Milliseconds()))
	flags.BoolVar(&options.view, "view", viewShortcut,
		"View results for local files, or add files in the Viewer when no inputs are given")
	flags.BoolVar(&options.noBrowser, "no-browser", false,
		"Print the ready Viewer URL without opening the default browser (requires Viewer)")
	return azdext.RegisterFlagOptions(cmd, azdext.FlagOptions{
		Name: "output", AllowedValues: []string{"default", "markdown", "json"},
		Default: outputDefault,
		Usage:   "Result format: default or markdown (YAML front matter and Markdown), json (complete response)",
	})
}

func runAnalyzeCommand(
	cmd *cobra.Command, extCtx *azdext.ExtensionContext, open sessionFactory, openViewer viewerFactory,
	options *analyzeOptions, args []string, interactive bool,
) (resultErr error) {
	ctx := cmd.Context()
	if err := ctx.Err(); err != nil {
		return err
	}
	switch extCtx.OutputFormat {
	case "default", "markdown":
		options.output.LLMInput = true
	case "json":
		options.output.LLMInput = false
	default:
		return commandError("invalid_output_format", "Unsupported analyze output format: "+extCtx.OutputFormat+".",
			"Use --output default, markdown, or json; none is no longer supported.")
	}
	for _, name := range []string{"output-file", "output-dir"} {
		if cmd.Flags().Changed(name) {
			if cmd.Flags().Changed("pretty") {
				return commandError("conflicting_analyze_options",
					"--pretty is not applicable with --"+name+", even when false.",
					"Remove --pretty to save results, or remove --"+name+" to preview terminal content.")
			}
			options.pretty = false
		}
	}
	if options.dryRun && options.yes {
		return commandError("dry_run_confirmation",
			"--dry-run cannot be combined with --yes.", "Remove --yes when planning.")
	}
	if options.view && options.dryRun {
		return commandError(exterrors.CodeConflictingArguments,
			"--view cannot be combined with --dry-run because no analysis result is produced.",
			"Omit --view when planning, or omit --dry-run to analyze and view.")
	}
	if !options.view && (options.noBrowser || cmd.Flags().Changed("no-browser")) {
		return commandError(exterrors.CodeConflictingArguments,
			"--no-browser requires --view.", "Add --view to start Viewer, or omit --no-browser.")
	}
	if options.inline && options.reuse {
		return commandError(exterrors.CodeConflictingArguments,
			"--reuse cannot be combined with --inline.", "Remove --inline to request reuse with async analysis.")
	}
	if options.concurrency < 1 || options.concurrency > 32 {
		return commandError("invalid_concurrency", "--concurrency must be between 1 and 32.", "Use -j 1 through -j 32.")
	}
	for _, name := range []string{"file", "source", "url", "analyzer", "output-file", "output-dir", "report-file"} {
		if cmd.Flags().Changed(name) && cmd.Flags().Lookup(name).Value.String() == "" {
			return commandError("empty_analyze_option",
				"Analyze options must not be empty.", "Remove the empty option or supply a value.")
		}
	}
	if options.service.DefaultAnalyzer != "" {
		if err := cuclient.ValidateAnalyzerID(options.service.DefaultAnalyzer); err != nil {
			return err
		}
	}
	options.input.Positional = args
	if cmd.Flags().Changed("pattern") {
		options.input.Pattern = &options.pattern
	}
	if !cmd.Flags().Changed("on-existing") && options.output.Existing == "" {
		var found bool
		options.output.Existing, found = os.LookupEnv("CU_ON_EXISTS")
		if !found {
			options.output.Existing = "error"
		}
	}
	pollInterval, err := analyzePollInterval(cmd.Flags().Changed("polling-ms"), options.pollingMS, os.LookupEnv)
	if err != nil {
		return err
	}
	options.service.PollInterval = pollInterval
	input := options.input
	if options.view && len(args)+len(input.Files)+len(input.Sources)+len(input.URLs) == 0 &&
		input.Pattern == nil && !input.Recursive {
		return runOnDemand(cmd, extCtx, open, openViewer, options)
	}
	discover := analysis.Discover
	if options.view {
		discover = func(ctx context.Context, input analysis.InputOptions) ([]analysis.Input, error) {
			return discoverViewerInputs(ctx, input, options.viewShortcut)
		}
	}
	inputs, err := discover(ctx, options.input)
	if err != nil {
		return err
	}
	plan, err := analysis.PlanOutputs(inputs, options.output)
	if err != nil {
		return err
	}
	if !options.dryRun && len(plan.Outputs) > 1 {
		if cmd.Flags().Changed("pretty") {
			return commandError("conflicting_analyze_options",
				"--pretty is not applicable when saving batch results, even when false.",
				"Remove --pretty to save batch results, or select one input without a result destination "+
					"to pretty-print terminal content.")
		}
		options.pretty = false
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var view analyzeViewer
	batch := options.view && len(inputs) > 1
	fileAnalysis := batch && interactive && !extCtx.NoPrompt && !cmd.Flags().Changed("analyzer")
	var captured []viewer.BatchResult
	var onResponse func(int, json.RawMessage)
	if options.view {
		if !batch && plan.Outputs[0].Skipped {
			return viewSkippedAnalysis(cmd, extCtx, open, plan, options, openViewer)
		}
		view, err = openViewer(ctx, inputs, cmd.ErrOrStderr(), options.noBrowser)
		if err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, view.Close()) }()
		if batch {
			allSkipped := !slices.ContainsFunc(plan.Outputs, func(output analysis.Output) bool { return !output.Skipped })
			if allSkipped {
				return viewSkippedBatch(cmd, extCtx, plan, options, view,
					viewerAnalyzerDefinitions(extCtx, open, options.service, cmd.ErrOrStderr(), nil))
			}
			if options.output.LLMInput {
				directory, err := os.MkdirTemp("", "cu-viewer-results-")
				if err != nil {
					return commandError(exterrors.CodeViewerResultInvalid,
						"A local staging directory for Viewer results could not be created.",
						"Check temporary-directory access or use --output json.")
				}
				defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(directory)) }()
				captured = make([]viewer.BatchResult, len(inputs))
				onResponse = captureBatchResponse(directory, captured)
			}
		}
	}
	if !options.dryRun && len(inputs) > 50 && !options.yes && extCtx.NoPrompt {
		return commandError("confirmation_required", "Analyzing more than 50 inputs requires cost confirmation.",
			"Pass --yes to confirm the batch in non-interactive mode.")
	}
	session, err := open(cmd, extCtx, options.service)
	if err != nil {
		return err
	}
	defer session.close()
	if session.analyzer == "" {
		return commandError("missing_analyzer",
			"No analyzer was selected.", "Pass --analyzer or configure CU_DEFAULT_ANALYZER.")
	}
	if err := cuclient.ValidateAnalyzerID(session.analyzer); err != nil {
		return err
	}
	var fieldOrders viewer.FieldOrderStore
	if view != nil && !batch {
		fieldOrders, err = viewer.NewFieldOrderStore(session.analyzer)
		if err != nil {
			return err
		}
	}
	mode, err := analysisMode(options.inline, session.apiVersion)
	if err != nil {
		return err
	}
	if options.dryRun {
		return writeAnalyzeJSON(cmd, plan.Preview(session.analyzer), options.pretty)
	}
	if len(inputs) > 50 && !options.yes {
		message := fmt.Sprintf("Analyze %d inputs with '%s'? This may incur cost.", len(inputs), session.analyzer)
		if fileAnalysis {
			message = fmt.Sprintf("Allow analyzing up to %d files from Viewer? This may incur cost.", len(inputs))
		}
		confirmed, err := session.confirm(ctx, message)
		if err != nil {
			return err
		}
		if !confirmed {
			return &cuclient.Error{
				Kind: cuclient.ErrorCancelled, Code: "analysis_not_confirmed", Message: "Analysis was not confirmed.",
			}
		}
	}
	progressWriter, progressFormat := cmd.OutOrStdout(), extCtx.OutputFormat
	if view != nil {
		// Viewer runs print status to stderr, so progress there cannot corrupt structured stdout.
		progressWriter, progressFormat = cmd.ErrOrStderr(), "default"
	}
	var beforeAnalysis func() error
	if !fileAnalysis && slices.ContainsFunc(plan.Outputs, func(output analysis.Output) bool { return !output.Skipped }) {
		beforeAnalysis = session.extraHeadersNotice
	}
	var selectedClient func(context.Context, string) (cuclient.Client, error)
	run := func(ctx context.Context, selections <-chan analysis.SelectedInput, onRecord func(int, analysis.Record),
	) (analysis.Execution, error) {
		timingCtx, flushTiming := collectCUTiming(ctx, cmd.ErrOrStderr(), options.timing)
		execution, err := executeAnalysis(timingCtx, progressWriter, progressFormat, beforeAnalysis,
			func(ctx context.Context, progress func(int, analysis.Input, bool) error) (analysis.Execution, error) {
				return analysis.Execute(ctx, session.client, plan, analysis.RunOptions{
					Analyzer: session.analyzer, Mode: mode, Concurrency: options.concurrency, Usage: options.usage,
					Reuse: options.reuse, Progress: progress, CaptureResponse: options.view && !batch,
					OnResponse: onResponse, Selected: selections, ClientForVersion: selectedClient, OnRecord: onRecord,
				})
			})
		flushTiming()
		if options.reuse {
			err = errors.Join(err, writeAnalyzeReuse(cmd.ErrOrStderr(), inputs, execution))
		}
		return execution, err
	}
	var load viewer.AnalyzerDefinitionLoader
	if view != nil {
		serviceOptions := options.service
		serviceOptions.Endpoint = session.endpoint
		load = viewerAnalyzerDefinitions(extCtx, open, serviceOptions, cmd.ErrOrStderr(), session)
	}
	if fileAnalysis {
		output := &onDemandOutput{writer: cmd.ErrOrStderr()}
		connect, closeServices := viewerServicePool(extCtx, open, options.service, output, session)
		defer closeServices()
		pinned := cmd.Flags().Changed("api-version") && options.service.APIVersion != ""
		catalog := viewerCatalog(connect, session.apiVersion, pinned, options.inline)
		selectedClient = func(ctx context.Context, version string) (cuclient.Client, error) {
			session, err := connect(ctx, version)
			if err != nil {
				return nil, err
			}
			return session.client, nil
		}
		return view.ShowFileAnalysis(ctx, plan, catalog, viewerDefinitionLoader(connect),
			func(ctx context.Context, selected <-chan analysis.SelectedInput, publish func(int, viewer.BatchResult)) error {
				execution, err := run(ctx, selected, func(index int, record analysis.Record) {
					publish(index, batchViewerResult(index, record, captured))
				})
				if err != nil {
					return err
				}
				return writeAnalyzeResult(cmd, extCtx.OutputFormat, execution, options.pretty)
			})
	}
	execution, err := run(ctx, nil, nil)
	if err != nil {
		analysisError, partial := errors.AsType[*cuclient.Error](err)
		if !batch || !partial || analysisError.Code != "analysis_failed" || ctx.Err() != nil ||
			!slices.ContainsFunc(execution.Records, func(record analysis.Record) bool { return record.Status != "failed" }) {
			return err
		}
	} else if err := writeAnalyzeResult(cmd, extCtx.OutputFormat, execution, options.pretty); err != nil {
		return err
	}
	if view != nil {
		if batch {
			viewErr := view.ShowBatch(ctx, batchViewerResults(execution, captured), load)
			if err != nil && ctx.Err() != nil && errors.Is(viewErr, ctx.Err()) {
				return err
			}
			return errors.Join(err, viewErr)
		}
		view.SetAnalyzerDefinitionLoader(session.analyzer, session.apiVersion,
			load)
		err := view.Show(ctx, execution.Response, fieldOrders)
		if err != nil && ctx.Err() == nil {
			_, diagnosticErr := fmt.Fprintln(cmd.ErrOrStderr(),
				"Analysis completed, but CU Viewer could not be opened. Existing output and saved files were retained.")
			if diagnosticErr != nil {
				return errors.Join(err, fmt.Errorf("write viewer failure status: %w", diagnosticErr))
			}
		}
		return err
	}
	return nil
}

func analysisMode(inline bool, apiVersion string) (cuclient.AnalysisMode, error) {
	if !inline {
		return cuclient.AnalysisModeAsync, nil
	}
	if apiVersion == cuclient.DefaultAPIVersion {
		return "", commandError("inline_requires_preview", "Inline analysis requires a preview API version.",
			"Select a YYYY-MM-DD-preview API version or omit --inline.")
	}
	return cuclient.AnalysisModeInline, nil
}

func writeAnalyzeReuse(writer io.Writer, inputs []analysis.Input, result analysis.Execution) error {
	for index, record := range result.Records {
		if record.Reuse == "" {
			continue
		}
		if index >= len(inputs) {
			return errors.New("Analysis reuse status has no matching input.")
		}
		if _, err := fmt.Fprintf(writer, "Input %d (%s): %s\n", index+1, analysisTarget(inputs[index]), record.Reuse); err != nil {
			return fmt.Errorf("write analysis reuse status: %w", err)
		}
	}
	if result.BilledUsage != nil {
		usage, err := json.Marshal(result.BilledUsage)
		if err != nil {
			return fmt.Errorf("encode billed analysis usage: %w", err)
		}
		if _, err := fmt.Fprintf(writer, "Billed usage: %s\n", usage); err != nil {
			return fmt.Errorf("write billed analysis usage: %w", err)
		}
	}
	return nil
}

func writeAnalyzeResult(cmd *cobra.Command, format string, execution analysis.Execution, pretty bool) error {
	ctx := cmd.Context()
	if execution.Stream != nil {
		if text, ok := execution.Stream.(string); ok && format != "json" {
			if err := ctx.Err(); err != nil {
				return err
			}
			if pretty {
				width, useColor := 80, false
				if file, ok := cmd.OutOrStdout().(*os.File); ok && azdext.IsInteractiveTerminal(file) {
					var err error
					width, _, err = term.GetSize(int(file.Fd())) //nolint:gosec // File descriptor fits in int.
					if err != nil {
						return fmt.Errorf("read preview terminal size: %w", err)
					}
					useColor = !color.NoColor
				}
				return preview.Render(ctx, cmd.OutOrStdout(), text, width, useColor)
			}
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), text); err != nil {
				return fmt.Errorf("write CU result: %w", err)
			}
			return nil
		}
		return writeAnalyzeJSON(cmd, execution.Stream, pretty)
	}

	return writeServiceResult(cmd, format, execution.Records)
}

func writeAnalyzeJSON(cmd *cobra.Command, result any, pretty bool) error {
	if !pretty {
		return writeServiceResult(cmd, "json", result)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("encode CU result: %w", err)
	}
	useColor := false
	if file, ok := cmd.OutOrStdout().(*os.File); ok {
		useColor = azdext.IsInteractiveTerminal(file) && !color.NoColor
	}
	return preview.RenderJSON(cmd.Context(), cmd.OutOrStdout(), data, useColor)
}

const minPollingMS, maxPollingMS = 50, 60000

func analyzePollInterval(changed bool, flag int, lookup func(string) (string, bool)) (time.Duration, error) {
	value, source := flag, "--polling-ms"
	if !changed {
		raw, found := lookup("CU_POLLING_MS")
		if !found {
			return cuclient.DefaultPollInterval, nil
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			parsed = -1
		}
		value, source = parsed, "CU_POLLING_MS"
	}
	if value < minPollingMS || value > maxPollingMS {
		return 0, commandError("invalid_polling_interval",
			fmt.Sprintf("%s must be an integer from %d to %d milliseconds.", source, minPollingMS, maxPollingMS),
			fmt.Sprintf("Use --polling-ms or CU_POLLING_MS with a value such as %d.",
				cuclient.DefaultPollInterval.Milliseconds()))
	}
	return time.Duration(value) * time.Millisecond, nil
}
