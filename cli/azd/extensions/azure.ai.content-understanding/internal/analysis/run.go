// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
)

type RunOptions struct {
	Analyzer        string
	Mode            cuclient.AnalysisMode
	Concurrency     int
	Usage           bool
	Reuse           bool
	CaptureResponse bool
	// ResumeAnalysis reads the existing operation for a single input instead of submitting it.
	ResumeAnalysis cuclient.ResumeAnalysis
	// OnResponse receives each successfully published input's complete response in completion order.
	OnResponse func(index int, response json.RawMessage)
	// Selected replaces automatic scheduling with explicit requests for pending plan positions.
	Selected <-chan SelectedInput
	// ClientForVersion resolves the client for a version pinned by a Viewer selection.
	ClientForVersion func(context.Context, string) (cuclient.Client, error)
	// OnRecord receives a completed attempt after any result has been saved.
	OnRecord func(index int, record Record)
	// Progress can be called concurrently; implementations must serialize their output.
	Progress func(index int, input Input, active bool) error
}

// SelectedInput selects an analyzer for one input position in the original plan.
type SelectedInput struct {
	Index      int
	Analyzer   string
	APIVersion string
}

type Record struct {
	Input    string                    `json:"input"`
	Status   string                    `json:"status"`
	Analyzer string                    `json:"analyzerId,omitempty"`
	Output   *string                   `json:"output"`
	Usage    json.RawMessage           `json:"usage,omitempty"`
	Reuse    string                    `json:"reuse,omitempty"`
	Reason   string                    `json:"reason,omitempty"`
	Error    string                    `json:"error,omitempty"`
	Failure  *cuclient.AnalysisFailure `json:"-"`
}

type Execution struct {
	Records     []Record
	Stream      any
	Response    json.RawMessage
	BilledUsage *cuclient.Usage
}

type outcome struct {
	index    int
	analyzer string
	payload  any
	usage    json.RawMessage
	counters *cuclient.Usage
	response json.RawMessage
	err      error
}

type reportRecord struct {
	Input    string          `json:"input"`
	Status   string          `json:"status"`
	Analyzer string          `json:"analyzer,omitempty"`
	Output   *string         `json:"output"`
	Usage    json.RawMessage `json:"usage,omitempty"`
	Reuse    string          `json:"reuse,omitempty"`
	Reason   string          `json:"reason,omitempty"`
	Error    string          `json:"error,omitempty"`
}

type reportCounts struct {
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Skipped   int `json:"skipped"`
	Total     int `json:"total"`
}

type report struct {
	Schema      string          `json:"schema"`
	Analyzer    string          `json:"analyzer"`
	View        string          `json:"result_view"`
	Counts      reportCounts    `json:"counts"`
	Results     []reportRecord  `json:"results"`
	BilledUsage *cuclient.Usage `json:"billed_usage,omitempty"`
}

