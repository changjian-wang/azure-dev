// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"context"
	"encoding/json"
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

	output := &onDemandOutput{writer: cmd.ErrOrStderr()}
	page, err := prepare(cmd.Context(), nil, output)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, page.Close()) }()

	var lock sync.Mutex
	var live *serviceSession
	closed := false
	defer func() {
		lock.Lock()
		defer lock.Unlock()
		closed = true
		if live != nil {
			live.close()
		}
	}()
	connect := func(ctx context.Context) (*serviceSession, error) {
		lock.Lock()
		defer lock.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if closed {
			return nil, context.Canceled
		}
		if live == nil {
			request := &cobra.Command{}
			request.SetContext(ctx)
			request.SetErr(output)
			session, err := open(request, extCtx, options.service)
			if err != nil {
				return nil, err
			}
			if _, err := analysisMode(options.inline, session.apiVersion); err != nil {
				session.close()
				return nil, err
			}
			live = session
		}
		return live, nil
	}
	return page.ShowOnDemand(cmd.Context(), viewer.OnDemandOptions{
		Concurrency: options.concurrency, FixedAnalyzer: options.service.DefaultAnalyzer,
		List: func(ctx context.Context) ([]string, error) {
			session, err := connect(ctx)
			if err != nil {
				return nil, err
			}
			return readyViewerAnalyzers(ctx, session.client)
		},
		ReadForRecommendation: func(ctx context.Context, input analysis.Input, firstPageOnly bool) (json.RawMessage, error) {
			file, err := input.Open()
			if err != nil {
				return nil, err
			}
			session, err := connect(ctx)
			if err != nil {
				return nil, errors.Join(err, file.Close())
			}
			response, err := session.client.Analyze(ctx, cuclient.AnalyzeRequest{
				AnalyzerID:    "prebuilt-read",
				Mode:          cuclient.AnalysisModeAsync,
				FirstPageOnly: firstPageOnly,
				Input:         cuclient.Input{Body: file, ContentType: "application/octet-stream"},
			})
			return response.JSON, errors.Join(err, file.Close())
		},
		Analyze: func(ctx context.Context, destination analysis.Output, id string, resume cuclient.ResumeAnalysis) error {
			session, err := connect(ctx)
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
				analysis.Plan{Outputs: []analysis.Output{destination}, Existing: "error"},
				analysis.RunOptions{Analyzer: id, Mode: mode, Concurrency: 1, Usage: options.usage, Reuse: options.reuse,
					ResumeAnalysis: resume})
			if options.reuse {
				err = errors.Join(err, writeAnalyzeReuse(output, []analysis.Input{destination.Input}, execution))
			}
			if err != nil && len(execution.Records) == 1 && execution.Records[0].Failure != nil {
				failure := *execution.Records[0].Failure
				failure.Err = err
				return &failure
			}
			return err
		},
		Definition: func(ctx context.Context, id, version string) (json.RawMessage, error) {
			session, err := connect(ctx)
			if err != nil {
				return nil, err
			}
			service := options.service
			service.Endpoint = session.endpoint
			return viewerAnalyzerDefinitions(extCtx, open, service, output, session)(ctx, id, version)
		},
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
