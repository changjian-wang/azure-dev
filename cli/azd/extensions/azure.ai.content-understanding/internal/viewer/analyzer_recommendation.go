// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package viewer

import (
	"encoding/json"
	"regexp"
	"strings"
)

const (
	maxRecommendationText       = 64 << 10
	maxRecommendationBatchPages = 20
)

var (
	invoiceHeading = regexp.MustCompile(
		`(?mi)^[ \t#*|]*(?:tax[ \t]+)?invoice(?:[ \t]+(?:number|no\.?|date|id)\b|[ \t]*(?:[:#]|$))`)
	receiptHeading = regexp.MustCompile(
		`(?mi)^[ \t#*|]*(?:sales[ \t]+)?receipt(?:[ \t]+(?:number|no\.?)\b|[ \t]*(?:[:#]|$))`)
	otherHeading = regexp.MustCompile(`(?mi)^[ \t#*|]*(bank statement|statement of account|purchase order|credit memo)\b`)
	billingCue   = regexp.MustCompile(`(?i)\b(?:bill[ \t]+to|billed[ \t]+to|billing address|due date)\b`)
	retailCue    = regexp.MustCompile(`(?i)\b(?:sales associate|cashier|amount tendered|change due|pos terminal)\b`)
	itemCue      = regexp.MustCompile(`(?i)\b(?:qty|quantity|unit price|item description)\b`)
	pricedItem   = regexp.MustCompile(`(?m)^[ \t]*[1-9][0-9]{0,2}[ \t]+[A-Za-z][^\r\n]*` +
		`(?:[ \t]+|[\r\n]+[ \t]*)\p{Sc}[ \t]*[0-9]`)
	subtotalCue = regexp.MustCompile(`(?mi)^[ \t#*|]*sub[- \t]*total\b`)
	taxCue      = regexp.MustCompile(`(?mi)^[ \t#*|]*(?:(?:sales|total)[ \t]+)?(?:tax|vat|gst)\b`)
	totalCue    = regexp.MustCompile(
		`(?mi)^[ \t#*|]*(?:(?:grand[ \t]+)?total(?:[ \t]+amount)?|amount[ \t]+(?:due|paid))[ \t*|]*(?:[:=]|\p{Sc}|[0-9]|$)`)
	markdownMarkup  = regexp.MustCompile(`(?s)<!--.*?-->|<[^<>\r\n]+>`)
	openingBalance  = regexp.MustCompile(`(?i)\b(?:opening|beginning)[ \t]+balance\b`)
	closingBalance  = regexp.MustCompile(`(?i)\b(?:closing|ending)[ \t]+balance\b`)
	statementPeriod = regexp.MustCompile(`(?i)\bstatement[ \t]+period\b`)
)

func recommendDocumentAnalyzer(body json.RawMessage) (string, error) {
	var envelope struct {
		Result struct {
			Contents []struct {
				Kind  string
				Start int `json:"startPageNumber"`
				End   int `json:"endPageNumber"`
				Pages []struct {
					Lines []struct {
						Content string
					}
				}
				Markdown string
			}
		}
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return "", err
	}
	if len(envelope.Result.Contents) != 1 {
		return "", nil
	}
	content := envelope.Result.Contents[0]
	if content.Kind != "document" || content.Start > 1 || content.End > 1 ||
		len(content.Pages) > 1 || (len(content.Pages) == 0 && content.End != 1) ||
		strings.Contains(content.Markdown, "<!-- PageBreak -->") {
		return "", nil
	}

	// OCR is independent of the currently selected analyzer's field schema.
	var ocr strings.Builder
	if len(content.Pages) == 1 {
		for _, line := range content.Pages[0].Lines {
			text := strings.TrimSpace(line.Content)
			if ocr.Len()+len(text)+1 > maxRecommendationText {
				return "", nil
			}
			ocr.WriteString(text)
			ocr.WriteByte('\n')
		}
	}
	text := ocr.String()
	if strings.TrimSpace(text) == "" {
		if len(content.Markdown) > maxRecommendationText {
			return "", nil
		}
		text = markdownMarkup.ReplaceAllString(content.Markdown, " ")
	}
	return recommendAnalyzerFromText(text), nil
}

func recommendAnalyzerFromText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if otherHeading.MatchString(text) || !totalCue.MatchString(text) {
		return ""
	}

	invoice := invoiceHeading.MatchString(text)
	receipt := receiptHeading.MatchString(text) || retailCue.MatchString(text)
	switch {
	case invoice && !receipt && billingCue.MatchString(text):
		return "prebuilt-invoice"
	case receipt && !invoice && subtotalCue.MatchString(text) && taxCue.MatchString(text) &&
		(pricedItem.MatchString(text) || itemCue.MatchString(text)):
		return "prebuilt-receipt"
	default:
		return ""
	}
}

func classifyPDFPageText(text string) string {
	switch recommendAnalyzerFromText(text) {
	case "prebuilt-invoice":
		return "invoice"
	case "prebuilt-receipt":
		return "receipt"
	}
	if heading := otherHeading.FindStringSubmatch(text); len(heading) > 1 {
		switch name := strings.ToLower(heading[1]); name {
		case "statement of account":
			return "bank statement"
		default:
			return name
		}
	}
	if statementPeriod.MatchString(text) && openingBalance.MatchString(text) && closingBalance.MatchString(text) {
		return "bank statement"
	}
	return ""
}
