// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"azure.ai.content-understanding/internal/extensionidentity"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFieldOrderPersistsAcrossSessionsAndIsolatesAnalyzers(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", directory)
	path := filepath.Join(directory, "config.json")
	id := extensionidentity.ID()
	otherID := "azure.ai.content-understanding"
	if otherID == id {
		otherID += "-pr"
	}
	const otherEntry = `{"version":"1.0.0","Viewer":{"fieldOrderByAnalyzer":{"prebuilt-invoice":{"$root":["/OtherBuild"]}}}}`
	original := `{"marker":9007199254740993,
		"extensions":{"ai-content-understanding":{"CU_API_VERSION":"2026-06-01-preview"}},
		"extension":{"installed":{"` + id + `":{"version":"0.1.1-preview","Viewer":{"other":true}},
		"` + otherID + `":` + otherEntry + `}}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	first, err := NewFieldOrderStore("prebuilt-invoice")
	require.NoError(t, err)
	second, err := NewFieldOrderStore("custom-invoice")
	require.NoError(t, err)
	order, err := first.Load(t.Context())
	require.NoError(t, err)
	assert.Empty(t, order)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(body))

	a := FieldOrder{"$root": {"/B", "/A"}, "/Nested": {"/Nested/A~1B~0"}}
	b := FieldOrder{"$root": {"/Other"}}
	require.NoError(t, first.Save(t.Context(), a))
	require.NoError(t, second.Save(t.Context(), b))
	reopened, err := NewFieldOrderStore("prebuilt-invoice")
	require.NoError(t, err)
	order, err = reopened.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, a, order)
	require.NoError(t, first.Save(t.Context(), FieldOrder{}))
	order, err = first.Load(t.Context())
	require.NoError(t, err)
	assert.Empty(t, order)
	order, err = second.Load(t.Context())
	require.NoError(t, err)
	assert.Equal(t, b, order)
	body, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(body), "9007199254740993")
	var saved struct {
		Extensions map[string]json.RawMessage `json:"extensions"`
		Extension  struct {
			Installed map[string]json.RawMessage `json:"installed"`
		} `json:"extension"`
	}
	require.NoError(t, json.Unmarshal(body, &saved))
	assert.JSONEq(t, `{"CU_API_VERSION":"2026-06-01-preview"}`, string(saved.Extensions["ai-content-understanding"]))
	assert.JSONEq(t, otherEntry, string(saved.Extension.Installed[otherID]))
	var entry struct {
		Version string `json:"version"`
		Viewer  struct {
			Other  bool                  `json:"other"`
			Orders map[string]FieldOrder `json:"fieldOrderByAnalyzer"`
		} `json:"Viewer"`
	}
	require.NoError(t, json.Unmarshal(saved.Extension.Installed[id], &entry))
	assert.Equal(t, "0.1.1-preview", entry.Version)
	assert.True(t, entry.Viewer.Other)
	assert.Equal(t, map[string]FieldOrder{"custom-invoice": b}, entry.Viewer.Orders)
}

func TestDefaultFieldOrderDoesNotCreateConfiguration(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	store, err := NewFieldOrderStore("prebuilt-invoice")
	require.NoError(t, err)
	order, err := store.Load(t.Context())
	require.NoError(t, err)
	assert.Empty(t, order)
	require.NoError(t, store.Save(t.Context(), FieldOrder{}))
	_, err = os.Stat(store.(*fieldOrderStore).path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestMarkdownPreferencePersistsOutsideInstallationAndPreservesFieldOrder(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("AZD_CONFIG_DIR", directory)
	path := filepath.Join(directory, "config.json")
	ctx := t.Context()
	first := &markdownPreferencesStore{path: path}
	enabled, err := first.load(ctx)
	require.NoError(t, err)
	assert.False(t, enabled)
	require.NoError(t, first.save(ctx, false))
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, first.save(ctx, true))
	orders, err := NewFieldOrderStore("prebuilt-layout")
	require.NoError(t, err)
	order := FieldOrder{"$root": {"/A"}}
	require.NoError(t, orders.Save(ctx, order))
	second := &markdownPreferencesStore{path: path}
	enabled, err = second.load(ctx)
	require.NoError(t, err)
	assert.True(t, enabled)

	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var configuration map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &configuration))
	assert.NotContains(t, string(configuration["extension"]), showLineBreaksKey)
	assert.Contains(t, string(configuration["extensions"]), showLineBreaksKey)

	require.NoError(t, second.save(ctx, false))
	enabled, err = first.load(ctx)
	require.NoError(t, err)
	assert.False(t, enabled)
	saved, err := orders.Load(ctx)
	require.NoError(t, err)
	assert.Equal(t, order, saved)
}

func TestConcurrentAnalyzerCustomizationsMergeFreshConfiguration(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	stores := make([]FieldOrderStore, 8)
	for index := range stores {
		store, err := NewFieldOrderStore("analyzer-" + string(rune('a'+index)))
		require.NoError(t, err)
		stores[index] = store
	}
	var workers sync.WaitGroup
	failures := make(chan error, len(stores))
	for _, store := range stores {
		workers.Go(func() { failures <- store.Save(t.Context(), FieldOrder{"$root": {"/B", "/A"}}) })
	}
	workers.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
	for _, store := range stores {
		order, err := store.Load(t.Context())
		require.NoError(t, err)
		assert.Equal(t, FieldOrder{"$root": {"/B", "/A"}}, order)
	}
}

func TestInvalidFieldOrdersAndCorruptSettingsAreNotWritten(t *testing.T) {
	directory := t.TempDir()
	store := &fieldOrderStore{path: filepath.Join(directory, "config.json"), analyzer: "analyzer"}
	original := `{"unrelated":{"keep":true}}`
	require.NoError(t, os.WriteFile(store.path, []byte(original), 0o600))
	for _, order := range []FieldOrder{
		nil, {"$root": nil}, {"wrong": {"/A"}}, {"$root": {"/A", "/A"}}, {"$root": {"/A/B"}},
		{"/A~2": {"/A~2/B"}}, {"$root": {"/" + strings.Repeat("a", maxFieldOrderSize)}},
	} {
		require.Error(t, store.Save(t.Context(), order))
		body, err := os.ReadFile(store.path)
		require.NoError(t, err)
		assert.Equal(t, original, string(body))
	}
	for _, malformed := range []string{"{", "null", `{"extension":{"installed":false}}`} {
		require.NoError(t, os.WriteFile(store.path, []byte(malformed), 0o600))
		_, err := store.Load(t.Context())
		require.Error(t, err)
		require.Error(t, store.Save(t.Context(), FieldOrder{"$root": {"/A"}}))
		body, err := os.ReadFile(store.path)
		require.NoError(t, err)
		assert.Equal(t, malformed, string(body))
	}
}

func TestFieldOrderRejectsURLAnalyzerIDsWithoutDisclosure(t *testing.T) {
	_, err := NewFieldOrderStore(
		"https://private-user:private-pass@resource.services.ai.azure.com?sig=private-sig#private-fragment")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private")
}

func TestLegacyFieldOrdersMigrateWithoutEndpoints(t *testing.T) {
	for _, operation := range []string{"load", "save"} {
		t.Run(operation, func(t *testing.T) {
			t.Setenv("AZD_CONFIG_DIR", t.TempDir())
			store, err := NewFieldOrderStore("prebuilt-invoice")
			require.NoError(t, err)
			path := store.(*fieldOrderStore).path
			original := `{"marker":9007199254740993,"extensions":{"keep":true},
				"extension":{"installed":{"` + extensionidentity.ID() + `":{"version":"1.0.0",
				"Viewer":{"other":true,"fieldOrderByAnalyzer":{
				"https://private-user:private-pass@first.example?sig=private-sig#prebuilt-invoice":{"$root":["/B","/A"]},
				"https://second.example/contentunderstanding#prebuilt-invoice":{"$root":["/B","/A"]},
				"prebuilt-invoice":{"$root":["/B","/A"]},
				"https://first.example#prebuilt-layout":{"$root":["/Other"]}}}}}}}`
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			a := FieldOrder{"$root": {"/B", "/A"}}
			if operation == "load" {
				order, err := store.Load(t.Context())
				require.NoError(t, err)
				assert.Equal(t, a, order)
			} else {
				require.NoError(t, store.Save(t.Context(), a))
			}
			body, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(body), "https://")
			assert.NotContains(t, string(body), "private")
			assert.Contains(t, string(body), "9007199254740993")
			var saved struct {
				Extensions map[string]bool `json:"extensions"`
				Extension  struct {
					Installed map[string]struct {
						Version string `json:"version"`
						Viewer  struct {
							Other  bool                  `json:"other"`
							Orders map[string]FieldOrder `json:"fieldOrderByAnalyzer"`
						} `json:"Viewer"`
					} `json:"installed"`
				} `json:"extension"`
			}
			require.NoError(t, json.Unmarshal(body, &saved))
			entry := saved.Extension.Installed[extensionidentity.ID()]
			assert.Equal(t, "1.0.0", entry.Version)
			assert.True(t, entry.Viewer.Other)
			assert.True(t, saved.Extensions["keep"])
			assert.Equal(t, map[string]FieldOrder{
				"prebuilt-invoice": a, "prebuilt-layout": {"$root": {"/Other"}},
			}, entry.Viewer.Orders)
			_, err = store.Load(t.Context())
			require.NoError(t, err)
			unchanged, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, body, unchanged)
		})
	}
}

func TestLegacyFieldOrderMigrationDoesNotWriteInvalidCanonicalOrder(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	store, err := NewFieldOrderStore("prebuilt-invoice")
	require.NoError(t, err)
	path := store.(*fieldOrderStore).path
	original := `{"extension":{"installed":{"` + extensionidentity.ID() + `":{"Viewer":{"fieldOrderByAnalyzer":{
		"prebuilt-invoice":null,"https://private.example#prebuilt-layout":{"$root":["/Other"]}}}}}}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	_, err = store.Load(t.Context())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(body))
}

