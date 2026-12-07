// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package cuclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type timingCredential struct {
	err error
}

func (c timingCredential) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	time.Sleep(200 * time.Millisecond)
	return azcore.AccessToken{Token: "fixture-token", ExpiresOn: time.Now().Add(time.Hour)}, c.err
}

type delayedBody struct {
	io.ReadCloser
	delay time.Duration
}

func (b *delayedBody) Read(buf []byte) (int, error) {
	if b.delay > 0 {
		time.Sleep(b.delay)
		b.delay = 0
	}
	return b.ReadCloser.Read(buf)
}

func TestCUTimingIncludesPollingDelaysRetriesAndResponseTransferButNotAuthentication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const location = "https://resource.test/contentunderstanding/analyzerResults/op1"
		const version = "2027-01-01"
		steps := []struct {
			verb, body, retryAfter string
			status                 int
			dispatch, transfer     time.Duration
		}{
			{http.MethodPost, `{"id":"op1","status":"NotStarted"}`, "1",
				http.StatusAccepted, 40 * time.Millisecond, 80 * time.Millisecond},
			{http.MethodGet, `{"id":"op1","status":"Running"}`, "2",
				http.StatusOK, 20 * time.Millisecond, 30 * time.Millisecond},
			{http.MethodGet, `{"error":{"code":"ServiceUnavailable"}}`, "1",
				http.StatusServiceUnavailable, 20 * time.Millisecond, 50 * time.Millisecond},
			{http.MethodGet, completedAnalysis(version, AnalysisModeAsync), "",
				http.StatusOK, 40 * time.Millisecond, 120 * time.Millisecond},
		}
		var got []Timing
		ctx := WithTiming(t.Context(), func(timing Timing) { got = append(got, timing) })
		ctx = WithTimingInput(ctx, 3)
		index := 0
		client, err := NewRESTTransport("https://resource.test", timingCredential{}, &TransportOptions{
			APIVersion: version,
			Transport: transportFunc(func(request *http.Request) (*http.Response, error) {
				require.Less(t, index, len(steps))
				step := steps[index]
				index++
				assert.Equal(t, step.verb, request.Method)
				if index == 1 {
					assert.Equal(t, "true", request.Header.Get("X-Ms-Analysis-Reuse"))
				} else {
					assert.Empty(t, request.Header.Get("X-Ms-Analysis-Reuse"))
				}
				time.Sleep(step.dispatch)
				resp := response(step.status, step.body)
				resp.Body = &delayedBody{ReadCloser: resp.Body, delay: step.transfer}
				if step.retryAfter != "" {
					resp.Header.Set("Retry-After", step.retryAfter)
				}
				if step.status == http.StatusAccepted {
					resp.Header.Set("Operation-Location", location)
				}
				return resp, nil
			}),
		})
		require.NoError(t, err)
		_, err = client.Analyze(ctx, AnalyzeRequest{
			AnalyzerID: "prebuilt-layout", Mode: AnalysisModeAsync, Reuse: true, Input: Input{URL: "https://input.test/a"},
		})
		require.NoError(t, err)
		require.Equal(t, len(steps), index)
		assert.Equal(t, []Timing{{
			Operation: "analyze", Input: 3, Call: 120 * time.Millisecond, Polling: 4280 * time.Millisecond, Polled: true,
		}}, got)
	})
}

