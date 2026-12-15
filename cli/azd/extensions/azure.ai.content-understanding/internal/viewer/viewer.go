// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	viewerstatic "azure.ai.content-understanding/cu-viewer-static"
	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	azdconfig "github.com/azure/azure-dev/cli/azd/pkg/config"
)

const contentSecurityPolicy = "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; " +
	"worker-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' blob: data:; " +
	"font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
	"frame-ancestors 'none'; form-action 'none'"

type Session struct {
	assets              fs.FS
	source              *os.File
	sourceInfo          fs.FileInfo
	sourceType          string
	sourcePath          string
	zip                 *zipPreviews
	labels              json.RawMessage
	warnings            []string
	sessionJSON         []byte
	fieldOrders         FieldOrderStore
	markdownPreferences *markdownPreferencesStore
	definitions         *analyzerDefinitions
	batch               []*batchDocument
	batchAnalysis       *fileAnalysis
	onDemand            *onDemandSession
	catalog             *viewerCatalog
	storedResult        *storedBatchResult
	mcpControlMu        sync.Mutex
	mcpHighlightMu      sync.Mutex
	mcpControlChanged   chan struct{}
	mcpLatestCommand    *MCPControlCommand
	mcpControlAcked     uint64
	mcpControlClients   map[string]time.Time
	mcpSequence         uint64
	mcpControlEnabled   bool
	listener            net.Listener
	server              *http.Server
	prefix              string
	address             string
	output              io.Writer
	open                browserOpener
	skipBrowser         bool
	closeOnce           sync.Once
	closeErr            error
}

// Prepare checks the local source and resources and reserves a loopback port before analysis.
func Prepare(ctx context.Context, input analysis.Input, output io.Writer) (*Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := azdconfig.GetUserConfigFilePath()
	if err != nil {
		return nil, err
	}
	session, err := prepare(ctx, input, output, viewerstatic.Files)
	if err != nil {
		return nil, err
	}
	session.markdownPreferences = &markdownPreferencesStore{path: path}
	return session, nil
}

// ValidateMCPSource accepts only source formats supported by the MCP prototype.
func ValidateMCPSource(ctx context.Context, input analysis.Input) (resultErr error) {
	file, err := input.Open()
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return localError(exterrors.CodeViewerSourceInvalid,
			"The selected source file could not be inspected.", "Use a readable PDF or image.")
	}
	contentType, err := sourceContentType(ctx, file, info.Size())
	if err != nil || (contentType != "application/pdf" && !strings.HasPrefix(contentType, "image/")) {
		return localError(exterrors.CodeViewerSourceInvalid,
			"The MCP prototype supports only PDF and image files.", "Select a PDF or supported image file.")
	}
	return nil
}

func prepare(
	ctx context.Context, input analysis.Input, output io.Writer, assets fs.FS,
) (*Session, error) {
	return prepareSource(ctx, input, output, assets)
}

func prepareSource(
	ctx context.Context, input analysis.Input, output io.Writer, assets fs.FS,
) (*Session, error) {
	document, err := prepareDocument(ctx, input)
	if err != nil {
		return nil, err
	}
	if err := document.listen(ctx, output, assets); err != nil {
		return nil, errors.Join(err, document.source.Close())
	}
	return document, nil
}

func prepareDocument(ctx context.Context, input analysis.Input) (_ *Session, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := input.Open()
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, file.Close())
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, localError(exterrors.CodeViewerSourceInvalid,
			"The CU Viewer source could not be inspected.", "Use a readable local file.")
	}
	contentType, err := sourceContentType(ctx, file, info.Size())
	if err != nil && !errors.Is(err, errPreviewUnsupported) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, localError(exterrors.CodeViewerSourceInvalid,
			"The CU Viewer source could not be read.", "Use a readable local file.")
	}
	labels, warnings, err := loadAdjacentLabels(ctx, input, contentType)
	if err != nil {
		return nil, err
	}
	return &Session{
		source: file, sourceInfo: info, sourceType: contentType,
		sourcePath: "source/" + filepath.Base(input.Path),
		labels:     labels, warnings: warnings,
	}, nil
}

