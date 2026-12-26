package usage

import (
	"encoding/json"
	"testing"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestUsageUpstreamTargetRoundTripFilterAndIdentity(t *testing.T) {
	for _, tc := range []coreusage.UpstreamTarget{
		{UpstreamOrigin: "https://[::1]:8443", UpstreamEndpoint: "POST /team%2Fwest/messages", UpstreamTransport: "http"},
		{UpstreamOrigin: "wss://ws.example", UpstreamEndpoint: "/v1/responses", UpstreamTransport: "websocket"},
		{UpstreamOrigin: "https://relay.example", UpstreamEndpoint: "POST /v1beta/models/m:generateContent", UpstreamTransport: "websocket_relay"},
	} {
		t.Run(tc.UpstreamTransport, func(t *testing.T) {
			s := NewRequestStatistics()
			record := sizedUsageRecord()
			record.UpstreamTarget = tc
			record.Size.UpstreamTransport = ""
			s.Record(t.Context(), record)
			payload, err := json.Marshal(s.Snapshot())
			if err != nil {
				t.Fatal(err)
			}
			var snapshot StatisticsSnapshot
			if err = json.Unmarshal(payload, &snapshot); err != nil {
				t.Fatal(err)
			}
			dest := NewRequestStatistics()
			requireMergeSnapshot(t, dest, snapshot)
			session := dest.QueryCapabilities()
			q := QueryRequest{Bound: session.Bound, NowMS: session.NowMS, Filter: QueryFilter{UpstreamTransport: &tc.UpstreamTransport}}
			page, err := dest.QueryDetails(t.Context(), q)
			if err != nil || session.UpstreamTargetVersion != 1 || len(page.Items) != 1 {
				t.Fatalf("target filter: %v, rows %d", err, len(page.Items))
			}
			d := page.Items[0].Detail
			if d.UpstreamOrigin != tc.UpstreamOrigin || d.UpstreamEndpoint != tc.UpstreamEndpoint || d.UpstreamTransport != tc.UpstreamTransport ||
				d.UpstreamRequestBytes != record.Size.UpstreamRequestBytes || d.Tokens.TotalTokens != record.Detail.TotalTokens {
				t.Fatal("target, byte counts or token accounting changed on readback")
			}
			if tc.UpstreamTransport == "websocket_relay" {
				dist := analyticsRead(t, dest, q).Data.RequestSize
				if dist == nil || dist.SampleCount != 1 || dist.WebsocketRequests[5] != 1 {
					t.Fatal("relay must count once in the WebSocket size distribution")
				}
			}
			details := snapshot.APIs[record.APIKey].Models[record.Model].Details
			details[0].UpstreamOrigin, details[0].UpstreamEndpoint = "", ""
			if got := requireMergeSnapshot(t, dest, snapshot); got.Added != 0 || got.Skipped != 1 {
				t.Fatal("optional upstream target changed duplicate detection")
			}
		})
	}
}

func TestUsageImportDropsUnsafeTargetWithoutLosingSize(t *testing.T) {
	s := NewRequestStatistics()
	s.Record(t.Context(), sizedUsageRecord())
	snapshot := s.Snapshot()
	d := &snapshot.APIs["size-key"].Models["gpt-5.6"].Details[0]
	for _, target := range [][2]string{
		{"https://name:private@example.test", "POST /messages"},
		{"https://example.test/path", "POST /messages"},
		{"https://example.test", "POST /messages?key=private"},
		{"https://example.test", "POST /%61pi_key/private"},
		{"https://example.test", "POST /\nmessages"},
		{"wss://example.test", "/v1/responses"},
		{"", "POST /messages"},
	} {
		d.UpstreamOrigin, d.UpstreamEndpoint = target[0], target[1]
		dest := NewRequestStatistics()
		requireMergeSnapshot(t, dest, snapshot)
		got := dest.Snapshot().APIs["size-key"].Models["gpt-5.6"].Details[0]
		if got.UpstreamOrigin != "" || got.UpstreamEndpoint != "" || got.UpstreamTransport != "http" || got.UpstreamRequestBytes == 0 {
			t.Fatal("unsafe target retained or legacy size lost")
		}
	}
}