func TestCUTimingForNonPollingCallsAndFailureBeforeDispatch(t *testing.T) {
	for _, tt := range []struct {
		name        string
		status      int
		authFailure bool
	}{
		{"success", http.StatusOK, false},
		{"service failure", http.StatusBadRequest, false},
		{"auth failure", http.StatusOK, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				credential := timingCredential{}
				if tt.authFailure {
					credential.err = errors.New("fixture authentication failure")
				}
				headers, err := ParseExtraHeaders(`{"X-Test-Tag":"fixture"}`)
				require.NoError(t, err)
				client, err := NewRESTTransport("https://resource.test", credential, &TransportOptions{
					ExtraHeaders: headers,
					ExtraHeadersNotice: func() error {
						time.Sleep(300 * time.Millisecond)
						return nil
					},
					Transport: transportFunc(func(*http.Request) (*http.Response, error) {
						require.False(t, tt.authFailure, "authentication failures must not dispatch")
						time.Sleep(30 * time.Millisecond)
						resp := response(tt.status, readyAnalyzer)
						resp.Body = &delayedBody{ReadCloser: resp.Body, delay: 16 * time.Millisecond}
						return resp, nil
					}),
				})
				require.NoError(t, err)
				var got []Timing
				ctx := WithTiming(t.Context(), func(timing Timing) { got = append(got, timing) })
				_, err = client.GetAnalyzer(ctx, "custom")
				if tt.authFailure || tt.status != http.StatusOK {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				if tt.authFailure {
					assert.Empty(t, got)
				} else {
					assert.Equal(t, []Timing{{Call: 46 * time.Millisecond}}, got)
				}
			})
		})
	}
}

func TestCUTimingReportsPollWaitWhenCancelledBeforeFirstPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var got []Timing
		ctx = WithTiming(ctx, func(timing Timing) { got = append(got, timing) })
		client, err := NewRESTTransport("https://resource.test", timingCredential{}, &TransportOptions{
			Transport: transportFunc(func(request *http.Request) (*http.Response, error) {
				require.Equal(t, http.MethodPost, request.Method)
				time.Sleep(100 * time.Millisecond)
				time.AfterFunc(300*time.Millisecond, cancel)
				resp := response(http.StatusAccepted, `{"id":"op1","status":"NotStarted"}`)
				resp.Header.Set("Operation-Location", "https://resource.test/contentunderstanding/analyzerResults/op1")
				resp.Header.Set("Retry-After", "2")
				return resp, nil
			}),
		})
		require.NoError(t, err)
		_, err = client.Analyze(ctx, AnalyzeRequest{
			AnalyzerID: "prebuilt-layout", Mode: AnalysisModeAsync, Input: Input{URL: "https://input.test/a"},
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, []Timing{{
			Operation: "analyze", Call: 100 * time.Millisecond, Polling: 300 * time.Millisecond, Polled: true,
		}}, got)
	})
}

func TestAsyncPollingUsesSubsecondIntervalUnlessServiceSendsRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name     string
		interval time.Duration
		header   string
		want     time.Duration
	}{
		{name: "default", want: 300 * time.Millisecond},
		{name: "configured", interval: 75 * time.Millisecond, want: 75 * time.Millisecond},
		{name: "retry-after-ms", header: "Retry-After-Ms", want: 350 * time.Millisecond},
		{name: "x-ms-retry-after-ms", header: "X-Ms-Retry-After-Ms", want: 350 * time.Millisecond},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const version = "2027-01-01"
				bodies := []string{`{"id":"op1","status":"NotStarted"}`, `{"id":"op1","status":"Running"}`,
					completedAnalysis(version, AnalysisModeAsync)}
				var sent []time.Time
				client, err := NewRESTTransportWithKeyCredential("https://resource.test",
					azcore.NewKeyCredential("fixture-key"), &TransportOptions{
						APIVersion: version, PollInterval: test.interval,
						Transport: transportFunc(func(*http.Request) (*http.Response, error) {
							sent = append(sent, time.Now())
							status := http.StatusOK
							if len(sent) == 1 {
								status = http.StatusAccepted
							}
							resp := response(status, bodies[len(sent)-1])
							if len(sent) == 1 {
								resp.Header.Set("Operation-Location",
									"https://resource.test/contentunderstanding/analyzerResults/op1")
							} else if test.header != "" {
								resp.Header.Set(test.header, "350")
							}
							return resp, nil
						}),
					})
				require.NoError(t, err)
				_, err = client.Analyze(t.Context(), AnalyzeRequest{
					AnalyzerID: "prebuilt-layout", Mode: AnalysisModeAsync, Input: Input{URL: "https://input.test/a"},
				})
				require.NoError(t, err)
				require.Len(t, sent, 3)
				assert.Equal(t, test.want, sent[2].Sub(sent[1]))
			})
		})
	}
}
