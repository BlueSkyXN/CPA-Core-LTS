package executor

import (
	"math"
	"testing"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func TestResponseFormatOrSourceUsesExplicitResponseFormat(t *testing.T) {
	opts := Options{
		SourceFormat:   sdktranslator.FormatOpenAI,
		ResponseFormat: sdktranslator.FormatClaude,
	}

	if got := ResponseFormatOrSource(opts); got != sdktranslator.FormatClaude {
		t.Fatalf("ResponseFormatOrSource() = %q, want %q", got, sdktranslator.FormatClaude)
	}
}

func TestResponseFormatOrSourceFallsBackToSourceFormat(t *testing.T) {
	opts := Options{SourceFormat: sdktranslator.FormatGemini}

	if got := ResponseFormatOrSource(opts); got != sdktranslator.FormatGemini {
		t.Fatalf("ResponseFormatOrSource() = %q, want %q", got, sdktranslator.FormatGemini)
	}
}

func TestUsageAccumulatorSumsNormalizedTokenCategories(t *testing.T) {
	accumulator := NewUsageAccumulator(coreusage.Detail{
		InputTokens:         100,
		CacheReadTokens:     30,
		CacheCreationTokens: 40,
		TotalTokens:         100,
	})
	accumulator.Add(coreusage.Detail{
		InputTokens: 5,
		TotalTokens: 5,
	})

	snapshot := accumulator.Snapshot()
	if snapshot.InputTokens != 105 || snapshot.CacheReadTokens != 30 || snapshot.CacheCreationTokens != 40 || snapshot.TotalTokens != 105 {
		t.Fatalf("accumulator snapshot = %+v, want normalized token categories summed", snapshot)
	}
}

func TestUsageAccumulatorFailsClosedOnTokenOverflow(t *testing.T) {
	accumulator := NewUsageAccumulator(coreusage.Detail{
		InputTokens:         math.MaxInt64,
		OutputTokens:        math.MaxInt64,
		ReasoningTokens:     math.MaxInt64,
		CachedTokens:        math.MaxInt64,
		CacheReadTokens:     math.MaxInt64,
		CacheCreationTokens: math.MaxInt64,
		TotalTokens:         math.MaxInt64,
	})
	accumulator.Add(coreusage.Detail{
		InputTokens:         1,
		OutputTokens:        1,
		ReasoningTokens:     1,
		CachedTokens:        1,
		CacheReadTokens:     1,
		CacheCreationTokens: 1,
		TotalTokens:         1,
	})

	snapshot := accumulator.Snapshot()
	if snapshot.InputTokens != 0 || snapshot.OutputTokens != 0 || snapshot.ReasoningTokens != 0 || snapshot.CachedTokens != 0 || snapshot.CacheReadTokens != 0 || snapshot.CacheCreationTokens != 0 || snapshot.TotalTokens != 0 {
		t.Fatalf("accumulator snapshot = %+v, want overflowed token fields to fail closed", snapshot)
	}
	if retrySnapshot := accumulator.RetryWithoutPenaltySnapshot(); retrySnapshot.FoldedOutputTokens != 0 {
		t.Fatalf("folded_output_tokens = %d, want 0 when the aggregate is not representable", retrySnapshot.FoldedOutputTokens)
	}
}

func TestUsageAccumulatorPreservesCacheObservationStates(t *testing.T) {
	t.Run("explicit_zero_single_phase", func(t *testing.T) {
		acc := NewUsageAccumulator(coreusage.Detail{})
		acc.Add(coreusage.Detail{
			InputTokens: 100,
			TotalTokens: 120,
			CacheObservation: &coreusage.CacheObservation{
				Version: 1,
				Read:    coreusage.CacheTokenObservation{State: "present", Value: coreusage.Int64Ptr(0), Source: "prompt_tokens_details.cached_tokens"},
				Write:   coreusage.CacheTokenObservation{State: "absent"},
			},
		})
		snap := acc.Snapshot()
		if snap.CacheObservation == nil || snap.CacheObservation.Read.State != "present" || snap.CacheObservation.Read.Value == nil || *snap.CacheObservation.Read.Value != 0 || snap.CacheObservation.Write.State != "absent" {
			t.Fatalf("unexpected explicit zero observation: %+v", snap.CacheObservation)
		}
		// Mutating returned snapshot must not affect internal accumulator state.
		*snap.CacheObservation.Read.Value = 99
		if *acc.Snapshot().CacheObservation.Read.Value != 0 {
			t.Fatal("Snapshot did not clone CacheObservation")
		}
	})

	t.Run("absent_stays_absent", func(t *testing.T) {
		acc := NewUsageAccumulator(coreusage.Detail{})
		acc.Add(coreusage.Detail{
			InputTokens: 100,
			TotalTokens: 120,
			CacheObservation: &coreusage.CacheObservation{
				Version: 1,
				Read:    coreusage.CacheTokenObservation{State: "absent"},
				Write:   coreusage.CacheTokenObservation{State: "absent"},
			},
		})
		snap := acc.Snapshot()
		if snap.CacheObservation == nil || snap.CacheObservation.Read.State != "absent" || snap.CacheObservation.Write.State != "absent" {
			t.Fatalf("unexpected absent observation: %+v", snap.CacheObservation)
		}
	})

	t.Run("multi_phase_sums_present_and_preserves_positive", func(t *testing.T) {
		acc := NewUsageAccumulator(coreusage.Detail{})
		acc.Add(coreusage.Detail{
			InputTokens:     50,
			CacheReadTokens: 20,
			TotalTokens:     60,
			CacheObservation: &coreusage.CacheObservation{
				Version: 1,
				Read:    coreusage.CacheTokenObservation{State: "present", Value: coreusage.Int64Ptr(20), Source: "prompt_tokens_details.cached_tokens"},
				Write:   coreusage.CacheTokenObservation{State: "absent"},
			},
		})
		acc.Add(coreusage.Detail{
			InputTokens:     40,
			CacheReadTokens: 15,
			TotalTokens:     50,
			CacheObservation: &coreusage.CacheObservation{
				Version: 1,
				Read:    coreusage.CacheTokenObservation{State: "present", Value: coreusage.Int64Ptr(15), Source: "input_tokens_details.cached_tokens"},
				Write:   coreusage.CacheTokenObservation{State: "present", Value: coreusage.Int64Ptr(0), Source: "input_tokens_details.cache_write_tokens"},
			},
		})
		snap := acc.Snapshot()
		if snap.CacheObservation == nil || snap.CacheObservation.Read.State != "present" || *snap.CacheObservation.Read.Value != 35 {
			t.Fatalf("unexpected summed read observation: %+v", snap.CacheObservation)
		}
		// Write was absent in phase 1 and explicit zero in phase 2 -> cannot claim total zero across both phases.
		if snap.CacheObservation.Write.State != "absent" {
			t.Fatalf("mixed absent + explicit zero write = %+v, want absent", snap.CacheObservation.Write)
		}
	})
}