func Execute(ctx context.Context, client cuclient.Client, plan Plan, options RunOptions) (Execution, error) {
	if err := ctx.Err(); err != nil {
		return Execution{}, err
	}
	if len(plan.Outputs) == 0 {
		return Execution{}, invalid("empty_inputs", "Select at least one analysis input.")
	}
	if options.CaptureResponse && len(plan.Outputs) != 1 {
		return Execution{}, invalid("invalid_response_capture", "Complete response capture requires exactly one input.")
	}
	if options.ResumeAnalysis != nil && (len(plan.Outputs) != 1 || plan.Outputs[0].Skipped || options.Selected != nil) {
		return Execution{}, invalid("invalid_analysis_resume", "Resuming analysis requires exactly one non-skipped input.")
	}
	if err := cuclient.ValidateAnalyzerID(options.Analyzer); err != nil {
		return Execution{}, err
	}
	if options.Concurrency < 1 || options.Concurrency > 32 {
		return Execution{}, invalid("invalid_concurrency", "--concurrency must be between 1 and 32.")
	}
	if options.Mode != cuclient.AnalysisModeAsync && options.Mode != cuclient.AnalysisModeInline {
		return Execution{}, invalid("invalid_analysis_mode", "Select async or inline analysis.")
	}
	if options.Reuse && options.Mode == cuclient.AnalysisModeInline {
		return Execution{}, invalid("inline_reuse_unsupported", "Analysis reuse is not supported for inline analysis.")
	}
	result := Execution{Records: make([]Record, len(plan.Outputs))}
	var counters []*cuclient.Usage
	if options.Reuse && options.Usage {
		counters = make([]*cuclient.Usage, len(plan.Outputs))
	}
	inputs := make([]Input, len(plan.Outputs))
	var jobs []int
	for index, output := range plan.Outputs {
		inputs[index] = output.Input
		record := Record{
			Input: output.Input.Reference, Output: output.Path,
			Status: "failed", Error: "Analysis was stopped before completion.",
		}
		if output.Skipped {
			record.Status, record.Error, record.Reason = "skipped", "", "result file already exists"
		} else {
			jobs = append(jobs, index)
			if options.Selected != nil {
				record.Status, record.Error, record.Reason = "skipped", "", "not analyzed in Viewer"
			}
		}
		result.Records[index] = record
	}
	workCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	completed := analyzeInputs(workCtx, client, inputs, jobs, plan.LLMInput, options)
	var publishErr error
	var selectionErr error
	completedAnalysis := false
	for item := range completed {
		if item.index < 0 {
			selectionErr = item.err
			cancel()
			continue
		}
		record := &result.Records[item.index]
		if options.Selected != nil {
			record.Status, record.Reason, record.Analyzer = "failed", "", item.analyzer
		}
		if options.Reuse && len(item.usage) != 0 {
			completedAnalysis = true
			record.Reuse = reuseStatus(item.counters)
			if counters != nil {
				counters[item.index] = item.counters
			}
		}
		if item.err != nil {
			record.Error = safeDiagnostic(item.err)
			record.Failure, _ = errors.AsType[*cuclient.AnalysisFailure](item.err)
		} else if err := workCtx.Err(); err != nil {
			record.Error = safeDiagnostic(err)
		} else if err := publishOutcome(plan, options, item, record, &result); err != nil {
			record.Error = "The analysis result could not be saved."
			publishErr = errors.Join(publishErr, err)
			cancel()
		}
		if options.OnRecord != nil {
			options.OnRecord(item.index, *record)
		}
	}
	summary := makeReport(options.Analyzer, plan.LLMInput, result.Records)
	var totalsErr error
	if counters != nil && completedAnalysis {
		result.BilledUsage, totalsErr = sumBilledUsage(counters)
		summary.BilledUsage = result.BilledUsage
	}
	if plan.Report != "" {
		if err := savePayload(plan.Report, summary, false); err != nil {
			return result, &cuclient.Error{
				Kind: cuclient.ErrorService, Code: "report_write_failed",
				Message: "The analysis report could not be saved; completed result files were retained.", Cause: err,
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	if selectionErr != nil {
		return result, selectionErr
	}
	if publishErr != nil {
		return result, &cuclient.Error{
			Kind: cuclient.ErrorService, Code: "result_write_failed",
			Message: "An analysis result could not be saved; pending analyses were stopped.", Cause: publishErr,
		}
	}
	if totalsErr != nil {
		return result, totalsErr
	}
	if summary.Counts.Failed != 0 {
		var message strings.Builder
		fmt.Fprintf(&message, "%d analysis input(s) failed", summary.Counts.Failed)
		if options.Selected == nil {
			fmt.Fprintf(&message, " (analyzer: %s)", options.Analyzer)
		}
		message.WriteByte('.')
		for _, record := range result.Records {
			if record.Status == "succeeded" && record.Output != nil {
				message.WriteString(" Successful result files were retained.")
				break
			}
		}
		fmt.Fprintf(&message, "\nSummary: %d succeeded, %d failed, %d skipped.",
			summary.Counts.Succeeded, summary.Counts.Failed, summary.Counts.Skipped)
		var details strings.Builder
		shown := 0
		for index, record := range result.Records {
			if record.Status != "failed" {
				continue
			}
			diagnostic := fmt.Sprintf("\nInput %d: %s", index+1, record.Error)
			if details.Len()+len(diagnostic) > 1400 && shown != 0 {
				fmt.Fprintf(&details, "\n%d additional failed input(s).", summary.Counts.Failed-shown)
				break
			}
			if len(diagnostic) > 1400 {
				runes := []rune(diagnostic)
				diagnostic = string(runes[:min(len(runes), 300)]) + "..."
			}
			details.WriteString(diagnostic)
			shown++
		}
		return result, &cuclient.Error{
			Kind: cuclient.ErrorService, Code: "analysis_failed",
			Message: message.String() + details.String(),
			Suggestion: "Correct the reported input or analyzer problem before retrying. " +
				"Use --report-file on future runs to save all per-input outcomes.",
		}
	}
	return result, nil
}

func publishOutcome(plan Plan, options RunOptions, item outcome, record *Record, result *Execution) error {
	output := plan.Outputs[item.index]
	if output.Path != nil {
		if err := savePayload(*output.Path, item.payload, plan.Existing == "reanalyze"); err != nil {
			return err
		}
	} else {
		result.Stream = item.payload
		if options.Usage && !plan.LLMInput {
			result.Stream = struct {
				Result any             `json:"result"`
				Usage  json.RawMessage `json:"usage"`
			}{item.payload, item.usage}
		}
	}
	record.Status, record.Error, record.Analyzer = "succeeded", "", item.analyzer
	if options.CaptureResponse {
		result.Response = item.response
	}
	if options.OnResponse != nil {
		options.OnResponse(item.index, item.response)
	}
	record.Usage = json.RawMessage("null")
	if options.Usage {
		record.Usage = item.usage
	}
	return nil
}

func analyzeInputs(
	ctx context.Context, client cuclient.Client, inputs []Input, jobs []int, llm bool, options RunOptions,
) <-chan outcome {
	completed := make(chan outcome)
	var next atomic.Int64
	nextInput := func() (SelectedInput, bool) {
		if options.Selected != nil {
			select {
			case <-ctx.Done():
				return SelectedInput{}, false
			case input, ok := <-options.Selected:
				return input, ok
			}
		}
		position := int(next.Add(1) - 1)
		if position >= len(jobs) {
			return SelectedInput{}, false
		}
		return SelectedInput{Index: jobs[position], Analyzer: options.Analyzer}, true
	}
	var workers sync.WaitGroup
	for range min(options.Concurrency, len(jobs)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				selected, ok := nextInput()
				if !ok {
					return
				}
				index := selected.Index
				if index < 0 || index >= len(inputs) {
					completed <- outcome{
						index: -1, err: invalid("invalid_input_selection", "The selected input is not in the plan."),
					}
					return
				}
				itemCtx := ctx
				if len(inputs) > 1 {
					itemCtx = cuclient.WithTimingInput(ctx, index+1)
				}
				itemOptions := options
				itemOptions.Analyzer = selected.Analyzer
				selectedClient := client
				var item outcome
				if selected.APIVersion != "" {
					if options.ClientForVersion == nil {
						item.err = invalid("unsupported_selection_version", "This analysis cannot select an API version.")
					} else {
						selectedClient, item.err = options.ClientForVersion(itemCtx, selected.APIVersion)
					}
				}
				if item.err == nil {
					item = analyzeWithProgress(itemCtx, selectedClient, inputs[index], index, llm, itemOptions)
				}
				item.index, item.analyzer = index, selected.Analyzer
				if !options.CaptureResponse && options.OnResponse == nil {
					item.response = nil
				}
				// Drain all started jobs before closing the service session, including on cancellation.
				completed <- item
			}
		})
	}
	go func() {
		workers.Wait()
		close(completed)
	}()
	return completed
}

