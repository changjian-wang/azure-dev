// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"sync"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/localio"
)

// BatchAnalysisRunner runs the CLI pipeline for selected files and publishes each outcome.
type BatchAnalysisRunner func(context.Context, <-chan analysis.SelectedInput, func(int, BatchResult)) error

type fileAnalysis struct {
	mu           sync.RWMutex
	files        []batchEntry
	analyzers    []string
	plan         analysis.Plan
	selected     chan analysis.SelectedInput
	pending      int
	lastAnalyzer string
	lastType     string
}

// ShowFileAnalysis shows existing results and accepts explicit choices for pending files.
func (s *Session) ShowFileAnalysis(
	ctx context.Context, plan analysis.Plan, analyzers []string, load AnalyzerDefinitionLoader, run BatchAnalysisRunner,
) error {
	if len(s.batch) < 2 || len(plan.Outputs) != len(s.batch) || len(analyzers) == 0 || run == nil {
		return errors.New("The Viewer cannot start per-file analysis for this batch.")
	}
	state := &fileAnalysis{
		files: make([]batchEntry, len(s.batch)), analyzers: analyzers, plan: plan,
		selected: make(chan analysis.SelectedInput, len(s.batch)),
	}
	var diagnostics []string
	for index, output := range plan.Outputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, previous := range s.batch[:index] {
			if os.SameFile(previous.session.sourceInfo, s.batch[index].session.sourceInfo) {
				return errors.New("The same local file was selected more than once. Specify each source file once.")
			}
		}
		if output.Skipped {
			if output.Path == nil {
				return errors.New("A skipped batch input has no saved result path.")
			}
			file, warnings := s.loadBatchFile(ctx, index, BatchResult{Path: *output.Path, Reused: true}, load)
			state.files[index] = file
			diagnostics = append(diagnostics, warnings...)
		} else {
			state.files[index] = s.batchFile(index, "pending")
			state.pending++
		}
	}
	if state.pending == 0 {
		return errors.New("The Viewer batch has no pending files to analyze.")
	}
	s.batchAnalysis = state
	return s.servePageWithWork(ctx, diagnostics, func(workCtx context.Context) error {
		err := run(workCtx, state.selected, func(index int, result BatchResult) {
			if workCtx.Err() != nil {
				return
			}
			file, _ := s.loadBatchFile(workCtx, index, result, load)
			state.mu.Lock()
			defer state.mu.Unlock()
			state.files[index] = file
			if file.Status == "ready" {
				state.lastAnalyzer = result.Analyzer
				state.lastType = s.batch[index].session.sourceType
			}
		})
		if workCtx.Err() == nil {
			state.finish()
		}
		return err
	})
}

func (s *Session) batchAnalysisJSON() ([]byte, error) {
	state := s.batchAnalysis
	state.mu.RLock()
	files := slices.Clone(state.files)
	analyzers := state.analyzers
	lastAnalyzer, lastType := state.lastAnalyzer, state.lastType
	state.mu.RUnlock()
	interactive := false
	for index := range files {
		switch files[index].Status {
		case "pending":
			interactive = true
			if lastType != "" && lastType == s.batch[index].session.sourceType {
				files[index].SuggestedAnalyzer = lastAnalyzer
			}
		case "analyzing":
			interactive = true
		}
	}
	if !interactive {
		analyzers = nil
	}
	return s.batchJSON(batchIndex{Files: files, Analyzers: analyzers})
}

func readAnalysisChoice(writer http.ResponseWriter, request *http.Request) (string, bool) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", "POST")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return "", false
	}
	if mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type")); err != nil ||
		mediaType != "application/json" {
		http.Error(writer, "The analyzer selection requires application/json.", http.StatusUnsupportedMediaType)
		return "", false
	}
	var id string
	decoder := json.NewDecoder(http.MaxBytesReader(writer, request.Body, 128))
	if err := decoder.Decode(&id); err != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(writer, "Select an analyzer from the available list.", http.StatusBadRequest)
		return "", false
	}
	return id, true
}

func (s *Session) submitFileAnalysis(writer http.ResponseWriter, request *http.Request, index int) {
	id, ok := readAnalysisChoice(writer, request)
	if !ok {
		return
	}
	state := s.batchAnalysis
	if !slices.Contains(state.analyzers, id) {
		http.Error(writer, "Select an analyzer from the available list.", http.StatusBadRequest)
		return
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if request.Context().Err() != nil {
		http.Error(writer, "The Viewer has stopped accepting analysis requests.", http.StatusServiceUnavailable)
		return
	}
	file := &state.files[index]
	if file.Status != "pending" {
		http.Error(writer, "This file is already submitted or has a result.", http.StatusConflict)
		return
	}
	output := state.plan.Outputs[index]
	message := ""
	if !s.batch[index].session.sourceUnchanged() {
		message = "The source changed. Reopen CU Viewer before analyzing this file."
	} else if state.plan.Existing != "reanalyze" && output.Path != nil {
		exists, err := localio.Check(*output.Path)
		switch {
		case err != nil:
			message = "The result path is no longer safe to use. No analysis was submitted."
		case exists:
			message = "A result now exists. Reopen CU Viewer to reuse it. No analysis was submitted."
		}
	}
	if message == "" {
		file.Status = "analyzing"
		state.selected <- analysis.SelectedInput{Index: index, Analyzer: id}
	} else {
		file.Status, file.Message = "unavailable", message
	}
	state.pending--
	if state.pending == 0 {
		close(state.selected)
	}
	if message != "" {
		http.Error(writer, message, http.StatusConflict)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func (state *fileAnalysis) finish() {
	state.mu.Lock()
	defer state.mu.Unlock()
	for index, file := range state.files {
		if file.Status == "pending" || file.Status == "analyzing" {
			state.files[index].Status = "unavailable"
			state.files[index].Message = "Analysis stopped before this file had a viewable result. " +
				"Check the terminal for details."
		}
	}
	if state.pending > 0 {
		close(state.selected)
		state.pending = 0
	}
}
