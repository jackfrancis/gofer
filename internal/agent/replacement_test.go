package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// Times for the tie cases below: the item opened, the second of its recorded close,
// and a second either side of it.
const (
	tieOpened  = "2026-01-01T00:00:00Z"
	tieAt      = "2026-02-01T00:00:00Z"
	tieEarlier = "2026-01-31T23:59:59Z"
	tieLater   = "2026-02-01T00:00:01Z"
)

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

// tieHit is a search hit (or an issues-endpoint answer) for o/r#n by alice.
func tieHit(n int, title, opened, updated string, draft bool) string {
	return fmt.Sprintf(`{"number":%d,"title":%q,"html_url":"https://github.com/o/r/pull/%d","repository_url":"https://api.github.com/repos/o/r","state":"open","created_at":%q,"updated_at":%q,"draft":%v,"user":{"login":"alice"},"pull_request":{"url":"x"}}`, n, title, n, opened, updated, draft)
}

// tiePull is the pulls endpoint's answer for o/r#n by alice.
func tiePull(n int, title, opened, updated string, draft bool) string {
	return fmt.Sprintf(`{"number":%d,"title":%q,"html_url":"https://github.com/o/r/pull/%d","state":"open","created_at":%q,"updated_at":%q,"draft":%v,"user":{"login":"alice"},"head":{"sha":"sha1"},"base":{"repo":{"full_name":"o/r"}}}`, n, title, n, opened, updated, draft)
}

// closedAtTie is o/r#1 as a one-item refresh retired it: closed, at tieAt.
func closedAtTie() worklist.WorkItem {
	old := prItem(1)
	old.GitHub.State = "closed"
	old.GitHub.UpdatedAt = mustTime(tieAt)
	old.Meta.CompletedAt = mustTime(tieAt)
	old.Signals.OpenedAt = mustTime(tieOpened)
	return old
}

// A tie is settled by what the direct read says, and that is what is written: another
// contributor's draft stays off the radar, an open answer older than the recorded
// close changes nothing, and a genuine reopen is stored with the read's fields, not
// the stale hit's. (Reproduced in the PR #70 review.)
func TestRunIngestTieWritesTheDirectRead(t *testing.T) {
	for _, tc := range []struct {
		name, updated      string
		draft, wantOnRadar bool
	}{
		{"another contributor's draft", tieLater, true, false},
		{"open, but older than the recorded close", tieEarlier, false, false},
		{"genuinely reopened", tieLater, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const current = "Latest from pull"
			sink := &memSink{items: []worklist.WorkItem{closedAtTie()}}
			var reads int
			srv := fullRefreshServer(t, tieHit(1, "Old search result", tieOpened, tieAt, false),
				tieHit(1, current, tieOpened, tc.updated, tc.draft), tiePull(1, current, tieOpened, tc.updated, tc.draft), &reads)
			if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, sink); err != nil {
				t.Fatal(err)
			}
			got := sink.items[0]
			if got.OnRadar() != tc.wantOnRadar || (tc.wantOnRadar && (got.GitHub.Title != current || !got.GitHub.UpdatedAt.Equal(mustTime(tc.updated)))) {
				t.Fatalf("direct reads=%d; stored onRadar=%v draft=%v updated=%s title=%q; want onRadar=%v", reads, got.OnRadar(), got.GitHub.Draft, got.GitHub.UpdatedAt, got.GitHub.Title, tc.wantOnRadar)
			}
			if tc.draft && !got.GitHub.Draft {
				t.Fatal("the draft state read was not recorded")
			}
		})
	}
}

// A new GitHub item at a reused path and number starts clean: the old merged PR's
// conversation stays with the old item, archived under its own ID, retired.
// (Reproduced in the PR #70 review.)
func TestRunIngestReplacementStartsClean(t *testing.T) {
	old := closedAtTie()
	old.GitHub.Merged = true
	old.Thread = []worklist.Message{{ID: "prior-turn", Role: worklist.RoleUser, Content: "Discussion of the old repository", At: mustTime(tieAt)}}
	store := worklist.NewMemoryStore()
	store.Seed("owner", old)
	var reads int
	const created = "2026-03-01T00:00:00Z"
	srv := fullRefreshServer(t, tieHit(1, "Unrelated replacement PR", created, created, false), "", "", &reads)
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(store, "owner")); err != nil {
		t.Fatal(err)
	}
	items, err := store.List(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	var replacement, archived *worklist.WorkItem
	for i := range items {
		switch items[i].ID {
		case old.ID:
			replacement = &items[i]
		case worklist.ArchivedID(old):
			archived = &items[i]
		}
	}
	if replacement == nil || replacement.GitHub.Title != "Unrelated replacement PR" || !replacement.OnRadar() || len(replacement.Thread) != 0 {
		t.Fatalf("the replacement is missing, off the radar, or kept the old conversation: %+v", replacement)
	}
	if archived == nil || archived.OnRadar() || len(archived.Thread) != 1 || archived.Thread[0].ID != "prior-turn" || !archived.GitHub.Merged {
		t.Fatalf("the old item and its conversation were not archived: %+v", archived)
	}
	if len(items) != 2 {
		t.Fatalf("%d stored items, want the replacement and the archived item", len(items))
	}
}

// roundTrip is an http.RoundTripper from a function.
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// deadlineSink refuses a write-back once the run's context has ended, as the agent
// plane's client does.
type deadlineSink struct{ *memSink }

func (s *deadlineSink) Ingest(ctx context.Context, items []worklist.WorkItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.memSink.Ingest(ctx, items)
}

// The tie reads never spend the time that writes the rest of the refresh: with 40s
// left and slow direct reads, an unrelated hit is still stored, and the tie stays
// closed. (Reproduced in the PR #70 review.)
func TestRunIngestTieReadsKeepTheWriteBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		var slowReads int
		rt := roundTrip(func(r *http.Request) (*http.Response, error) {
			q := r.URL.Query().Get("q")
			var body string
			switch {
			case r.URL.Path == "/user":
				body = `{"login":"me"}`
			case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
				body = fmt.Sprintf(`{"total_count":2,"items":[%s,%s]}`, tieHit(1, "Tie", tieOpened, tieAt, false), tieHit(2, "Unrelated work", tieOpened, tieLater, false))
			case r.URL.Path == "/search/issues":
				body = `{"total_count":0,"items":[]}`
			case r.URL.Path == "/repos/o/r":
				body = `{"id":1,"full_name":"o/r","private":false}`
			case r.URL.Path == "/repos/o/r/issues/1" || r.URL.Path == "/repos/o/r/pulls/1":
				slowReads++
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(25 * time.Second):
				}
				body = tieHit(1, "Tie", tieOpened, tieAt, false)
				if strings.Contains(r.URL.Path, "/pulls/") {
					body = tiePull(1, "Tie", tieOpened, tieAt, false)
				}
			default:
				body = `[]`
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		sink := &deadlineSink{&memSink{items: []worklist.WorkItem{closedAtTie()}}}
		err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: "http://gh.test", Client: &http.Client{Transport: rt, Timeout: 30 * time.Second}}, fakeVendor{token: "tok"}, sink)
		var stored bool
		for _, it := range sink.items {
			if it.GitHub.Number == 2 {
				stored = true
			}
		}
		if !stored {
			t.Fatalf("slow tie reads=%d; the unrelated hit was never stored: %v", slowReads, err)
		}
		if sink.items[0].OnRadar() {
			t.Fatal("an unresolved tie reopened the item")
		}
	})
}

// storeRefresh runs a full refresh against store whose PR search returns hit, and
// whose direct reads of o/r#1 answer issue and pull.
func storeRefresh(t *testing.T, store worklist.Store, hit, issue, pull string) {
	t.Helper()
	var reads int
	srv := fullRefreshServer(t, hit, issue, pull, &reads)
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(store, "owner")); err != nil {
		t.Fatal(err)
	}
}

// Hiding keeps an item's identity (its creation time is a GitHub fact, not a
// judgment), so a hidden predecessor is archived like any other, its conversation and
// hidden flag with it, and the replacement starts clean. (Reproduced in the PR #70
// review, through the real hide.)
func TestRunIngestHiddenPredecessorIsArchived(t *testing.T) {
	old := prItem(1, worklist.Message{ID: "p1", Role: worklist.RoleUser, Content: "notes for the original item"})
	old.GitHub.Title = "Original"
	old.Signals.OpenedAt = mustTime(tieOpened)
	old.GitHub.UpdatedAt = mustTime(tieAt)
	worklist.HideItem(&old, mustTime(tieLater))
	mem := worklist.NewMemoryStore()
	mem.Seed("owner", old)
	const creation = "2026-03-01T10:00:00Z"
	hit := tieHit(1, "Replacement PR", creation, creation, false)
	storeRefresh(t, mem, hit, hit, tiePull(1, "Replacement PR", creation, creation, false))
	rows, _ := mem.List(context.Background(), "owner")
	got, _, _ := mem.Get(context.Background(), "owner", old.ID)
	if len(rows) != 2 || got.GitHub.Title != "Replacement PR" || !got.OnRadar() || len(got.Thread) != 0 {
		t.Fatalf("rows=%d title=%q hidden=%t onRadar=%t thread=%+v", len(rows), got.GitHub.Title, got.IsHidden(), got.OnRadar(), got.Thread)
	}
	archived, ok, _ := mem.Get(context.Background(), "owner", worklist.ArchivedID(old))
	if !ok || !archived.IsHidden() || len(archived.Thread) != 1 {
		t.Fatalf("the hidden predecessor was not archived whole: ok=%v %+v", ok, archived)
	}
}

// A repository renamed onto a vacated path brings its own items, which may have been
// created before the ones that left: the open PR found there is the item now, not a
// stale write. (Reproduced in the PR #70 review.)
func TestRunIngestEarlierCreatedItemAtThePath(t *testing.T) {
	old := closedAtTie()
	old.GitHub.Merged = true
	old.GitHub.Title = "Original merged PR"
	mem := worklist.NewMemoryStore()
	mem.Seed("owner", old)
	const otherCreation = "2025-02-01T09:00:00Z"
	const freshUpdate = "2026-03-02T09:00:00Z"
	const otherTitle = "Open PR from existing repo now at o/r"
	hit := tieHit(1, otherTitle, otherCreation, freshUpdate, false)
	for range 2 {
		storeRefresh(t, mem, hit, hit, tiePull(1, otherTitle, otherCreation, freshUpdate, false))
	}
	got, _, _ := mem.Get(context.Background(), "owner", old.ID)
	if !got.OnRadar() || got.GitHub.Title != otherTitle {
		t.Fatalf("stored title=%q merged=%t onRadar=%t; want the open PR now at the path", got.GitHub.Title, got.GitHub.Merged, got.OnRadar())
	}
}

