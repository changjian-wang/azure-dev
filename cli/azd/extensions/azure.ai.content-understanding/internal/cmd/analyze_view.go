// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/spf13/cobra"
)

const maxSavedResultBytes = 64 * 1024 * 1024

type analyzeViewer interface {
	Show(context.Context, json.RawMessage, viewer.FieldOrderStore) error
	Close() error
}

type viewerFactory func(context.Context, analysis.Input, io.Writer) (analyzeViewer, error)

func prepareViewer(ctx context.Context, input analysis.Input, output io.Writer) (analyzeViewer, error) {
	return viewer.Prepare(ctx, input, output)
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
	cmd *cobra.Command, format string, plan analysis.Plan, options *analyzeOptions, openViewer viewerFactory,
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
	if err := writeAnalyzeResult(cmd, format, execution, options.pretty); err != nil {
		return err
	}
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
