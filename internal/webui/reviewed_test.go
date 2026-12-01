package webui

import (
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

func TestReviewedButton(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	pr := func(n int, title string, m *worklist.ReviewMark) worklist.WorkItem {
		return worklist.WorkItem{ID: "github:o/r#" + title, Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Number: n, Repo: "o/r", Title: title, URL: "https://github.com/o/r/pull/" + title, MyReview: m}}
	}
	current := pr(1, "1", worklist.NewReviewMark(a, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), a))
	stale := pr(2, "2", worklist.NewReviewMark(a, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), b))
	none := pr(3, "3", nil)
	waiting := pr(4, "4", worklist.NewReviewMark(b, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), b))
	out := renderPage(t, pageData{View: "worklist", Items: []worklist.WorkItem{current, stale, none}, Waiting: []worklist.WorkItem{waiting}})
	row := func(n string) string {
		i := strings.Index(out, `href="https://github.com/o/r/pull/`+n+`"`)
		if i < 0 {
			t.Fatalf("no row %s", n)
		}
		s := out[i:]
		return s[:strings.Index(s, "</div>")] // the title's div
	}
	if r := row("1"); !strings.Contains(r, `class="btn btn-sm zz-reviewed"`) || !strings.Contains(r, `href="https://github.com/o/r/pull/1/files"`) ||
		!strings.Contains(r, `M3 8.5l3.25 3.25L13 5`) || !strings.Contains(r, ">Reviewed</a>") {
		t.Errorf("a review at the head draws the green Reviewed button with a check, right of the title:\n%s", r)
	}
	if r := row("2"); !strings.Contains(r, `zz-reviewed zz-reviewed--stale`) || !strings.Contains(r, `href="https://github.com/o/r/compare/`+a+`..`+b+`"`) ||
		!strings.Contains(r, `<rect`) || strings.Contains(r, `M3 8.5l3.25`) || !strings.Contains(r, ">Stale review</a>") {
		t.Errorf("a review of an older commit draws the yellow button with an empty box, linking the changes since:\n%s", r)
	}
	if r := row("3"); strings.Contains(r, "zz-reviewed") {
		t.Errorf("no review draws no button:\n%s", r)
	}
	if r := row("4"); !strings.Contains(r, "zz-reviewed") {
		t.Errorf("a waiting item shows its review too:\n%s", r)
	}

	thread := renderPage(t, pageData{View: "thread", Item: stale, ConvEnabled: true})
	head := thread[strings.Index(thread, `class="zz-thread-head"`):]
	head = head[:strings.Index(head, `class="zz-meta"`)]
	if !strings.Contains(head, "zz-reviewed--stale") {
		t.Errorf("the Discuss page shows the button beside the title:\n%s", head)
	}
}

// The link is built from GitHub's origin, the item's repository and number, and the
// mark's commits, never from the stored URL a run writes back. A stale review links
// the repository's comparison, which still works after an amend or rebase.
func TestReviewedButtonLink(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		repo   string
		number int
		url    string
		head   string
		want   string
	}{
		{"o/r", 7, "https://github.com/o/r/pull/7", a, "https://github.com/o/r/pull/7/files"},
		{"o/r", 7, "https://evil.example/pull/7", a, "https://github.com/o/r/pull/7/files"},
		{"o/r", 7, "https://github.com/x/y/pull/9", b, "https://github.com/o/r/compare/" + a + ".." + b},
		{"o/r/../../evil", 7, "", a, ""},
		{"evil.example/r", 7, "", b, ""},
		{"o/..", 7, "", a, ""},
		{"o/r", 0, "", a, ""},
	} {
		it := worklist.WorkItem{Type: worklist.TypePullRequest, GitHub: worklist.GitHubRef{Repo: tc.repo, Number: tc.number, URL: tc.url,
			MyReview: worklist.NewReviewMark(a, time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), tc.head)}}
		v := reviewBadge(it)
		if v == nil || v.URL != tc.want {
			t.Errorf("%s #%d (url %q): link %+v, want %q", tc.repo, tc.number, tc.url, v, tc.want)
		}
	}
}
