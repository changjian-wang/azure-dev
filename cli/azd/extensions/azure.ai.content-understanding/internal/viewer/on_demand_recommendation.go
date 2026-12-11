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
	"slices"
	"unicode/utf8"

	"azure.ai.content-understanding/internal/exterrors"
)

type pendingRecommendation struct {
	Format string             `json:"format"`
	CanOCR bool               `json:"canOCR,omitempty"`
	OCR    *ocrRecommendation `json:"ocr,omitempty"`
}

type ocrRecommendation struct {
	Status     string `json:"status"`
	AnalyzerID string `json:"analyzerId,omitempty"`
}

func (state *onDemandSession) pendingRecommendation(file *onDemandFile) *pendingRecommendation {
	checkable := file.entry.Status == "pending" || file.entry.Status == "failed"
	if state.closed || !checkable || state.options.FixedAnalyzer != "" {
		return nil
	}
	hasSpecialized := slices.Contains(state.analyzers, "prebuilt-invoice") ||
		slices.Contains(state.analyzers, "prebuilt-receipt")
	canOCR := hasSpecialized && state.options.ReadForRecommendation != nil &&
		slices.Contains(state.analyzers, "prebuilt-read")
	switch file.source.sourceType {
	case "application/pdf":
		if hasSpecialized || slices.Contains(state.analyzers, "prebuilt-layout") {
			return &pendingRecommendation{Format: "pdf", CanOCR: canOCR, OCR: file.ocrRecommendation}
		}
	case "image/png", "image/jpeg":
		if canOCR {
			return &pendingRecommendation{Format: "image", CanOCR: true, OCR: file.ocrRecommendation}
		}
	}
	return nil
}

func (s *Session) classifyPDFPageBatch(writer http.ResponseWriter, request *http.Request, file *onDemandFile) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", "POST")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	mediaType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		http.Error(writer, "Send the PDF page texts as a JSON array.", http.StatusUnsupportedMediaType)
		return
	}
	const maxRequestBytes = 6*maxRecommendationText + 3*maxRecommendationBatchPages + 2 // Include JSON escaping.
	body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxRequestBytes))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		http.Error(writer, "The PDF text is too long to check for a recommendation.", http.StatusRequestEntityTooLarge)
		return
	case err != nil || !utf8.Valid(body):
		http.Error(writer, "Could not read the PDF text.", http.StatusBadRequest)
		return
	}
	var entries []*string
	if err := json.Unmarshal(body, &entries); err != nil || len(entries) == 0 {
		http.Error(writer, "Send a non-empty array of PDF page texts.", http.StatusBadRequest)
		return
	}
	if len(entries) > maxRecommendationBatchPages {
		http.Error(writer, "The batch has too many pages to check for a recommendation.", http.StatusRequestEntityTooLarge)
		return
	}
	size := 0
	for _, page := range entries {
		if page == nil {
			http.Error(writer, "Each PDF page text must be a string.", http.StatusBadRequest)
			return
		}
		size += len(*page)
		if size > maxRecommendationText {
			http.Error(writer, "The PDF text is too long to check for a recommendation.", http.StatusRequestEntityTooLarge)
			return
		}
	}
	state := s.onDemand
	state.mu.RLock()
	recommendation := state.pendingRecommendation(file)
	if recommendation == nil || recommendation.Format != "pdf" {
		state.mu.RUnlock()
		http.Error(writer, "This file is not available for a recommendation.", http.StatusConflict)
		return
	}
	state.mu.RUnlock()
	types := make([]string, len(entries))
	for i, page := range entries {
		types[i] = classifyPDFPageText(*page)
	}
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	if err := json.NewEncoder(writer).Encode(types); err != nil {
		s.server.ErrorLog.Print("Could not send the local PDF page types.")
	}
}

func (s *Session) submitRecommendationOCR(writer http.ResponseWriter, request *http.Request, file *onDemandFile) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", "POST")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	state := s.onDemand
	state.mu.Lock()
	defer state.mu.Unlock()
	recommendation := state.pendingRecommendation(file)
	if request.Context().Err() != nil || recommendation == nil || !recommendation.CanOCR ||
		file.ocrRecommendation != nil {
		http.Error(writer, "Recommendation OCR is not available for this file.", http.StatusConflict)
		return
	}
	if !file.source.sourceUnchanged() {
		http.Error(writer, "The staged file changed. No OCR was submitted.", http.StatusConflict)
		return
	}
	file.ocrRecommendation = &ocrRecommendation{Status: "reading"}
	state.jobs <- onDemandJob{file: file, readForRecommendation: true}
	writer.WriteHeader(http.StatusAccepted)
}

func (s *Session) runRecommendationOCR(ctx context.Context, file *onDemandFile) {
	state := s.onDemand
	var analyzer string
	var err error
	if !file.source.sourceUnchanged() {
		err = errors.New("The staged file changed before OCR started.")
	} else {
		var body json.RawMessage
		body, err = state.options.ReadForRecommendation(ctx, file.output.Input, file.source.sourceType == "application/pdf")
		if err == nil {
			analyzer, err = recommendDocumentAnalyzer(body)
		}
	}
	result := &ocrRecommendation{Status: "done"}
	if err != nil {
		result.Status = "failed"
		if ctx.Err() == nil {
			s.server.ErrorLog.Print("Recommendation OCR failed: ", exterrors.FromError(err))
		}
	}
	state.mu.Lock()
	if err == nil && slices.Contains(state.analyzers, analyzer) {
		result.AnalyzerID = analyzer
	}
	file.ocrRecommendation = result
	state.mu.Unlock()
}