// A tie's direct read that finds the PR merged since records the merge, so a later
// search lagging it cannot reopen the item. (Reproduced in the PR #70 review.)
func TestRunIngestTieRecordsAConfirmedMerge(t *testing.T) {
	old := closedAtTie()
	mem := worklist.NewMemoryStore()
	mem.Seed("owner", old)
	const mergeAt = "2026-02-01T00:00:02Z"
	closed := strings.Replace(tieHit(1, "Merged", tieOpened, mergeAt, false), `"state":"open"`, `"state":"closed"`, 1)
	merged := strings.Replace(tiePull(1, "Merged", tieOpened, mergeAt, false), `"state":"open"`, `"state":"closed","merged_at":"`+mergeAt+`"`, 1)
	storeRefresh(t, mem, tieHit(1, "Open before first close", tieOpened, tieAt, false), closed, merged)
	got, _, _ := mem.Get(context.Background(), "owner", old.ID)
	if !got.GitHub.Merged || !got.GitHub.UpdatedAt.Equal(mustTime(mergeAt)) || got.OnRadar() {
		t.Fatalf("the confirmed merge was not recorded: merged=%v updated=%s onRadar=%v", got.GitHub.Merged, got.GitHub.UpdatedAt, got.OnRadar())
	}
	storeRefresh(t, mem, tieHit(1, "Open briefly between close and merge", tieOpened, tieLater, false), closed, merged)
	got, _, _ = mem.Get(context.Background(), "owner", old.ID)
	if got.OnRadar() || !got.GitHub.Merged {
		t.Fatalf("merged PR resurrected: onRadar=%t state=%s merged=%t title=%q", got.OnRadar(), got.GitHub.State, got.GitHub.Merged, got.GitHub.Title)
	}
}

// withIssueID gives a JSON object fixture GitHub's "id" field.
func withIssueID(raw string, id int64) string {
	return fmt.Sprintf(`{"id":%d,`, id) + strings.TrimPrefix(raw, "{")
}

// A one-item refresh refreshes only the GitHub item it was asked for: when another
// item occupies the path, it writes and ranks nothing, leaving a full refresh's
// searches to decide whether that item is the user's work. (Reproduced in the PR #70
// review.)
func TestRunIngestItemStopsAtAnotherItem(t *testing.T) {
	old := prItem(1)
	old.GitHub.IssueID = 101
	old.GitHub.Title = "PR the viewer authored"
	old.GitHub.Author = "me"
	old.Signals.OpenedAt = mustTime(tieOpened)
	old.Signals.Reasons = []worklist.Reason{worklist.ReasonAuthor}
	old.GitHub.UpdatedAt = mustTime(tieAt)
	mem := worklist.NewMemoryStore()
	mem.Seed("owner", old)
	const replacementTime = "2026-03-02T00:00:00Z"
	g := &itemGitHub{}
	srv := g.server(t, withIssueID(tieHit(1, "No relationship to the viewer", replacementTime, replacementTime, false), 202),
		withIssueID(tiePull(1, "No relationship to the viewer", replacementTime, replacementTime, false), 303), `[]`)
	ranker := &itemIDRanker{}
	runItemRefresh(t, srv, NewStoreSink(mem, "owner"), old.ID, ranker)
	got, _, _ := mem.Get(context.Background(), "owner", old.ID)
	if got.GitHub.IssueID != old.GitHub.IssueID || got.GitHub.Title != old.GitHub.Title {
		t.Fatalf("a one-item refresh of issue %d stored issue %d (%q)", old.GitHub.IssueID, got.GitHub.IssueID, got.GitHub.Title)
	}
	if len(ranker.ids) > 0 || g.touched("/timeline") {
		t.Fatalf("enriched or ranked another item: ranked %v", ranker.ids)
	}
}

// A draft of another item at the path is not an older copy of the stored PR, whatever
// the times say: it is recorded retired, displacing the stored PR from the radar.
// (Reproduced in the PR #70 review.)
func TestRunIngestAnotherItemsDraftDisplaces(t *testing.T) {
	old := prItem(1)
	old.GitHub.IssueID = 101
	old.GitHub.Title = "Previous repository"
	old.Signals.OpenedAt = mustTime(tieOpened)
	old.GitHub.UpdatedAt = mustTime("2026-03-02T00:00:00Z")
	mem := worklist.NewMemoryStore()
	mem.Seed("owner", old)
	var reads int
	const title = "Another contributor's draft in the renamed repository"
	hit := withIssueID(tieHit(1, title, tieOpened, tieAt, true), 202)
	srv := fullRefreshServer(t, hit, hit, withIssueID(tiePull(1, title, tieOpened, tieAt, true), 303), &reads)
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(mem, "owner")); err != nil {
		t.Fatal(err)
	}
	got, _, _ := mem.Get(ctx, "owner", old.ID)
	if got.OnRadar() || got.GitHub.IssueID != 202 || !got.GitHub.Draft {
		t.Fatalf("stored id=%d draft=%v onRadar=%v (%q); want the other item's draft, retired", got.GitHub.IssueID, got.GitHub.Draft, got.OnRadar(), got.GitHub.Title)
	}
	if arch, ok, _ := mem.Get(ctx, "owner", worklist.ArchivedID(old)); !ok || arch.OnRadar() {
		t.Fatalf("the displaced PR was not archived: ok=%v %+v", ok, arch)
	}
}

// A repository moved back onto its old path updates none of its items: the search and
// a direct read both name the original PR, unchanged since it was archived, and the
// full refresh brings it back with its conversation. (Reproduced in the PR #70
// review.)
func TestRunIngestUnchangedItemReturnsToItsPath(t *testing.T) {
	a := prItem(1, worklist.Message{ID: "a", Role: worklist.RoleUser, Content: "A conversation"})
	a.GitHub.IssueID = 101
	a.GitHub.Title = "A"
	a.Signals.OpenedAt = mustTime(tieOpened)
	a.GitHub.UpdatedAt = mustTime(tieAt)
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	refresh := func(id int64, title, created, updated string) {
		hit := withIssueID(tieHit(1, title, created, updated, false), id)
		storeRefresh(t, s, hit, hit, withIssueID(tiePull(1, title, created, updated, false), id+1000))
	}
	refresh(202, "B", tieEarlier, tieLater)
	ctx := context.Background()
	if prior, _, err := s.Get(ctx, "owner", a.ID); err != nil || prior.GitHub.IssueID != 202 {
		t.Fatalf("precondition: %v %v", prior.GitHub.IssueID, err)
	}
	refresh(101, "A", tieOpened, tieAt)
	got, _, err := s.Get(ctx, "owner", a.ID)
	if err != nil || got.GitHub.IssueID != 101 || len(got.Thread) != 1 || got.GitHub.AtPath {
		t.Fatalf("stored id=%d title=%q thread=%d atPath=%v (err=%v)", got.GitHub.IssueID, got.GitHub.Title, len(got.Thread), got.GitHub.AtPath, err)
	}
}

// returnFixture stores A (issue 101) at o/r#1, then has a full refresh put B (issue
// 202) there, archiving A. originallyDraft makes A another contributor's retired
// draft.
func returnFixture(t *testing.T, originallyDraft bool) (*worklist.MemoryStore, worklist.WorkItem) {
	t.Helper()
	a := prItem(1, worklist.Message{ID: "a", Role: worklist.RoleUser, Content: "A's original conversation"})
	a.GitHub.IssueID = 101
	a.GitHub.Title = "A"
	a.Signals.OpenedAt = mustTime(tieOpened)
	a.GitHub.UpdatedAt = mustTime(tieAt)
	if originallyDraft {
		a.GitHub.Author = "alice"
		a.GitHub.Draft = true
		a.Meta.CompletedAt = mustTime(tieAt)
	}
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	hitB := withIssueID(tieHit(1, "B", tieEarlier, tieLater, false), 202)
	storeRefresh(t, s, hitB, hitB, withIssueID(tiePull(1, "B", tieEarlier, tieLater, false), 1202))
	if got, _, _ := s.Get(context.Background(), "owner", a.ID); got.GitHub.IssueID != 202 {
		t.Fatal("B was not installed")
	}
	return s, a
}

// An archived item confirmed back at its path is written as the direct read shows it,
// never as the search hit did: merged or another contributor's draft stays off the
// radar, and an open one returns with the read's fields. (Reproduced in the PR #70
// review.)
func TestRunIngestReturnWritesTheDirectRead(t *testing.T) {
	for _, tc := range []struct {
		name          string
		merged, draft bool
	}{{"merged", true, false}, {"another contributor's draft", false, true}, {"open with newer metadata", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, a := returnFixture(t, false)
			hit := withIssueID(tieHit(1, "Stale ready search result", tieOpened, tieAt, false), 101)
			const liveTitle = "Current direct result"
			issue := withIssueID(tieHit(1, liveTitle, tieOpened, tieLater, tc.draft), 101)
			pull := withIssueID(tiePull(1, liveTitle, tieOpened, tieLater, tc.draft), 1101)
			if tc.merged {
				issue = strings.Replace(issue, `"state":"open"`, `"state":"closed"`, 1)
				pull = strings.Replace(pull, `"state":"open"`, `"state":"closed","merged_at":"`+tieLater+`"`, 1)
			}
			storeRefresh(t, s, hit, issue, pull)
			got, _, _ := s.Get(context.Background(), "owner", a.ID)
			if got.GitHub.IssueID != 101 || got.OnRadar() != (!tc.merged && !tc.draft) || got.GitHub.Title != liveTitle ||
				!got.GitHub.UpdatedAt.Equal(mustTime(tieLater)) || len(got.Thread) != 1 {
				t.Fatalf("stored id=%d onRadar=%v title=%q merged=%t draft=%t updated=%s thread=%d", got.GitHub.IssueID, got.OnRadar(), got.GitHub.Title, got.GitHub.Merged, got.GitHub.Draft, got.GitHub.UpdatedAt, len(got.Thread))
			}
		})
	}
}

// A later update time on a search hit of an archived item proves activity, not that it
// holds its old path again: the direct read still serves the current item, which
// stays. (Reproduced in the PR #70 review.)
func TestRunIngestLaterActivityIsNotPathProof(t *testing.T) {
	s, a := returnFixture(t, false)
	hit := withIssueID(tieHit(1, "Stale path for A", tieOpened, "2026-03-01T10:00:00Z", false), 101)
	current := withIssueID(tieHit(1, "B", tieEarlier, tieLater, false), 202)
	storeRefresh(t, s, hit, current, withIssueID(tiePull(1, "B", tieEarlier, tieLater, false), 1202))
	if got, _, _ := s.Get(context.Background(), "owner", a.ID); got.GitHub.IssueID != 202 {
		t.Fatalf("issue 202 at the path was replaced by archived issue %d (%q)", got.GitHub.IssueID, got.GitHub.Title)
	}
}

// A draft observation of an archived item is settled the same way: confirmed at its
// path, it displaces the current item, retired. (Reproduced in the PR #70 review.)
func TestRunIngestReturningDraftDisplaces(t *testing.T) {
	s, a := returnFixture(t, true)
	hit := withIssueID(tieHit(1, "A, still another contributor's draft", tieOpened, tieAt, true), 101)
	storeRefresh(t, s, hit, hit, withIssueID(tiePull(1, "A, still another contributor's draft", tieOpened, tieAt, true), 1101))
	got, _, _ := s.Get(context.Background(), "owner", a.ID)
	if got.OnRadar() || got.GitHub.IssueID != 101 || len(got.Thread) != 1 {
		t.Fatalf("stored id=%d onRadar=%t title=%q thread=%d; want A's draft, retired, with its conversation", got.GitHub.IssueID, got.OnRadar(), got.GitHub.Title, len(got.Thread))
	}
}

// getItem reads id from the owner's store.
func getItem(s *worklist.MemoryStore, id string) worklist.WorkItem {
	it, _, _ := s.Get(context.Background(), "owner", id)
	return it
}

