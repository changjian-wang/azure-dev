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
	"strings"
	"unicode/utf8"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

const maxSavedResultBytes = 64 * 1024 * 1024

type analyzeViewer interface {
	Show(context.Context, json.RawMessage, viewer.FieldOrderStore) error
	SetAnalyzerDefinitionLoader(id, version string, load viewer.AnalyzerDefinitionLoader)
	Close() error
}

type viewerFactory func(context.Context, analysis.Input, io.Writer) (analyzeViewer, error)

func prepareViewer(ctx context.Context, input analysis.Input, output io.Writer) (analyzeViewer, error) {
	return viewer.Prepare(ctx, input, output)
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
	cmd.Short = "Analyze and view one local file"
	cmd.Long = "Analyze and view one local file, or reopen its saved result.\n\n" +
		"Equivalent to analyze with --view, --output json, --output-file <FILE>.result.json, " +
		"--on-existing skip, and --time.\n" +
		"Override --output, --output-file, or --on-existing; use --time=false to disable timing. " +
		"Other analyze options also apply, but --view cannot be disabled.\n" +
		"Only one local file is supported; --source, --url, --pattern, and --recursive cannot be used.\n" +
		"--dry-run, --pretty, and --output-dir also cannot be used.\n" +
		"A skipped result must be complete successful JSON; if no result exists, analysis may incur charges.\n" +
		"The local viewer runs until Ctrl+C."
	cmd.Example = `  azd ai cu view invoice.pdf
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

func discoverViewerInput(ctx context.Context, options analysis.InputOptions) ([]analysis.Input, error) {
	if len(options.Sources) != 0 || len(options.URLs) != 0 ||
		options.Pattern != nil || options.Recursive || len(options.Positional)+len(options.Files) != 1 {
		return nil, commandError(exterrors.CodeConflictingArguments,
			"--view requires one local file and cannot be combined with --source, --url, "+
				"--pattern, --recursive, or multiple inputs.",
			"Select one local file supported by the analyzer, or omit --view.")
	}
	selected := options.Positional
	if len(options.Files) != 0 {
		selected = options.Files
	}
	input, err := analysis.DiscoverFile(ctx, selected[0])
	if err != nil {
		return nil, err
	}
	return []analysis.Input{input}, nil
}

func viewSkippedAnalysis(
	cmd *cobra.Command, extCtx *azdext.ExtensionContext, open sessionFactory,
	plan analysis.Plan, options *analyzeOptions, openViewer viewerFactory,
) (resultErr error) {
	ctx := cmd.Context()
	output := plan.Outputs[0]
	response, err := localio.ReadBytes(*output.Path, maxSavedResultBytes)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return commandError(exterrors.CodeViewerResultInvalid, "The skipped result could not be read.",
			"Use an existing, readable CU JSON result of at most 64 MiB, or omit --view to only skip analysis.")
	}
	analyzer, err := savedResultAnalyzer(response)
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
	session, err := openViewer(ctx, output.Input, cmd.ErrOrStderr())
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

func savedResultAnalyzer(raw []byte) (string, error) {
	var response struct {
		Status string `json:"status"`
		Result struct {
			AnalyzerID string `json:"analyzerId"`
			APIVersion string `json:"apiVersion"`
			Contents   []struct {
				Kind string `json:"kind"`
			} `json:"contents"`
		} `json:"result"`
	}
	if utf8.Valid(raw) && json.Unmarshal(raw, &response) == nil &&
		strings.EqualFold(response.Status, "Succeeded") && len(response.Result.Contents) > 0 &&
		cuclient.ValidateAnalyzerID(response.Result.AnalyzerID) == nil {
		api := response.Result.APIVersion
		normalized, versionErr := cuclient.NormalizeAPIVersion(api)
		hasKinds := true
		for _, content := range response.Result.Contents {
			hasKinds = hasKinds && strings.TrimSpace(content.Kind) != ""
		}
		if versionErr == nil && normalized == api && hasKinds {
			return response.Result.AnalyzerID, nil
		}
	}
	return "", commandError(exterrors.CodeViewerResultInvalid,
		"The saved response is not a complete successful analysis with an analyzer, API version, and content.",
		"Select the full JSON saved by analyze --output json, without an extra wrapper or edits.")
}
