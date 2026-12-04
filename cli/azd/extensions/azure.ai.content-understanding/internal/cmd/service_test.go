// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"azure.ai.content-understanding/internal/config"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/azure/azure-dev/cli/azd/pkg/azdext"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type serviceHTTPTransport func(*http.Request) (*http.Response, error)

func (f serviceHTTPTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestServiceExtraHeadersReachSubmissionPollingRetryAndManagementWithoutChangingOutput(t *testing.T) {
	startUserConfigHost(t, &userConfigServer{})
	t.Setenv("CU_API_KEY", "synthetic-test-key")
	t.Setenv(config.ExtraHeadersSetting, `{"x-ms-mmi-test-in-prod":"true","x-client-tag":"bug bash; path=%2F"}`)
	const endpoint = "https://selected.services.ai.azure.com"
	const input = "https://input.test/document.pdf"
	const notice = "CU extra headers: X-Client-Tag=\"bug bash; path=%2F\" X-Ms-Mmi-Test-In-Prod=\"true\"\n"
	const result = `{"id":"op1","status":"Succeeded","result":{"contents":[]}}`
	calls := map[string]int{}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = serviceHTTPTransport(func(request *http.Request) (*http.Response, error) {
		assert.Equal(t, "selected.services.ai.azure.com", request.URL.Host)
		assert.Equal(t, "synthetic-test-key", request.Header.Get("Ocp-Apim-Subscription-Key"))
		assert.Equal(t, "true", request.Header.Get("X-Ms-Mmi-Test-In-Prod"))
		assert.Equal(t, "bug bash; path=%2F", request.Header.Get("X-Client-Tag"))
		path := request.URL.Path
		calls[path]++
		status, body := http.StatusOK, result
		header := http.Header{"Content-Type": {"application/json"}}
		switch path {
		case "/contentunderstanding/analyzers/prebuilt-layout:analyze":
			assert.Equal(t, http.MethodPost, request.Method)
			data, err := io.ReadAll(request.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"inputs":[{"url":"`+input+`"}]}`, string(data))
			status, body = http.StatusAccepted, `{"id":"op1","status":"NotStarted"}`
			header.Set("Operation-Location", endpoint+"/contentunderstanding/analyzerResults/op1")
		case "/contentunderstanding/analyzerResults/op1":
			if calls[path] == 1 {
				status, body = http.StatusServiceUnavailable, `{"error":{"code":"ServiceUnavailable"}}`
			}
		case "/contentunderstanding/analyzers/prebuilt-layout":
			body = `{"analyzerId":"prebuilt-layout","status":"ready"}`
		default:
			t.Errorf("unexpected request: %s %s", request.Method, request.URL)
			status = http.StatusNotFound
		}
		return &http.Response{
			StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: request,
		}, nil
	})
	args := []string{"analyze", "--endpoint", endpoint, "--url", input, "--output", "json"}
	_, stderr, err := executeRoot(t, append(args, "--dry-run", "--time")...)
	require.NoError(t, err)
	assert.Empty(t, stderr)
	assert.Empty(t, calls)

	stdout, stderr, err := executeRoot(t, append(args, "--pretty=false")...)
	require.NoError(t, err)
	assert.JSONEq(t, result, stdout)
	assert.Equal(t, notice, stderr)
	assert.Equal(t, 2, calls["/contentunderstanding/analyzerResults/op1"])

	output := filepath.Join(testutil.TempDir(t), "result.json")
	stdout, stderr, err = executeRoot(t, append(args, "--output-file", output, "--time")...)
	require.NoError(t, err)
	assert.NotContains(t, stdout, "bug bash")
	assert.NotContains(t, stdout, "CU timing")
	assert.Regexp(t, `^CU timing: analyze call=[0-9]+\.[0-9]{2}s polling=[0-9]+\.[0-9]{2}s total=[0-9]+\.[0-9]{2}s\n$`,
		strings.TrimPrefix(stderr, notice))
	saved, err := os.ReadFile(output) // #nosec G304 -- Reads the result from this test's private directory.
	require.NoError(t, err)
	assert.JSONEq(t, result, string(saved))

	stdout, stderr, err = executeRoot(t, "analyzer", "show", "prebuilt-layout",
		"--endpoint", endpoint, "--output", "json", "--time")
	require.NoError(t, err)
	assert.JSONEq(t, `{"analyzerId":"prebuilt-layout","status":"ready"}`, stdout)
	assert.Regexp(t, `^CU timing: call=[0-9]+\.[0-9]{2}s\n$`, strings.TrimPrefix(stderr, notice))
	assert.Equal(t, 1, calls["/contentunderstanding/analyzers/prebuilt-layout"])
}

func TestServiceKeyAuthenticationWithoutAzureLogin(t *testing.T) {
	startHost(t, &deploymentServer{
		get: func(context.Context) (*azdext.GetDeploymentContextResponse, error) {
			t.Error("key mode must not read deployment context")
			return nil, status.Error(codes.Unauthenticated, "not logged in")
		},
		lookup: func(context.Context, *azdext.LookupTenantRequest) (*azdext.LookupTenantResponse, error) {
			t.Error("key mode must not resolve an Entra tenant")
			return nil, status.Error(codes.Unauthenticated, "not logged in")
		},
	})
	argsPath := installAuthenticationCLI(t, false)
	t.Setenv("CU_API_KEY", "private-resource-key")
	t.Setenv("CU_AUTH_MODE", "login")
	t.Setenv("CU_ENDPOINT", "https://configured.services.ai.azure.com")
	t.Setenv("AZURE_SUBSCRIPTION_ID", "unavailable-subscription")
	calls := 0
	responseStatus := http.StatusOK
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = serviceHTTPTransport(func(request *http.Request) (*http.Response, error) {
		calls++
		assert.Equal(t, "configured.services.ai.azure.com", request.URL.Host)
		assert.Equal(t, "private-resource-key", request.Header.Get("Ocp-Apim-Subscription-Key"))
		assert.Empty(t, request.Header.Get("Authorization"))
		body := `{"modelDeployments":{}}`
		if responseStatus != http.StatusOK {
			body = `{"error":{"code":"AuthenticationFailed","message":"private-resource-key"}}`
		}
		return &http.Response{
			StatusCode: responseStatus, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: request,
		}, nil
	})
	for _, args := range [][]string{
		{"doctor", "--output", "json", "--debug"},
		{"doctor", "--environment", "subscription", "--debug"},
	} {
		stdout, stderr, err := executeRoot(t, args...)
		require.NoError(t, err)
		assert.NotContains(t, stdout+stderr, "private")
		if args[1] == "--output" {
			var result doctorResult
			require.NoError(t, json.Unmarshal([]byte(stdout), &result))
			assert.Equal(t, "API key (process CU_API_KEY)", result.Authentication)
		} else {
			assert.Contains(t, stdout, "API key (process CU_API_KEY)")
		}
	}
	assert.Equal(t, 2, calls)
	assert.NoFileExists(t, argsPath, "key authentication must never invoke azd auth token")

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	session, err := openServiceSession(cmd, &azdext.ExtensionContext{}, config.Options{})
	require.NoError(t, err)
	defer session.close()
	_, err = session.clientForEndpoint(session.endpoint)
	require.NoError(t, err)
	_, err = session.clientForEndpoint("https://other.services.ai.azure.com")
	require.ErrorContains(t, err, "only be used with the configured CU endpoint")
	_, err = session.resolveAccount(t.Context(), "other-resource", "", "")
	require.ErrorContains(t, err, "requires Microsoft Entra ID")
	assert.Equal(t, 2, calls, "resource selectors must not send the key to another endpoint")
	assert.NoFileExists(t, argsPath)

	responseStatus = http.StatusUnauthorized
	stdout, stderr, err := executeRoot(t, "doctor", "--debug")
	require.Error(t, err)
	assert.Empty(t, stdout)
	assert.NotContains(t, err.Error()+stderr, "private-resource-key")
	assert.Equal(t, 3, calls)
	assert.NoFileExists(t, argsPath, "a rejected key must not fall back to azd auth token")
}

type confirmServer struct {
	azdext.UnimplementedPromptServiceServer
	confirm func(context.Context, *azdext.ConfirmRequest) (*azdext.ConfirmResponse, error)
}

func (s *confirmServer) Confirm(
	ctx context.Context, request *azdext.ConfirmRequest,
) (*azdext.ConfirmResponse, error) {
	return s.confirm(ctx, request)
}

func TestServiceSessionUsesHostAndRESTClient(t *testing.T) {
	for _, mode := range []string{"yes", "no", "missing decision", "host failure"} {
		t.Run(mode, func(t *testing.T) {
			startHost(t, &deploymentServer{get: func(context.Context) (*azdext.GetDeploymentContextResponse, error) {
				return nil, status.Error(codes.Internal, "deployment must not be queried")
			}}, &confirmServer{confirm: func(
				ctx context.Context, request *azdext.ConfirmRequest,
			) (*azdext.ConfirmResponse, error) {
				md, _ := metadata.FromIncomingContext(ctx)
				assert.Equal(t, []string{"private-host-token"}, md.Get("authorization"))
				if assert.NotNil(t, request.Options) {
					assert.Equal(t, "Delete analyzer?", request.Options.Message)
					if assert.NotNil(t, request.Options.DefaultValue) {
						assert.False(t, *request.Options.DefaultValue)
					}
				}
				if mode == "host failure" {
					return nil, status.Error(codes.Unavailable, "host detail")
				}
				if mode == "missing decision" {
					return &azdext.ConfirmResponse{}, nil
				}
				return &azdext.ConfirmResponse{Value: new(mode == "yes")}, nil
			}})
			cmd := &cobra.Command{}
			cmd.SetContext(azdext.WithAccessToken(t.Context()))
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			session, err := openServiceSession(cmd, &azdext.ExtensionContext{}, config.Options{
				Endpoint: "https://configured.services.ai.azure.com", TenantID: "configured-tenant",
				APIVersion: cuclient.PreviewAPIVersion, DefaultAnalyzer: "configured-analyzer",
				ModelDeployments: map[string]string{"gpt-5.2": "configured-deployment"},
				SubscriptionID:   "selected-subscription", ResourceGroup: "selected-group",
			})
			require.NoError(t, err)
			defer session.close()
			assert.IsType(t, &cuclient.RESTTransport{}, session.client)
			assert.Equal(t, cuclient.PreviewAPIVersion, session.apiVersion)
			assert.Equal(t, "configured-analyzer", session.analyzer)
			assert.Equal(t, "https://configured.services.ai.azure.com/contentunderstanding", session.endpoint)
			assert.Empty(t, session.environment)
			assert.Equal(t, map[string]string{"gpt-5.2": "configured-deployment"}, session.models)
			assert.Equal(t, "selected-subscription", session.scope.SubscriptionID)
			assert.Equal(t, "selected-group", session.scope.ResourceGroup)
			copyClient, err := session.clientForEndpoint("https://destination.services.ai.azure.com")
			require.NoError(t, err)
			assert.IsType(t, &cuclient.RESTTransport{}, copyClient)
			_, err = session.clientForEndpoint("http://unsafe.example")
			require.Error(t, err)
			cancelled, cancel := context.WithCancel(cmd.Context())
			cancel()
			_, err = session.resolveAccount(cancelled, "source-account", "", "")
			require.ErrorIs(t, err, context.Canceled)
			confirmed, err := session.confirm(cmd.Context(), "Delete analyzer?")
			if mode == "missing decision" || mode == "host failure" {
				require.Error(t, err)
				assert.False(t, confirmed)
			} else {
				require.NoError(t, err)
				assert.Equal(t, mode == "yes", confirmed)
			}
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String())
		})
	}
}

func TestServiceSessionConfigurationFailure(t *testing.T) {
	t.Setenv("AZD_SERVER", "")
	t.Setenv("AZD_ACCESS_TOKEN", "")
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	session, err := openServiceSession(cmd, &azdext.ExtensionContext{}, config.Options{})
	require.Error(t, err)
	assert.Nil(t, session)
}

func TestServiceSessionRejectsUntrustedEnvironmentBeforeAuthentication(t *testing.T) {
	startHost(t, &deploymentServer{get: func(context.Context) (*azdext.GetDeploymentContextResponse, error) {
		t.Error("invalid endpoints must fail before loading deployment context")
		return nil, status.Error(codes.Internal, "unexpected deployment lookup")
	}})
	argsPath := installAuthenticationCLI(t, true)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	session, err := openServiceSession(cmd, &azdext.ExtensionContext{Environment: "untrusted"}, config.Options{})
	require.ErrorContains(t, err, "Azure resource endpoint")
	assert.Nil(t, session)
	assert.NotContains(t, err.Error(), "private")
	assert.NoFileExists(t, argsPath, "an invalid environment endpoint must not invoke azd auth token")
	assert.Empty(t, stdout.String())
	assert.Empty(t, stderr.String())
}