// A direct read proving an archived item is back at its path is reconciled with that
// item's history: an open answer older than its recorded merge brings it back merged
// and retired, never reopened. (Reproduced in the PR #70 review.)
func TestRunIngestArchivedMergeStaysFinal(t *testing.T) {
	a := closedAtTie()
	a.GitHub.IssueID = 101
	a.GitHub.Merged = true
	a.GitHub.Title = "A was merged"
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	b := withIssueID(tieHit(1, "B", tieEarlier, tieLater, false), 202)
	storeRefresh(t, s, b, b, withIssueID(tiePull(1, "B", tieEarlier, tieLater, false), 1202))
	if cur, arch := getItem(s, a.ID), getItem(s, worklist.ArchivedID(a)); cur.GitHub.IssueID != 202 || !arch.GitHub.Merged {
		t.Fatalf("bad precondition: cur=%+v arch=%+v", cur.GitHub, arch.GitHub)
	}
	old := withIssueID(tieHit(1, "Old A", tieOpened, tieEarlier, false), 101)
	storeRefresh(t, s, old, old, withIssueID(tiePull(1, "Old A", tieOpened, tieEarlier, false), 1101))
	if cur := getItem(s, a.ID); cur.GitHub.IssueID != 101 || cur.OnRadar() || !cur.GitHub.Merged {
		t.Fatalf("id=%d updated=%s merged=%t onRadar=%t; want A back, merged, retired", cur.GitHub.IssueID, cur.GitHub.UpdatedAt, cur.GitHub.Merged, cur.OnRadar())
	}
}

// A direct read that names the current item, not the archived one a lagging search
// showed, still counts: a newer merge it shows retires the current item. (Reproduced
// in the PR #70 review.)
func TestRunIngestReadOfTheCurrentItemIsKept(t *testing.T) {
	s, a := returnFixture(t, false)
	staleHit := withIssueID(tieHit(1, "A from search", tieOpened, tieAt, false), 101)
	const closedAt = "2026-03-05T00:00:00Z"
	merge := func(s string) string {
		return strings.Replace(s, `"state":"open"`, `"state":"closed","merged_at":"`+closedAt+`"`, 1)
	}
	storeRefresh(t, s, staleHit, merge(withIssueID(tieHit(1, "B now merged", tieEarlier, closedAt, false), 202)),
		merge(withIssueID(tiePull(1, "B now merged", tieEarlier, closedAt, false), 1202)))
	if cur := getItem(s, a.ID); cur.GitHub.IssueID != 202 || cur.OnRadar() || !cur.GitHub.Merged {
		t.Fatalf("id=%d merged=%t onRadar=%t; want B, merged, retired", cur.GitHub.IssueID, cur.GitHub.Merged, cur.OnRadar())
	}
}

// redirectServer serves o/r as renamed to o/new (o/r redirects to it), where issue 1
// is A (101). The full refresh's review search still shows A under its old path, the
// PR search under the new one.
func redirectServer(t *testing.T) *httptest.Server {
	t.Helper()
	asNew := func(raw string) string { return strings.ReplaceAll(raw, "o/r", "o/new") }
	oldHit := withIssueID(tieHit(1, "A", tieOpened, tieAt, false), 101)
	newHit, newPull := asNew(oldHit), asNew(withIssueID(tiePull(1, "A", tieOpened, tieAt, false), 1101))
	srv := httptest.NewServer(githubtest.OnePull(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, oldHit)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, newHit)
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, `{"total_count":0,"items":[]}`)
		case r.URL.Path == "/repos/o/r":
			http.Redirect(w, r, "/repositories/7", http.StatusMovedPermanently)
		case r.URL.Path == "/repositories/7" || r.URL.Path == "/repos/o/new":
			fmt.Fprint(w, `{"id":7,"full_name":"o/new","private":false}`)
		case r.URL.Path == "/repos/o/new/issues/1":
			fmt.Fprint(w, newHit)
		case r.URL.Path == "/repos/o/new/pulls/1":
			fmt.Fprint(w, newPull)
		default:
			fmt.Fprint(w, `[]`)
		}
	})))
	t.Cleanup(srv.Close)
	return srv
}

// A path that redirects (the repository was renamed) is not the archived item's return
// to its old path: nothing is restored under the old name, so the item is on the radar
// once, under the canonical one. (Reproduced in the PR #70 review.)
func TestRunIngestRedirectIsNotAReturn(t *testing.T) {
	s, _ := returnFixture(t, false)
	srv := redirectServer(t)
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	items, err := s.List(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	// Every row on the radar, not only the returning item's: the displaced item at
	// the old path is retired too, since the path's only evidence of use was the
	// redirected hit. (Reproduced in the PR #70 review.)
	var active []string
	for _, it := range items {
		if it.OnRadar() {
			active = append(active, fmt.Sprintf("%s (%d)", it.ID, it.GitHub.IssueID))
		}
	}
	if len(active) != 1 || active[0] != "github:o/new#1 (101)" {
		t.Fatalf("o/r redirects to o/new, where issue 101 is; rows on the radar: %v", active)
	}
}

// A one-item refresh of an item whose path now redirects writes nothing under the old
// name: the item lives under another ID, which a full refresh finds.
func TestRunIngestItemStopsAtARedirect(t *testing.T) {
	a := prItem(1)
	a.GitHub.IssueID, a.GitHub.Title = 101, "A, before the rename"
	a.Signals.OpenedAt = mustTime(tieOpened)
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	srv := redirectServer(t)
	runItemRefresh(t, srv, NewStoreSink(s, "owner"), a.ID, nil)
	if got := getItem(s, a.ID); got.GitHub.Title != "A, before the rename" || got.GitHub.Repo != "o/r" {
		t.Fatalf("wrote under the old name: %+v", got.GitHub)
	}
}

// An archived version restored because it is newer than the direct read is retired by
// its own state: another contributor's draft stays off the radar. (Reproduced in the
// PR #70 review.)
func TestRunIngestReturningArchivedDraftStaysOff(t *testing.T) {
	s, a := returnFixture(t, true)
	hit := withIssueID(tieHit(1, "A as draft", tieOpened, tieAt, true), 101)
	issue := withIssueID(tieHit(1, "Slightly older A, still a draft", tieOpened, tieEarlier, true), 101)
	storeRefresh(t, s, hit, issue, withIssueID(tiePull(1, "Slightly older A, still a draft", tieOpened, tieEarlier, true), 1101))
	if got := getItem(s, a.ID); got.GitHub.IssueID != 101 || got.OnRadar() || !got.GitHub.Draft {
		t.Fatalf("id=%d author=%q draft=%v onRadar=%v; want alice's draft, retired", got.GitHub.IssueID, got.GitHub.Author, got.GitHub.Draft, got.OnRadar())
	}
}

// A newer merge a direct read shows for the item at the path is recorded even when
// that item was already retired as closed, so a lagging open hit cannot reopen it.
// (Reproduced in the PR #70 review.)
func TestRunIngestMergeAfterTheOccupantWasRetired(t *testing.T) {
	s, a := returnFixture(t, false)
	const t0, t1, t2 = "2026-03-01T10:00:00Z", "2026-03-01T10:00:01Z", "2026-03-01T10:00:02Z"
	closed := func(s string) string { return strings.Replace(s, `"state":"open"`, `"state":"closed"`, 1) }
	runItemRefresh(t, (&itemGitHub{}).server(t, closed(withIssueID(tieHit(1, "B initially closed", tieEarlier, t0, false), 202)),
		closed(withIssueID(tiePull(1, "B initially closed", tieEarlier, t0, false), 1202)), `[]`), NewStoreSink(s, "owner"), a.ID, nil)
	if b := getItem(s, a.ID); b.GitHub.IssueID != 202 || b.OnRadar() || b.GitHub.Merged {
		t.Fatal("bad precondition: B was not retired as closed-but-unmerged")
	}
	retiredAt := getItem(s, a.ID).Meta.CompletedAt
	mergedIssue := closed(withIssueID(tieHit(1, "Merged B", tieEarlier, t2, false), 202))
	mergedPull := strings.Replace(withIssueID(tiePull(1, "Merged B", tieEarlier, t2, false), 1202), `"state":"open"`, `"state":"closed","merged_at":"`+t2+`"`, 1)
	storeRefresh(t, s, withIssueID(tieHit(1, "Stale A", tieOpened, tieAt, false), 101), mergedIssue, mergedPull)
	if b := getItem(s, a.ID); !b.GitHub.Merged || !b.Meta.CompletedAt.Equal(retiredAt) {
		t.Fatalf("merged=%t completed=%s; want the merge recorded, the retirement time kept (%s)", b.GitHub.Merged, b.Meta.CompletedAt, retiredAt)
	}
	storeRefresh(t, s, withIssueID(tieHit(1, "B briefly open", tieEarlier, t1, false), 202), mergedIssue, mergedPull)
	if b := getItem(s, a.ID); b.OnRadar() || !b.GitHub.Merged {
		t.Fatalf("a lagging hit undid the recorded merge: onRadar=%v state=%q", b.OnRadar(), b.GitHub.State)
	}
}

// A restored item's review request is decided from current evidence (the search's
// membership, the pull's requested reviewers), never from the archived snapshot that
// supplies its other fields; only a partial review search keeps the archived request,
// as a refresh carries any. (Reproduced in the PR #70 review.)
func TestReturningReviewMembership(t *testing.T) {
	arch := prItem(1)
	arch.GitHub.IssueID, arch.GitHub.Author = 101, "alice"
	arch.GitHub.UpdatedAt = mustTime(tieAt)
	arch.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested}
	arch.Signals.ReviewRequestedBy = "bob"
	arch.Meta.CompletedAt = mustTime(tieAt)
	read := prItem(1)
	read.GitHub.IssueID, read.GitHub.Author = 101, "alice"
	read.GitHub.UpdatedAt = mustTime(tieEarlier) // older: the archive's fields are written
	read.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved}
	obs := read
	for _, tc := range []struct {
		name            string
		obsRequested    bool
		reviewsComplete bool
		want            bool
	}{
		{"complete search, no request now", false, true, false},
		{"the search shows a request", true, true, true},
		{"partial search: the archived request is carried", false, false, true},
	} {
		o := obs
		if tc.obsRequested {
			o.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested}
		}
		got, _ := returning(read, arch, o, false, false, "me", tc.reviewsComplete, time.Now())
		if has := slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested); has != tc.want || (!has && got.Signals.ReviewRequestedBy != "") {
			t.Errorf("%s: reasons %v requester %q; want requested=%v", tc.name, got.Signals.Reasons, got.Signals.ReviewRequestedBy, tc.want)
		}
		if !got.GitHub.AtPath || !got.OnRadar() {
			t.Errorf("%s: atPath=%v onRadar=%v; want an open item back at its path", tc.name, got.GitHub.AtPath, got.OnRadar())
		}
	}
}

