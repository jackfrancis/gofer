package aei

import (
	"testing"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

func TestEffortsFromRunParameters(t *testing.T) {
	got := efforts(map[string]string{ingest.EffortMediumParam: " medium ", ingest.EffortMaxParam: "xhigh"})
	if len(got) != 2 || got[worklist.EffortMedium] != "medium" || got[worklist.EffortMax] != "xhigh" {
		t.Fatalf("efforts = %v", got)
	}
	if got := efforts(map[string]string{ingest.EffortMaxParam: "high"}); len(got) != 1 || got[worklist.EffortMax] != "high" {
		t.Fatalf("max only: efforts = %v", got)
	}
	if got := efforts(map[string]string{"ai_model": "m", ingest.EffortMaxParam: "  "}); got != nil {
		t.Fatalf("no mapping: efforts = %v, want nil", got)
	}
}
