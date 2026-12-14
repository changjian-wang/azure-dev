// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"
)

// AnalyzerCatalog describes the allowed API versions and their analyzer lists.
// An empty requested version uses the CLI's resolved default.
type AnalyzerCatalog struct {
	Versions       []string
	DefaultVersion string
	List           func(context.Context, string) (string, []string, error)
}

type catalogEntry struct {
	APIVersion string   `json:"apiVersion"`
	Analyzers  []string `json:"analyzers"`
}

type viewerCatalog struct {
	options       AnalyzerCatalog
	fixedAnalyzer string
	load          sync.Mutex
	mu            sync.RWMutex
	entries       map[string]catalogEntry
}

func newViewerCatalog(options AnalyzerCatalog, fixed string) *viewerCatalog {
	return &viewerCatalog{options: options, fixedAnalyzer: fixed, entries: make(map[string]catalogEntry)}
}

func (c *viewerCatalog) requestVersion(writer http.ResponseWriter, request *http.Request) (string, bool) {
	query, err := url.ParseQuery(request.URL.RawQuery)
	versions, specified := query["api-version"]
	if err != nil || len(query) > 1 || (len(query) == 1 && !specified) || (specified && len(versions) != 1) {
		http.Error(writer, "Select a valid Viewer API version.", http.StatusBadRequest)
		return "", false
	}
	if !specified || versions[0] == "" {
		return c.options.DefaultVersion, true
	}
	version := versions[0]
	if _, cached := c.entry(version); !slices.Contains(c.options.Versions, version) && !cached {
		http.Error(writer, "Select an API version available in this Viewer session.", http.StatusBadRequest)
		return "", false
	}
	return version, true
}

func (c *viewerCatalog) entry(version string) (catalogEntry, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	entry, ok := c.entries[version]
	return entry, ok
}

func (c *viewerCatalog) choice(version, analyzer string) (string, bool) {
	if c.fixedAnalyzer != "" {
		return version, analyzer == c.fixedAnalyzer
	}
	entry, ok := c.entry(version)
	return entry.APIVersion, ok && slices.Contains(entry.Analyzers, analyzer)
}

func (s *Session) serveAnalyzerCatalog(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodGet {
		writer.Header().Set("Allow", "GET")
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if state := s.onDemand; state != nil {
		state.mu.RLock()
		available := !state.closed && len(state.files) != 0
		state.mu.RUnlock()
		if !available {
			http.Error(writer, "Add a file before loading analyzers.", http.StatusConflict)
			return
		}
	}
	catalog := s.catalog
	version, ok := catalog.requestVersion(writer, request)
	if !ok {
		return
	}
	entry, err := catalog.list(request.Context(), version)
	if request.Context().Err() != nil {
		return
	}
	if err != nil {
		s.server.ErrorLog.Print("Unable to list analyzers: ", exterrors.FromError(err))
		http.Error(writer, "Could not load analyzers for this API version. Check azd sign-in and the CU resource, then retry.",
			http.StatusBadGateway)
		return
	}
	if len(entry.Analyzers) == 0 {
		http.Error(writer, "No ready analyzers were returned for this API version.", http.StatusBadGateway)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(writer).Encode(entry); err != nil {
		s.server.ErrorLog.Print("Could not write the Viewer analyzer catalog.")
	}
}

func (c *viewerCatalog) list(ctx context.Context, version string) (catalogEntry, error) {
	if c.fixedAnalyzer != "" {
		return catalogEntry{APIVersion: version, Analyzers: []string{c.fixedAnalyzer}}, nil
	}
	c.load.Lock()
	defer c.load.Unlock()
	if err := ctx.Err(); err != nil {
		return catalogEntry{}, err
	}
	if entry, ok := c.entry(version); ok {
		return entry, nil
	}
	actual, ids, err := c.options.List(ctx, version)
	if err != nil {
		return catalogEntry{}, err
	}
	normalized, versionErr := cuclient.NormalizeAPIVersion(actual)
	if versionErr != nil || actual != normalized || (version != "" && actual != version) {
		return catalogEntry{}, errors.New("The analyzer catalog did not identify the requested API version.")
	}
	entry := catalogEntry{APIVersion: actual, Analyzers: ids}
	if ctx.Err() == nil && len(ids) != 0 {
		c.mu.Lock()
		c.entries[version], c.entries[actual] = entry, entry
		c.mu.Unlock()
	}
	return entry, nil
}
