// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"azure.ai.content-understanding/internal/analysis"
	"azure.ai.content-understanding/internal/cuclient"
	"azure.ai.content-understanding/internal/localio"
	"azure.ai.content-understanding/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecommendDocumentAnalyzerRequiresClearSinglePageEvidence(t *testing.T) {
	const receipt = `{"kind":"document","pages":[{"lines":[{"content":"Sales Associate: Casey"},` +
		`{"content":"2 Notebook"},{"content":"$4.00"},{"content":"Sub-Total"},{"content":"$4.00"},` +
		`{"content":"Tax $0.40"},{"content":"Total $4.40"}]}]}`
	const invoice = `{"kind":"document","startPageNumber":1,"endPageNumber":1,` +
		`"markdown":"# Invoice\nInvoice no.: 103\nBill to: Contoso\n<table>\n<td>Total</td><td>$21.00</td>\n</table>"}`
	for _, sample := range []struct {
		name, contents, want string
	}{
		{"receipt from OCR, without receipt title", receipt, "prebuilt-receipt"},
		{"invoice from Markdown table", invoice, "prebuilt-invoice"},
		{"mixed content", invoice + "," + receipt, ""},
		{"multipage even with a clear first page",
			strings.Replace(invoice, `"endPageNumber":1`, `"endPageNumber":2`, 1), ""},
		{"ambiguous headings", strings.Replace(invoice, "# Invoice", `# Invoice\n# Receipt`, 1), ""},
		{"fields from the previous analyzer alone", `{"kind":"document","endPageNumber":1,` +
			`"fields":{"MerchantName":{"type":"string","valueString":"Example"},` +
			`"TotalAmount":{"type":"number","valueNumber":4}}}`, ""},
	} {
		t.Run(sample.name, func(t *testing.T) {
			body := json.RawMessage(fmt.Sprintf(`{"status":"Succeeded","result":{"contents":[%s]}}`, sample.contents))
			got, err := recommendDocumentAnalyzer(body)
			require.NoError(t, err)
			assert.Equal(t, sample.want, got)
		})
	}
}

func TestClassifyPDFPageText(t *testing.T) {
	const invoice = "Invoice\nBill to: Contoso\nTotal $21.00"
	const receipt = "Receipt\nQty\nSub-Total $4.00\nTax $0.40\nTotal $4.40"
	const statement = "Statement period\nOpening balance\nClosing balance"
	for _, sample := range []struct {
		name, text, want string
	}{
		{"invoice", invoice, "invoice"},
		{"receipt", receipt, "receipt"},
		{"statement without a heading", statement, "bank statement"},
		{"equivalent statement heading", "Statement of Account", "bank statement"},
		{"only partial evidence", "Closing balance", ""},
		{"no text", "", ""},
	} {
		t.Run(sample.name, func(t *testing.T) {
			assert.Equal(t, sample.want, classifyPDFPageText(sample.text))
		})
	}
}

