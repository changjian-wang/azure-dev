// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	viewerstatic "azure.ai.content-understanding/cu-viewer-static"
	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
	azdconfig "github.com/azure/azure-dev/cli/azd/pkg/config"
)

const maxSavedResultBytes = 64 * 1024 * 1024

// BatchResult describes an entry in input order, including results that cannot be opened.
type BatchResult struct {
	Path, Analyzer, Message string
	Reused                  bool
}

type batchEntry struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	Directory       string               `json:"directory"`
	Status          string               `json:"status"`
	Message         string               `json:"message,omitempty"`
	PreviewURL      string               `json:"previewUrl,omitempty"`
	APIVersion      string               `json:"apiVersion,omitempty"`
	ResultState     *onDemandResultState `json:"resultState,omitempty"`
	AnalysisAttempt *onDemandAttempt     `json:"analysisAttempt,omitempty"`
}

type batchDocument struct {
	session   *Session
	directory string
}

type storedBatchResult struct {
	path       string
	digest     [sha256.Size]byte
	data       documentSession
	apiVersion string
}

func (result *storedBatchResult) read() (json.RawMessage, error) {
	body, err := localio.ReadBytes(result.path, maxSavedResultBytes)
	if err != nil || sha256.Sum256(body) != result.digest {
		return nil, errors.New("The saved result is no longer available or has changed.")
	}
	return body, nil
}

func (result *storedBatchResult) readSession() ([]byte, error) {
	body, err := result.read()
	if err != nil {
		return nil, err
	}
	data := result.data
	data.Result = body
	return json.Marshal(data)
}

// PrepareBatch pins each source and reserves one shared loopback listener.
func PrepareBatch(ctx context.Context, inputs []analysis.Input, output io.Writer) (*Session, error) {
	path, err := azdconfig.GetUserConfigFilePath()
	if err != nil {
		return nil, err
	}
	return prepareBatch(ctx, inputs, output, viewerstatic.Files, &markdownPreferencesStore{path: path})
}

func prepareBatch(
	ctx context.Context, inputs []analysis.Input, output io.Writer, assets fs.FS, preferences *markdownPreferencesStore,
) (_ *Session, resultErr error) {
	if len(inputs) < 2 {
		return nil, errors.New("A Viewer batch requires at least two local files.")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	batch := &Session{markdownPreferences: preferences}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, batch.closeSources())
		}
	}()
	for _, input := range inputs {
		session, err := prepareDocument(ctx, input)
		if err != nil {
			return nil, err
		}
		directory := filepath.Dir(input.Path)
		if relative, err := filepath.Rel(cwd, directory); err == nil {
			directory = relative
		}
		session.markdownPreferences = preferences
		batch.batch = append(batch.batch, &batchDocument{session: session, directory: filepath.ToSlash(directory)})
	}
	if err := batch.listen(ctx, output, assets); err != nil {
		return nil, err
	}
	for _, document := range batch.batch {
		document.session.server = batch.server
	}
	return batch, nil
}

// ShowBatch opens one page with a small file index. Complete responses are read by document ID.
func (s *Session) ShowBatch(ctx context.Context, results []BatchResult, load AnalyzerDefinitionLoader) error {
	if len(s.batch) < 2 || len(results) != len(s.batch) {
		return errors.New("The Viewer batch results do not match the prepared inputs.")
	}
	files := make([]batchEntry, len(results))
	var diagnostics []string
	available := 0
	for index, result := range results {
		if err := ctx.Err(); err != nil {
			return err
		}
		file, warnings := s.loadBatchFile(ctx, index, result, load)
		if file.viewable() {
			available++
		}
		diagnostics = append(diagnostics, warnings...)
		files[index] = file
	}
	if available == 0 {
		return localError(exterrors.CodeViewerResultInvalid, "No batch results can be opened in CU Viewer. "+diagnostics[0],
			"Use readable full CU JSON results.")
	}
	var err error
	s.sessionJSON, err = s.batchJSON(batchIndex{Files: files})
	if err != nil {
		return err
	}
	return s.servePage(ctx, diagnostics)
}

type batchIndex struct {
	Files             []batchEntry `json:"files"`
	ThemeURL          string       `json:"themeUrl,omitempty"`
	APIVersions       []string     `json:"apiVersions,omitempty"`
	DefaultAPIVersion string       `json:"defaultApiVersion,omitempty"`
	OnDemand          bool         `json:"onDemand,omitempty"`
	FixedAnalyzer     string       `json:"fixedAnalyzer,omitempty"`
}

func (s *Session) batchJSON(index batchIndex) ([]byte, error) {
	if s.markdownPreferences != nil {
		index.ThemeURL = "./theme"
	}
	return json.Marshal(index)
}

