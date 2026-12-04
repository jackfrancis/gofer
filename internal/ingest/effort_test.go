package ingest

import (
	"context"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// A converse run carries the effort mapping of the model that answers it: the
// default model's, or the chosen model's on an override, and none for a model with
// no mapping. Other runs carry none.
func TestConverseCarriesTheModelsEffort(t *testing.T) {
	d := &recordDispatcher{}
	ig := New(d, "gofer-agent", "http://gofer/sink", nil, "https://api.example/responses", "model-x")
	ig.UseEfforts("https://api.example/responses", "model-x", map[string]string{worklist.EffortMedium: "medium", worklist.EffortMax: "high"})
	ig.UseEfforts("https://api.example/chat", "model-y", map[string]string{worklist.EffortMax: "xhigh"})
	ig.UseEfforts("https://api.example/chat", "model-z", nil)

	ctx := context.Background()
	refs := []worklist.TurnRef{{Item: "i1", Turn: "t1"}, {Item: "i2", Turn: "t2"}, {Item: "i3", Turn: "t3"}, {Item: "i4", Turn: "t4"}}
	if err := ig.Converse(ctx, "github:1", refs[0], "", ""); err != nil {
		t.Fatal(err)
	}
	if err := ig.Converse(ctx, "github:1", refs[1], "https://api.example/chat", "model-y"); err != nil {
		t.Fatal(err)
	}
	if err := ig.Converse(ctx, "github:1", refs[2], "https://api.example/chat", "model-z"); err != nil {
		t.Fatal(err)
	}
	// The same model id on another connection has its own mapping (here none).
	if err := ig.Converse(ctx, "github:1", refs[3], "https://other.example/responses", "model-x"); err != nil {
		t.Fatal(err)
	}
	for i, want := range []struct{ medium, max string }{{"medium", "high"}, {"", "xhigh"}, {"", ""}, {"", ""}} {
		p := d.specs[i].Parameters
		if got := p[EffortMediumParam]; got != want.medium {
			t.Errorf("run %d: %s = %q, want %q", i, EffortMediumParam, got, want.medium)
		}
		if got := p[EffortMaxParam]; got != want.max {
			t.Errorf("run %d: %s = %q, want %q", i, EffortMaxParam, got, want.max)
		}
		_, hasMedium := p[EffortMediumParam]
		_, hasMax := p[EffortMaxParam]
		if (want.medium == "" && hasMedium) || (want.max == "" && hasMax) {
			t.Errorf("run %d carries an empty effort parameter: %+v", i, p)
		}
	}

	if _, err := ig.ScheduledResearch(ctx, "github:1", "i9"); err != nil {
		t.Fatal(err)
	}
	p := d.specs[len(d.specs)-1].Parameters
	if _, ok := p[EffortMaxParam]; ok {
		t.Fatalf("a research run carries an effort mapping: %+v", p)
	}
}