func TestConflictingLegacyFieldOrdersDoNotWriteOrDiscloseEndpoints(t *testing.T) {
	for _, secondKey := range []string{"prebuilt-invoice", "https://second.example#prebuilt-invoice"} {
		t.Run(secondKey, func(t *testing.T) {
			t.Setenv("AZD_CONFIG_DIR", t.TempDir())
			store, err := NewFieldOrderStore("prebuilt-invoice")
			require.NoError(t, err)
			path := store.(*fieldOrderStore).path
			original := `{"extension":{"installed":{"` + extensionidentity.ID() + `":{"Viewer":{"fieldOrderByAnalyzer":{
				"https://private-user:private-pass@first.example?sig=private-sig#prebuilt-invoice":{"$root":["/B","/A"]},
				"` + secondKey + `":{"$root":["/A","/B"]}}}}}}}`
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
			_, err = store.Load(t.Context())
			require.ErrorContains(t, err, "conflicting saved field orders")
			assert.NotContains(t, err.Error(), "https://")
			assert.NotContains(t, err.Error(), "private")
			require.Error(t, store.Save(t.Context(), FieldOrder{"$root": {"/C"}}))
			body, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, original, string(body))
		})
	}
}

type memoryFieldOrders struct {
	order FieldOrder
	err   error
	saves int
}

