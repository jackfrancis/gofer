package webui

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// A turn's link to a GitHub item the owner has a work item for is followed by a link
// to that item's gofer thread: in an agent reply's Markdown (links and bare URLs),
// and in the owner's own plain-text message and posted comment. The thread's own
// item, an item the owner does not have and an archive get none.
func TestThreadLinksToOtherItemsThreads(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	item := func(id, repo string, n int) worklist.WorkItem {
		return worklist.WorkItem{ID: id, Type: worklist.TypePullRequest,
			GitHub: worklist.GitHubRef{Repo: repo, Number: n, Title: "T " + id, URL: "https://github.com/" + repo + "/pull/" + itoa(n)}}
	}
	self := item("github:o/r#1", "o/r", 1)
	self.Thread = []worklist.Message{
		{ID: "q1", Role: worklist.RoleUser, Content: "Compare https://github.com/o/r/pull/2. And <x> https://github.com/z/z/pull/9", At: at},
		{ID: "a1", Role: worklist.RoleAgent, ReplyTo: "q1", At: at.Add(time.Minute),
			Content: "See [PR 2](https://github.com/O/R/pull/2), this one https://github.com/o/r/pull/1, issue https://github.com/o/r/issues/3#issuecomment-5 and [gone](https://github.com/o/r/pull/4)."},
		{ID: "c1", Role: worklist.RoleComment, At: at.Add(2 * time.Minute), Content: "Dup of https://github.com/o/r/issues/3",
			Comment: &worklist.PostedComment{Repo: "o/r", Number: 1, URL: "https://github.com/o/r/pull/1#issuecomment-1"}},
	}
	other := item("github:o/r#2", "o/r", 2)
	issue := item("github:o/r#3", "o/r", 3)
	issue.Type = worklist.TypeIssue
	issue.Meta.HiddenAt = at // hidden: its thread still opens
	archived := item("github:o/r#4", "o/r", 4)
	archived.GitHub.IssueID = 44
	archived.ID = worklist.ArchivedID(archived)

	store := worklist.NewMemoryStore()
	store.Seed("u1", self, other, issue, archived)
	out := openThread(t, readHandler(store), url.QueryEscape(self.ID))
	chat := out[strings.Index(out, `class="zz-chat"`):]

	link := func(id string) string {
		return `<a class="zz-thread-link" href="/items/thread?id=` + url.QueryEscape(id) + `"`
	}
	for _, want := range []string{
		`Compare https://github.com/o/r/pull/2 ` + link(other.ID),  // the user's message, before its "."
		`PR 2</a> ` + link(other.ID),                               // a reply's link, the repository's case aside
		`issuecomment-5</a> ` + link(issue.ID),                     // a reply's bare URL
		`Dup of https://github.com/o/r/issues/3 ` + link(issue.ID), // the posted comment
		`And &lt;x&gt; https://github.com/z/z/pull/9`,              // the owner's text still escaped
	} {
		if !strings.Contains(chat, want) {
			t.Errorf("thread lacks %s:\n%s", want, chat)
		}
	}
	if n := strings.Count(chat, `class="zz-thread-link"`); n != 4 {
		t.Errorf("%d thread links, want 4 (none to the thread itself, an unknown item or an archive):\n%s", n, chat)
	}
	if strings.Contains(chat, link(self.ID)) || strings.Contains(chat, url.QueryEscape(archived.ID)) {
		t.Errorf("a thread link to the thread itself or to an archive:\n%s", chat)
	}
}

// Without the page's links (no thread), turns render as before.
func TestTurnRenderWithoutLinks(t *testing.T) {
	if got := string(turnText(nil, "a <b> https://github.com/o/r/pull/2")); got != "a &lt;b&gt; https://github.com/o/r/pull/2" {
		t.Errorf("turnText(nil) = %s", got)
	}
	if got := turnMarkdown(nil, "[x](https://github.com/o/r/pull/2)"); strings.Contains(string(got), "zz-thread-link") {
		t.Errorf("turnMarkdown(nil) linked a thread: %s", got)
	}
}