// archivedByB stores A (issue 101, with reasons) at o/r#1, then has a full refresh
// put B (issue 202) there, archiving A.
func archivedByB(t *testing.T, reasons ...worklist.Reason) (*worklist.MemoryStore, worklist.WorkItem) {
	t.Helper()
	a := prItem(1)
	a.GitHub.IssueID = 101
	a.GitHub.Title = "Newer archived title"
	a.GitHub.Author = "alice"
	a.GitHub.UpdatedAt = mustTime(tieAt)
	a.Signals.OpenedAt = mustTime(tieOpened)
	a.Signals.Reasons = reasons
	if slices.Contains(reasons, worklist.ReasonReviewRequested) {
		a.Signals.ReviewRequestedBy = "bob"
	}
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	hitB := withIssueID(tieHit(1, "B now at path", tieEarlier, tieLater, false), 202)
	storeRefresh(t, s, hitB, hitB, withIssueID(tiePull(1, "B now at path", tieEarlier, tieLater, false), 1202))
	if cur, arch := getItem(s, a.ID), getItem(s, worklist.ArchivedID(a)); cur.GitHub.IssueID != 202 || arch.GitHub.IssueID != 101 {
		t.Fatal("bad precondition: A not archived by B")
	}
	return s, a
}

// A returned item's request kept from its archive after a partial review search is
// carried, not a fresh hit: a whole timeline showing it withdrawn drops it, and no
// team request is attributed to the user on it. (Reproduced in the PR #70 review.)
func TestRunIngestReturnedRequestIsCarried(t *testing.T) {
	const personal = `{"event":"review_requested","created_at":"2026-02-01T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}`
	const removed = `{"event":"review_request_removed","created_at":"2026-02-02T00:00:00Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}}`
	const team = `{"event":"review_requested","created_at":"2026-02-02T01:00:00Z","requested_team":{"slug":"unconfirmed"},"actor":{"login":"carol"}}`
	for _, tc := range []struct {
		name, timeline string
		wantNoRequest  bool
	}{{"complete timeline removed personal request", "[" + personal + "," + removed + "]", true}, {"no search or stored proof of team membership", "[" + personal + "," + removed + "," + team + "]", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, a := archivedByB(t, worklist.ReasonReviewRequested)
			const now = "2026-02-03T00:00:00Z"
			hit := withIssueID(tieHit(1, "A returned", tieOpened, now, false), 101)
			pull := withIssueID(tiePull(1, "A returned", tieOpened, now, false), 1101)
			pull = strings.Replace(pull, `"number":1`, `"requested_reviewers":[],"number":1`, 1)
			var reads int
			base := fullRefreshServer(t, hit, hit, pull, &reads)
			var readTimeline atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/search/issues" && strings.Contains(r.URL.Query().Get("q"), "review-requested:@me"):
					fmt.Fprint(w, `{"total_count":0,"items":[],"incomplete_results":true}`)
				case r.URL.Path == "/repos/o/r/issues/1/timeline":
					readTimeline.Store(true)
					fmt.Fprint(w, tc.timeline)
				default:
					base.Config.Handler.ServeHTTP(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
				t.Fatal(err)
			}
			got := getItem(s, a.ID)
			if !readTimeline.Load() || got.GitHub.IssueID != 101 || !got.OnRadar() {
				t.Fatal("return or timeline was not exercised")
			}
			if (tc.wantNoRequest && slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested)) || got.Signals.TeamConfirmed != nil {
				t.Errorf("archived-only request after complete timeline: reasons=%v requester=%q team=%+v", got.Signals.Reasons, got.Signals.ReviewRequestedBy, got.Signals.TeamConfirmed)
			}
		})
	}
}

// What the payload proves of the user's relationship (an assignment) comes from the
// snapshot that wins the comparison, with its title and time. (Reproduced in the PR
// #70 review.)
func TestRunIngestAssignmentFollowsTheWinningSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name              string
		assignedInArchive bool
	}{{"newer assignment", true}, {"newer unassignment", false}} {
		t.Run(tc.name, func(t *testing.T) {
			add := func(raw string, assignee bool) string {
				if !assignee {
					return raw
				}
				return strings.Replace(raw, `"number":1`, `"number":1,"assignees":[{"login":"me"}]`, 1)
			}
			reason := worklist.ReasonInvolved
			if tc.assignedInArchive {
				reason = worklist.ReasonAssignee
			}
			s, a := archivedByB(t, reason)
			hit := withIssueID(add(tieHit(1, "Newer archived title", tieOpened, tieAt, false), tc.assignedInArchive), 101)
			issue := withIssueID(add(tieHit(1, "Stale direct title", tieOpened, tieEarlier, false), !tc.assignedInArchive), 101)
			pull := withIssueID(add(tiePull(1, "Stale direct title", tieOpened, tieEarlier, false), !tc.assignedInArchive), 1101)
			storeRefresh(t, s, hit, issue, pull)
			got := getItem(s, a.ID)
			if got.GitHub.Title != a.GitHub.Title {
				t.Fatal("archive did not win the timestamp comparison")
			}
			if slices.Contains(got.Signals.Reasons, worklist.ReasonAssignee) != tc.assignedInArchive {
				t.Fatalf("restored title/update time from newer snapshot but reasons=%v; newer assignment to viewer=%v", got.Signals.Reasons, tc.assignedInArchive)
			}
		})
	}
}

// A repository rename the public-only gate confirmed retires the item displaced at
// its former name even when an unrelated search was partial: that is proof, not an
// absence. (Reproduced in the PR #70 review.)
func TestRunIngestRedirectRetiresDuringAPartialFetch(t *testing.T) {
	s, _ := returnFixture(t, false)
	base := redirectServer(t)
	var partial, renamed atomic.Bool
	// Only the *unrelated issue search* is partial. Both PR searches and the canonical
	// repository lookup still succeed.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search/issues" && strings.Contains(r.URL.Query().Get("q"), "is:issue") {
			partial.Store(true)
			fmt.Fprint(w, `{"total_count":0,"items":[],"incomplete_results":true}`)
			return
		}
		if r.URL.Path == "/repos/o/r" {
			renamed.Store(true)
		}
		base.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	if !partial.Load() || !renamed.Load() {
		t.Fatal("the partial search or the rename lookup was not exercised")
	}
	old, newItem := getItem(s, "github:o/r#1"), getItem(s, "github:o/new#1")
	if !newItem.OnRadar() || newItem.GitHub.IssueID != 101 {
		t.Fatal("actual target not materialized")
	}
	if old.OnRadar() {
		t.Fatalf("known alias is still an active item for displaced ID %d, alongside the verified canonical PR %d", old.GitHub.IssueID, newItem.GitHub.IssueID)
	}
}

// An on-radar row and a hidden but open row are both retired by a full refresh
// when the repository has moved. Exercise the same redirect fixture as the PR tests,
// with a user hide before the full refresh.
func TestRunIngestRedirectRetiresAHiddenDisplacedItem(t *testing.T) {
	s, _ := returnFixture(t, false)
	ctx := context.Background()
	err := s.Update(ctx, "owner", func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for i := range current {
			if current[i].ID == "github:o/r#1" && current[i].GitHub.IssueID == 202 {
				worklist.HideItem(&current[i], mustTime(tieLater))
				return current[i : i+1], nil
			}
		}
		return nil, fmt.Errorf("fixture has no displaced PR")
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := redirectServer(t)
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	old := getItem(s, "github:o/r#1")
	if !old.IsHidden() || old.InHiddenList() || old.Meta.CompletedAt.IsZero() {
		t.Fatalf("confirmed redirect after a complete fetch left the old row: hidden=%v still in hidden list=%v retired=%v", old.IsHidden(), old.InHiddenList(), !old.Meta.CompletedAt.IsZero())
	}
	if worklist.UnhideItem(&old) && old.OnRadar() {
		t.Fatal("Unhide brings back the known-displaced row")
	}
}

// A fresh review-search hit is still known to refer to only the earlier team
// while its exact request is outstanding; a newer team must not broaden that confirmation.
func TestRunIngestReturnKeepsItsTeamConfirmation(t *testing.T) {
	a := prItem(1)
	a.GitHub.IssueID = 101
	a.GitHub.Author = "alice"
	a.GitHub.Title = "A"
	a.GitHub.UpdatedAt = mustTime(tieAt)
	a.Signals.OpenedAt = mustTime(tieOpened)
	a.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested}
	a.Signals.ReviewRequestedBy = "bob"
	a.Signals.TeamConfirmed = worklist.NewTeamConfirmation([]worklist.ConfirmedRequest{{Team: "reviewers", At: mustTime(tieAt)}})
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	b := withIssueID(tieHit(1, "B", tieEarlier, tieLater, false), 202)
	storeRefresh(t, s, b, b, withIssueID(tiePull(1, "B", tieEarlier, tieLater, false), 1202))
	const after = "2026-03-01T10:00:00Z"
	hit := withIssueID(tieHit(1, "A returned", tieOpened, after, false), 101)
	issue := hit
	pull := withIssueID(tiePull(1, "A returned", tieOpened, after, false), 1101)
	var reads int
	base := fullRefreshServer(t, hit, issue, pull, &reads)
	timeline := fmt.Sprintf(`[{"event":"review_requested","created_at":%q,"requested_team":{"slug":"reviewers"},"actor":{"login":"bob"}},{"event":"review_requested","created_at":%q,"requested_team":{"slug":"other-team"},"actor":{"login":"carol"}}]`, tieAt, tieLater)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search/issues" && strings.Contains(r.URL.Query().Get("q"), "review-requested:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, hit)
		case r.URL.Path == "/repos/o/r/issues/1/timeline":
			fmt.Fprint(w, timeline)
		default:
			base.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, a.ID)
	if got.GitHub.IssueID != 101 || !got.OnRadar() {
		t.Fatal("A failed to return")
	}
	c := got.Signals.TeamConfirmed
	if c == nil || len(c.Requests) != 1 || c.Requests[0].Team != "reviewers" || got.Signals.ReviewRequestedBy != "bob" {
		t.Fatalf("the original team request is unchanged: confirmations=%+v requester=%q; want only reviewers and bob", c, got.Signals.ReviewRequestedBy)
	}
}

