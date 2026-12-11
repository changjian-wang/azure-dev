// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	viewerstatic "azure.ai.content-understanding/cu-viewer-static"
	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
	"azure.ai.content-understanding/internal/localio"
	azdconfig "github.com/azure/azure-dev/cli/azd/pkg/config"
)

const (
	maxAddedFiles        = 50
	maxAddedFileBytes    = 200 << 20
	maxAddedSessionBytes = 512 << 20
)

// OnDemandOptions connects the local Viewer to the existing CLI analysis pipeline.
type OnDemandOptions struct {
	Concurrency           int
	FixedAnalyzer         string
	List                  func(context.Context) ([]string, error)
	Analyze               func(context.Context, analysis.Output, string, cuclient.ResumeAnalysis) error
	ReadForRecommendation func(context.Context, analysis.Input, bool) (json.RawMessage, error)
	Definition            AnalyzerDefinitionLoader
}

type onDemandSession struct {
	directory string
	options   OnDemandOptions
	jobs      chan onDemandJob
	upload    sync.Mutex
	catalog   sync.Mutex
	mu        sync.RWMutex
	closed    bool
	files     []*onDemandFile
	analyzers []string
	hashes    map[[sha256.Size]byte]struct{}
	size      int64
	lastID    string
	lastType  string
}

type onDemandFile struct {
	entry             batchEntry
	source            *Session
	result            *Session
	output            analysis.Output
	ocrRecommendation *ocrRecommendation
	resume            cuclient.ResumeAnalysis
}

type onDemandAttempt struct {
	AnalyzerID string `json:"analyzerId"`
	Token      string `json:"token,omitempty"`
}

type onDemandResultState struct {
	AnalyzerID          string `json:"analyzerId"`
	Version             int    `json:"version"`
	ChangeToken         string `json:"changeToken,omitempty"`
	Reanalyzing         bool   `json:"reanalyzing,omitempty"`
	RecommendedAnalyzer string `json:"recommendedAnalyzer,omitempty"`
}

type onDemandJob struct {
	file                  *onDemandFile
	analyzer              string
	reanalyze             bool
	readForRecommendation bool
	resume                cuclient.ResumeAnalysis
}

// PrepareOnDemand reserves a local Viewer for files explicitly added in its browser.
func PrepareOnDemand(ctx context.Context, output io.Writer) (*Session, error) {
	path, err := azdconfig.GetUserConfigFilePath()
	if err != nil {
		return nil, err
	}
	return prepareOnDemand(ctx, output, viewerstatic.Files, &markdownPreferencesStore{path: path}, "")
}

func prepareOnDemand(
	ctx context.Context, output io.Writer, assets fs.FS, preferences *markdownPreferencesStore, parent string,
) (*Session, error) {
	dir, err := os.MkdirTemp(parent, "cu-viewer-files-")
	if err != nil {
		return nil, localError(exterrors.CodeViewerSourceInvalid,
			"CU Viewer could not create session storage.", "Check the permissions of your temporary directory.")
	}
	if _, err := localio.Check(filepath.Join(dir, "check")); err != nil {
		return nil, errors.Join(localError(exterrors.CodeViewerSourceInvalid,
			"CU Viewer requires a private temporary directory.", "Set your temporary directory to a private location."),
			os.Remove(dir))
	}
	s := &Session{markdownPreferences: preferences, onDemand: &onDemandSession{
		directory: dir, jobs: make(chan onDemandJob, maxAddedFiles), hashes: map[[sha256.Size]byte]struct{}{},
	}}
	if err := s.listen(ctx, output, assets); err != nil {
		return nil, errors.Join(err, os.Remove(dir))
	}
	return s, nil
}