func (s *Session) listen(ctx context.Context, output io.Writer, assets fs.FS) error {
	if err := validateAssets(assets); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return localError(exterrors.CodeViewerListenFailed,
			"The CU Viewer could not reserve a local port.", "Allow loopback networking and retry.")
	}
	s.assets, s.listener, s.prefix = assets, listener, "/"+rand.Text()+"/"
	s.output, s.open = output, openBrowser
	s.address = "http://" + listener.Addr().String() + s.prefix
	s.server = &http.Server{
		Handler: s, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 30 * time.Second,
		ErrorLog: log.New(output, "CU Viewer: ", 0),
	}
	return nil
}

// Show publishes the complete response, opens the browser, and waits for cancellation.
func (s *Session) Show(ctx context.Context, response json.RawMessage, fieldOrders FieldOrderStore) (resultErr error) {
	return s.show(ctx, response, fieldOrders)
}

func (s *Session) show(
	ctx context.Context, response json.RawMessage, fieldOrders FieldOrderStore,
) error {
	data, err := s.documentData(ctx, response, fieldOrders)
	if err != nil {
		return err
	}
	s.sessionJSON, err = json.Marshal(data)
	if err != nil {
		return localError(exterrors.CodeViewerResultInvalid,
			"The CU Viewer session could not be encoded.", "Retry the analysis with --view.")
	}
	return s.servePage(ctx, documentWarnings(data))
}

type documentSession struct {
	Source            *string           `json:"source"`
	ContentSources    map[string]string `json:"contentSources,omitempty"`
	Name              string            `json:"name"`
	Result            json.RawMessage   `json:"result,omitempty"`
	Labels            json.RawMessage   `json:"labels,omitempty"`
	FieldOrderURL     string            `json:"fieldOrderUrl,omitempty"`
	ShowLineBreaksURL string            `json:"showLineBreaksUrl,omitempty"`
	ThemeURL          string            `json:"themeUrl,omitempty"`
	SchemaURL         string            `json:"schemaUrl,omitempty"`
	MCPControlURL     string            `json:"mcpControlUrl,omitempty"`
	Warnings          []string          `json:"warnings,omitempty"`
}

type MCPControlCommand struct {
	Sequence uint64 `json:"sequence"`
	Kind     string `json:"kind"`
	Target   string `json:"target"`
}

// PublishMCP serves a result without returning its bearer URL to the MCP client.
func (s *Session) PublishMCP(ctx context.Context, response json.RawMessage) error {
	data, err := s.documentData(ctx, response, nil)
	if err != nil {
		return err
	}
	data.MCPControlURL = "./mcp-control"
	s.sessionJSON, err = json.Marshal(data)
	if err != nil {
		return localError(exterrors.CodeViewerResultInvalid,
			"The CU Viewer session could not be encoded.", "Retry the analysis.")
	}
	s.mcpControlMu.Lock()
	s.mcpControlChanged = make(chan struct{})
	s.mcpControlClients = make(map[string]time.Time)
	s.mcpControlEnabled = true
	s.mcpControlMu.Unlock()
	s.server.BaseContext = func(net.Listener) context.Context { return ctx }
	go func() {
		if err := s.server.Serve(s.listener); err != nil &&
			!errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			s.server.ErrorLog.Print("The CU Viewer local service stopped unexpectedly.")
		}
	}()
	if err := s.checkReady(ctx); err != nil {
		_ = s.Close()
		return localError(exterrors.CodeViewerServeFailed,
			"The CU Viewer local service is not responding.", "Allow loopback networking and retry.")
	}
	return nil
}

