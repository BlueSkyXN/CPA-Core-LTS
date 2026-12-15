package main

import (
	"errors"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type limitWindow struct {
	Remaining *float64 `json:"remaining_percent"`
	ResetsAt  string   `json:"resets_at"`
}

type balanceResponse struct {
	Included struct {
		Balance   *float64 `json:"balance_usd"`
		Allowance *float64 `json:"allowance_usd"`
		Period    struct {
			Until string `json:"until"`
		} `json:"period"`
		Session *limitWindow `json:"session"`
		Weekly  *limitWindow `json:"weekly"`
	} `json:"included"`
	Purchased struct {
		Balance *float64 `json:"balance_usd"`
	} `json:"purchased"`
}

type usageTotals struct {
	Requests *float64 `json:"request_count"`
	Value    *float64 `json:"usage_usd"`
	Input    *float64 `json:"input_tokens"`
	Cached   *float64 `json:"cached_input_tokens"`
	Output   *float64 `json:"output_tokens"`
}

func cloudQuota(call hostCall, callback, key string) (pluginapi.QuotaFetchResponse, error) {
	var balance balanceResponse
	if err := cloudGet(call, callback, "/api/balance", key, &balance); err != nil {
		return pluginapi.QuotaFetchResponse{}, err
	}
	result, err := balance.quota()
	if err != nil {
		return pluginapi.QuotaFetchResponse{}, err
	}
	var history struct {
		Totals usageTotals `json:"totals"`
	}
	// Balance and activity are reported independently. A delayed or unavailable
	// usage report must not hide the balance or produce zero-valued usage.
	if err := cloudGet(call, callback, "/api/usage?range=7d", key, &history); err != nil || history.Totals.Requests == nil {
		return result, nil
	}
	totals := history.Totals
	addMetric(&result, "requests_7d", "Requests · 7 days", totals.Requests, false)
	addMetric(&result, "usage_usd_7d", "Usage value · 7 days", totals.Value, true)
	addMetric(&result, "input_tokens_7d", "Input tokens · 7 days", totals.Input, false)
	addMetric(&result, "cached_input_tokens_7d", "Cached input tokens · 7 days", totals.Cached, false)
	addMetric(&result, "output_tokens_7d", "Output tokens · 7 days", totals.Output, false)
	return result, nil
}

func addMetric(result *pluginapi.QuotaFetchResponse, key, label string, value *float64, currency bool) {
	if value == nil {
		return
	}
	metric := pluginapi.QuotaMetric{Key: "ollama_" + key, Label: label, Value: *value, Format: "number"}
	if currency {
		metric.Format, metric.Currency = "currency", "USD"
	}
	result.Summary = append(result.Summary, metric)
}

func (b balanceResponse) quota() (pluginapi.QuotaFetchResponse, error) {
	var result pluginapi.QuotaFetchResponse
	inc := b.Included
	if b.Purchased.Balance == nil {
		return result, errors.New("Ollama balance is missing purchased credits")
	}
	var buckets []pluginapi.QuotaBucket
	if inc.Session != nil || inc.Weekly != nil {
		for _, w := range []struct {
			name  string
			limit *limitWindow
		}{{"Session", inc.Session}, {"Weekly", inc.Weekly}} {
			if w.limit == nil || w.limit.Remaining == nil || *w.limit.Remaining < 0 || *w.limit.Remaining > 100 || w.limit.ResetsAt == "" {
				return result, fmt.Errorf("invalid Ollama %s limit", w.name)
			}
			buckets = append(buckets, pluginapi.QuotaBucket{Window: w.name, Description: w.name, RemainingFraction: *w.limit.Remaining / 100, ResetTime: w.limit.ResetsAt})
		}
	} else {
		if inc.Allowance == nil || inc.Balance == nil || inc.Period.Until == "" {
			return result, errors.New("Ollama balance is missing included credits or the billing period")
		}
		addMetric(&result, "included_balance", "Included balance", inc.Balance, true)
		addMetric(&result, "included_allowance", "Monthly allowance", inc.Allowance, true)
		var fraction float64
		if *inc.Allowance > 0 {
			fraction = min(1, max(0, *inc.Balance / *inc.Allowance))
		}
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window: "Monthly", Description: "Monthly", RemainingFraction: fraction, ResetTime: inc.Period.Until,
		})
	}
	addMetric(&result, "purchased_balance", "Purchased balance", b.Purchased.Balance, true)
	result.Groups = []pluginapi.QuotaGroup{{DisplayName: "Ollama Cloud", Buckets: buckets}}
	return result, nil
}