func analyzeWithProgress(
	ctx context.Context, client cuclient.Client, input Input, index int, llm bool, options RunOptions,
) outcome {
	if options.Progress != nil {
		if err := options.Progress(index, input, true); err != nil {
			return outcome{err: err}
		}
	}
	item := analyzeOne(ctx, client, input, llm, options)
	if options.Progress != nil {
		item.err = errors.Join(item.err, options.Progress(index, input, false))
	}
	return item
}

func analyzeOne(
	ctx context.Context, client cuclient.Client, input Input, llm bool, options RunOptions,
) outcome {
	if err := ctx.Err(); err != nil {
		return outcome{err: err}
	}
	var response cuclient.AnalyzeResponse
	var err error
	if options.ResumeAnalysis != nil {
		response, err = options.ResumeAnalysis(ctx)
	} else {
		response, err = submitAnalysis(ctx, client, input, options)
	}
	if err != nil {
		return outcome{err: err}
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(response.JSON, &envelope); err != nil || envelope == nil {
		return outcome{err: invalidAnalysisResponse()}
	}
	if nested := bytes.TrimSpace(envelope["result"]); len(nested) == 0 || nested[0] != '{' {
		return outcome{err: invalidAnalysisResponse()}
	}
	usage := envelope["usage"]
	if len(usage) == 0 {
		var err error
		usage, err = json.Marshal(response.Usage)
		if err != nil {
			return outcome{err: err}
		}
	}
	item := outcome{payload: response.JSON, usage: usage, response: response.JSON, counters: response.Usage}
	if llm {
		var requestedUsage json.RawMessage
		if options.Usage {
			requestedUsage = usage
		}
		item.payload, item.err = renderLLM(envelope["result"], requestedUsage)
	}
	return item
}

func submitAnalysis(
	ctx context.Context, client cuclient.Client, input Input, options RunOptions,
) (_ cuclient.AnalyzeResponse, resultErr error) {
	request := cuclient.AnalyzeRequest{
		AnalyzerID: options.Analyzer, Mode: options.Mode, Reuse: options.Reuse, Input: cuclient.Input{URL: input.URL},
	}
	if input.Path != "" {
		file, err := input.Open()
		if err != nil {
			return cuclient.AnalyzeResponse{}, err
		}
		defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
		request.Input.Body, request.Input.ContentType = file, "application/octet-stream"
	}
	if err := ctx.Err(); err != nil {
		return cuclient.AnalyzeResponse{}, err
	}
	return client.Analyze(ctx, request)
}

func invalidAnalysisResponse() error {
	return &cuclient.Error{
		Kind: cuclient.ErrorService, Code: "invalid_analysis_response",
		Message: "The CU client returned an invalid complete analysis response.",
	}
}

func savePayload(path string, payload any, replace bool) error {
	var body []byte
	if text, ok := payload.(string); ok {
		body = []byte(text)
	} else {
		var err error
		body, err = json.MarshalIndent(payload, "", "  ")
		if err != nil {
			return err
		}
		body = append(body, '\n')
	}
	return localio.Write(path, body, replace)
}

func makeReport(analyzer string, llm bool, records []Record) report {
	summary := report{
		Schema: "cu-cli/analyze-report/v1", Analyzer: analyzer, View: "full",
		Counts: reportCounts{Total: len(records)}, Results: make([]reportRecord, len(records)),
	}
	if llm {
		summary.View = "llm-input"
	}
	for index, record := range records {
		switch record.Status {
		case "succeeded":
			summary.Counts.Succeeded++
		case "skipped":
			summary.Counts.Skipped++
		case "failed":
			summary.Counts.Failed++
		}
		summary.Results[index] = reportRecord{
			Input: record.Input, Status: record.Status, Analyzer: record.Analyzer, Output: record.Output,
			Usage: record.Usage, Reuse: record.Reuse, Reason: record.Reason, Error: record.Error,
		}
	}
	return summary
}

func safeDiagnostic(err error) string {
	if errors.Is(err, context.Canceled) {
		return "Analysis was cancelled."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Analysis timed out."
	}
	if domain, ok := errors.AsType[*cuclient.Error](err); ok {
		message := domain.Message
		if domain.Suggestion != "" {
			message += " " + domain.Suggestion
		}
		return exterrors.Redact(message)
	}
	return "Analysis failed; check the input, authentication, and service availability."
}

// SafeDiagnostic returns a redacted diagnostic suitable for user-facing reports.
func SafeDiagnostic(err error) string {
	return safeDiagnostic(err)
}