// HighlightMCP publishes a session-scoped field or Markdown highlight and waits for Viewer acknowledgement.
func (s *Session) HighlightMCP(ctx context.Context, kind, target string) error {
	if !s.mcpControlEnabled ||
		(kind != "field" && kind != "markdown") || target == "" || len(target) > 2048 {
		return errors.New("invalid or unavailable Viewer highlight target")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mcpHighlightMu.Lock()
	defer s.mcpHighlightMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	s.mcpControlMu.Lock()
	s.mcpSequence++
	command := MCPControlCommand{Sequence: s.mcpSequence, Kind: kind, Target: target}
	s.mcpLatestCommand = &command
	s.notifyMCPControlLocked()
	s.mcpControlMu.Unlock()

	for {
		s.mcpControlMu.Lock()
		if s.mcpControlAcked >= command.Sequence {
			s.mcpControlMu.Unlock()
			return nil
		}
		changed := s.mcpControlChanged
		s.mcpControlMu.Unlock()

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

func (s *Session) notifyMCPControlLocked() {
	close(s.mcpControlChanged)
	s.mcpControlChanged = make(chan struct{})
}

// MCPAddress returns the local Viewer address for host-side browser launching only.
func (s *Session) MCPAddress() string {
	return s.address
}

// OpenMCPBrowser opens the Viewer with the platform's default browser.
func (s *Session) OpenMCPBrowser(ctx context.Context) error {
	if s.open == nil {
		return errors.New("Viewer browser opener is unavailable")
	}
	return s.open(ctx, s.address, s.output)
}

func (s *Session) documentData(
	ctx context.Context, response json.RawMessage, fieldOrders FieldOrderStore,
) (documentSession, error) {
	if err := ctx.Err(); err != nil {
		return documentSession{}, err
	}
	if !json.Valid(response) || len(bytes.TrimSpace(response)) == 0 ||
		bytes.TrimSpace(response)[0] != '{' {
		return documentSession{}, localError(exterrors.CodeViewerResultInvalid,
			"The CU Viewer did not receive a complete analysis response.", "Retry the analysis.")
	}
	if !s.sourceUnchanged() {
		return documentSession{}, localError(exterrors.CodeViewerSourceInvalid,
			"The source changed before the viewer started.", "Keep the source unchanged and retry the command.")
	}
	data := documentSession{
		Name: s.sourceInfo.Name(), Result: response, Labels: s.labels, Warnings: s.warnings,
	}
	if source := s.sourceURL(); source != "" {
		data.Source = &source
	} else if strings.EqualFold(filepath.Ext(s.sourceInfo.Name()), ".zip") {
		previews, err := newZIPPreviews(ctx, s.source, s.sourceInfo.Size(), response)
		if err := ctx.Err(); err != nil {
			return documentSession{}, err
		}
		if err != nil {
			data.Warnings = append(data.Warnings,
				"The ZIP member index is invalid or exceeds preview limits. Analysis results are still available.")
		} else if previews == nil {
			data.Warnings = append(data.Warnings,
				"No supported ZIP member can be previewed. Analysis results are still available.")
		} else {
			s.zip = previews
			data.ContentSources = previews.urls
			if previews.nestedUnavailable {
				data.Warnings = append(data.Warnings,
					"Some nested ZIP archives could not be indexed for preview. Analysis results are still available.")
			}
		}
	}
	s.fieldOrders = fieldOrders
	if fieldOrders != nil {
		data.FieldOrderURL = "./field-order"
	}
	if s.markdownPreferences != nil {
		data.ShowLineBreaksURL = "./show-line-breaks"
		data.ThemeURL = "./theme"
	}
	if s.definitions != nil {
		if err := s.definitions.bind(response); err != nil || len(s.definitions.targets) == 0 {
			data.Warnings = append(data.Warnings, "Analyzer definitions are unavailable because the analysis metadata is invalid.")
		} else {
			data.SchemaURL = "./schema/"
		}
	}
	return data, nil
}

func documentWarnings(data documentSession) []string {
	if data.Source == nil && len(data.ContentSources) == 0 && len(data.Warnings) == 0 {
		return []string{"Source preview unavailable for this file format. Analysis results are still available."}
	}
	return data.Warnings
}

func (s *Session) servePage(ctx context.Context, warnings []string) error {
	return s.servePageWithWork(ctx, warnings, nil)
}

// SkipBrowserLaunch lets a host open the ready Viewer URL instead of the system browser.
func (s *Session) SkipBrowserLaunch() {
	s.skipBrowser = true
}

func (s *Session) servePageWithWork(
	ctx context.Context, warnings []string, run func(context.Context) error,
) (resultErr error) {
	ctx, cancel := context.WithCancel(ctx)
	retry := "Retry the analysis with --view."
	s.server.BaseContext = func(net.Listener) context.Context { return ctx }
	done := make(chan struct{})
	var serveErr error
	var work <-chan error
	var workErr error
	go func() {
		serveErr = s.server.Serve(s.listener)
		close(done)
	}()
	defer func() {
		cancel()
		if work != nil {
			workErr = <-work
		}
		if !errors.Is(workErr, ctx.Err()) {
			resultErr = errors.Join(workErr, resultErr)
		}
		resultErr = errors.Join(resultErr, s.Close())
		<-done
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) && !errors.Is(serveErr, net.ErrClosed) {
			resultErr = errors.Join(resultErr, localError(exterrors.CodeViewerServeFailed,
				"The CU Viewer local service stopped unexpectedly.", retry))
		}
	}()
	if err := s.checkReady(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return localError(exterrors.CodeViewerServeFailed,
			"The CU Viewer local service is not responding.", "Allow loopback networking and retry.")
	}
	if !s.skipBrowser {
		if err := s.open(ctx, s.address, s.output); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return localError(exterrors.CodeViewerBrowserFailed,
				"The default browser could not be opened. Local source and saved data were retained.",
				"Configure a default browser and retry the command.")
		}
	}
	for _, warning := range warnings {
		if _, err := fmt.Fprintln(s.output, "Warning:", warning); err != nil {
			return localError(exterrors.CodeViewerOutputFailed,
				"The CU Viewer warning could not be written.", "Check the command's diagnostic output destination.")
		}
	}
	if _, err := fmt.Fprintf(s.output, "CU Viewer: %s\nPress Ctrl+C to stop the local viewer.\n", s.address); err != nil {
		return localError(exterrors.CodeViewerOutputFailed,
			"The CU Viewer status could not be written.", "Check the command's diagnostic output destination.")
	}
	if run != nil {
		finished := make(chan error, 1)
		work = finished
		go func() { finished <- run(ctx) }()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return localError(exterrors.CodeViewerServeFailed,
				"The CU Viewer local service stopped unexpectedly.", retry)
		case workErr = <-work:
			work = nil
		}
	}
}