func (s *Session) batchFile(index int, status string) batchEntry {
	document := s.batch[index]
	return batchEntry{ID: strconv.Itoa(index + 1), Name: document.session.sourceInfo.Name(),
		Directory: document.directory, Status: status}
}

func (f batchEntry) viewable() bool {
	return f.Status == "ready" || f.Status == "reused"
}

func (f batchEntry) previewable() bool {
	return f.Status == "pending" || f.Status == "analyzing" || f.Status == "failed" || f.Status == "unconfirmed"
}

func (f batchEntry) withPreview(document *Session) batchEntry {
	if f.previewable() {
		f.PreviewURL = document.sourceURL()
	}
	return f
}

func (s *Session) loadBatchFile(
	ctx context.Context, index int, result BatchResult, load AnalyzerDefinitionLoader,
) (batchEntry, []string) {
	file := s.batchFile(index, "unavailable")
	file.Message = result.Message
	var warnings []string
	if file.Message == "" {
		var err error
		warnings, err = s.batch[index].load(ctx, result, load)
		if err != nil {
			file.Message = err.Error()
		} else if result.Reused {
			file.Status = "reused"
		} else {
			file.Status = "ready"
		}
	}
	if file.viewable() {
		file.APIVersion = s.batch[index].session.storedResult.apiVersion
	}
	if !file.viewable() {
		warnings = append(warnings, file.Message)
	}
	diagnostics := make([]string, len(warnings))
	for i, warning := range warnings {
		diagnostics[i] = fmt.Sprintf("Input %d (%s): %s", index+1, file.Name, warning)
	}
	return file, diagnostics
}

func (d *batchDocument) load(ctx context.Context, result BatchResult, load AnalyzerDefinitionLoader) ([]string, error) {
	body, err := readResult(result.Path)
	if err != nil {
		return nil, err
	}
	analyzer := result.Analyzer
	if result.Reused {
		analyzer, err = savedResultAnalyzer(body)
		if err != nil {
			return nil, err
		}
	}
	fieldOrders, err := NewFieldOrderStore(analyzer)
	if err != nil {
		return nil, err
	}
	if load != nil {
		d.session.SetAnalyzerDefinitionLoader(analyzer, "", load)
	}
	data, err := d.session.documentData(ctx, body, fieldOrders)
	if err != nil {
		return nil, err
	}
	data.Result = nil
	version := ""
	if metadata, err := readResultMetadata(body); err == nil {
		if normalized, err := cuclient.NormalizeAPIVersion(metadata.Version); err == nil && normalized == metadata.Version {
			version = metadata.Version
		}
	}
	d.session.storedResult = &storedBatchResult{
		path: result.Path, digest: sha256.Sum256(body), data: data, apiVersion: version,
	}
	return documentWarnings(data), nil
}

func (s *Session) serveBatchDocument(writer http.ResponseWriter, request *http.Request, route string) {
	id, name, ok := strings.Cut(route, "/")
	index, err := strconv.Atoi(id)
	if !ok || err != nil || index < 1 || index > len(s.batch) || strconv.Itoa(index) != id {
		http.NotFound(writer, request)
		return
	}
	index--
	document := s.batch[index].session
	if s.batchAnalysis != nil {
		if name == "analyze" {
			s.submitFileAnalysis(writer, request, index)
			return
		}
		s.batchAnalysis.mu.RLock()
		file := s.batchAnalysis.files[index]
		s.batchAnalysis.mu.RUnlock()
		if file.previewable() && document.isSourceResource(name) {
			document.serveResource(writer, request, name)
			return
		}
		if !file.viewable() {
			http.NotFound(writer, request)
			return
		}
	}
	if document.storedResult == nil {
		http.NotFound(writer, request)
		return
	}
	document.serveResource(writer, request, name)
}

func readResult(path string) (json.RawMessage, error) {
	body, err := localio.ReadBytes(path, maxSavedResultBytes)
	if err != nil {
		return nil, &cuclient.Error{Kind: cuclient.ErrorValidation, Code: exterrors.CodeViewerResultInvalid,
			Message:    "The skipped result could not be read.",
			Suggestion: "Use an existing, readable CU JSON result of at most 64 MiB, or omit --view to only skip analysis."}
	}
	return body, nil
}

// ReadSavedResult validates a skipped output before reopening it without a service call.
func ReadSavedResult(path string) (json.RawMessage, string, error) {
	body, err := readResult(path)
	if err != nil {
		return nil, "", err
	}
	analyzer, err := savedResultAnalyzer(body)
	return body, analyzer, err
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
	return "", &cuclient.Error{Kind: cuclient.ErrorValidation, Code: exterrors.CodeViewerResultInvalid,
		Message:    "The saved response is not a complete successful analysis with an analyzer, API version, and content.",
		Suggestion: "Select the full JSON saved by analyze --output json, without an extra wrapper or edits."}
}
