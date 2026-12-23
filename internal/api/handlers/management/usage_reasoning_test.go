package management

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

func TestUsageImportReasoningObservation(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		accept      bool
	}{
		{"legacy", "", true},
		{"default", `,"reasoning_observation":{"version":1,"effort":"absent","tokens":"absent"}`, true},
		{"zero", `,"reasoning_effort":"max","reasoning_observation":{"version":1,"effort":"present","tokens":"present"}`, true},
		{"invalid-meter", `,"reasoning_observation":{"version":1,"tokens":"invalid"}`, true},
		{"contradiction", `,"reasoning_effort":"xhigh","reasoning_observation":{"version":1,"effort":"absent"}`, false},
		{"missing-effort", `,"reasoning_observation":{"version":1,"effort":"present"}`, false},
		{"empty", `,"reasoning_observation":{"version":1}`, false},
		{"null", `,"reasoning_observation":null`, false},
		{"null-field", `,"reasoning_observation":{"version":1,"tokens":"present","effort":null}`, false},
		{"unknown", `,"reasoning_observation":{"version":1,"tokens":"zero"}`, false},
		{"alias", `,"Reasoning_Observation":{"version":1,"tokens":"present"}`, false},
		{"version", `,"reasoning_observation":{"version":2,"tokens":"present"}`, false},
		{"case", `,"reasoning_observation":{"version":1,"Tokens":"present"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, v := range []int{2, 3} {
				for _, reversed := range []bool{false, true} {
					stats, h, before := seededUsageImportHandler()
					version := fmt.Sprintf(`"version":%d`, v)
					row := `{"timestamp":"2026-06-10T08:00:00Z","tokens":{"input_tokens":1,"output_tokens":0,"reasoning_tokens":0,"cached_tokens":0,"total_tokens":1}`
					block := `"usage":{"apis":{"fixture":{"models":{"m":{"details":[` + row + `,"auth_index":"a"},` + row + tc.field + `}]}}}}}`
					if reversed {
						version, block = block, version
					}
					rec := performUsageImport(h, []byte("{"+version+","+block+"}"))
					if tc.accept && (v == 3 || tc.field == "") {
						if rec.Code != http.StatusOK {
							t.Fatalf("v%d import=%d", v, rec.Code)
						}
						got := stats.Snapshot().APIs["fixture"].Models["m"].Details[1]
						if (got.ReasoningObservation != nil) != (tc.field != "") {
							t.Fatal("lost or fabricated observation")
						}
					} else if rec.Code != http.StatusBadRequest || !reflect.DeepEqual(before, stats.Snapshot()) {
						t.Fatalf("v%d failed atomic rejection, status=%d", v, rec.Code)
					}
				}
			}
		})
	}
}