func (s *Session) checkReady(ctx context.Context) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, s.address, nil)
	if err != nil {
		return err
	}
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	if err := response.Body.Close(); err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return errors.New("viewer readiness check failed")
	}
	return nil
}

func (s *Session) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	writer.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	origin := request.Header.Get("Origin")
	site := request.Header.Get("Sec-Fetch-Site")
	if request.Host != s.listener.Addr().String() ||
		(origin != "" && origin != "http://"+request.Host) ||
		(site != "" && site != "same-origin" && site != "none") {
		http.Error(writer, "Forbidden", http.StatusForbidden)
		return
	}
	name, found := strings.CutPrefix(request.URL.Path, s.prefix)
	if !found || (name != "" && !fs.ValidPath(name)) {
		http.NotFound(writer, request)
		return
	}
	if name == "analyzers" && s.catalog != nil {
		s.serveAnalyzerCatalog(writer, request)
		return
	}
	if name == "mcp-control" && s.mcpControlEnabled {
		s.serveMCPControl(writer, request)
		return
	}
	if name == "mcp-control/ack" && s.mcpControlEnabled {
		s.acknowledgeMCPControl(writer, request)
		return
	}
	if s.onDemand != nil && s.serveOnDemand(writer, request, name) {
		return
	}

	if route, ok := strings.CutPrefix(name, "documents/"); ok && len(s.batch) != 0 {
		s.serveBatchDocument(writer, request, route)
		return
	}
	s.serveResource(writer, request, name)
}