// ShowOnDemand opens the empty workspace and processes explicitly submitted files until cancellation.
func (s *Session) ShowOnDemand(ctx context.Context, options OnDemandOptions) error {
	state := s.onDemand
	if state == nil || options.Analyze == nil || options.Concurrency < 1 || options.Concurrency > 32 {
		return errors.New("Invalid on-demand Viewer options.")
	}
	if options.FixedAnalyzer != "" {
		if err := cuclient.ValidateAnalyzerID(options.FixedAnalyzer); err != nil {
			return err
		}
		state.analyzers = []string{options.FixedAnalyzer}
	} else if options.List == nil {
		return errors.New("The Viewer requires an analyzer catalog.")
	}
	state.options = options
	return s.servePageWithWork(ctx, nil, func(ctx context.Context) error {
		var workers sync.WaitGroup
		for range options.Concurrency {
			workers.Go(func() {
				for ctx.Err() == nil {
					select {
					case <-ctx.Done():
						return
					case job := <-state.jobs:
						if ctx.Err() != nil {
							return
						}
						if job.readForRecommendation {
							s.runRecommendationOCR(ctx, job.file)
						} else {
							s.runOnDemandJob(ctx, job)
						}
					}
				}
			})
		}
		workers.Wait()
		return ctx.Err()
	})
}

func (s *Session) onDemandJSON() ([]byte, error) {
	state := s.onDemand
	state.mu.RLock()
	defer state.mu.RUnlock()
	files := make([]batchEntry, len(state.files))
	for i, file := range state.files {
		files[i] = file.entry
		files[i].Recommendation = state.pendingRecommendation(file)
		if state.options.FixedAnalyzer == "" && file.entry.Status == "pending" &&
			state.lastType != "" && file.source.sourceType == state.lastType {
			files[i].SuggestedAnalyzer = state.lastID
		}
	}
	return s.batchJSON(batchIndex{
		Files: files, Analyzers: state.analyzers, OnDemand: true, FixedAnalyzer: state.options.FixedAnalyzer,
	})
}

func (s *Session) serveOnDemand(writer http.ResponseWriter, request *http.Request, name string) bool {
	switch name {
	case "files":
		s.addOnDemandFile(writer, request)
	case "analyzers":
		s.loadOnDemandAnalyzers(writer, request)
	default:
		route, ok := strings.CutPrefix(name, "documents/")
		if !ok {
			return false
		}
		s.serveOnDemandDocument(writer, request, route)
	}
	return true
}

