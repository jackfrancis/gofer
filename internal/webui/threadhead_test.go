package webui

import (
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// threadHead is the thread page's header: the item's row, up to the conversation.
func threadHead(t *testing.T, out string) string {
	t.Helper()
	i, j := strings.Index(out, `class="zz-thread-head"`), strings.Index(out, `class="zz-chat"`)
	if i < 0 || j < i {
		t.Fatalf("no thread header before the conversation:\n%s", out)
	}
	return out[i:j]
}

// The Discuss page opens with the item exactly as its radar row shows it (priority,
// waiting badge, GitHub labels in their colors, review button, CI, rank bar, axes and
// rationale), without the radar's own controls: no comment checkbox and no Discuss
// button. Its Hide returns to the thread.
func TestThreadHeaderIsTheRadarRow(t *testing.T) {
	a := strings.Repeat("a", 40)
	pr := worklist.WorkItem{ID: "github:o/r#1", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Number: 1, Repo: "o/r", Title: "A PR", URL: "https://github.com/o/r/pull/1", Author: "alice",
			LabelColors: map[string]string{"kind/bug": "d73a4a"},
			MyReview:    worklist.NewReviewMark(a, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), a),
			CI:          &worklist.CISummary{Passed: 2}},
		Signals: worklist.Signals{Labels: []string{"kind/bug", "legacy"}},
		Meta:    worklist.Metadata{Priority: "high", Rank: 0.8, Relevance: 0.9, Impact: 0.5, Engagement: 0.4, Urgency: 0.7, Rationale: "Review requested."},
	}
	radar := renderPage(t, pageData{View: "worklist", Items: []worklist.WorkItem{pr}, ConvEnabled: true, CommentConnected: true})
	thread := renderPage(t, pageData{View: "thread", Item: pr, ConvEnabled: true, User: &session.User{ID: "u1"}})
	head := threadHead(t, thread)
	for _, want := range []string{
		`>A PR</a>`, "zz-reviewed", `<span>o/r #1</span>`, `title="Opened by alice"`,
		`<span class="Label zz-priority Label--danger">high</span>`,
		`<span class="Label zz-ghlabel ghl-d73a4a">kind/bug</span><span class="Label zz-ghlabel">legacy</span>`,
		`<li class="zz-ci-pass">`, `<div class="zz-bar"><span class="zz-w-80"></span></div>`,
		`Relevance <b>`, `Urgency <b>`, `<div class="zz-rationale">Review requested.</div>`,
		`name="back" value="thread"`, `>Hide</button>`,
	} {
		if !strings.Contains(head, want) {
			t.Errorf("thread header lacks %s:\n%s", want, head)
		}
		if want != `name="back" value="thread"` && !strings.Contains(radar, want) {
			t.Errorf("radar row lacks %s, so the two differ", want)
		}
	}
	for _, not := range []string{"zz-select", "zz-discuss", "data-search-title", `class="zz-rev"`} {
		if strings.Contains(head, not) {
			t.Errorf("thread header carries the radar's own %s:\n%s", not, head)
		}
	}
	if !strings.Contains(radar, "zz-select") || !strings.Contains(radar, "zz-discuss") || strings.Contains(radar, `name="back" value="thread"`) {
		t.Error("the radar row keeps its own controls and returns to the radar")
	}

	pr.Meta = worklist.Metadata{AwaitingRefresh: true}
	if head := threadHead(t, renderPage(t, pageData{View: "thread", Item: pr, ConvEnabled: true})); !strings.Contains(head, "Waiting for the next refresh") || strings.Contains(head, "zz-bar") {
		t.Errorf("an item awaiting its refresh says so in place of a score:\n%s", head)
	}
}

// A hidden item's thread opens with its hidden-section row: greyscale, uncolored
// labels, no score, and Unhide back to the thread.
func TestThreadHeaderHiddenItem(t *testing.T) {
	pr := worklist.WorkItem{ID: "github:o/r#1", Type: worklist.TypePullRequest,
		GitHub:  worklist.GitHubRef{Number: 1, Repo: "o/r", Title: "A PR", LabelColors: map[string]string{"kind/bug": "d73a4a"}},
		Signals: worklist.Signals{Labels: []string{"kind/bug"}},
		Meta:    worklist.Metadata{HiddenAt: time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)},
	}
	head := threadHead(t, renderPage(t, pageData{View: "thread", Item: pr, ItemHidden: true, Assistant: true}))
	for _, want := range []string{`zz-item zz-item--hidden`, `<span class="Label zz-ghlabel">kind/bug</span>`, `name="hidden" value="false"`, `name="back" value="thread"`, ">Unhide</button>", "Hidden from your radar until you unhide it"} {
		if !strings.Contains(head, want) {
			t.Errorf("hidden thread header lacks %s:\n%s", want, head)
		}
	}
	for _, not := range []string{"zz-priority", "zz-bar", "ghl-", "data-search-title"} {
		if strings.Contains(head, not) {
			t.Errorf("hidden thread header carries %s:\n%s", not, head)
		}
	}
}

// The handler scores the item as the radar does at read time (worklist.Resolve), so
// the two show one rank, and links the stylesheet for its labels' colors.
func TestThreadScoresLikeTheRadar(t *testing.T) {
	high, _ := readFixture()
	high.GitHub.LabelColors = map[string]string{"kind/bug": "d73a4a"}
	high.Signals.Labels = []string{"kind/bug"}
	store := worklist.NewMemoryStore()
	store.Seed("u1", high) // stored unscored
	h := readHandler(store)

	want := worklist.Rescore(high, readNow)
	if want.Priority == "" {
		t.Fatal("fixture should score")
	}
	head := threadHead(t, openThread(t, h, high.ID))
	if !strings.Contains(head, ">"+string(want.Priority)+"</span>") || strings.Contains(head, ">unranked</span>") {
		t.Errorf("thread header should show the radar's priority %q:\n%s", want.Priority, head)
	}
	if body := openThread(t, h, high.ID); !strings.Contains(body, `<link rel="stylesheet" href="/labels.css?c=d73a4a">`) {
		t.Error("thread page should link its labels' colors")
	}
}