func (s *Session) serveMCPControl(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writer.Header().Set("Allow", http.MethodGet)
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	clientID := request.URL.Query().Get("client_id")
	if !validMCPControlClientID(clientID) {
		http.Error(writer, "A valid Viewer client ID is required.", http.StatusBadRequest)
		return
	}
	after, err := strconv.ParseUint(request.URL.Query().Get("after"), 10, 64)
	if err != nil {
		http.Error(writer, "A valid Viewer sequence is required.", http.StatusBadRequest)
		return
	}

	s.mcpControlMu.Lock()
	now := time.Now()
	for id, lastSeen := range s.mcpControlClients {
		if now.Sub(lastSeen) > 5*time.Minute {
			delete(s.mcpControlClients, id)
		}
	}
	s.mcpControlClients[clientID] = now
	s.mcpControlMu.Unlock()

	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		s.mcpControlMu.Lock()
		command := s.mcpLatestCommand
		if command != nil && command.Sequence > after {
			s.mcpControlMu.Unlock()
			writer.Header().Set("Content-Type", "application/json; charset=utf-8")
			if err := json.NewEncoder(writer).Encode(command); err != nil {
				s.server.ErrorLog.Print("The Viewer control response could not be written.")
			}
			return
		}
		changed := s.mcpControlChanged
		s.mcpControlMu.Unlock()
		select {
		case <-request.Context().Done():
			return
		case <-timer.C:
			writer.WriteHeader(http.StatusNoContent)
			return
		case <-changed:
		}
	}
}

func (s *Session) acknowledgeMCPControl(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		writer.Header().Set("Allow", http.MethodPost)
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	clientID := request.URL.Query().Get("client_id")
	if !validMCPControlClientID(clientID) {
		http.Error(writer, "A valid Viewer client ID is required.", http.StatusBadRequest)
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 1024)
	var acknowledgement struct {
		Sequence uint64 `json:"sequence"`
	}
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&acknowledgement); err != nil || acknowledgement.Sequence == 0 {
		http.Error(writer, "A valid Viewer acknowledgement is required.", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		http.Error(writer, "A valid Viewer acknowledgement is required.", http.StatusBadRequest)
		return
	}

	s.mcpControlMu.Lock()
	lastSeen, knownClient := s.mcpControlClients[clientID]
	if !knownClient || time.Since(lastSeen) > 5*time.Minute {
		s.mcpControlMu.Unlock()
		http.Error(writer, "The Viewer client is not active.", http.StatusGone)
		return
	}
	if s.mcpLatestCommand == nil || acknowledgement.Sequence != s.mcpLatestCommand.Sequence {
		s.mcpControlMu.Unlock()
		http.Error(writer, "The Viewer command is no longer current.", http.StatusConflict)
		return
	}
	s.mcpControlAcked = acknowledgement.Sequence
	s.notifyMCPControlLocked()
	s.mcpControlMu.Unlock()
	writer.WriteHeader(http.StatusNoContent)
}

func validMCPControlClientID(value string) bool {
	if len(value) < 16 || len(value) > 64 {
		return false
	}
	for _, char := range value {
		if (char < 'a' || char > 'z') &&
			(char < 'A' || char > 'Z') &&
			(char < '0' || char > '9') &&
			char != '-' && char != '_' {
			return false
		}
	}
	return true
}

