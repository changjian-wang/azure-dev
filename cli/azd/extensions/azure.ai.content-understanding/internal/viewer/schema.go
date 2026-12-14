// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/exterrors"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
)

const maxDefinitionBytes = 16 << 20

type AnalyzerDefinitionLoader func(ctx context.Context, analyzerID, apiVersion string) (json.RawMessage, error)

type analyzerDefinitionTarget struct {
	id      string
	version string
}

type analyzerDefinitions struct {
	fallback analyzerDefinitionTarget
	load     AnalyzerDefinitionLoader
	targets  map[int]analyzerDefinitionTarget
}

// SetAnalyzerDefinitionLoader binds the read-only definition lookup before the session starts.
func (s *Session) SetAnalyzerDefinitionLoader(id, version string, load AnalyzerDefinitionLoader) {
	s.definitions = &analyzerDefinitions{fallback: analyzerDefinitionTarget{id: id, version: version}, load: load}
}

type resultMetadata struct {
	ID       string `json:"analyzerId"`
	Version  string `json:"apiVersion"`
	Contents []struct {
		ID string `json:"analyzerId"`
	} `json:"contents"`
}

func readResultMetadata(response json.RawMessage) (resultMetadata, error) {
	var envelope struct {
		resultMetadata
		Result *resultMetadata `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return resultMetadata{}, err
	}
	if envelope.Result != nil {
		return *envelope.Result, nil
	}
	return envelope.resultMetadata, nil
}

func (d *analyzerDefinitions) bind(response json.RawMessage) error {
	result, err := readResultMetadata(response)
	if err != nil {
		return err
	}
	id := result.ID
	if id == "" {
		id = d.fallback.id
	}
	version := result.Version
	if version == "" {
		version = d.fallback.version
	}
	normalized, err := cuclient.NormalizeAPIVersion(version)
	if err != nil || version == "" || version != normalized {
		return errors.New("the analyzed result does not identify a supported API version")
	}
	d.targets = make(map[int]analyzerDefinitionTarget)
	for index, content := range result.Contents {
		analyzer := content.ID
		if analyzer == "" {
			analyzer = id
		}
		if cuclient.ValidateAnalyzerID(analyzer) == nil {
			d.targets[index] = analyzerDefinitionTarget{id: analyzer, version: version}
		}
	}
	return nil
}

func (s *Session) serveAnalyzerDefinition(writer http.ResponseWriter, request *http.Request, entry string) {
	if request.Method != http.MethodGet {
		writer.Header().Set("Allow", http.MethodGet)
		http.Error(writer, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	index, indexErr := strconv.Atoi(entry)
	target, found := s.definitions.targets[index]
	if indexErr != nil || strconv.Itoa(index) != entry || !found || request.URL.RawQuery != "" {
		http.Error(writer, "No analyzer definition is available for this content.", http.StatusNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(request.Context(), 30*time.Second)
	defer cancel()
	body, err := s.definitions.load(ctx, target.id, target.version)
	if err != nil {
		s.server.ErrorLog.Print("Analyzer definition could not be read.")
		writeAnalyzerDefinitionError(writer, err)
		return
	}
	raw := bytes.TrimSpace(body)
	if len(raw) == 0 || len(raw) > maxDefinitionBytes || raw[0] != '{' || !json.Valid(raw) {
		s.server.ErrorLog.Print("Analyzer definition did not contain a supported JSON object.")
		http.Error(writer, "The analyzer definition is invalid or exceeds the Viewer size limit.", http.StatusBadGateway)
		return
	}
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	http.ServeContent(writer, request, "schema.json", time.Time{}, bytes.NewReader(body))
}

func writeAnalyzerDefinitionError(writer http.ResponseWriter, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		http.Error(writer, "The analyzer definition request timed out. Retry Extract schema.", http.StatusGatewayTimeout)
		return
	}
	safe := exterrors.FromError(err)
	if service, ok := errors.AsType[*azdext.ServiceError](safe); ok {
		switch service.StatusCode {
		case http.StatusNotFound:
			http.Error(writer, "The analyzer was not found in the configured CU resource.", http.StatusNotFound)
			return
		case http.StatusUnauthorized, http.StatusForbidden:
			http.Error(writer, "The CU resource denied access to the analyzer. Check the account's CU permissions.", service.StatusCode)
			return
		}
	}
	if local, ok := errors.AsType[*azdext.LocalError](safe); ok {
		if local.Code == exterrors.CodeDeadlineExceeded {
			http.Error(writer, "The analyzer definition request timed out. Retry Extract schema.", http.StatusGatewayTimeout)
			return
		}
		if local.Category == azdext.LocalErrorCategoryAuth {
			status := http.StatusUnauthorized
			if domain, ok := errors.AsType[*cuclient.Error](err); ok && domain.StatusCode == http.StatusForbidden {
				status = http.StatusForbidden
			}
			http.Error(writer, "Access to the analyzer failed. Check azd authentication and the account's CU permissions.", status)
			return
		}
	}
	http.Error(writer, "The analyzer definition could not be loaded. Check the CU resource and azd authentication, then retry.",
		http.StatusBadGateway)
}
