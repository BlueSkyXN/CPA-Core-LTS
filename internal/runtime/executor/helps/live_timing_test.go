package helps

import (
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/liveactivity"
)

func TestLiveRequestTimingFollowsSemanticTracker(t *testing.T) {
	dispatch := &liveactivity.Attempt{}
	reporter := NewUsageReporter(dispatch.WithContext(t.Context()), "example", "fixture", nil)
	reporter.EnableSemanticTiming("openai")
	reporter.BeginResponseTiming()
	first := reporter.currentResponseTiming()
	first.markTTFB(first.started)
	if reasoning, answer := dispatch.Milliseconds(); reasoning != nil || answer != nil {
		t.Fatal("network bytes are not semantic events")
	}
	first.markTTFT(first.started)
	if reasoning, answer := dispatch.Milliseconds(); reasoning == nil || *reasoning != 0 || answer != nil {
		t.Fatal("measured zero or missing timing lost")
	}
	reporter.BeginResponseTiming()
	first.markTTFA(first.started.Add(time.Second))
	if reasoning, answer := dispatch.Milliseconds(); reasoning != nil || answer != nil {
		t.Fatal("old transport contaminated the current attempt")
	}
	reporter.ObserveTimingMessage("openai", []byte(`{"choices":[{"delta":{"reasoning_content":"test","content":"answer"}}]}`))
	snapshot := reporter.timingSnapshot()
	reasoning, answer := dispatch.Milliseconds()
	if reasoning == nil || answer == nil || *reasoning != snapshot.TTFT.Milliseconds() || *answer != snapshot.TTFA.Milliseconds() {
		t.Fatal("live and published timing semantics differ")
	}
	*answer = -1
	if _, fresh := dispatch.Milliseconds(); *fresh < 0 {
		t.Fatal("caller mutated live timing")
	}
}