// A direct read after an ordinary same-second closure is not itself a hit of
// review-requested:@me. Only an observed hit proves any requested team covers the viewer.
func TestRunIngestTiedReopenIsNoReviewSearchHit(t *testing.T) {
	old := closedAtTie()
	old.GitHub.IssueID = 101
	s := worklist.NewMemoryStore()
	s.Seed("owner", old)
	hit := withIssueID(tieHit(1, "A tied-open hit", tieOpened, tieAt, false), 101)
	pull := withIssueID(tiePull(1, "A now open", tieOpened, tieLater, false), 1101)
	pull = strings.Replace(pull, `"number":1`, `"requested_reviewers":[{"login":"me"}],"number":1`, 1)
	var reads int
	base := fullRefreshServer(t, hit, hit, pull, &reads)
	timeline := `[{"event":"review_requested","created_at":"2026-02-01T00:00:01Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},{"event":"review_request_removed","created_at":"2026-02-01T00:00:02Z","requested_reviewer":{"login":"me"},"actor":{"login":"bob"}},{"event":"review_requested","created_at":"2026-02-01T00:00:03Z","requested_team":{"slug":"other-team"},"actor":{"login":"carol"}}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/issues/1/timeline" {
			fmt.Fprint(w, timeline)
			return
		}
		base.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, old.ID)
	if !got.OnRadar() {
		t.Fatal("setup failed: direct read confirmed the reopen")
	}
	if got.Signals.TeamConfirmed != nil {
		t.Fatalf("complete review search returned no matches and only the direct read named the viewer; confirmed team=%+v requester=%q", got.Signals.TeamConfirmed, got.Signals.ReviewRequestedBy)
	}
}

// The two searches are separate snapshots. Only the old PR (101) appeared in
// the review search. The newer replacement at the same path (202) is on the
// radar for its assignment, not a request for a review.
func TestRunIngestReviewMembershipStaysWithItsIssue(t *testing.T) {
	a := withIssueID(tieHit(1, "Old A", tieOpened, tieAt, false), 101)
	b := withIssueID(tieHit(1, "Current B", tieEarlier, tieLater, false), 202)
	b = strings.Replace(b, `"number":1`, `"number":1,"assignees":[{"login":"me"}]`, 1)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, a)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, b)
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, `{"total_count":0,"items":[]}`)
		case r.URL.Path == "/repos/o/r/issues/1":
			fmt.Fprint(w, b)
		case r.URL.Path == "/repos/o/r/pulls/1":
			fmt.Fprint(w, withIssueID(tiePull(1, "Current B", tieEarlier, tieLater, false), 1202))
		case r.URL.Path == "/repos/o/r/issues/1/timeline":
			fmt.Fprint(w, `[{"event":"review_requested","created_at":"2026-02-01T00:00:00Z","requested_team":{"slug":"unconfirmed"},"actor":{"login":"carol"}}]`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	s := worklist.NewMemoryStore()
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, "github:o/r#1")
	if got.GitHub.IssueID != 202 || !got.OnRadar() {
		t.Fatal("B was not materialized")
	}
	if slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) || got.Signals.TeamConfirmed != nil {
		t.Fatalf("only issue 101 matched review-requested:@me; issue 202 has reasons=%v requester=%q team=%+v", got.Signals.Reasons, got.Signals.ReviewRequestedBy, got.Signals.TeamConfirmed)
	}
}

// The same immutable PR can also be present under both paths during a rename.
func TestRunIngestReviewMembershipFollowsARename(t *testing.T) {
	s, _ := returnFixture(t, false)
	srv := redirectServer(t)
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, "github:o/new#1")
	if !got.OnRadar() || got.GitHub.IssueID != 101 {
		t.Fatal("canonical PR was not materialized")
	}
	if !slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) {
		t.Fatalf("the review search actually returned immutable issue 101 under its old name; canonical issue %d reasons=%v", got.GitHub.IssueID, got.Signals.Reasons)
	}
}

// Same two independent search snapshots as TestRunIngestReviewMembershipStaysWithItsIssue,
// except that the issue which no longer owns the path was updated more recently.
func TestRunIngestTwoIssuesAtOnePathAreSettledByARead(t *testing.T) {
	a := withIssueID(tieHit(1, "Old A no longer at this path", tieOpened, tieLater, false), 101)
	b := withIssueID(tieHit(1, "Current B", tieEarlier, tieAt, false), 202)
	b = strings.Replace(b, `"number":1`, `"number":1,"assignees":[{"login":"me"}]`, 1)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, a)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprintf(w, `{"total_count":1,"items":[%s]}`, b)
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, `{"total_count":0,"items":[]}`)
		case r.URL.Path == "/repos/o/r/issues/1":
			fmt.Fprint(w, b)
		case r.URL.Path == "/repos/o/r/pulls/1":
			fmt.Fprint(w, withIssueID(tiePull(1, "Current B", tieEarlier, tieAt, false), 1202))
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	s := worklist.NewMemoryStore()
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, "github:o/r#1")
	if !got.OnRadar() || got.GitHub.IssueID != 202 || !slices.Contains(got.Signals.Reasons, worklist.ReasonAssignee) {
		t.Fatalf("actual PR at the path is assigned issue 202; refreshed row is id=%d title=%q reasons=%v", got.GitHub.IssueID, got.GitHub.Title, got.Signals.Reasons)
	}
}

// An ordinary rename, with no older displaced issue archived under the original
// path. The original implementation's rename test pre-seeds that special history.
func TestRunIngestRenameKeepsOneRow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hidden bool
	}{{"empty radar", false}, {"old path was hidden", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s := worklist.NewMemoryStore()
			if tc.hidden {
				a := prItem(1, worklist.Message{ID: "q", Role: worklist.RoleUser, Content: "notes on the original PR"})
				a.GitHub.IssueID = 101
				a.GitHub.Author = "alice"
				a.GitHub.Title = "A"
				a.Signals.OpenedAt = mustTime(tieOpened)
				a.GitHub.UpdatedAt = mustTime(tieAt)
				worklist.HideItem(&a, mustTime(tieLater))
				s.Seed("owner", a)
			}
			srv := redirectServer(t)
			ctx := context.Background()
			if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
				t.Fatal(err)
			}
			rows, err := s.List(ctx, "owner")
			if err != nil {
				t.Fatal(err)
			}
			var active []string
			for _, it := range rows {
				if it.OnRadar() && it.GitHub.IssueID == 101 {
					active = append(active, it.ID)
				}
			}
			if tc.hidden {
				if len(active) != 0 {
					t.Errorf("the viewer hid immutable issue 101 before its repo rename; it resurfaced under %v", active)
				}
				return
			}
			if len(active) != 1 || active[0] != "github:o/new#1" {
				t.Fatalf("a single PR with immutable ID 101 produced active rows %v", active)
			}
		})
	}
}

// Fixtures for moves: a hit for issue id at repo#n, a search answer, and a full
// refresh against local stubs (aliases maps a repository to its canonical name, ""
// for a 404; direct serves fixed bodies by path).
func moveHit(id int64, repo string, n int, title, updated string) string {
	return strings.ReplaceAll(withIssueID(tieHit(n, title, tieOpened, updated, false), id), "o/r", repo)
}
func moveSearch(hits []string) string {
	return fmt.Sprintf(`{"total_count":%d,"items":[%s]}`, len(hits), strings.Join(hits, ","))
}

// All repository/issue responses are local fixtures. aliases maps an observed repo
// to its canonical address; an empty canonical address means GitHub returns 404.
func runMoveRefresh(t *testing.T, s *worklist.MemoryStore, involves, reviews []string, aliases map[string]string, direct map[string]string) {
	t.Helper()
	// Unless direct says otherwise, a read of a path answers what the searches showed
	// there (the issue, and the pull for a pull request): GitHub serves the item a
	// search found at its path.
	served := map[string]string{}
	for _, raw := range append(slices.Clone(involves), reviews...) {
		var hit map[string]any
		if json.Unmarshal([]byte(raw), &hit) != nil {
			continue
		}
		repo := strings.TrimPrefix(fmt.Sprint(hit["repository_url"]), "https://api.github.com/repos/")
		n := int(hit["number"].(float64))
		issue := fmt.Sprintf("/repos/%s/issues/%d", repo, n)
		served[issue] = raw
		if _, pr := hit["pull_request"]; pr {
			hit["id"] = hit["id"].(float64) + 1000 // a pull's own id is another number
			delete(hit, "pull_request")
			hit["head"] = map[string]any{"sha": "sha1"}
			hit["base"] = map[string]any{"repo": map[string]any{"full_name": repo}}
			pull, _ := json.Marshal(hit)
			served[fmt.Sprintf("/repos/%s/pulls/%d", repo, n)] = string(pull)
		}
	}
	for path, body := range direct {
		served[path] = body
	}
	direct = served
	srv := httptest.NewServer(githubtest.OnePull(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		p := r.URL.Path
		switch {
		case p == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case p == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, moveSearch(reviews))
		case p == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprint(w, moveSearch(involves))
		case p == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		case direct[p] != "":
			fmt.Fprint(w, direct[p])
		case strings.HasPrefix(p, "/repos/") && strings.Count(p, "/") == 3:
			repo := strings.TrimPrefix(p, "/repos/")
			canon, override := aliases[repo]
			if !override {
				canon = repo
			}
			if canon == "" {
				http.NotFound(w, r)
				return
			}
			if canon != repo {
				http.Redirect(w, r, "/repos/"+canon, 301)
				return
			}
			fmt.Fprintf(w, `{"full_name":%q,"private":false}`, canon)
		default:
			fmt.Fprint(w, `[]`)
		}
	})))
	t.Cleanup(srv.Close)
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
}
func seedMoved(t *testing.T, hidden, merged bool) (*worklist.MemoryStore, worklist.WorkItem) {
	t.Helper()
	a := prItem(1, worklist.Message{ID: "q", Role: worklist.RoleUser, Content: "Conversation belonging to A"})
	a.GitHub.IssueID = 101
	a.GitHub.Author = "alice"
	a.GitHub.Title = "A"
	a.Signals.OpenedAt = mustTime(tieOpened)
	a.GitHub.UpdatedAt = mustTime(tieAt)
	if hidden {
		worklist.HideItem(&a, mustTime(tieLater))
	}
	if merged {
		a.GitHub.State = "closed"
		a.GitHub.Merged = true
		a.Meta.CompletedAt = mustTime(tieLater)
	}
	s := worklist.NewMemoryStore()
	s.Seed("owner", a)
	return s, a
}

func TestRunIngestRenameAndBackKeepsTheConversation(t *testing.T) {
	s, a := seedMoved(t, true, false)
	old := moveHit(101, "o/r", 1, "A", tieAt)
	newerPath := moveHit(101, "o/new", 1, "A", tieAt)
	runMoveRefresh(t, s, []string{newerPath}, []string{old}, map[string]string{"o/r": "o/new"}, nil)
	f := getItem(s, "github:o/new#1")
	if !f.IsHidden() || len(f.Thread) != 1 {
		t.Fatal("first rename did not move the owner state")
	}
	runMoveRefresh(t, s, []string{old}, []string{newerPath}, map[string]string{"o/new": "o/r"}, nil)
	got := getItem(s, a.ID)
	if !got.IsHidden() || len(got.Thread) != 1 {
		t.Fatalf("after A returned to its original path: current id=%d hidden=%t onRadar=%t thread=%d", got.GitHub.IssueID, got.IsHidden(), got.OnRadar(), len(got.Thread))
	}
}
func TestRunIngestMoveAndPathReuseInOneRefresh(t *testing.T) {
	s, _ := seedMoved(t, true, false)
	a := moveHit(101, "o/new", 1, "A renamed", tieAt)
	b := moveHit(202, "o/r", 1, "B now at old path", tieLater)
	runMoveRefresh(t, s, []string{a, b}, nil, nil, nil)
	got := getItem(s, "github:o/new#1")
	repl := getItem(s, "github:o/r#1")
	if got.GitHub.IssueID != 101 || repl.GitHub.IssueID != 202 {
		t.Fatal("search did not discover both items")
	}
	if !got.IsHidden() || len(got.Thread) != 1 {
		t.Fatalf("replacement is correctly stored but renamed A is hidden=%v onRadar=%v thread=%d; the owner's state did not follow A", got.IsHidden(), got.OnRadar(), len(got.Thread))
	}
}
func TestRunIngestMovedMergeStaysFinal(t *testing.T) {
	s, _ := seedMoved(t, false, true)
	hit := moveHit(101, "o/new", 1, "Old open version", tieEarlier)
	runMoveRefresh(t, s, []string{hit}, nil, nil, nil)
	got := getItem(s, "github:o/new#1")
	if got.GitHub.IssueID == 101 && (got.OnRadar() || !got.GitHub.Merged) {
		t.Fatalf("recorded merge under old name at %s; same id under new name has onRadar=%v merged=%v updated=%s", tieAt, got.OnRadar(), got.GitHub.Merged, got.GitHub.UpdatedAt)
	}
}
func TestRunIngestPublicCopySurvivesADefunctFormerName(t *testing.T) {
	s, _ := seedMoved(t, false, false)
	c := getItem(s, "github:o/r#1")
	c.ID = "github:o/new#1"
	c.GitHub.Repo = "o/new"
	s.Seed("owner", c)
	old := moveHit(101, "o/r", 1, "A", tieAt)
	hit := moveHit(101, "o/new", 1, "A", tieAt)
	runMoveRefresh(t, s, []string{old}, []string{hit}, map[string]string{"o/r": ""}, nil)
	got := getItem(s, c.ID)
	if !got.OnRadar() {
		t.Fatalf("public copy in complete review search was retired because the other copy's old repo returned 404: %s %s", got.ID, got.Meta.CompletedAt)
	}
}
func TestRunIngestContestedPathReadFindsItClosed(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := moveHit(101, "o/r", 1, "Old occupant", tieEarlier)
	b := moveHit(202, "o/r", 1, "Stale B from search", tieAt)
	merged := strings.Replace(moveHit(202, "o/r", 1, "Confirmed closed B", tieLater), `"state":"open"`, `"state":"closed"`, 1)
	mergedPull := strings.Replace(withIssueID(tiePull(1, "Confirmed closed B", tieOpened, tieLater, false), 1202), `"state":"open"`, `"state":"closed","merged_at":"`+tieLater+`"`, 1)
	runMoveRefresh(t, s, []string{b}, []string{a}, nil, map[string]string{"/repos/o/r/issues/1": merged, "/repos/o/r/pulls/1": mergedPull})
	got, ok, _ := s.Get(context.Background(), "owner", "github:o/r#1")
	if ok && got.OnRadar() {
		t.Fatalf("direct endpoint answered closed at %s but scored item %d is %q, %q at %s", tieLater, got.GitHub.IssueID, got.GitHub.Title, got.GitHub.State, got.GitHub.UpdatedAt)
	}
}

// A virtual clock, the real workload and a deadline-aware sink. The collision probes
// are optional; they should not consume the time needed to persist the unambiguous #3.
func TestRunIngestContestedPathReadsLeaveWriteTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		var probes int
		hit := func(id int64, n int) string { return moveHit(id, "o/r", n, "hit", tieAt) }
		rt := roundTrip(func(r *http.Request) (*http.Response, error) {
			p := r.URL.Path
			q := r.URL.Query().Get("q")
			var body string
			switch {
			case p == "/user":
				body = `{"login":"me"}`
			case p == "/search/issues" && strings.Contains(q, "review-requested:@me"):
				body = moveSearch([]string{hit(101, 1), hit(102, 2)})
			case p == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
				body = moveSearch([]string{hit(201, 1), hit(202, 2), hit(303, 3)})
			case p == "/search/issues":
				body = moveSearch(nil)
			case p == "/repos/o/r":
				body = `{"id":1,"full_name":"o/r","private":false}`
			case p == "/repos/o/r/issues/1" || p == "/repos/o/r/issues/2":
				probes++
				select {
				case <-r.Context().Done():
					return nil, r.Context().Err()
				case <-time.After(25 * time.Second):
				}
				if p == "/repos/o/r/issues/1" {
					body = hit(201, 1)
				} else {
					body = hit(202, 2)
				}
			default:
				body = `[]`
			}
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
		})
		sink := &deadlineSink{&memSink{}}
		err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: "http://mock.test", Client: &http.Client{Transport: rt, Timeout: 30 * time.Second}}, fakeVendor{token: "tok"}, sink)
		for _, it := range sink.items {
			if it.GitHub.Number == 3 {
				return
			}
		}
		t.Fatalf("probes=%d; unrelated verified issue #3 never persisted: %v", probes, err)
	})
}

// The read offered to the workload in production has no threads. A visible
// conversation may not have a read receipt, e.g. a user turn awaits an answer.
func TestRunIngestUnreadConversationMovesBack(t *testing.T) {
	s, a := seedMoved(t, false, false)
	old := moveHit(101, "o/r", 1, "A", tieAt)
	next := moveHit(101, "o/new", 1, "A", tieAt)
	runMoveRefresh(t, s, []string{next}, []string{old}, map[string]string{"o/r": "o/new"}, nil)
	f := getItem(s, "github:o/new#1")
	if !f.OnRadar() || len(f.Thread) != 1 || f.ThreadReadThrough != "" || !f.ThreadReadAt.IsZero() {
		t.Fatalf("initial move did not set up a live, unread conversation: %+v", f)
	}
	runMoveRefresh(t, s, []string{old}, []string{next}, map[string]string{"o/new": "o/r"}, nil)
	got := getItem(s, a.ID)
	if !got.OnRadar() || len(got.Thread) != 1 || got.Thread[0].ID != "q" {
		former := getItem(s, "github:o/new#1")
		t.Fatalf("issue %d at its original path: active=%v turns=%d; retired former path still has %d turn(s)", got.GitHub.IssueID, got.OnRadar(), len(got.Thread), len(former.Thread))
	}
}

// The path replacement (and 24 other items) lands in the first 25-row write;
// the same PR at its new path is the next row by GitHub updated_at.
func TestRunIngestMoveAcrossWriteChunks(t *testing.T) {
	s, a := seedMoved(t, true, false)
	hits := []string{moveHit(202, "o/r", 1, "New occupant B", tieLater)}
	for n := 2; n <= writeBackChunk; n++ {
		hits = append(hits, moveHit(1000+int64(n), "o/r", n, fmt.Sprintf("Filler #%d", n), tieLater))
	}
	hits = append(hits, moveHit(101, "o/new", 1, "A at its new path", tieAt))
	if len(hits) != writeBackChunk+1 {
		t.Fatal("wrong setup")
	}
	runMoveRefresh(t, s, hits, nil, nil, nil)
	moved, b := getItem(s, "github:o/new#1"), getItem(s, a.ID)
	if moved.GitHub.IssueID != 101 || b.GitHub.IssueID != 202 {
		t.Fatal("both hits must be present")
	}
	if !moved.IsHidden() || len(moved.Thread) != 1 {
		arch, _, _ := s.Get(context.Background(), "owner", worklist.ArchivedID(a))
		t.Fatalf("%d items: moved PR hidden=%v turns=%d; source was archived with hidden=%v turns=%d before the second chunk", len(hits), moved.IsHidden(), len(moved.Thread), arch.IsHidden(), len(arch.Thread))
	}
}

func TestRunIngestMovedDraftFollowsTheWinningSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		storedDraft, hitDraft bool
	}{{"newer archived draft", true, false}, {"newer ready PR", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, a := seedMoved(t, false, false)
			a.GitHub.Draft = tc.storedDraft
			a.GitHub.Author = "alice"
			if tc.storedDraft {
				a.Meta.CompletedAt = mustTime(tieAt)
			}
			s.Seed("owner", a)
			hit := moveHit(101, "o/new", 1, "Older snapshot", tieEarlier)
			if tc.hitDraft {
				hit = strings.Replace(hit, `"draft":false`, `"draft":true`, 1)
			}
			runMoveRefresh(t, s, []string{hit}, nil, nil, nil)
			got := getItem(s, "github:o/new#1")
			if got.GitHub.IssueID != 101 || got.GitHub.Draft != tc.storedDraft || !got.GitHub.UpdatedAt.Equal(a.GitHub.UpdatedAt) {
				t.Fatal("newer source snapshot was not selected")
			}
			if got.OnRadar() == tc.storedDraft {
				t.Fatalf("selected source state: other author's draft=%t; radar=%t, time=%s", got.GitHub.Draft, got.OnRadar(), got.Meta.CompletedAt)
			}
		})
	}
}

// The winning contested-path lookup finds a PR closed after both search snapshots.
// A subsequent search snapshot dated between the stored open and direct closure
// must not resurrect it.
func TestRunIngestContestedPathClosureIsRecorded(t *testing.T) {
	s := worklist.NewMemoryStore()
	b := prItem(1)
	b.GitHub.IssueID = 202
	b.GitHub.Title = "B"
	b.Signals.OpenedAt = mustTime(tieOpened)
	b.GitHub.UpdatedAt = mustTime(tieEarlier)
	s.Seed("owner", b)
	aHit := moveHit(101, "o/r", 1, "A, outdated address", tieEarlier)
	bHit := moveHit(202, "o/r", 1, "B from search", tieAt)
	closed := strings.Replace(moveHit(202, "o/r", 1, "B now closed", tieLater), `"state":"open"`, `"state":"closed"`, 1)
	pull := strings.Replace(withIssueID(tiePull(1, "B now closed", tieOpened, tieLater, false), 1202), `"state":"open"`, `"state":"closed"`, 1)
	direct := map[string]string{"/repos/o/r/issues/1": closed, "/repos/o/r/pulls/1": pull}
	runMoveRefresh(t, s, []string{bHit}, []string{aHit}, nil, direct)
	got := getItem(s, b.ID)
	if got.GitHub.State != "closed" || !got.GitHub.UpdatedAt.Equal(mustTime(tieLater)) {
		t.Errorf("direct REST read confirmed B closed at %s; saved state=%q updated=%s retired=%t", tieLater, got.GitHub.State, got.GitHub.UpdatedAt, !got.OnRadar())
	}
	runMoveRefresh(t, s, []string{bHit}, nil, nil, direct)
	got = getItem(s, b.ID)
	if got.OnRadar() {
		t.Fatalf("stale open hit dated %s put B back on the radar after its confirmed close at %s", tieAt, tieLater)
	}
}

// A rename must not stamp a stale payload's scoring inputs with the later
// GitHub timestamp of the source row. Labels affect ranking and filtering.
func TestRunIngestMovedLabelsFollowTheWinningSnapshot(t *testing.T) {
	s, a := seedMoved(t, false, false)
	a.Signals.Labels = []string{"current-label"}
	a.GitHub.LabelColors = map[string]string{"current-label": "112233"}
	s.Seed("owner", a)
	hit := strings.Replace(moveHit(101, "o/new", 1, "Older snapshot", tieEarlier), `"state":"open"`, `"state":"open","labels":[{"name":"obsolete-label","color":"ffffff"}]`, 1)
	runMoveRefresh(t, s, []string{hit}, nil, nil, nil)
	got := getItem(s, "github:o/new#1")
	if !got.GitHub.UpdatedAt.Equal(a.GitHub.UpdatedAt) || got.GitHub.Title != a.GitHub.Title {
		t.Fatal("setup: the source snapshot did not win")
	}
	if len(got.Signals.Labels) != 1 || got.Signals.Labels[0] != "current-label" {
		t.Fatalf("restored source revision %s with its colors %v but the stale hit's labels %v", got.GitHub.UpdatedAt, got.GitHub.LabelColors, got.Signals.Labels)
	}
}

// A contested-path read is an issue read like any other: an answer naming another
// repository (here, one GitHub will not show) supplies nothing, and the path stays
// unsettled, so the fetch is incomplete and nothing at the path is written or
// retired from it. (Reproduced in the PR #70 review.)
func TestRunIngestContestedPathReadNamesAnotherRepository(t *testing.T) {
	s := worklist.NewMemoryStore()
	b := prItem(1)
	b.GitHub.IssueID = 202
	b.GitHub.Title = "B as stored"
	b.Signals.OpenedAt = mustTime(tieOpened)
	b.GitHub.UpdatedAt = mustTime(tieEarlier)
	s.Seed("owner", b)
	aHit := moveHit(101, "o/r", 1, "A from search", tieEarlier)
	bHit := moveHit(202, "o/r", 1, "B from search", tieAt)
	elsewhere := strings.Replace(moveHit(202, "x/secret", 1, "Data from elsewhere", tieLater), `"state":"open"`, `"state":"closed"`, 1)
	runMoveRefresh(t, s, []string{bHit}, []string{aHit}, map[string]string{"x/secret": ""}, map[string]string{"/repos/o/r/issues/1": elsewhere})
	got := getItem(s, b.ID)
	if got.GitHub.Title != "B as stored" || !got.OnRadar() {
		t.Fatalf("an answer naming another repository was used: title=%q state=%q onRadar=%v", got.GitHub.Title, got.GitHub.State, got.OnRadar())
	}
}

// A rename was positively confirmed by the repository lookup and both PR searches;
// only the unrelated issue search was incomplete. A PR that has never been
// discussed or hidden still needs exactly one active row.
func TestRunIngestAliasWithoutConversationIsRetired(t *testing.T) {
	a := prItem(1)
	a.GitHub.IssueID = 101
	a.GitHub.Title = "A"
	a.GitHub.UpdatedAt = mustTime(tieAt)
	a.Signals.OpenedAt = mustTime(tieOpened)
	store := worklist.NewMemoryStore()
	store.Seed("owner", a)
	base := redirectServer(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		if r.URL.Path == "/search/issues" && strings.Contains(q, "is:issue") {
			fmt.Fprint(w, `{"total_count":0,"items":[],"incomplete_results":true}`)
			return
		}
		base.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	ctx := context.Background()
	if err := Run(ctx, Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(store, "owner")); err != nil {
		t.Fatal(err)
	}
	rows, err := store.List(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	var active []string
	for _, it := range rows {
		if it.GitHub.IssueID == 101 && it.OnRadar() {
			active = append(active, it.ID)
		}
	}
	if len(active) != 1 || active[0] != "github:o/new#1" {
		t.Fatalf("confirmed rename o/r → o/new; active rows for issue 101: %v", active)
	}
}

// A -> new path, and another issue B takes the old one; then A returns. The first
// refresh intentionally archives A's former path empty, because its state went to
// the new path. That empty archive must not shadow the row that holds its state.
func TestRunIngestEmptyArchiveDoesNotShadowTheConversation(t *testing.T) {
	s, a := seedMoved(t, true, false)
	b := moveHit(202, "o/r", 1, "B takes the former path", tieLater)
	away := moveHit(101, "o/new", 1, "A renamed", tieAt)
	runMoveRefresh(t, s, []string{away, b}, nil, nil, nil)
	if got, empty := getItem(s, "github:o/new#1"), getItem(s, worklist.ArchivedID(a)); !got.IsHidden() || len(got.Thread) != 1 || empty.GitHub.IssueID != 101 || len(empty.Thread) != 0 {
		t.Fatal("bad first-move precondition")
	}
	const updated = "2026-03-01T10:00:00Z"
	back := moveHit(101, "o/r", 1, "A returns", updated)
	oldAlias := moveHit(101, "o/new", 1, "A returns", updated)
	pull := withIssueID(tiePull(1, "A returns", tieOpened, updated, false), 1101)
	runMoveRefresh(t, s, []string{back}, []string{oldAlias}, map[string]string{"o/new": "o/r"}, map[string]string{"/repos/o/r/issues/1": back, "/repos/o/r/pulls/1": pull})
	cur, former := getItem(s, a.ID), getItem(s, "github:o/new#1")
	if cur.GitHub.IssueID != 101 || cur.OnRadar() || !cur.IsHidden() || len(cur.Thread) != 1 {
		t.Fatalf("A returned: current id=%d hidden=%v turns=%d; former name still has hidden=%v turns=%d", cur.GitHub.IssueID, cur.IsHidden(), len(cur.Thread), former.IsHidden(), len(former.Thread))
	}
}

// When a contested direct read confirms the archived A is back and closed at its
// old path, its closure is a directly verified return (not a stale write about A).
func TestRunIngestContestedPathClosureOfAnArchivedItem(t *testing.T) {
	s, a := returnFixture(t, false)
	if cur := getItem(s, a.ID); !cur.OnRadar() || cur.GitHub.IssueID != 202 {
		t.Fatal("bad fixture: B should be the active row")
	}
	hitA := moveHit(101, "o/r", 1, "Old A search hit", tieAt)
	hitB := moveHit(202, "o/r", 1, "Old B search hit", tieAt)
	const updated = "2026-03-01T10:00:00Z"
	close := func(raw string) string { return strings.Replace(raw, `"state":"open"`, `"state":"closed"`, 1) }
	direct := map[string]string{"/repos/o/r/issues/1": close(moveHit(101, "o/r", 1, "A is back but closed", updated)), "/repos/o/r/pulls/1": close(withIssueID(tiePull(1, "A is back but closed", tieOpened, updated, false), 1101))}
	runMoveRefresh(t, s, []string{hitB}, []string{hitA}, nil, direct)
	got := getItem(s, a.ID)
	if got.GitHub.IssueID != 101 || got.OnRadar() || got.GitHub.State != "closed" || !got.GitHub.UpdatedAt.Equal(mustTime(updated)) {
		t.Fatalf("direct read: issue 101 closed at %s; stored id=%d onRadar=%v title=%q state=%q", updated, got.GitHub.IssueID, got.OnRadar(), got.GitHub.Title, got.GitHub.State)
	}
}

// Title and assignments are from the same winning issue snapshot. Only discovery
// by the review-requested search is evidence independent of that snapshot.
func TestRunIngestContestedPathReadDecidesAssignment(t *testing.T) {
	for _, nowAssigned := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct-assigned-%t", nowAssigned), func(t *testing.T) {
			assigned := func(raw string, v bool) string {
				if !v {
					return raw
				}
				return strings.Replace(raw, `"number":1`, `"number":1,"assignees":[{"login":"me"}]`, 1)
			}
			s := worklist.NewMemoryStore()
			hitB := assigned(moveHit(202, "o/r", 1, "Search snapshot", tieAt), !nowAssigned)
			hitA := moveHit(101, "o/r", 1, "Old occupant", tieEarlier)
			direct := map[string]string{"/repos/o/r/issues/1": assigned(moveHit(202, "o/r", 1, "New direct title", tieLater), nowAssigned), "/repos/o/r/pulls/1": assigned(withIssueID(tiePull(1, "New direct title", tieOpened, tieLater, false), 1202), nowAssigned)}
			runMoveRefresh(t, s, []string{hitB}, []string{hitA}, nil, direct)
			got := getItem(s, "github:o/r#1")
			if got.GitHub.IssueID != 202 || got.GitHub.Title != "New direct title" {
				t.Fatal("setup: the direct copy did not win")
			}
			if slices.Contains(got.Signals.Reasons, worklist.ReasonAssignee) != nowAssigned {
				t.Fatalf("newer direct issue assigned=%v; scored reasons=%v despite persisting direct title and timestamp", nowAssigned, got.Signals.Reasons)
			}
		})
	}
}

// A first conflict at a path (no archive yet) is settled by a read of the path: a
// lagging hit for an item no longer there never displaces the one GitHub serves.
// (Reproduced in the PR #70 review.)
func TestRunIngestFirstConflictIsSettledByARead(t *testing.T) {
	s := worklist.NewMemoryStore()
	b := prItem(1, worklist.Message{ID: "qb", Role: worklist.RoleUser, Content: "B discussion"})
	b.GitHub.IssueID = 202
	b.GitHub.Title = "B currently at the path"
	b.GitHub.UpdatedAt = mustTime(tieAt)
	b.Signals.OpenedAt = mustTime(tieOpened)
	s.Seed("owner", b)
	stale := moveHit(101, "o/r", 1, "A no longer at this path", tieEarlier)
	runMoveRefresh(t, s, []string{stale}, nil, nil, map[string]string{
		"/repos/o/r/issues/1": moveHit(202, "o/r", 1, "B currently at the path", tieAt),
		"/repos/o/r/pulls/1":  withIssueID(tiePull(1, "B currently at the path", tieOpened, tieAt, false), 1202),
	})
	got := getItem(s, b.ID)
	if got.GitHub.IssueID != 202 || len(got.Thread) != 1 {
		t.Errorf("direct occupant=202, stored=%d (%s), conversation length=%d", got.GitHub.IssueID, got.GitHub.Title, len(got.Thread))
	}
}

// The issue and pull reads are combined only when they name one pull request (one
// node ID); otherwise nothing is written. (Reproduced in the PR #70 review.)
func TestRefreshItemIssueAndPullMustNameOneItem(t *testing.T) {
	s, a := seedMoved(t, false, false)
	issue := strings.Replace(moveHit(101, "o/r", 1, "A is open", tieAt), `"id":101`, `"id":101,"node_id":"PR_A"`, 1)
	pull := strings.Replace(tiePull(1, "B was merged", tieOpened, tieLater, false), `"state":"open"`, `"id":1202,"node_id":"PR_B","state":"closed","merged_at":"`+tieLater+`"`, 1)
	srv := (&itemGitHub{}).server(t, issue, pull, "[]")
	_ = Run(context.Background(), Params{JobType: JobIngest, ItemID: a.ID, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner"))
	got := getItem(s, a.ID)
	if got.GitHub.Merged || !got.OnRadar() {
		t.Errorf("issue 101: title=%q merged=%t onRadar=%t", got.GitHub.Title, got.GitHub.Merged, got.OnRadar())
	}
}

// An issue read answered from another repository (a transfer) is the item elsewhere:
// a one-item refresh writes nothing under the old path. (Reproduced in the PR #70
// review.)
func TestRefreshItemTransferredIssueWritesNothing(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := prItem(1)
	a.Type = worklist.TypeIssue
	a.GitHub.IssueID = 101
	a.GitHub.Title = "old title"
	a.GitHub.UpdatedAt = mustTime(tieAt)
	a.Signals.OpenedAt = mustTime(tieOpened)
	s.Seed("owner", a)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/issues/1":
			http.Redirect(w, r, "/repos/o/other/issues/1", http.StatusMovedPermanently)
		case "/repos/o/other/issues/1":
			fmt.Fprintf(w, `{"id":101,"number":1,"node_id":"I_A","repository_url":"https://api.github.com/repos/o/other","html_url":"https://github.com/o/other/issues/1","title":"after transfer","state":"open","created_at":%q,"updated_at":%q}`, tieOpened, tieLater)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	_ = Run(context.Background(), Params{JobType: JobIngest, ItemID: a.ID, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner"))
	got := getItem(s, a.ID)
	if got.GitHub.Title == "after transfer" {
		t.Errorf("old item written with repo=%s url=%s after outside-repo redirect", got.GitHub.Repo, got.GitHub.URL)
	}
}

// A pending review request is carried by issue ID across a rename after a partial
// review search. (Reproduced in the PR #70 review.)
func TestRunIngestMovedItemKeepsItsPendingRequest(t *testing.T) {
	s, a := seedMoved(t, false, false)
	a.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested}
	a.Signals.ReviewRequestedBy = "bob"
	s.Seed("owner", a)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, `{"total_count":0,"items":[],"incomplete_results":true}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprint(w, moveSearch([]string{moveHit(101, "o/new", 1, "renamed copy", tieAt)}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, "github:o/new#1")
	if !slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) {
		t.Errorf("new path lost pending review request: reasons=%v requester=%q", got.Signals.Reasons, got.Signals.ReviewRequestedBy)
	}
}

