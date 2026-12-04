// Copyright (c) Microsoft Corporation. All rights reserved.
// Licensed under the MIT License.

package analysis

import (
	"math"

	"azure.ai.content-understanding/internal/cuclient"
)

func reuseStatus(usage *cuclient.Usage) string {
	if usage == nil || usage.AnalysisReused == nil {
		return "reuse status not reported"
	}
	if *usage.AnalysisReused {
		return "reused (no charge)"
	}
	return "not reused"
}

func sumBilledUsage(inputs []*cuclient.Usage) (*cuclient.Usage, error) {
	total := &cuclient.Usage{}
	for _, usage := range inputs {
		if usage == nil || (usage.AnalysisReused != nil && *usage.AnalysisReused) {
			continue
		}
		for _, counter := range []struct {
			sum   **int64
			value *int64
		}{
			{&total.DocumentPagesMinimal, usage.DocumentPagesMinimal},
			{&total.DocumentPagesBasic, usage.DocumentPagesBasic},
			{&total.DocumentPagesStandard, usage.DocumentPagesStandard},
			{&total.DocumentPagesMinimalInline, usage.DocumentPagesMinimalInline},
			{&total.DocumentPagesBasicInline, usage.DocumentPagesBasicInline},
			{&total.DocumentPagesStandardInline, usage.DocumentPagesStandardInline},
			{&total.ContextualizationTokens, usage.ContextualizationTokens},
			{&total.AdvancedContextualizationTokens, usage.AdvancedContextualizationTokens},
		} {
			if counter.value == nil {
				continue
			}
			if *counter.sum == nil {
				*counter.sum = new(int64(0))
			}
			sum := *counter.sum
			if *counter.value < 0 || *counter.value > math.MaxInt64-*sum {
				return nil, invalidBilledUsage()
			}
			*sum += *counter.value
		}
		for _, counter := range []struct {
			sum   **float64
			value *float64
		}{
			{&total.AudioHours, usage.AudioHours},
			{&total.VideoHours, usage.VideoHours},
		} {
			if counter.value == nil {
				continue
			}
			if *counter.sum == nil {
				*counter.sum = new(float64(0))
			}
			sum := *counter.sum
			*sum += *counter.value
			if *counter.value < 0 || math.IsInf(*sum, 0) || math.IsNaN(*sum) {
				return nil, invalidBilledUsage()
			}
		}
		for model, count := range usage.Tokens {
			if count < 0 || count > math.MaxInt64-total.Tokens[model] {
				return nil, invalidBilledUsage()
			}
			if total.Tokens == nil {
				total.Tokens = make(map[string]int64)
			}
			total.Tokens[model] += count
		}
	}
	return total, nil
}

func invalidBilledUsage() error {
	return &cuclient.Error{
		Kind: cuclient.ErrorService, Code: "invalid_billed_usage",
		Message: "Billed usage could not be totaled because a service counter is invalid or too large.",
	}
}