func (s *memoryFieldOrders) Load(context.Context) (FieldOrder, error) {
	return s.order, s.err
}

func (s *memoryFieldOrders) Save(_ context.Context, order FieldOrder) error {
	if s.err != nil {
		return s.err
	}
	s.saves++
	s.order = order
	return nil
}

func TestFieldOrderHTTPIsSessionScopedValidatedAndExplicitOnFailure(t *testing.T) {
	var output bytes.Buffer
	session := testSession(t, &output)
	store := &memoryFieldOrders{order: FieldOrder{"$root": {"/B", "/A"}}}
	session.fieldOrders = store
	request := func(method, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, session.address+"field-order", strings.NewReader(body))
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		response := httptest.NewRecorder()
		session.ServeHTTP(response, req)
		return response
	}
	response := request(http.MethodGet, "", nil)
	require.Equal(t, http.StatusOK, response.Code)
	assert.JSONEq(t, `{"$root":["/B","/A"]}`, response.Body.String())
	response = request(http.MethodPut, `{}`, map[string]string{"Content-Type": "application/json"})
	assert.Equal(t, http.StatusNoContent, response.Code)
	assert.Empty(t, store.order)
	for _, test := range []struct {
		body, contentType string
		code              int
	}{
		{`{"$root":["/A","/A"]}`, "application/json", http.StatusBadRequest},
		{`{"$root":["/A/B"]}`, "application/json", http.StatusBadRequest},
		{`null`, "application/json", http.StatusBadRequest},
		{`{} {}`, "application/json", http.StatusBadRequest},
		{`{}`, "text/plain", http.StatusUnsupportedMediaType},
		{strings.Repeat(" ", maxFieldOrderSize) + "{}", "application/json", http.StatusRequestEntityTooLarge},
	} {
		response := request(http.MethodPut, test.body, map[string]string{"Content-Type": test.contentType})
		assert.Equal(t, test.code, response.Code)
	}
	for _, headers := range []map[string]string{
		{"Content-Type": "application/json", "Origin": "https://other.example"},
		{"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"},
	} {
		assert.Equal(t, http.StatusForbidden, request(http.MethodPut, `{}`, headers).Code)
	}
	assert.Equal(t, 1, store.saves)
	assert.Equal(t, http.StatusMethodNotAllowed, request(http.MethodPost, `{}`, nil).Code)
	store.err = errors.New("https://private-user:private-pass@host/path?sig=private-sig#private-fragment")
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		response := request(method, `{}`, map[string]string{"Content-Type": "application/json"})
		assert.Equal(t, http.StatusInternalServerError, response.Code)
		assert.NotContains(t, response.Body.String(), "private")
	}
	assert.NotContains(t, output.String(), "private")
}