// (Reproduced in the PR #70 review.) The original dispatch named this row and turn before AEI began the workload.
func TestConverseQueuedRunFollowsAMovedTurn(t *testing.T) {
	s, a := seedMoved(t, false, false)
	ask := a.TurnKey(0)
	runMoveRefresh(t, s, []string{moveHit(101, "o/new", 1, "A", tieAt)}, nil, nil, nil)
	if it := getItem(s, "github:o/new#1"); len(it.Thread) != 1 || it.TurnKey(0) != ask {
		t.Fatal("turn didn't move in setup")
	}
	model := &fakeConverser{reply: "the answer"}
	if err := Run(context.Background(), Params{JobType: JobConverse, ItemID: a.ID, Turn: ask, GitHubBaseURL: deadGitHub(t), Converser: model}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	if !getItem(s, "github:o/new#1").Answered(ask) {
		t.Fatalf("queued run returned success; model invoked=%t; moved user turn is still unanswered", model.gotUser != "")
	}
}

// A cross-repository redirect is evidence the old path is no longer occupied,
// including when the destination repository allocated another issue number.
func TestRunIngestTransferToAnotherNumberRetiresThePath(t *testing.T) {
	s := worklist.NewMemoryStore()
	old := prItem(1)
	old.Type = worklist.TypeIssue
	old.GitHub.IssueID = 202
	old.GitHub.Title = "former occupant"
	old.GitHub.UpdatedAt = mustTime(tieAt)
	old.Signals.OpenedAt = mustTime(tieOpened)
	s.Seed("owner", old)
	const stale = `{"id":101,"node_id":"I_A","number":1,"state":"open","repository_url":"https://api.github.com/repos/o/r","title":"issue before transfer","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-02-01T00:00:00Z"}`
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(r.URL.Query().Get("q"), "is:issue"):
			fmt.Fprint(w, moveSearch([]string{stale}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		case r.URL.Path == "/repos/o/r/issues/1":
			http.Redirect(w, r, "/repos/o/other/issues/37", http.StatusMovedPermanently)
		case r.URL.Path == "/repos/o/other/issues/37":
			fmt.Fprint(w, strings.NewReplacer(`"number":1`, `"number":37`, `/repos/o/r`, `/repos/o/other`).Replace(stale))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	if got := getItem(s, old.ID); got.OnRadar() {
		t.Fatalf("path redirects to o/other#37, but %q still shows issue %d on the radar", old.ID, got.GitHub.IssueID)
	}
}

func TestRunIngestRenameBackCarriesTheActiveRequest(t *testing.T) {
	s, a := seedMoved(t, false, false)
	hit := moveHit(101, "o/new", 1, "A", tieAt)
	runMoveRefresh(t, s, []string{hit}, []string{hit}, nil, nil)
	moved := getItem(s, "github:o/new#1")
	if !slices.Contains(moved.Signals.Reasons, worklist.ReasonReviewRequested) || !moved.OnRadar() || getItem(s, a.ID).OnRadar() {
		t.Fatal("bad first-rename setup")
	}
	// The repo moved back. There is no evidence the pending review request ended.
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, `{"total_count":0,"items":[],"incomplete_results":true}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprint(w, moveSearch([]string{moveHit(101, "o/r", 1, "A", tieAt)}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, a.ID)
	if !slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) {
		t.Fatalf("active PR before rename back: %v; same PR after partial review search: %v", moved.Signals.Reasons, got.Signals.Reasons)
	}
}

// The PRs endpoint can be redirected after the issue read. Two copies of the
// same node do not establish that it is still served at the old path.
func TestRunIngestItemPullReadFromAMovedRepository(t *testing.T) {
	s, a := seedMoved(t, false, false)
	issue := strings.Replace(moveHit(101, "o/r", 1, "Old title", tieAt), `"id":101`, `"id":101,"node_id":"PR_A"`, 1)
	pull := strings.ReplaceAll(tiePull(1, "After the rename", tieOpened, tieLater, false), "o/r", "o/other")
	pull = strings.Replace(pull, `"number":1`, `"number":1,"id":1101,"node_id":"PR_A"`, 1)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/issues/1":
			fmt.Fprint(w, issue)
		case "/repos/o/r/pulls/1":
			http.Redirect(w, r, "/repos/o/other/pulls/1", http.StatusMovedPermanently)
		case "/repos/o/other/pulls/1":
			fmt.Fprint(w, pull)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	_ = Run(context.Background(), Params{JobType: JobIngest, ItemID: a.ID, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner"))
	got := getItem(s, a.ID)
	if got.GitHub.Title == "After the rename" {
		t.Fatalf("bound the new repository's pull response to %s: repo=%s url=%s", a.ID, got.GitHub.Repo, got.GitHub.URL)
	}
}

func TestRunIngestItemPullWithoutANodeID(t *testing.T) {
	s, a := seedMoved(t, false, false)
	issue := strings.Replace(moveHit(101, "o/r", 1, "A is open", tieAt), `"id":101`, `"id":101,"node_id":"PR_A"`, 1)
	// Different creation time, independently numbered pull ID, and no comparable node ID.
	pull := strings.Replace(tiePull(1, "B merged", tieEarlier, tieLater, false), `"state":"open"`, `"id":1202,"state":"closed","merged_at":"`+tieLater+`"`, 1)
	srv := (&itemGitHub{}).server(t, issue, pull, "[]")
	_ = Run(context.Background(), Params{JobType: JobIngest, ItemID: a.ID, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner"))
	if got := getItem(s, a.ID); got.GitHub.Merged {
		t.Fatalf("merge attributed to issue %d when the second response had no node ID", got.GitHub.IssueID)
	}
}

// A and B have used the same path. A has a queued question, but after B
// replaces it the only row with A's turn is the (retired) archive, not a
// current address for A. Live data from B must never be given to A's question.
func TestConverseArchivedTurnGetsNoReplacementContext(t *testing.T) {
	s, a := returnFixture(t, false)
	if b := getItem(s, a.ID); b.GitHub.IssueID != 202 {
		t.Fatal("fixture didn't establish the new occupant")
	}
	const body = "This description belongs only to replacement PR B."
	issue := strings.Replace(moveHit(202, "o/r", 1, "Current B", tieLater), `"id":202`, `"id":202,"node_id":"PR_B","body":"`+body+`"`, 1)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/issues/1":
			fmt.Fprint(w, issue)
		case "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"id":1202,"node_id":"PR_B","number":1,"state":"open","base":{"ref":"main","repo":{"full_name":"o/r"}},"head":{"sha":"0123456789012345678901234567890123456789"}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	model := &fakeConverser{reply: "An answer"}
	if err := Run(context.Background(), Params{JobType: JobConverse, ItemID: a.ID, Turn: a.TurnKey(0), GitHubBaseURL: srv.URL, Client: srv.Client(), Converser: model}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(model.gotSource, body) {
		t.Fatalf("model for archived item %s (issue %d) received the description of current issue 202: %q", model.gotItem.ID, model.gotItem.GitHub.IssueID, model.gotSource)
	}
}

// Review requests belong to the active row by issue ID even when moving to a
// previously unseen path. Repo renames need not change the issue's updated_at.
func TestRunIngestSecondMoveCarriesTheActiveRequest(t *testing.T) {
	s, a := seedMoved(t, false, false)
	a.Signals.Reasons = []worklist.Reason{worklist.ReasonReviewRequested}
	a.Signals.ReviewRequestedBy = "bob"
	s.Seed("owner", a)
	// The retired o/r alias sorts before active o/z, both with the same timestamp.
	z := moveHit(101, "o/z", 1, "A", tieAt)
	runMoveRefresh(t, s, []string{z}, []string{z}, nil, nil)
	if r, z := getItem(s, a.ID), getItem(s, "github:o/z#1"); r.OnRadar() || !z.OnRadar() || !slices.Contains(z.Signals.Reasons, worklist.ReasonReviewRequested) || !r.GitHub.UpdatedAt.Equal(z.GitHub.UpdatedAt) {
		t.Fatal("failed to establish the first move and pending request")
	}
	// Only the involves search found the item; nothing says the request ended.
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, `{"total_count":0,"items":[],"incomplete_results":true}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr") && strings.Contains(q, "involves:@me"):
			fmt.Fprint(w, moveSearch([]string{moveHit(101, "o/new", 1, "A", tieAt)}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	got := getItem(s, "github:o/new#1")
	if !slices.Contains(got.Signals.Reasons, worklist.ReasonReviewRequested) {
		t.Fatalf("active PR %d lost the pending review request under new path; reasons=%v", got.GitHub.IssueID, got.Signals.Reasons)
	}
}

// A panel reply that started before the path was reused may still be saved
// on A. If that reply triggers a synthesis, B must not provide its context.
func TestSynthesisNeverReadsAnArchivedItemsPath(t *testing.T) {
	ctx := context.Background()
	s, a := seedMoved(t, false, false)
	a.Thread = []worklist.Message{
		{ID: "first", Role: worklist.RoleUser, Kind: worklist.KindReviewRequest, Content: "Review A", At: mustTime(tieOpened)},
		{ID: "answer-first", Role: worklist.RoleAgent, ReplyTo: "first", Model: "one", Content: "First review of A", At: mustTime(tieEarlier)},
		{ID: "panel", Role: worklist.RoleUser, Kind: worklist.KindReviewRequest, Content: worklist.IndependentReviewPrompt, At: mustTime(tieAt)},
	}
	s.Seed("owner", a)
	replacement := moveHit(202, "o/r", 1, "Current B", tieLater)
	runMoveRefresh(t, s, []string{replacement}, nil, nil, nil)
	if getItem(s, a.ID).GitHub.IssueID != 202 {
		t.Fatal("fixture did not replace A with B")
	}
	arch := worklist.ArchivedID(a)
	ref, err := worklist.ApplyReplyAndChain(ctx, s, "owner", a.ID, "panel", worklist.Message{ID: "answer-panel", Model: "two", Content: "Independent review of A", At: mustTime(tieLater)}, mustTime(tieLater))
	if err != nil {
		t.Fatal(err)
	}
	if !getItem(s, arch).Answered("panel") {
		t.Fatal("the in-flight answer belongs to A")
	}
	if ref.Turn == "" {
		return
	} // not dispatching a synthesis for an archive is safe
	const body = "This live GitHub description belongs to replacement B."
	issue := strings.Replace(replacement, `"id":202`, `"id":202,"node_id":"PR_B","body":"`+body+`"`, 1)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case "/repos/o/r/issues/1":
			fmt.Fprint(w, issue)
		case "/repos/o/r/pulls/1":
			fmt.Fprint(w, `{"id":1202,"node_id":"PR_B","number":1,"state":"open","base":{"ref":"main","repo":{"full_name":"o/r"}},"head":{"sha":"0123456789012345678901234567890123456789"}}`)
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	model := &fakeConverser{reply: "AGREEMENT\nThe two reviews agree."}
	if err := Run(ctx, Params{JobType: JobConverse, ItemID: ref.Item, Turn: ref.Turn, GitHubBaseURL: srv.URL, Client: srv.Client(), Converser: model}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(model.gotSource, body) {
		t.Fatalf("synthesis dispatched to %s for issue %d received the description of issue 202: %q", ref.Item, model.gotItem.GitHub.IssueID, model.gotSource)
	}
}
