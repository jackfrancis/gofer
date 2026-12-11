package webui

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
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

// A work session's turns link to the owner's items' threads too, wherever the box is
// drawn: on the radar, in the box's own read, and on the session's page. A session
// has no item of its own, so every item it links to gets one, its members included;
// an item off the radar (hidden here) still does, and an unknown one does not.
func TestWorkSessionLinksToItemsThreads(t *testing.T) {
	s := newSessionHarness(t)
	s.add(worklist.WorkItem{ID: "k-9", Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Repo: "kubernetes/kubernetes", Number: 9, Title: "Hidden", IssueID: 9, State: "open"},
		Meta: worklist.Metadata{HiddenAt: s.now}})
	key := s.key(url.Values{})
	s.do(http.MethodPost, "/sessions/message", url.Values{"content": {"Is https://github.com/kubernetes/test-infra/pull/38500 first?"}, "key": {key}}, s.h.SessionPost)
	err := s.ws.Update(context.Background(), sessionOwner, key, func(ss *worksession.Session, found bool) (bool, error) {
		if !found {
			t.Fatal("the session was not stored")
		}
		ss.Thread = append(ss.Thread, worklist.Message{ID: "a1", Role: worklist.RoleAgent, ReplyTo: ss.Thread[0].ID, At: s.now,
			Content: "Start with [the kubelet fix](https://github.com/Kubernetes/Kubernetes/pull/1200), then https://github.com/kubernetes/kubernetes/issues/9 and https://github.com/o/r/pull/1."})
		return true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	link := func(id string) string {
		return `<a class="zz-thread-link" href="/items/thread?id=` + url.QueryEscape(id) + `"`
	}
	wants := []string{
		`Is https://github.com/kubernetes/test-infra/pull/38500 ` + link("ti-2"),
		`the kubelet fix</a> ` + link("k-1"),
		`issues/9</a> ` + link("k-9"),
	}
	for name, body := range map[string]string{
		"radar":     s.do(http.MethodGet, "/", nil, s.h.Index).Body.String(),
		"box":       s.do(http.MethodGet, "/sessions/panel", nil, s.h.SessionPanel).Body.String(),
		"page":      s.do(http.MethodGet, "/sessions/view?id="+key, nil, s.h.SessionView).Body.String(),
		"box by id": s.do(http.MethodGet, "/sessions/panel?id="+url.QueryEscape(key), nil, s.h.SessionPanel).Body.String(),
	} {
		i := strings.Index(body, "zz-session-chat")
		if i < 0 {
			t.Errorf("%s: no session conversation:\n%s", name, body)
			continue
		}
		chat := body[i:]
		for _, want := range wants {
			if !strings.Contains(chat, want) {
				t.Errorf("%s lacks %s:\n%s", name, want, chat)
			}
		}
		if n := strings.Count(chat, `class="zz-thread-link"`); n != len(wants) {
			t.Errorf("%s: %d thread links, want %d (none for an unknown item):\n%s", name, n, len(wants), chat)
		}
	}
}

// A thread link follows the whole URL it names: never inside a .patch or .diff URL
// or a non-ASCII fragment, and never after another URL beside it.
func TestTurnTextLinkFollowsItsWholeURL(t *testing.T) {
	l := newThreadLinks(nil, []worklist.WorkItem{{ID: "github:o/r#1", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1}}})
	link := ` <a class="zz-thread-link" href="/items/thread?id=` + url.QueryEscape("github:o/r#1") + `"`
	for _, tc := range []struct{ src, want string }{
		{"https://github.com/search?q=https://github.com/o/r/pull/1&type=code", "https://github.com/search?q=https://github.com/o/r/pull/1&amp;type=code"},
		{"(see https://github.com/o/r/issues/1#:~:text=run())", "(see https://github.com/o/r/issues/1#:~:text=run()" + link},
		{"**https://github.com/o/r/pull/1**", "**https://github.com/o/r/pull/1" + link},
		{"https://github.com/o/r/pull/1.patch", "https://github.com/o/r/pull/1.patch" + link},
		{"https://github.com/o/r/pull/1/files,https://github.com/o/r/actions/runs/123", "https://github.com/o/r/pull/1/files" + link},
		{"https://github.com/o/r/issues/1#résumé done", "https://github.com/o/r/issues/1#résumé" + link},
		{"https://github.com/o/r/pull/1?ref=https://example.org/news today", "https://github.com/o/r/pull/1?ref=https://example.org/news" + link},
		{"https://github.com/o/r/pull/1/files。次に進む。", "https://github.com/o/r/pull/1/files" + link},
		{"“https://github.com/o/r/pull/1”", "“https://github.com/o/r/pull/1" + link},
		{"[https://github.com/o/r/pull/1/files](https://github.com/o/r/pull/1/files)", "[https://github.com/o/r/pull/1/files" + link + ` title="Open this item&#39;s thread in gofer">gofer thread</a>](https://github.com/o/r/pull/1/files` + link},
	} {
		got := string(turnText(l, tc.src))
		if !strings.Contains(got, tc.want) {
			t.Errorf("turnText(%q) = %s\nwant it to contain %s", tc.src, got, tc.want)
		}
		if n := strings.Count(got, "zz-thread-link"); n != strings.Count(tc.want, "zz-thread-link") {
			t.Errorf("turnText(%q): %d links, want %d: %s", tc.src, n, strings.Count(tc.want, "zz-thread-link"), got)
		}
	}
}