func (s *Session) serveResource(writer http.ResponseWriter, request *http.Request, name string) {
	if name == "field-order" && s.fieldOrders != nil {
		s.serveFieldOrder(writer, request)
		return
	}
	if entry, ok := strings.CutPrefix(name, "schema/"); ok && s.definitions != nil {
		s.serveAnalyzerDefinition(writer, request, entry)
		return
	}
	if s.markdownPreferences != nil {
		switch name {
		case "show-line-breaks":
			if len(s.batch) != 0 || s.onDemand != nil {
				break
			}
			serveViewerPreference(writer, request, s.server.ErrorLog, "show-line-breaks", "Show line breaks",
				"a JSON boolean", s.markdownPreferences.load, decodeShowLineBreaks, s.markdownPreferences.save)
			return
		case "theme":
			serveViewerPreference(writer, request, s.server.ErrorLog, "theme", "Viewer theme",
				"a JSON string: system, light, or dark", s.markdownPreferences.loadTheme, decodeTheme, s.markdownPreferences.saveTheme)
			return
		}
	}
	if request.Method != http.MethodGet && request.Method != http.MethodHead {
		writer.Header().Set("Allow", "GET, HEAD")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.isSourceResource(name) {
		if !s.sourceUnchanged() {
			http.Error(writer, "The viewer source is no longer available or has changed.", http.StatusGone)
			return
		}
		writer.Header().Set("Content-Type", s.sourceType)
		http.ServeContent(writer, request, s.sourceInfo.Name(), s.sourceInfo.ModTime(),
			io.NewSectionReader(s.source, 0, s.sourceInfo.Size()))
		return
	}
	if s.zip != nil {
		if member := s.zip.routes[name]; member != nil {
			s.serveZIPPreview(writer, request, member)
			return
		}
	}
	body := s.sessionJSON
	if name == "session.json" && (s.batchAnalysis != nil || s.onDemand != nil) {
		var err error
		if s.onDemand != nil {
			body, err = s.onDemandJSON()
		} else {
			body, err = s.batchAnalysisJSON()
		}
		if err != nil {
			s.server.ErrorLog.Print("The file analysis state could not be encoded.")
			http.Error(writer, "The file analysis state could not be read.", http.StatusInternalServerError)
			return
		}
	} else if name == "session.json" && s.storedResult != nil {
		var err error
		body, err = s.storedResult.readSession()
		if err != nil {
			http.Error(writer, err.Error(), http.StatusGone)
			return
		}
	} else if name != "session.json" {
		if s.assets == nil {
			http.NotFound(writer, request)
			return
		}
		if name == "" {
			name = "index.html"
		}
		info, err := fs.Stat(s.assets, name)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
			http.NotFound(writer, request)
			return
		}
		if err == nil {
			body, err = fs.ReadFile(s.assets, name)
		}
		if err != nil {
			s.server.ErrorLog.Printf("A bundled Viewer resource could not be read: %s", name)
			http.Error(writer, "The viewer resource could not be read.", http.StatusInternalServerError)
			return
		}
	}
	contentType := mime.TypeByExtension(filepath.Ext(name))
	switch filepath.Ext(name) {
	case ".js", ".mjs":
		contentType = "text/javascript; charset=utf-8"
	case ".wasm":
		contentType = "application/wasm"
	}
	if contentType != "" {
		writer.Header().Set("Content-Type", contentType)
	}
	http.ServeContent(writer, request, name, time.Time{}, bytes.NewReader(body))
}

