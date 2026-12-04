package agent

import (
	"context"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// effortConverser records the effort level the context of its Reply carries.
type effortConverser struct{ got string }

func (e *effortConverser) Reply(ctx context.Context, _ worklist.WorkItem, _, _ string, _ []worklist.Message, _ string, _ worklist.ToolBox) (string, error) {
	e.got = worklist.EffortFrom(ctx)
	return "ok", nil
}

// A converse run answers the turn at its effort level: a review at max, a Discuss
// turn at medium unless the user asked for max.
func TestRunConverseAnswersAtTheTurnsEffort(t *testing.T) {
	for name, tc := range map[string]struct {
		turn worklist.Message
		want string
	}{
		"discuss":        {worklist.Message{ID: "q", Role: worklist.RoleUser, Content: "why?"}, worklist.EffortMedium},
		"discuss at max": {worklist.Message{ID: "q", Role: worklist.RoleUser, Content: "why?", Effort: worklist.EffortMax}, worklist.EffortMax},
		"review":         {worklist.Message{ID: "q", Role: worklist.RoleUser, Content: "review this PR", Kind: worklist.KindReviewRequest}, worklist.EffortMax},
	} {
		t.Run(name, func(t *testing.T) {
			sink := &memSink{items: []worklist.WorkItem{{ID: "github:o/r#1", Thread: []worklist.Message{tc.turn}}}}
			ec := &effortConverser{}
			if err := Run(context.Background(), Params{JobType: JobConverse, GitHubBaseURL: deadGitHub(t), ItemID: "github:o/r#1", Turn: "q", Converser: ec}, fakeVendor{token: "t"}, sink); err != nil {
				t.Fatal(err)
			}
			if ec.got != tc.want {
				t.Fatalf("the converser was asked at %q, want %q", ec.got, tc.want)
			}
		})
	}
}
