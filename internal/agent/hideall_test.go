package agent

import (
	"context"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// A run that reads its dispatched turn after the owner cleared it with Hide all
// (queued, or after a restart lost its record) never sends it to the model and
// replies nothing. A turn the owner hid on its own is still answered, as before.
func TestRunConverseSkipsTurnClearedByHideAll(t *testing.T) {
	for _, tc := range []struct {
		name   string
		byAll  bool
		called bool
	}{
		{"hidden by Hide all", true, false},
		{"hidden on its own", false, true},
	} {
		sink := &memSink{items: []worklist.WorkItem{{
			ID:     "github:o/r#1",
			Thread: []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "cleared question", Hidden: true, HiddenRev: 1, HiddenByAll: tc.byAll}},
		}}}
		fc := &fakeConverser{reply: "an answer"}
		err := Run(context.Background(),
			Params{JobType: JobConverse, GitHubBaseURL: deadGitHub(t), ItemID: "github:o/r#1", Turn: "q", Converser: fc},
			fakeVendor{token: "t"}, sink)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if called := fc.gotUser != ""; called != tc.called {
			t.Fatalf("%s: model called = %v, want %v", tc.name, called, tc.called)
		}
		if replied := len(sink.items[0].Thread) == 2; replied != tc.called {
			t.Fatalf("%s: replied = %v, want %v (%+v)", tc.name, replied, tc.called, sink.items[0].Thread)
		}
	}
}