func (s *Session) serveFieldOrder(writer http.ResponseWriter, request *http.Request) {
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		order, err := s.fieldOrders.Load(request.Context())
		if err != nil {
			s.server.ErrorLog.Print("Analyzer field order could not be read from azd settings.")
			http.Error(writer, "Analyzer field order could not be read from azd settings.", http.StatusInternalServerError)
			return
		}
		body, err := json.Marshal(order)
		if err != nil {
			s.server.ErrorLog.Print("Analyzer field order could not be encoded.")
			http.Error(writer, "Analyzer field order could not be encoded.", http.StatusInternalServerError)
			return
		}
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		http.ServeContent(writer, request, "field-order.json", time.Time{}, bytes.NewReader(body))
	case http.MethodPut:
		contentType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
		if err != nil || contentType != "application/json" {
			http.Error(writer, "Field order requires application/json.", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxFieldOrderSize))
		if err != nil {
			code := http.StatusBadRequest
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				code = http.StatusRequestEntityTooLarge
			}
			http.Error(writer, "Field order could not be read within the 1 MiB limit.", code)
			return
		}
		var order FieldOrder
		if err := json.Unmarshal(body, &order); err != nil || validateFieldOrder(order) != nil {
			http.Error(writer, "Field order requires unique direct child JSON-pointer paths.", http.StatusBadRequest)
			return
		}
		if err := s.fieldOrders.Save(request.Context(), order); err != nil {
			s.server.ErrorLog.Print("Analyzer field order was not saved to azd settings.")
			http.Error(writer, "Analyzer field order was not saved to azd settings.", http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	default:
		writer.Header().Set("Allow", "GET, HEAD, PUT")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func serveViewerPreference[T bool | string](
	writer http.ResponseWriter, request *http.Request, logger *log.Logger,
	name, label, expected string,
	load func(context.Context) (T, error), decode func([]byte) (T, error), save func(context.Context, T) error,
) {
	switch request.Method {
	case http.MethodGet, http.MethodHead:
		value, err := load(request.Context())
		if err != nil {
			message := label + " could not be read from azd settings."
			logger.Print(message)
			http.Error(writer, message, http.StatusInternalServerError)
			return
		}
		body, err := json.Marshal(value)
		if err != nil {
			message := label + " could not be encoded."
			logger.Print(message)
			http.Error(writer, message, http.StatusInternalServerError)
			return
		}
		writer.Header().Set("Content-Type", "application/json; charset=utf-8")
		http.ServeContent(writer, request, name+".json", time.Time{}, bytes.NewReader(body))
	case http.MethodPut:
		contentType, _, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
		if err != nil || contentType != "application/json" {
			http.Error(writer, label+" requires application/json.", http.StatusUnsupportedMediaType)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, 32))
		if err != nil {
			code := http.StatusBadRequest
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				code = http.StatusRequestEntityTooLarge
			}
			http.Error(writer, label+" could not be read.", code)
			return
		}
		value, err := decode(body)
		if err != nil {
			http.Error(writer, label+" requires "+expected+".", http.StatusBadRequest)
			return
		}
		if err := save(request.Context(), value); err != nil {
			message := label + " could not be saved to azd settings."
			logger.Print(message)
			http.Error(writer, message, http.StatusInternalServerError)
			return
		}
		writer.WriteHeader(http.StatusNoContent)
	default:
		writer.Header().Set("Allow", "GET, HEAD, PUT")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Session) sourceURL() string {
	if s.sourceType == "" {
		return ""
	}
	return "./source/" + url.PathEscape(s.sourceInfo.Name())
}

func (s *Session) isSourceResource(name string) bool {
	return s.sourceType != "" && name == s.sourcePath
}

func (s *Session) sourceUnchanged() bool {
	info, err := s.source.Stat()
	return err == nil && info.Mode().IsRegular() && info.Size() == s.sourceInfo.Size() &&
		info.ModTime().Equal(s.sourceInfo.ModTime())
}

func (s *Session) Close() error {
	s.closeOnce.Do(func() {
		serverErr := s.server.Close()
		listenerErr := s.listener.Close()
		if errors.Is(listenerErr, net.ErrClosed) {
			listenerErr = nil
		}
		if s.catalog != nil {
			s.catalog.load.Lock()
			defer s.catalog.load.Unlock()
		}
		if errors.Join(serverErr, listenerErr, s.closeSources()) != nil {
			s.closeErr = localError(exterrors.CodeViewerCloseFailed,
				"The CU Viewer could not release all local resources.", "Close the viewer command and retry.")
		}
	})
	return s.closeErr
}

func (s *Session) closeSources() error {
	var err error
	if s.source != nil {
		err = s.source.Close()
	}
	for _, document := range s.batch {
		err = errors.Join(err, document.session.source.Close())
	}
	if s.onDemand != nil {
		err = errors.Join(err, s.onDemand.close())
	}
	return err
}

func localError(code, message, suggestion string) error {
	return &azdext.LocalError{
		Code: code, Category: azdext.LocalErrorCategoryDependency,
		Message: message, Suggestion: suggestion,
	}
}