func TestOnDemandStagesDeduplicatesAndDownloadsOnlyExplicitlyAnalyzedFiles(t *testing.T) {
	t.Setenv("AZD_CONFIG_DIR", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := prepareOnDemand(ctx, io.Discard, testAssets(), nil, testutil.TempDir(t))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	opened, finished := make(chan string, 1), make(chan error, 1)
	processing, complete := make(chan string, 2), make(chan struct{}, 1)
	reading, completeOCR := make(chan bool, 1), make(chan struct{}, 1)
	const receiptBody = `{"contents":[{"kind":"document","endPageNumber":1,` +
		`"markdown":"Sales Associate: Casey\n2 Notebook\n$4.00\nSub-Total $4.00\nTax $0.40\nTotal $4.40"}]}`
	const originalResponse = `{"status":"Succeeded","result":` + receiptBody + `,"future":9007199254740993}`
	const revisedResponse = `{"status":"Succeeded","result":` + receiptBody + `,"future":9007199254740997}`
	var listed, ocrCalls, checks atomic.Int32
	s.open = func(_ context.Context, address string, _ io.Writer) error {
		opened <- address
		return nil
	}
	go func() {
		finished <- s.ShowOnDemand(ctx, OnDemandOptions{
			Concurrency: 1,
			List: func(context.Context) ([]string, error) {
				listed.Add(1)
				return []string{
					"prebuilt-layout", "prebuilt-receipt", "prebuilt-invoice", "prebuilt-read",
					"broken-analyzer", "poll-unavailable",
				}, nil
			},
			ReadForRecommendation: func(ctx context.Context, _ analysis.Input, firstPageOnly bool) (json.RawMessage, error) {
				ocrCalls.Add(1)
				reading <- firstPageOnly
				select {
				case <-completeOCR:
					return json.RawMessage(originalResponse), nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
			Analyze: func(ctx context.Context, output analysis.Output, id string, resume cuclient.ResumeAnalysis) error {
				if resume != nil {
					checks.Add(1)
					response, err := resume(ctx)
					if err != nil {
						return err
					}
					return localio.Write(*output.Path, response.JSON, false)
				}
				processing <- id
				select {
				case <-complete:
				case <-ctx.Done():
					return ctx.Err()
				}
				switch id {
				case "broken-analyzer":
					return &cuclient.AnalysisFailure{Retryable: true,
						Err: &cuclient.Error{Kind: cuclient.ErrorService, Message: "Unsupported document."}}
				case "poll-unavailable":
					return &cuclient.AnalysisFailure{Err: context.DeadlineExceeded, Resume: func(ctx context.Context) (
						cuclient.AnalyzeResponse, error,
					) {
						select {
						case <-complete:
							return cuclient.AnalyzeResponse{JSON: json.RawMessage(originalResponse)}, nil
						case <-ctx.Done():
							return cuclient.AnalyzeResponse{}, ctx.Err()
						}
					}}
				case "prebuilt-receipt":
					return localio.Write(*output.Path, []byte(revisedResponse), false)
				default:
					return localio.Write(*output.Path, []byte(originalResponse), false)
				}
			},
		})
	}()
	var address string
	select {
	case address = <-opened:
	case err := <-finished:
		t.Fatalf("Viewer stopped before opening: %v", err)
	case <-ctx.Done():
		t.Fatal("Viewer did not open")
	}
	client := &http.Client{Timeout: 3 * time.Second}
	loadFiles := func() batchIndex {
		t.Helper()
		res, body := viewerRequest(t, client, http.MethodGet, address+"session.json", nil)
		require.Equal(t, http.StatusOK, res.StatusCode)
		var index batchIndex
		require.NoError(t, json.Unmarshal(body, &index))
		require.True(t, index.OnDemand)
		return index
	}
	send := func(path, contentType string, body io.Reader, header map[string]string, code int) string {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, address+path, body)
		require.NoError(t, err)
		request.Header.Set("Content-Type", contentType)
		for name, value := range header {
			request.Header.Set(name, value)
		}
		res, err := client.Do(request)
		require.NoError(t, err)
		reply, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, code, res.StatusCode)
		return string(reply)
	}
	upload := func(name, data, origin string, code int) {
		t.Helper()
		var body bytes.Buffer
		part := multipart.NewWriter(&body)
		file, err := part.CreateFormFile("file", name)
		require.NoError(t, err)
		_, err = io.WriteString(file, data)
		require.NoError(t, err)
		require.NoError(t, part.Close())
		send("files", part.FormDataContentType(), &body, map[string]string{"Origin": origin}, code)
	}
	initial := loadFiles()
	require.NotNil(t, initial.Files)
	assert.Empty(t, initial.Files)
	assert.Zero(t, listed.Load())
	res, _ := viewerRequest(t, client, http.MethodGet, address+"analyzers", nil)
	assert.Equal(t, http.StatusConflict, res.StatusCode)
	upload("../outside.pdf", "%PDF-1.7\n", "", http.StatusBadRequest)
	upload("report.pdf", "%PDF-1.7\n", "https://unrelated.example", http.StatusForbidden)
	upload("report.pdf", "%PDF-1.7\n", "", http.StatusCreated)
	upload("copy.pdf", "%PDF-1.7\n", "", http.StatusConflict)
	upload("report.pdf", "%PDF-1.7\nother", "", http.StatusCreated)
	assert.Len(t, loadFiles().Files, 2)
	assert.Zero(t, listed.Load())
	assert.Empty(t, processing, "staging must not submit analysis")
	res, _ = viewerRequest(t, client, http.MethodGet, address+"documents/1/result.json", nil)
	assert.Equal(t, http.StatusNotFound, res.StatusCode)
	for range 2 {
		res, _ = viewerRequest(t, client, http.MethodGet, address+"analyzers", nil)
		assert.Equal(t, http.StatusNoContent, res.StatusCode)
	}
	assert.EqualValues(t, 1, listed.Load())

	rec := loadFiles().Files[0].Recommendation
	require.NotNil(t, rec)
	assert.Equal(t, "pdf", rec.Format)
	assert.True(t, rec.CanOCR)
	res, sourceBody := viewerRequest(t, client, http.MethodGet, address+"documents/1/source/report.pdf",
		map[string]string{"Range": "bytes=0-4"})
	assert.Equal(t, http.StatusPartialContent, res.StatusCode)
	assert.Equal(t, "%PDF-", string(sourceBody))
	const invoicePage = `"Invoice\nBill to: Contoso\nTotal $21.00"`
	const statementPage = `"Statement period\nOpening balance\nClosing balance"`
	recommend := func(body string, code int) string {
		return send("documents/1/recommend", "application/json", strings.NewReader(body), nil, code)
	}
	reply := recommend("["+invoicePage+"]", http.StatusOK)
	assert.JSONEq(t, `["invoice"]`, reply)
	reply = recommend("["+invoicePage+","+statementPage+"]", http.StatusOK)
	assert.JSONEq(t, `["invoice","bank statement"]`, reply)
	recommend("["+invoicePage+",null]", http.StatusBadRequest)
	recommend(`["`+strings.Repeat("x", maxRecommendationText+1)+`"]`, http.StatusRequestEntityTooLarge)
	batch := "[" + strings.Repeat(`"",`, maxRecommendationBatchPages-1) + `""]`
	reply = recommend(batch, http.StatusOK)
	assert.JSONEq(t, batch, reply)
	recommend("["+strings.Repeat(`"",`, maxRecommendationBatchPages)+`""]`, http.StatusRequestEntityTooLarge)
	assert.Zero(t, ocrCalls.Load(), "checking the local PDF text must not call Azure OCR")
	assert.Empty(t, processing)

	send("documents/2/recommend-ocr", "", nil, map[string]string{"Origin": "https://unrelated.example"},
		http.StatusForbidden)
	assert.Zero(t, ocrCalls.Load())
	send("documents/2/recommend-ocr", "", nil, nil, http.StatusAccepted)
	select {
	case firstPageOnly := <-reading:
		assert.True(t, firstPageOnly, "PDF recommendation OCR must be capped at page 1")
	case <-ctx.Done():
		t.Fatal("The requested recommendation OCR did not start")
	}
	send("documents/2/recommend-ocr", "", nil, nil, http.StatusConflict)
	send("documents/2/analyze", "application/json", strings.NewReader(`"prebuilt-layout"`), nil, http.StatusConflict)
	completeOCR <- struct{}{}
	require.Eventually(t, func() bool {
		ocr := loadFiles().Files[1].Recommendation.OCR
		return ocr != nil && ocr.Status == "done" && ocr.AnalyzerID == "prebuilt-receipt"
	}, time.Second, 10*time.Millisecond)
	send("documents/2/recommend-ocr", "", nil, nil, http.StatusConflict)
	assert.EqualValues(t, 1, ocrCalls.Load())
	assert.Equal(t, "pending", loadFiles().Files[1].Status)
	assert.Empty(t, processing, "OCR must not submit field extraction")
	res, _ = viewerRequest(t, client, http.MethodGet, address+"documents/2/result.json", nil)
	assert.Equal(t, http.StatusNotFound, res.StatusCode)

	send("documents/1/analyze", "application/json", strings.NewReader(`"unknown"`), nil, http.StatusBadRequest)
	send("documents/1/analyze", "application/json", strings.NewReader(`"prebuilt-layout"`), nil, http.StatusAccepted)
	send("documents/1/analyze", "application/json", strings.NewReader(`"prebuilt-layout"`), nil, http.StatusConflict)
	select {
	case id := <-processing:
		assert.Equal(t, "prebuilt-layout", id)
	case <-ctx.Done():
		t.Fatal("The selected file was not processed")
	}
	assert.Equal(t, "analyzing", loadFiles().Files[0].Status)
	complete <- struct{}{}
	require.Eventually(t, func() bool { return loadFiles().Files[0].Status == "ready" }, time.Second, 10*time.Millisecond)
	assert.Equal(t, "prebuilt-layout", loadFiles().Files[1].SuggestedAnalyzer)
	send("documents/1/analyze", "application/json", strings.NewReader(`"prebuilt-layout"`), nil, http.StatusConflict)
	res, body := viewerRequest(t, client, http.MethodGet, address+"documents/1/result.json", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	kind, params, err := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
	require.NoError(t, err)
	assert.Equal(t, "attachment", kind)
	assert.Equal(t, "report.pdf.result.json", params["filename"])
	assert.Equal(t, originalResponse, string(body), "the download must preserve complete result bytes")

	reanalyze := func(analyzer, token string, code int) {
		t.Helper()
		send("documents/1/reanalyze", "application/json", strings.NewReader(strconv.Quote(analyzer)),
			map[string]string{"If-Match": strconv.Quote(token)}, code)
	}
	download := func(want string) {
		t.Helper()
		res, body := viewerRequest(t, client, http.MethodGet, address+"documents/1/result.json", nil)
		require.Equal(t, http.StatusOK, res.StatusCode)
		assert.Equal(t, want, string(body))
	}
	original := loadFiles().Files[0].ResultState
	require.NotNil(t, original)
	require.NotEmpty(t, original.ChangeToken)
	assert.Equal(t, "prebuilt-layout", original.AnalyzerID)
	assert.Equal(t, "prebuilt-receipt", original.RecommendedAnalyzer)
	reanalyze("prebuilt-layout", original.ChangeToken, http.StatusBadRequest)
	reanalyze("prebuilt-receipt", "", http.StatusPreconditionFailed)
	reanalyze("prebuilt-receipt", original.ChangeToken, http.StatusAccepted)
	reanalyze("prebuilt-receipt", original.ChangeToken, http.StatusConflict)
	working := loadFiles().Files[0]
	assert.Equal(t, "ready", working.Status)
	assert.True(t, working.ResultState.Reanalyzing)
	assert.Equal(t, original.Version, working.ResultState.Version)
	download(originalResponse)
	complete <- struct{}{}
	require.Eventually(t, func() bool {
		return loadFiles().Files[0].ResultState.Version == original.Version+1
	}, time.Second, 10*time.Millisecond)
	corrected := loadFiles().Files[0].ResultState
	assert.Equal(t, "prebuilt-receipt", corrected.AnalyzerID)
	assert.Empty(t, corrected.RecommendedAnalyzer, "the current analyzer should not be recommended again")
	download(revisedResponse)

	reanalyze("broken-analyzer", corrected.ChangeToken, http.StatusAccepted)
	complete <- struct{}{}
	require.Eventually(t, func() bool {
		return strings.Contains(loadFiles().Files[0].Message, "The previous result is still available")
	}, time.Second, 10*time.Millisecond)
	failed := loadFiles().Files[0]
	assert.Equal(t, "ready", failed.Status)
	assert.Equal(t, corrected.Version, failed.ResultState.Version)
	assert.Equal(t, corrected.AnalyzerID, failed.ResultState.AnalyzerID)
	assert.NotEqual(t, corrected.ChangeToken, failed.ResultState.ChangeToken)
	reanalyze("broken-analyzer", corrected.ChangeToken, http.StatusPreconditionFailed)
	download(revisedResponse)
	require.Len(t, processing, 2)
	assert.Equal(t, "prebuilt-receipt", <-processing)
	assert.Equal(t, "broken-analyzer", <-processing)
	assert.Empty(t, processing)

	start := func(fileID, action, analyzer, token string, code int) {
		t.Helper()
		var header map[string]string
		if token != "" {
			header = map[string]string{"If-Match": strconv.Quote(token)}
		}
		send("documents/"+fileID+"/"+action, "application/json", strings.NewReader(strconv.Quote(analyzer)), header, code)
	}
	finishAttempt := func(wantID string) {
		t.Helper()
		select {
		case id := <-processing:
			require.Equal(t, wantID, id)
			complete <- struct{}{}
		case <-ctx.Done():
			t.Fatal("The file analysis did not start")
		}
	}
	start("2", "analyze", "broken-analyzer", "", http.StatusAccepted)
	finishAttempt("broken-analyzer")
	require.Eventually(t, func() bool { return loadFiles().Files[1].Status == "failed" }, time.Second, 10*time.Millisecond)
	firstFailure := loadFiles().Files[1]
	assert.Contains(t, firstFailure.Message, "Unsupported document.")
	require.NotNil(t, firstFailure.AnalysisAttempt)
	assert.Equal(t, "broken-analyzer", firstFailure.AnalysisAttempt.AnalyzerID)
	token := firstFailure.AnalysisAttempt.Token
	require.NotEmpty(t, token)
	upload("report-renamed.pdf", "%PDF-1.7\nother", "", http.StatusConflict)
	start("2", "analyze", "prebuilt-receipt", "", http.StatusPreconditionFailed)
	start("2", "analyze", "broken-analyzer", token, http.StatusAccepted)
	start("2", "analyze", "broken-analyzer", token, http.StatusConflict)
	finishAttempt("broken-analyzer")
	require.Eventually(t, func() bool { return loadFiles().Files[1].Status == "failed" }, time.Second, 10*time.Millisecond)
	secondAttempt := loadFiles().Files[1].AnalysisAttempt
	require.NotNil(t, secondAttempt)
	newToken := secondAttempt.Token
	assert.NotEqual(t, token, newToken)
	start("2", "analyze", "prebuilt-receipt", token, http.StatusPreconditionFailed)
	start("2", "analyze", "prebuilt-receipt", newToken, http.StatusAccepted)
	finishAttempt("prebuilt-receipt")
	require.Eventually(t, func() bool { return loadFiles().Files[1].Status == "ready" }, time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 1, ocrCalls.Load(), "retrying does not rerun cached OCR")

	upload("uncertain.pdf", "%PDF-1.7\nuncertain", "", http.StatusCreated)
	start("3", "analyze", "poll-unavailable", "", http.StatusAccepted)
	finishAttempt("poll-unavailable")
	require.Eventually(t, func() bool {
		return loadFiles().Files[2].Status == "unconfirmed"
	}, time.Second, 10*time.Millisecond)
	unknown := loadFiles().Files[2].AnalysisAttempt
	require.NotNil(t, unknown)
	require.NotEmpty(t, unknown.Token)
	start("3", "analyze", "prebuilt-receipt", unknown.Token, http.StatusConflict)
	start("3", "check-analysis", "poll-unavailable", "", http.StatusPreconditionFailed)
	start("3", "check-analysis", "poll-unavailable", unknown.Token, http.StatusAccepted)
	start("3", "check-analysis", "poll-unavailable", unknown.Token, http.StatusConflict)
	complete <- struct{}{}
	require.Eventually(t, func() bool { return loadFiles().Files[2].Status == "ready" }, time.Second, 10*time.Millisecond)
	assert.EqualValues(t, 1, checks.Load())
	assert.Empty(t, processing, "checking the original operation must not submit another analysis")
	res, body = viewerRequest(t, client, http.MethodGet, address+"documents/3/result.json", nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, originalResponse, string(body))

	cancel()
	require.ErrorIs(t, <-finished, context.Canceled)
	assert.NoDirExists(t, s.onDemand.directory)
}