func (s *Session) loadOnDemandAnalyzers(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writer.Header().Set("Allow", "GET")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	state := s.onDemand
	state.catalog.Lock()
	defer state.catalog.Unlock()
	state.mu.RLock()
	closed, loaded, empty := state.closed, len(state.analyzers) > 0, len(state.files) == 0
	state.mu.RUnlock()
	if closed || empty || request.Context().Err() != nil {
		http.Error(writer, "Add a file before loading analyzers.", http.StatusConflict)
		return
	}
	if !loaded {
		ids, err := state.options.List(request.Context())
		if request.Context().Err() != nil {
			return
		}
		if err != nil || len(ids) == 0 {
			if err != nil {
				s.server.ErrorLog.Print("Unable to list analyzers: ", exterrors.FromError(err))
			} else {
				s.server.ErrorLog.Print("No available analyzers were returned.")
			}
			http.Error(writer, "Could not load analyzers. Check azd sign-in and the CU resource, then retry.",
				http.StatusBadGateway)
			return
		}
		state.mu.Lock()
		state.analyzers = ids
		state.mu.Unlock()
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (s *Session) addOnDemandFile(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", "POST")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	state := s.onDemand
	if !state.upload.TryLock() {
		http.Error(writer, "Another file is being added. Try again when it finishes.", http.StatusTooManyRequests)
		return
	}
	defer state.upload.Unlock()
	state.mu.RLock()
	closed, fileCount, size := state.closed, len(state.files), state.size
	state.mu.RUnlock()
	if closed || request.Context().Err() != nil {
		http.Error(writer, "This Viewer session has ended.", http.StatusServiceUnavailable)
		return
	}
	if fileCount >= maxAddedFiles || size >= maxAddedSessionBytes {
		http.Error(writer, "This Viewer session is limited to 50 files and 512 MiB of source data.",
			http.StatusRequestEntityTooLarge)
		return
	}
	if err := http.NewResponseController(writer).SetReadDeadline(time.Now().Add(2 * time.Minute)); err != nil {
		http.Error(writer, "The Viewer could not set a local file transfer deadline.", http.StatusInternalServerError)
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, maxAddedFileBytes+(64<<10))
	reader, err := request.MultipartReader()
	if err != nil {
		http.Error(writer, "Expected a local file.", http.StatusUnsupportedMediaType)
		return
	}
	part, err := reader.NextPart()
	if err != nil {
		http.Error(writer, "Could not read the selected file.", http.StatusBadRequest)
		return
	}
	name, valid := addedFilename(part)
	if !valid {
		http.Error(writer, "Choose a file with a valid filename.", http.StatusBadRequest)
		return
	}
	dir, err := os.MkdirTemp(state.directory, "file-")
	if err != nil {
		s.server.ErrorLog.Print("Could not create a temporary folder for the selected file.")
		http.Error(writer, "The Viewer could not stage this file locally.", http.StatusInternalServerError)
		return
	}
	keep := false
	defer func() {
		if !keep {
			if err := os.RemoveAll(dir); err != nil {
				s.server.ErrorLog.Print("Could not clean up a rejected local file.")
			}
		}
	}()
	path := filepath.Join(dir, name)
	root, err := os.OpenRoot(dir)
	if err != nil {
		s.server.ErrorLog.Print("Could not open the temporary folder for the selected file.")
		http.Error(writer, "The Viewer could not stage this file locally.", http.StatusInternalServerError)
		return
	}
	defer func() {
		if err := root.Close(); err != nil {
			s.server.ErrorLog.Print("Could not close the temporary folder for the selected file.")
		}
	}()
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		http.Error(writer, "The Viewer could not stage this file locally.", http.StatusInternalServerError)
		return
	}
	hash := sha256.New()
	limit := min(maxAddedFileBytes, maxAddedSessionBytes-size)
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(part, limit+1))
	if err := errors.Join(err, file.Close()); err != nil {
		http.Error(writer, "The local file transfer failed.", http.StatusBadRequest)
		return
	}
	if n > limit {
		http.Error(writer, "Files are limited to 200 MiB each and 512 MiB per Viewer session.",
			http.StatusRequestEntityTooLarge)
		return
	}
	if _, err := reader.NextPart(); n == 0 || err != io.EOF {
		http.Error(writer, "Select one non-empty file per request.", http.StatusBadRequest)
		return
	}
	digest := [sha256.Size]byte(hash.Sum(nil))
	if _, exists := state.hashes[digest]; exists {
		http.Error(writer, "A file with the same contents is already in Files.", http.StatusConflict)
		return
	}
	input, err := analysis.DiscoverFile(request.Context(), path)
	if err != nil {
		http.Error(writer, "The staged file could not be opened.", http.StatusBadRequest)
		return
	}
	document, err := prepareDocument(request.Context(), input)
	if err != nil {
		http.Error(writer, "The staged file could not be opened.", http.StatusBadRequest)
		return
	}
	document.server, document.markdownPreferences = s.server, s.markdownPreferences
	state.mu.Lock()
	state.files = append(state.files, &onDemandFile{
		entry:  batchEntry{ID: strconv.Itoa(fileCount + 1), Name: name, Status: "pending"},
		source: document,
		output: analysis.Output{Input: input, Path: new(filepath.Join(dir, "results", "analysis.json"))},
	})
	state.size += n
	state.hashes[digest] = struct{}{}
	state.mu.Unlock()
	keep = true
	writer.WriteHeader(http.StatusCreated)
}

func addedFilename(part *multipart.Part) (string, bool) {
	_, params, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
	name := params["filename"]
	return name, err == nil && part.FormName() == "file" && utf8.ValidString(name) && len(name) <= 240 &&
		fs.ValidPath(name) && name != "." && filepath.IsLocal(name) && !strings.ContainsAny(name, `/\:`) &&
		strings.TrimRight(name, ". ") == name &&
		strings.IndexFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }) < 0
}

