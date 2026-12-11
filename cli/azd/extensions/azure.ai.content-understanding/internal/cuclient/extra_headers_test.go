// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cuclient

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtraHeadersDecodeOnceAndReportOnce(t *testing.T) {
	headers, err := ParseExtraHeaders(
		`{"X-Ms-Mmi-Test-In-Prod":"true","x-client-tag":"Slash=\u002f; path=%2F; literal=\\u002F; quote=\""}`)
	require.NoError(t, err)
	assert.Equal(t, "Slash=/; path=%2F; literal=\\u002F; quote=\"", headers.values["X-Client-Tag"])
	var stderr bytes.Buffer
	notice := headers.Notice(&stderr, func(message string) string { return "\x1b[94m" + message + "\x1b[0m" })
	require.NoError(t, notice())
	require.NoError(t, notice())
	assert.Equal(t, "\x1b[94mCU extra headers: x-client-tag=\"Slash=/; path=%2F; literal=\\\\u002F; quote=\\\"\" "+
		"x-ms-mmi-test-in-prod=\"true\"\x1b[0m\n", stderr.String())
}

func TestExtraHeadersRejectInvalidConfigurationsWithoutEchoingValues(t *testing.T) {
	for _, tt := range []struct{ name, raw, message string }{
		{"empty", "", "JSON object"},
		{"malformed", `{"X-Tag":"private-value"`, "JSON object"},
		{"trailing data", `{"X-Tag":"private-value"} {}`, "JSON object"},
		{"not an object", `[]`, "JSON object"},
		{"not a string", `{"X-Tag":true}`, "JSON object"},
		{"null", `{"X-Tag":null}`, "JSON object"},
		{"duplicate", `{"X-Tag":"first","x-\u0074ag":"private-value"}`, "duplicate"},
		{"invalid name", `{"X Tag":"private-value"}`, "invalid HTTP header name"},
		{"carriage return", `{"X-Tag":"private-value\r"}`, "invalid HTTP header value"},
		{"line feed", `{"X-Tag":"private-value\n"}`, "invalid HTTP header value"},
		{"bearer", `{"AUTHORIZATION":"private-value"}`, "cannot override"},
		{"resource key", `{"ocp-apim-subscription-key":"private-value"}`, "cannot override"},
		{"proxy", `{"Proxy-Authorization":"private-value"}`, "cannot override"},
		{"host", `{"Host":"private-value"}`, "cannot override"},
		{"framing", `{"Transfer-Encoding":"private-value"}`, "cannot override"},
		{"reuse", `{"x-ms-analysis-reuse":"private-value"}`, "cannot override"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseExtraHeaders(tt.raw)
			require.ErrorContains(t, err, tt.message)
			domain, ok := errors.AsType[*Error](err)
			require.True(t, ok)
			assert.Equal(t, ErrorValidation, domain.Kind)
			assert.NotContains(t, err.Error(), "private-value")
		})
	}
}