func TestShowLineBreaksHTTPRejectsInvalidAndForeignWrites(t *testing.T) {
	var output bytes.Buffer
	session := testSession(t, &output)
	session.markdownPreferences = &markdownPreferencesStore{path: filepath.Join(t.TempDir(), "config.json")}
	request := func(method, body, origin string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, session.address+"show-line-breaks", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		session.ServeHTTP(response, req)
		return response
	}
	assert.Equal(t, "false", request(http.MethodGet, "", "").Body.String())
	assert.Equal(t, http.StatusForbidden, request(http.MethodPut, "true", "https://other.example").Code)
	for _, body := range []string{`null`, `"true"`, `true false`} {
		assert.Equal(t, http.StatusBadRequest, request(http.MethodPut, body, "").Code)
	}
	assert.Equal(t, http.StatusRequestEntityTooLarge, request(http.MethodPut, strings.Repeat(" ", 40)+"true", "").Code)
	assert.Equal(t, "false", request(http.MethodGet, "", "").Body.String())
	require.Equal(t, http.StatusNoContent, request(http.MethodPut, "true", "").Code)
	assert.Equal(t, "true", request(http.MethodGet, "", "").Body.String())
}

func TestThemePreferenceHTTPPersistsOnlyValidOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	var output bytes.Buffer
	session := testSession(t, &output)
	session.markdownPreferences = &markdownPreferencesStore{path: path}
	request := func(method, body, origin string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), method, session.address+"theme", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		session.ServeHTTP(response, req)
		return response
	}
	assert.Equal(t, `"system"`, request(http.MethodGet, "", "").Body.String())
	require.NoError(t, session.markdownPreferences.save(t.Context(), true))
	assert.Equal(t, http.StatusForbidden, request(http.MethodPut, `"dark"`, "https://other.example").Code)
	for _, body := range []string{`null`, `false`, `"auto"`, `"dark" "light"`} {
		assert.Equal(t, http.StatusBadRequest, request(http.MethodPut, body, "").Code)
	}
	assert.Equal(t, `"system"`, request(http.MethodGet, "", "").Body.String())
	for _, mode := range []string{"dark", "light", "system"} {
		require.Equal(t, http.StatusNoContent, request(http.MethodPut, strconv.Quote(mode), "").Code)
		saved, err := (&markdownPreferencesStore{path: path}).loadTheme(t.Context())
		require.NoError(t, err)
		assert.Equal(t, mode, saved)
	}
	layers, err := loadViewerConfig(path, viewerPreferenceKeys)
	require.NoError(t, err)
	assert.NotContains(t, layers[len(layers)-1], themeKey)
	enabled, err := session.markdownPreferences.load(t.Context())
	require.NoError(t, err)
	assert.True(t, enabled)
}