func (s *Session) serveOnDemandDocument(writer http.ResponseWriter, request *http.Request, route string) {
	id, name, ok := strings.Cut(route, "/")
	index, err := strconv.Atoi(id)
	state := s.onDemand
	state.mu.RLock()
	if !ok || err != nil || index < 1 || index > len(state.files) || strconv.Itoa(index) != id || state.closed {
		state.mu.RUnlock()
		http.NotFound(writer, request)
		return
	}
	file := state.files[index-1]
	if name == "analyze" || name == "reanalyze" || name == "check-analysis" {
		state.mu.RUnlock()
		s.submitOnDemand(writer, request, file, name)
		return
	}
	switch name {
	case "recommend":
		state.mu.RUnlock()
		s.classifyPDFPageBatch(writer, request, file)
		return
	case "recommend-ocr":
		state.mu.RUnlock()
		s.submitRecommendationOCR(writer, request, file)
		return
	}
	document := file.result
	if document == nil {
		recommendation := state.pendingRecommendation(file)
		state.mu.RUnlock()
		if recommendation != nil && recommendation.Format == "pdf" && name == file.source.sourcePath {
			file.source.serveResource(writer, request, name)
			return
		}
		http.NotFound(writer, request)
		return
	}
	if name != "session.json" && name != "result.json" {
		state.mu.RUnlock()
		document.serveResource(writer, request, name)
		return
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		state.mu.RUnlock()
		writer.Header().Set("Allow", "GET, HEAD")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Read the old result before releasing the lock that protects its replacement and cleanup.
	read := document.storedResult.readSession
	if name == "result.json" {
		read = func() ([]byte, error) { return document.storedResult.read() }
	}
	body, err := read()
	state.mu.RUnlock()
	if err != nil {
		http.Error(writer, err.Error(), http.StatusGone)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	if name == "result.json" {
		writer.Header().Set("Content-Disposition", mime.FormatMediaType("attachment",
			map[string]string{"filename": file.entry.Name + ".result.json"}))
	}
	http.ServeContent(writer, request, name, time.Time{}, bytes.NewReader(body))
}

func (s *Session) submitOnDemand(writer http.ResponseWriter, request *http.Request, file *onDemandFile, action string) {
	id, ok := readAnalysisChoice(writer, request)
	if !ok {
		return
	}
	state := s.onDemand
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.closed || request.Context().Err() != nil {
		http.Error(writer, "This Viewer session has ended.", http.StatusServiceUnavailable)
		return
	}
	if !slices.Contains(state.analyzers, id) {
		http.Error(writer, "Select an analyzer from the available list.", http.StatusBadRequest)
		return
	}
	result := file.entry.ResultState
	reanalyze := action == "reanalyze"
	var resume cuclient.ResumeAnalysis
	if reanalyze {
		if result == nil || result.Reanalyzing || state.options.FixedAnalyzer != "" {
			http.Error(writer, "This file cannot change analyzers right now.", http.StatusConflict)
			return
		}
		if id == result.AnalyzerID {
			http.Error(writer, "Choose a different analyzer.", http.StatusBadRequest)
			return
		}
		if result.ChangeToken == "" || request.Header.Get("If-Match") != strconv.Quote(result.ChangeToken) {
			http.Error(writer, "The file state changed. Open Change analyzer again.", http.StatusPreconditionFailed)
			return
		}
	} else {
		attempt := file.entry.AnalysisAttempt
		if action == "check-analysis" {
			if file.entry.Status != "unconfirmed" || file.resume == nil || attempt == nil || attempt.AnalyzerID != id {
				http.Error(writer, "The original analysis cannot be checked right now.", http.StatusConflict)
				return
			}
			resume = file.resume
		} else {
			if file.entry.Status != "pending" && file.entry.Status != "failed" {
				http.Error(writer, "This file is not available for a new analysis.", http.StatusConflict)
				return
			}
			if file.ocrRecommendation != nil && file.ocrRecommendation.Status == "reading" {
				http.Error(writer, "Wait for the recommendation scan to finish before analyzing.", http.StatusConflict)
				return
			}
		}
		if (file.entry.Status == "failed" || action == "check-analysis") &&
			(attempt == nil || attempt.Token == "" || request.Header.Get("If-Match") != strconv.Quote(attempt.Token)) {
			http.Error(writer, "The file state changed. Check its current status before trying again.",
				http.StatusPreconditionFailed)
			return
		}
	}
	if !file.source.sourceUnchanged() {
		const message = "The staged file changed. No analysis was submitted."
		if !reanalyze {
			file.entry.Status, file.entry.Message = "unavailable", message
			file.entry.AnalysisAttempt, file.resume = nil, nil
		}
		http.Error(writer, message, http.StatusConflict)
		return
	}
	if reanalyze {
		result.Reanalyzing, result.ChangeToken = true, ""
		file.entry.Message = ""
	} else {
		file.entry.Status, file.entry.Message = "analyzing", ""
		file.entry.AnalysisAttempt, file.resume = nil, nil
	}
	state.jobs <- onDemandJob{file: file, analyzer: id, reanalyze: reanalyze, resume: resume}
	writer.WriteHeader(http.StatusAccepted)
}

func (s *Session) runOnDemandJob(ctx context.Context, job onDemandJob) {
	state := s.onDemand
	file := job.file
	output := file.output
	if job.reanalyze {
		output.Path = new(filepath.Join(filepath.Dir(*output.Path), rand.Text()+".json"))
	}
	source := file.source
	next := batchDocument{session: &Session{
		source: source.source, sourceInfo: source.sourceInfo, sourceType: source.sourceType, sourcePath: source.sourcePath,
		labels: source.labels, warnings: slices.Clone(source.warnings), server: source.server,
		markdownPreferences: source.markdownPreferences,
	}}
	err := state.options.Analyze(ctx, output, job.analyzer, job.resume)
	failure, _ := errors.AsType[*cuclient.AnalysisFailure](err)
	var recommended string
	if err == nil {
		var body json.RawMessage
		body, err = readResult(*output.Path)
		if err == nil {
			result := BatchResult{Path: *output.Path, Analyzer: job.analyzer}
			_, err = next.loadResponse(ctx, result, state.options.Definition, body)
			if err == nil && state.options.FixedAnalyzer == "" {
				switch source.sourceType {
				case "application/pdf", "image/png", "image/jpeg":
					var recommendationErr error
					recommended, recommendationErr = recommendDocumentAnalyzer(body)
					if recommendationErr != nil {
						s.server.ErrorLog.Print("Could not read the saved result for an analyzer recommendation.")
					}
				}
			}
		}
	}
	state.mu.Lock()
	old := file.result
	if err != nil {
		detail := exterrors.FromError(err)
		if job.reanalyze {
			file.entry.ResultState.Reanalyzing, file.entry.ResultState.ChangeToken = false, rand.Text()
			file.entry.Message = "Could not reanalyze. The previous result is still available. " + detail.Error()
		} else if failure != nil {
			attempt := &onDemandAttempt{AnalyzerID: job.analyzer}
			file.entry.Message = detail.Error()
			if failure.Retryable {
				file.entry.Status = "failed"
				attempt.Token = rand.Text()
			} else {
				file.entry.Status = "unconfirmed"
				if failure.Resume != nil {
					attempt.Token = rand.Text()
					file.resume = failure.Resume
				}
			}
			file.entry.AnalysisAttempt = attempt
		} else {
			file.entry.Status, file.entry.Message = "unavailable", detail.Error()
		}
		state.mu.Unlock()
		if ctx.Err() == nil {
			s.server.ErrorLog.Print("On-demand analysis failed: ", detail)
		}
		s.removeOnDemandResult(*output.Path)
		return
	}
	version := 1
	if job.reanalyze {
		version = file.entry.ResultState.Version + 1
	}
	result := &onDemandResultState{AnalyzerID: job.analyzer, Version: version}
	if state.options.FixedAnalyzer == "" && len(state.analyzers) > 1 {
		result.ChangeToken = rand.Text()
		if recommended != "" && job.analyzer != "prebuilt-procurement" &&
			job.analyzer != recommended && !strings.HasPrefix(job.analyzer, recommended+".") &&
			slices.Contains(state.analyzers, recommended) {
			result.RecommendedAnalyzer = recommended
		}
	}
	file.result = next.session
	file.entry.Status, file.entry.Message, file.entry.ResultState = "ready", "", result
	state.lastID, state.lastType = job.analyzer, source.sourceType
	state.mu.Unlock()
	if old != nil {
		s.removeOnDemandResult(old.storedResult.path)
	}
}

func (s *Session) removeOnDemandResult(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.server.ErrorLog.Print("Could not clean up an obsolete on-demand result.")
	}
}

func (state *onDemandSession) close() error {
	state.upload.Lock()
	defer state.upload.Unlock()
	state.catalog.Lock()
	defer state.catalog.Unlock()
	state.mu.Lock()
	defer state.mu.Unlock()
	state.closed = true
	var err error
	for _, file := range state.files {
		err = errors.Join(err, file.source.source.Close())
	}
	// #nosec G703 -- prepareOnDemand creates and owns this private temporary directory.
	return errors.Join(err, os.RemoveAll(state.directory))
}
