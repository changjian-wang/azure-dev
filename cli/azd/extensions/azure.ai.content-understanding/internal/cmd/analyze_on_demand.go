// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"errors"
	"io"
	"sync"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/viewer"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
)

func runOnDemand(
	cmd *cobra.Command, extCtx *azdext.ExtensionContext, open sessionFactory, prepare viewerFactory,
	options *analyzeOptions,
) (resultErr error) {
	if extCtx.NoPrompt {
		return commandError(exterrors.CodeConflictingArguments, "Opening Viewer with no inputs requires interaction.",
			"Omit --no-prompt or specify local files on the command line.")
	}
	for _, flag := range []string{"output-file", "output-dir", "report-file", "pretty", "on-existing", "yes"} {
		if cmd.Flags().Changed(flag) {
			return commandError(exterrors.CodeConflictingArguments, "--"+flag+" requires CLI file inputs when using --view.",
				"Specify local files or omit the flag and download results from Viewer.")
		}
	}
	if cmd.Flags().Changed("output") && extCtx.OutputFormat != "json" {
		return commandError(exterrors.CodeConflictingArguments, "An empty Viewer only offers JSON result downloads.",
			"Omit --output or use --output json.")
	}
	version := options.service.APIVersion
	if version != "" {
		if _, err := cuclient.NormalizeAPIVersion(version); err != nil {
			return err
		}
		if _, err := analysisMode(options.inline, version); err != nil {
			return err
		}
	}

	output := &onDemandOutput{writer: cmd.ErrOrStderr()}
	page, err := prepare(cmd.Context(), nil, output, options.noBrowser)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, page.Close()) }()

	connect, closeServices := viewerServicePool(extCtx, open, options.service, output, nil)
	defer closeServices()
	catalog := viewerCatalog(connect, version, version != "" && cmd.Flags().Changed("api-version"), options.inline)
	return page.ShowOnDemand(cmd.Context(), viewer.OnDemandOptions{
		Concurrency: options.concurrency, FixedAnalyzer: options.service.DefaultAnalyzer, Catalog: catalog,
		Analyze: func(
			ctx context.Context, outputFile analysis.Output, id, version string, resume cuclient.ResumeAnalysis,
		) error {
			session, err := connect(ctx, version)
			if err != nil {
				return &cuclient.AnalysisFailure{Err: err, Retryable: resume == nil, Resume: resume}
			}
			mode, err := analysisMode(options.inline, session.apiVersion)
			if err != nil {
				return &cuclient.AnalysisFailure{Err: err, Retryable: resume == nil, Resume: resume}
			}
			ctx, flush := collectCUTiming(ctx, output, options.timing)
			defer flush()
			execution, err := analysis.Execute(ctx, session.client,
				analysis.Plan{Outputs: []analysis.Output{outputFile}, Existing: "error"},
				analysis.RunOptions{Analyzer: id, Mode: mode, Concurrency: 1, Usage: options.usage, Reuse: options.reuse,
					ResumeAnalysis: resume})
			if options.reuse {
				err = errors.Join(err, writeAnalyzeReuse(output, []analysis.Input{outputFile.Input}, execution))
			}
			if err != nil && len(execution.Records) == 1 && execution.Records[0].Failure != nil {
				failure := *execution.Records[0].Failure
				failure.Err = err
				return &failure
			}
			return err
		},
		Definition: viewerDefinitionLoader(connect),
	})
}

type onDemandOutput struct {
	mu     sync.Mutex
	writer io.Writer
}

func (out *onDemandOutput) Write(body []byte) (int, error) {
	out.mu.Lock()
	defer out.mu.Unlock()
	return out.writer.Write(body)
}
