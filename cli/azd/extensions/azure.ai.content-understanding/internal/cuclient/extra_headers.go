// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cuclient

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"golang.org/x/net/http/httpguts"
)

// ExtraHeaders holds validated custom headers for CU data-plane requests.
type ExtraHeaders struct {
	values map[string]string
}

// ParseExtraHeaders decodes a JSON object without collapsing duplicate header names.
func ParseExtraHeaders(value string) (ExtraHeaders, error) {
	invalidObject := func() error {
		return invalidExtraHeaders("Set CU_EXTRA_HEADERS to a JSON object of header names and string values.")
	}
	if !utf8.ValidString(value) {
		return ExtraHeaders{}, invalidObject()
	}
	decoder := json.NewDecoder(strings.NewReader(value))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return ExtraHeaders{}, invalidObject()
	}
	headers := make(map[string]string)
	for decoder.More() {
		nameToken, err := decoder.Token()
		name, ok := nameToken.(string)
		if err != nil || !ok {
			return ExtraHeaders{}, invalidObject()
		}
		if !httpguts.ValidHeaderFieldName(name) {
			return ExtraHeaders{}, invalidExtraHeaders("CU_EXTRA_HEADERS contains an invalid HTTP header name.")
		}
		name = http.CanonicalHeaderKey(name)
		if reservedHeader(strings.ToLower(name)) {
			return ExtraHeaders{}, invalidExtraHeaders(
				"CU_EXTRA_HEADERS cannot override authentication, transport, or CLI-managed headers.")
		}
		if _, exists := headers[name]; exists {
			return ExtraHeaders{}, invalidExtraHeaders("CU_EXTRA_HEADERS contains a duplicate HTTP header name.")
		}
		var field *string
		if err := decoder.Decode(&field); err != nil || field == nil {
			return ExtraHeaders{}, invalidObject()
		}
		if !httpguts.ValidHeaderFieldValue(*field) {
			return ExtraHeaders{}, invalidExtraHeaders("CU_EXTRA_HEADERS contains an invalid HTTP header value.")
		}
		headers[name] = *field
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return ExtraHeaders{}, invalidObject()
	}
	if _, err := decoder.Token(); err != io.EOF {
		return ExtraHeaders{}, invalidObject()
	}
	return ExtraHeaders{values: headers}, nil
}

func invalidExtraHeaders(message string) error {
	return &Error{
		Kind: ErrorValidation, Code: "invalid_extra_headers", Message: message,
		Suggestion: "Correct CU_EXTRA_HEADERS, or set it to {} to send no extra headers.",
	}
}

func reservedHeader(name string) bool {
	switch name {
	case "authorization", "www-authenticate", "cookie", "cookie2", "set-cookie",
		"api-key", "x-api-key", "x-ms-api-key", "ocp-apim-subscription-key", "x-auth-token",
		"x-ms-authorization-auxiliary",
		"host", "content-length", "connection", "keep-alive", "transfer-encoding", "te", "trailer",
		"upgrade", "expect", "forwarded", "via",
		"accept", "accept-encoding", "content-encoding", "content-type", "user-agent",
		"traceparent", "tracestate", "baggage", "x-ms-client-request-id", "x-ms-correlation-request-id",
		"x-ms-analysis-reuse":
		return true
	default:
		return strings.HasPrefix(name, "proxy-") || strings.HasPrefix(name, "x-forwarded-")
	}
}

// Notice returns a function that reports the headers at most once, even across concurrent CU clients.
func (h ExtraHeaders) Notice(writer io.Writer, format func(string) string) func() error {
	return sync.OnceValue(func() error {
		if len(h.values) == 0 {
			return nil
		}
		var line strings.Builder
		line.WriteString("CU extra headers:")
		for _, name := range slices.Sorted(maps.Keys(h.values)) {
			fmt.Fprintf(&line, " %s=%q", strings.ToLower(name), h.values[name])
		}
		message := line.String()
		if format != nil {
			message = format(message)
		}
		if _, err := fmt.Fprintln(writer, message); err != nil {
			return &Error{
				Kind: ErrorValidation, Code: "extra_headers_notice_failed", Cause: err,
				Message:    "The CU extra header notice could not be written to stderr.",
				Suggestion: "Check the command's diagnostic output destination.",
			}
		}
		return nil
	})
}

type extraHeadersTransport struct {
	inner   policy.Transporter
	headers ExtraHeaders
	notice  func() error
}

func (t *extraHeadersTransport) Do(request *http.Request) (*http.Response, error) {
	if t.notice != nil {
		if err := t.notice(); err != nil {
			return nil, err
		}
	}
	// Add headers only on the wire, after SDK logging and CU resource/credential checks.
	wire := request.Clone(request.Context())
	for name, value := range t.headers.values {
		wire.Header.Set(name, value)
	}
	return t.inner.Do(wire)
}
