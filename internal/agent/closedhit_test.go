package agent

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

var closedHitAt = time.Date(2026, 12, 2, 17, 5, 11, 0, time.UTC)

// closedHitServer answers the radar queries with #70, which the index still matches
// as open but whose payload says closed at closedHitAt (merged, when merged), and an
// open #80. The issue search is partial, and with it the whole fetch, so nothing is
// retired by absence.
func closedHitServer(t *testing.T, merged bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case r.URL.Path == "/search/issues":
			q := r.URL.Query().Get("q")
			switch {
			case strings.Contains(q, "is:issue"):
				_, _ = w.Write([]byte(`{"incomplete_results":true,"items":[]}`))
			case strings.Contains(q, "involves:@me"):
				mergedAt := "null"
				if merged {
					mergedAt = fmt.Sprintf("%q", closedHitAt.Format(time.RFC3339))
				}
				fmt.Fprintf(w, `{"total_count":2,"items":[
					{"number":70,"title":"T","html_url":"u","state":"closed","updated_at":%[1]q,"repository_url":"https://api.github.com/repos/o/r","user":{"login":"me"},"pull_request":{"url":"x","merged_at":%[2]s}},
					{"number":80,"title":"T","html_url":"u","state":"open","updated_at":%[1]q,"repository_url":"https://api.github.com/repos/o/r","user":{"login":"me"},"pull_request":{"url":"x"}}]}`,
					closedHitAt.Format(time.RFC3339), mergedAt)
			default:
				_, _ = w.Write([]byte(`{"total_count":0,"items":[]}`))
			}
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
}

// A search hit whose payload says closed is retired, even by a partial refresh: it
// is positive evidence, as a confirmed close is. That holds over a stored copy that
// is open, and over one an earlier refresh stored from the same closed hit as open
// work (the same state at the same time, not retired). A pull request closed without
// merging, which GitHub's stored copy shows updated strictly later (reopened since),
// is left as stored (a merged one cannot reopen), and a closed hit with no stored row
// is stored retired, never on the radar.
func TestRunIngestRetiresClosedSearchHit(t *testing.T) {
	thread := worklist.Message{Role: worklist.RoleUser, Content: "ready?"}
	sameState := prItem(70, thread)
	sameState.GitHub.State, sameState.GitHub.Merged, sameState.GitHub.UpdatedAt = "closed", true, closedHitAt
	reopened := prItem(70, thread)
	reopened.GitHub.UpdatedAt = closedHitAt.Add(time.Hour)
	open := prItem(70, thread)
	open.GitHub.UpdatedAt = closedHitAt.Add(-time.Hour)

	cases := []struct {
		name    string
		stored  []worklist.WorkItem
		merged  bool
		retired bool
	}{
		{"stored open", []worklist.WorkItem{open, prItem(80)}, true, true},
		{"stored as open work from the closed hit", []worklist.WorkItem{sameState, prItem(80)}, true, true},
		{"closed unmerged, reopened since", []worklist.WorkItem{reopened, prItem(80)}, false, false},
		{"merged, a later open copy stored", []worklist.WorkItem{reopened, prItem(80)}, true, true},
		{"no stored row", []worklist.WorkItem{prItem(80)}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := closedHitServer(t, tc.merged)
			defer srv.Close()
			sink := &memSink{items: tc.stored}
			if err := Run(context.Background(),
				Params{JobType: JobIngest, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
				fakeVendor{token: "tok"}, sink); err != nil {
				t.Fatal(err)
			}
			got := itemByID(t, sink.items, "github:o/r#70")
			if retired := !got.Meta.CompletedAt.IsZero(); retired != tc.retired {
				t.Fatalf("retired=%v, want %v", retired, tc.retired)
			}
			if tc.retired && (got.GitHub.Merged != tc.merged || got.GitHub.State != "closed") {
				t.Errorf("retired with merged=%v state=%q, want the closed state the hit showed (merged=%v)", got.GitHub.Merged, got.GitHub.State, tc.merged)
			}
			if len(tc.stored) > 1 && len(got.Thread) != 1 {
				t.Errorf("thread has %d turns, want it kept", len(got.Thread))
			}
			if o := itemByID(t, sink.items, "github:o/r#80"); !o.Meta.CompletedAt.IsZero() {
				t.Error("the open #80 was retired")
			}
		})
	}
}

// addWorkRead is PR #1 as Add Work reads it: open at GitHub version seen, which the
// add records as AddedSeen (webui.addedItem), its GitHub fields carrying no update
// time.
func addWorkRead(seen time.Time) worklist.WorkItem {
	it := prItem(1)
	it.AddedSeen = seen
	return it
}

// closeHit and mergeHit turn a fixture hit (moveHit) into one whose payload says
// closed, or records a merge at tieAt, as a lagging index returns it.
func closeHit(h string) string { return strings.Replace(h, `"state":"open"`, `"state":"closed"`, 1) }
func mergeHit(h string) string {
	return strings.Replace(h, `"pull_request":{`, `"pull_request":{"merged_at":"`+tieAt+`",`, 1)
}

// A closed search hit goes through every rule a hit does before it is retired, so
// the state those rules leave decides.
func TestClosedSearchHitIsReconciledFirst(t *testing.T) {
	const key = "github:o/r#1"
	// The path was reused: GitHub serves B (issue 202) there now, and a lagging search
	// still returns A (101), closed. A direct read settles the path, as for an open
	// hit, so B and its conversation stay.
	t.Run("a contested path is read first", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1, worklist.Message{Role: worklist.RoleUser, Content: "B's thread"})
		b.GitHub.IssueID = 202
		b.GitHub.UpdatedAt = mustTime(tieAt)
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{closeHit(moveHit(101, "o/r", 1, "A no longer here", tieEarlier))}, nil, nil,
			map[string]string{"/repos/o/r/issues/1": moveHit(202, "o/r", 1, "B now", tieAt), "/repos/o/r/pulls/1": withIssueID(tiePull(1, "B now", tieOpened, tieAt, false), 1202)})
		if g := getItem(s, key); g.GitHub.IssueID != 202 || !g.OnRadar() || len(g.Thread) != 1 {
			t.Errorf("occupant=%d onRadar=%v thread=%d, want B live with its thread", g.GitHub.IssueID, g.OnRadar(), len(g.Thread))
		}
	})
	// A row stored merged but never retired, newer than the closed hit: its own
	// snapshot stands, retired as it is.
	t.Run("a newer stored merge is retired as stored", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 101
		b.GitHub.UpdatedAt = mustTime(tieLater)
		b.GitHub.Merged, b.GitHub.State = true, "closed"
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{mergeHit(closeHit(moveHit(101, "o/r", 1, "older merge", tieAt)))}, nil, nil, nil)
		if g := getItem(s, key); g.OnRadar() || !g.GitHub.UpdatedAt.Equal(b.GitHub.UpdatedAt) {
			t.Errorf("onRadar=%v updated=%s, want retired with the stored snapshot", g.OnRadar(), g.GitHub.UpdatedAt)
		}
	})
	// An added PR the search returns merged (state lagging merged_at): retired, still
	// added, rather than read directly and put back on the radar.
	t.Run("an added item's merge retires it", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := addedPR(1, mustTime(tieEarlier))
		b.GitHub.IssueID = 101
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{mergeHit(moveHit(101, "o/r", 1, "marked open but merged", tieAt))}, nil, nil, nil)
		if g := getItem(s, key); g.OnRadar() || !g.GitHub.Merged || !g.IsAdded() {
			t.Errorf("onRadar=%v merged=%v added=%v, want retired merged and still added", g.OnRadar(), g.GitHub.Merged, g.IsAdded())
		}
	})
	// An added PR stored reopened, later than the close the search shows: it stays.
	t.Run("an added item's newer reopen stands", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := addedPR(1, mustTime(tieEarlier))
		b.GitHub.IssueID = 101
		b.GitHub.UpdatedAt = mustTime(tieLater)
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{closeHit(moveHit(101, "o/r", 1, "stale close", tieAt))}, nil, nil, nil)
		if g := getItem(s, key); !g.OnRadar() || !g.GitHub.UpdatedAt.Equal(b.GitHub.UpdatedAt) {
			t.Errorf("onRadar=%v updated=%s, want the reopen at %s kept", g.OnRadar(), g.GitHub.UpdatedAt, tieLater)
		}
	})
	// Two searches return the item, one merged: the merge stands whether the unmerged
	// copy is a close at the same second or an open copy with a later time.
	t.Run("a merge survives conflicting search copies", func(t *testing.T) {
		for _, later := range []bool{false, true} {
			s := worklist.NewMemoryStore()
			unmerged := closeHit(moveHit(101, "o/r", 1, "no merge yet", tieAt))
			if later {
				unmerged = moveHit(101, "o/r", 1, "unmerged, inconsistent later time", tieLater)
			}
			runMoveRefresh(t, s, []string{unmerged}, []string{mergeHit(closeHit(moveHit(101, "o/r", 1, "confirmed merge", tieAt)))}, nil, nil)
			if g := getItem(s, key); !g.GitHub.Merged || g.OnRadar() {
				t.Errorf("later=%t onRadar=%v merged=%v, want retired merged", later, g.OnRadar(), g.GitHub.Merged)
			}
		}
	})
	// Two items claim the path; the direct read names B, open at the same second as
	// the search's closed copy of B: the read decides, and B stays on the radar.
	t.Run("a direct read settles a same-second reopen", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := moveHit(202, "o/r", 1, "B", tieAt)
		runMoveRefresh(t, s, []string{closeHit(b)}, []string{moveHit(101, "o/r", 1, "A moved away", tieEarlier)}, nil, map[string]string{"/repos/o/r/issues/1": b})
		if g := getItem(s, key); !g.OnRadar() || g.GitHub.IssueID != 202 {
			t.Errorf("id=%d state=%s onRadar=%v, want B open", g.GitHub.IssueID, g.GitHub.State, g.OnRadar())
		}
	})
	// A stale close that loses to a newer stored reopen still carries its review
	// membership: a complete review search that did not return it clears the request.
	t.Run("a stale close reconciles the review request", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 101
		b.GitHub.UpdatedAt = mustTime(tieLater)
		b.Signals.OpenedAt = mustTime(tieOpened)
		b.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonReviewRequested}
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{closeHit(moveHit(101, "o/r", 1, "old close", tieAt))}, nil, nil, nil)
		g := getItem(s, key)
		if !g.OnRadar() || slices.Contains(g.Signals.Reasons, worklist.ReasonReviewRequested) {
			t.Errorf("onRadar=%v reasons=%v, want open with the request cleared", g.OnRadar(), g.Signals.Reasons)
		}
	})
}

// An added PR first seen closed under its repository's new name: the move gives the
// new row its conversation and add, retired, and the old row keeps neither twice.
func TestClosedSearchHitMovesAnAddedItem(t *testing.T) {
	s, a := seedMoved(t, false, false)
	a.AddedAt = mustTime(tieAt)
	s.Seed("owner", a)
	next := closeHit(moveHit(101, "o/new", 1, "A after close and rename", tieLater))
	runMoveRefresh(t, s, []string{next}, nil, map[string]string{"o/r": "o/new"}, map[string]string{"/repos/o/r/issues/1": next})
	dest, source := getItem(s, "github:o/new#1"), getItem(s, a.ID)
	if len(dest.Thread) != 1 || !dest.IsAdded() || dest.OnRadar() {
		t.Fatalf("destination exists=%v added=%v thread=%d onRadar=%v; old exists=%v added=%v thread=%d",
			dest.ID != "", dest.IsAdded(), len(dest.Thread), dest.OnRadar(), source.ID != "", source.IsAdded(), len(source.Thread))
	}
	if len(source.Thread) != 0 || source.OnRadar() {
		t.Errorf("old row thread=%d onRadar=%v, want it retired and empty", len(source.Thread), source.OnRadar())
	}
}

// readerFunc answers a direct read of an added item.
type readerFunc func() worklist.WorkItem

func (f readerFunc) Item(context.Context, string, string, int, string) (worklist.WorkItem, error) {
	return f(), nil
}

// A direct read of an added item the searches did not return applies the same state
// rules as a hit: a merge is closed whatever state says, and a close older than a
// reopen the store records leaves the item as stored.
func TestReadAddedStateRules(t *testing.T) {
	now := time.Now()
	stored := addedPR(21, closedHitAt.Add(-24*time.Hour)) // added before every read below
	stored.GitHub.UpdatedAt = closedHitAt
	read := func(state string, merged bool, at time.Time) readerFunc {
		return func() worklist.WorkItem {
			it := prItem(21)
			it.GitHub.State, it.GitHub.Merged, it.GitHub.UpdatedAt = state, merged, at
			return it
		}
	}
	cases := []struct {
		name string
		read readerFunc
		want [3]int // open, retired, unread
	}{
		{"merged, state open", read("open", true, closedHitAt), [3]int{0, 1, 0}},
		{"close older than the stored reopen", read("closed", false, closedHitAt.Add(-time.Hour)), [3]int{0, 0, 1}},
		{"close at the same time", read("closed", false, closedHitAt), [3]int{0, 1, 0}},
	}
	for _, tc := range cases {
		got := readAdded(context.Background(), tc.read, "tok", "me", nil, nil, []worklist.WorkItem{stored}, now)
		if have := [3]int{len(got.open), len(got.retired), got.unread}; have != tc.want {
			t.Errorf("%s: open/retired/unread %v, want %v", tc.name, have, tc.want)
		}
	}
}

// A close that the times cannot tell from a reopen is read directly before it
// removes work GitHub may still show open, and a direct read's close is recorded
// over a stored snapshot that already said closed but was never retired.
func TestClosedSearchHitIsConfirmed(t *testing.T) {
	merged := func(s string) string { return mergeHit(closeHit(s)) }
	hit := func(id int64, when string) string { return moveHit(id, "o/r", 1, "PR", when) }
	pull := func(when string) string { return tiePull(1, "PR", tieOpened, when, false) }
	const key = "github:o/r#1"
	// Stored open, the search closed at the same second, GitHub open: a reopen.
	t.Run("a same-second close GitHub shows reopened", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		old := prItem(1)
		old.GitHub.IssueID = 101
		old.GitHub.UpdatedAt = mustTime(tieAt)
		s.Seed("owner", old)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, map[string]string{"/repos/o/r/issues/1": hit(101, tieAt), "/repos/o/r/pulls/1": pull(tieAt)})
		if g := getItem(s, key); !g.OnRadar() {
			t.Errorf("state=%s onRadar=%v, want the reopen GitHub shows kept", g.GitHub.State, g.OnRadar())
		}
	})
	// An added PR stored merged but never retired, read merged at an older time: it is
	// retired as stored, its time not rolled back.
	t.Run("an added item's stored merge is retired as stored", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := addedPR(1, mustTime(tieEarlier))
		b.GitHub.IssueID = 101
		b.GitHub.State, b.GitHub.Merged = "closed", true
		b.GitHub.UpdatedAt = mustTime(tieLater)
		s.Seed("owner", b)
		runMoveRefresh(t, s, nil, nil, nil, map[string]string{"/repos/o/r/issues/1": merged(hit(101, tieAt))})
		if g := getItem(s, key); g.OnRadar() || !g.GitHub.Merged || !g.GitHub.UpdatedAt.Equal(b.GitHub.UpdatedAt) {
			t.Errorf("state=%s merged=%v onRadar=%v updated=%s", g.GitHub.State, g.GitHub.Merged, g.OnRadar(), g.GitHub.UpdatedAt)
		}
	})
	// Two items claim the path; the direct read confirms the stored merge, which an
	// earlier version stored as open work: it is retired.
	t.Run("a contested read confirms a stored merge never retired", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 101
		b.GitHub.State, b.GitHub.Merged = "closed", true
		b.GitHub.UpdatedAt = mustTime(tieAt)
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieEarlier))}, []string{hit(202, tieEarlier)}, nil, map[string]string{"/repos/o/r/issues/1": merged(hit(101, tieAt))})
		if g := getItem(s, key); g.OnRadar() {
			t.Errorf("state=%s merged=%v onRadar=%v, want retired", g.GitHub.State, g.GitHub.Merged, g.OnRadar())
		}
	})
	// A stored close never retired ties an open hit; the tie read shows a merge since.
	// The write records the merge retired, never with a zero retirement time.
	t.Run("a tie read retires a close stored as open work", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 101
		b.GitHub.State = "closed"
		b.GitHub.UpdatedAt = mustTime(tieAt)
		s.Seed("owner", b)
		mergedPull := strings.Replace(closeHit(pull(tieLater)), `"state":"closed"`, `"state":"closed","merged_at":"`+tieLater+`"`, 1)
		runMoveRefresh(t, s, []string{hit(101, tieAt)}, nil, nil, map[string]string{"/repos/o/r/issues/1": merged(hit(101, tieLater)), "/repos/o/r/pulls/1": mergedPull})
		if g := getItem(s, key); g.OnRadar() || !g.GitHub.Merged {
			t.Errorf("state=%s merged=%v onRadar=%v, want retired merged", g.GitHub.State, g.GitHub.Merged, g.OnRadar())
		}
	})
	// Two items claim the path; the issue read confirms the search's close of 101 at
	// the same second. That read settles the path: no second read is needed, so a pull
	// read GitHub refuses changes nothing.
	t.Run("a same-second close the path read confirms", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 202
		s.Seed("owner", b)
		a := closeHit(hit(101, tieAt))
		srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query().Get("q")
			switch {
			case r.URL.Path == "/user":
				fmt.Fprint(w, `{"login":"me"}`)
			case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
				fmt.Fprint(w, moveSearch([]string{hit(202, tieAt)}))
			case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
				fmt.Fprint(w, moveSearch([]string{a}))
			case r.URL.Path == "/search/issues":
				fmt.Fprint(w, moveSearch(nil))
			case r.URL.Path == "/repos/o/r/issues/1":
				fmt.Fprint(w, a)
			case r.URL.Path == "/repos/o/r/pulls/1":
				w.WriteHeader(http.StatusForbidden)
			default:
				fmt.Fprint(w, `[]`)
			}
		}))
		defer srv.Close()
		if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
			t.Fatal(err)
		}
		if g := getItem(s, key); g.GitHub.IssueID != 101 || g.OnRadar() {
			t.Errorf("id=%d onRadar=%v, want 101 retired at the path", g.GitHub.IssueID, g.OnRadar())
		}
	})
	// The search shows 101 merged at a path 202 held; the path read names 101 but
	// lags, open and older. It proves which item is there, and the merge stands.
	t.Run("a path read keeps the search's newer merge", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 202
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{merged(hit(101, tieAt))}, nil, nil, map[string]string{"/repos/o/r/issues/1": hit(101, tieEarlier), "/repos/o/r/pulls/1": pull(tieEarlier)})
		if g := getItem(s, key); g.GitHub.IssueID != 101 || g.OnRadar() || !g.GitHub.Merged {
			t.Errorf("id=%d onRadar=%v merged=%v, want 101 retired merged", g.GitHub.IssueID, g.OnRadar(), g.GitHub.Merged)
		}
	})
}

// Add Work stores an item only after reading it open, and records the GitHub version
// it read (AddedSeen): a search close older than that version leaves the item, and
// GitHub showing it open keeps it on the radar.
func TestClosedSearchHitBeforeTheAddIsConfirmed(t *testing.T) {
	s := worklist.NewMemoryStore()
	rows, outcome := worklist.AddItem(nil, addWorkRead(mustTime(tieLater)), mustTime(tieLater))
	if outcome != worklist.AddNew {
		t.Fatal(outcome)
	}
	s.Seed("owner", rows...)
	open := moveHit(101, "o/r", 1, "reopened", tieLater)
	stale := closeHit(moveHit(101, "o/r", 1, "closed before the user added it", tieAt))
	runMoveRefresh(t, s, []string{stale}, nil, nil, map[string]string{"/repos/o/r/issues/1": open, "/repos/o/r/pulls/1": tiePull(1, "reopened", tieOpened, tieLater, false)})
	if g := getItem(s, rows[0].ID); !g.OnRadar() {
		t.Errorf("added at %v, closed by the search at %s: state=%q onRadar=%v, want kept", g.AddedAt, tieAt, g.GitHub.State, g.OnRadar())
	}
}

// A direct read settles a close the times cannot, with one write per item that keeps
// the owner state, and it is held to the same identity and state rules everywhere.
func TestClosedSearchHitReadRules(t *testing.T) {
	const key = "github:o/r#1"
	hit := func(n int64, when string) string { return moveHit(n, "o/r", 1, "Search or issue", when) }
	direct := func(n int64, when string, draft bool) map[string]string {
		return map[string]string{"/repos/o/r/issues/1": hit(n, when), "/repos/o/r/pulls/1": withIssueID(tiePull(1, "Direct", tieOpened, when, draft), n+1000)}
	}
	merged := func(s string) string { return mergeHit(closeHit(s)) }
	// The tie read finds another contributor's draft while the review search dropped
	// the request: the item is retired as a draft, never left live beside it.
	t.Run("a tie read's draft is the one write", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 101
		b.GitHub.UpdatedAt = mustTime(tieAt)
		b.Signals.OpenedAt = mustTime(tieOpened)
		b.Signals.Reasons = []worklist.Reason{worklist.ReasonInvolved, worklist.ReasonReviewRequested}
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, direct(101, tieLater, true))
		if g := getItem(s, key); g.OnRadar() || !g.GitHub.Draft {
			t.Errorf("onRadar=%v draft=%v reasons=%v, want retired as a draft", g.OnRadar(), g.GitHub.Draft, g.Signals.Reasons)
		}
	})
	// Read open at T0, search closed at T1, added (read open by Add Work) at T2: the
	// older open answer confirms nothing, and the add stands.
	t.Run("an older open read does not confirm a close", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		rows, _ := worklist.AddItem(nil, addWorkRead(mustTime(tieLater)), mustTime(tieLater))
		s.Seed("owner", rows...)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, direct(101, tieEarlier, false))
		if g := getItem(s, key); !g.OnRadar() {
			t.Errorf("state=%s onRadar=%v, want the added item kept", g.GitHub.State, g.OnRadar())
		}
	})
	// The first conflict at a path: the read names the observed item, open at the
	// same second as the search's close. The read settles the tie.
	t.Run("a path read settles a same-second reopen", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := prItem(1)
		b.GitHub.IssueID = 202
		s.Seed("owner", b)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, direct(101, tieAt, false))
		if g := getItem(s, key); g.GitHub.IssueID != 101 || !g.OnRadar() {
			t.Errorf("id=%d state=%s onRadar=%v, want 101 open", g.GitHub.IssueID, g.GitHub.State, g.OnRadar())
		}
	})
	// An archived item returns: the search shows it merged, the read is older and
	// open. The merge stands, as without an archive.
	t.Run("a returning item keeps the search's merge", func(t *testing.T) {
		s, _ := returnFixture(t, false)
		runMoveRefresh(t, s, []string{merged(hit(101, tieLater))}, nil, nil, direct(101, tieAt, false))
		if g := getItem(s, key); g.GitHub.IssueID != 101 || !g.GitHub.Merged || g.OnRadar() {
			t.Errorf("id=%d merged=%v onRadar=%v, want 101 retired merged", g.GitHub.IssueID, g.GitHub.Merged, g.OnRadar())
		}
	})
	// An added row with no recorded identity; the review search returns 101 closed,
	// the read names 202. That is a path conflict: 202 gets no review request.
	t.Run("a read of another issue ID takes nothing from the hit", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		rows, _ := worklist.AddItem(nil, prItem(1), mustTime(tieLater))
		s.Seed("owner", rows...)
		runMoveRefresh(t, s, nil, []string{closeHit(hit(101, tieAt))}, nil, direct(202, tieLater, false))
		if g := getItem(s, key); g.GitHub.IssueID == 202 && slices.Contains(g.Signals.Reasons, worklist.ReasonReviewRequested) {
			t.Errorf("202 stored with %v from 101's review search", g.Signals.Reasons)
		}
	})
	// An added PR stored closed ties an open hit; the read shows a merge since. The
	// one write carries the add, so the merge is recorded retired.
	t.Run("a tie read's merge carries the add", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		b := addedPR(1, mustTime(tieEarlier))
		b.GitHub.State = "closed"
		b.GitHub.IssueID = 101
		b.GitHub.UpdatedAt = mustTime(tieAt)
		s.Seed("owner", b)
		m := direct(101, tieLater, false)
		m["/repos/o/r/issues/1"] = merged(hit(101, tieLater))
		m["/repos/o/r/pulls/1"] = strings.Replace(closeHit(withIssueID(tiePull(1, "Direct", tieOpened, tieLater, false), 1101)), `"state":"closed"`, `"state":"closed","merged_at":"`+tieLater+`"`, 1)
		runMoveRefresh(t, s, []string{hit(101, tieAt)}, nil, nil, m)
		if g := getItem(s, key); g.OnRadar() || !g.GitHub.Merged || !g.IsAdded() {
			t.Errorf("onRadar=%v merged=%v added=%v, want retired merged and still added", g.OnRadar(), g.GitHub.Merged, g.IsAdded())
		}
	})
}

// A direct read decides only what it can: a merge is final, an answer older than
// the evidence in dispute settles nothing, an added item stays wanted as another
// contributor's draft, and the read's decision survives relocation and renames.
func TestClosedSearchHitReadLimits(t *testing.T) {
	const key = "github:o/r#1"
	hit := func(id int64, when string) string { return moveHit(id, "o/r", 1, "Search or issue", when) }
	direct := func(id int64, when string, draft bool) map[string]string {
		return map[string]string{"/repos/o/r/issues/1": hit(id, when), "/repos/o/r/pulls/1": withIssueID(tiePull(1, "Direct", tieOpened, when, draft), id+1000)}
	}
	// An archived close and a direct open read at the same second: the read wins the
	// return, and relocation against that archive does not undo it.
	t.Run("a verified return survives relocation", func(t *testing.T) {
		a := prItem(1, worklist.Message{ID: "a", Role: worklist.RoleUser, Content: "A conversation"})
		a.GitHub.IssueID = 101
		a.GitHub.State = "closed"
		a.GitHub.UpdatedAt = mustTime(tieAt)
		a.Meta.CompletedAt = mustTime(tieAt)
		a.Signals.OpenedAt = mustTime(tieOpened)
		a.ID = worklist.ArchivedID(a)
		b := prItem(1)
		b.GitHub.IssueID = 202
		s := worklist.NewMemoryStore()
		s.Seed("owner", a, b)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, direct(101, tieAt, false))
		if g := getItem(s, key); g.GitHub.IssueID != 101 || !g.OnRadar() || g.GitHub.State != "open" {
			t.Errorf("id=%d onRadar=%v state=%s, want 101 open", g.GitHub.IssueID, g.OnRadar(), g.GitHub.State)
		}
	})
	// An added PR, stored open (a closed hit ties it) or closed (an open hit ties
	// it); the read shows another contributor's open draft. The owner asked for it.
	t.Run("an added item stays wanted as a draft", func(t *testing.T) {
		for _, wasClosed := range []bool{false, true} {
			s := worklist.NewMemoryStore()
			old := addedPR(1, mustTime(tieEarlier))
			old.GitHub.IssueID = 101
			old.GitHub.UpdatedAt = mustTime(tieAt)
			h := closeHit(hit(101, tieAt))
			if wasClosed {
				old.GitHub.State = "closed"
				h = hit(101, tieAt)
			}
			s.Seed("owner", old)
			runMoveRefresh(t, s, []string{h}, nil, nil, direct(101, tieLater, true))
			if g := getItem(s, key); !g.OnRadar() || !g.GitHub.Draft || !g.IsAdded() {
				t.Errorf("stored closed=%v: onRadar=%v draft=%v added=%v, want an open added draft", wasClosed, g.OnRadar(), g.GitHub.Draft, g.IsAdded())
			}
		}
	})
	// The stored row is 101; the search closes 101; the read proves the path serves
	// 202. 101 is displaced: retired, its conversation kept.
	t.Run("a known displaced item is retired", func(t *testing.T) {
		a := prItem(1, worklist.Message{ID: "a", Role: worklist.RoleUser, Content: "A's discussion"})
		a.GitHub.IssueID = 101
		a.GitHub.UpdatedAt = mustTime(tieAt)
		a.Signals.OpenedAt = mustTime(tieOpened)
		s := worklist.NewMemoryStore()
		s.Seed("owner", a)
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, direct(202, tieLater, false))
		if g := getItem(s, key); g.OnRadar() || len(g.Thread) != 1 {
			t.Errorf("id=%d onRadar=%v thread=%d, want 101 retired with its thread", g.GitHub.IssueID, g.OnRadar(), len(g.Thread))
		}
	})
	// Read closed at T0, search closed at T1, added (read open) at T2: the older close
	// contradicts the add and confirms nothing.
	t.Run("a close older than the add confirms nothing", func(t *testing.T) {
		b := addedPR(1, mustTime(tieLater))
		b.GitHub.IssueID = 101
		b.GitHub.UpdatedAt = mustTime(tieAt)
		s := worklist.NewMemoryStore()
		s.Seed("owner", b)
		m := direct(101, tieEarlier, false)
		for p, v := range m {
			m[p] = closeHit(v)
		}
		runMoveRefresh(t, s, []string{closeHit(hit(101, tieAt))}, nil, nil, m)
		if g := getItem(s, key); !g.OnRadar() {
			t.Errorf("retired at %s, want the added item kept", g.GitHub.UpdatedAt)
		}
	})
	// A recorded close ties an open hit; the read shows a merge with an older time.
	// The merge is final, and a later open hit cannot revive the PR.
	t.Run("a direct merge is final whatever its time", func(t *testing.T) {
		b := prItem(1)
		b.GitHub.IssueID = 101
		b.GitHub.State = "closed"
		b.GitHub.UpdatedAt = mustTime(tieAt)
		b.Meta.CompletedAt = mustTime(tieAt)
		s := worklist.NewMemoryStore()
		s.Seed("owner", b)
		m := direct(101, tieEarlier, false)
		m["/repos/o/r/issues/1"] = strings.Replace(closeHit(m["/repos/o/r/issues/1"]), `"pull_request":{`, `"pull_request":{"merged_at":"`+tieEarlier+`",`, 1)
		m["/repos/o/r/pulls/1"] = strings.Replace(closeHit(m["/repos/o/r/pulls/1"]), `"state":"closed"`, `"state":"closed","merged_at":"`+tieEarlier+`"`, 1)
		runMoveRefresh(t, s, []string{hit(101, tieAt)}, nil, nil, m)
		if g := getItem(s, key); !g.GitHub.Merged || g.OnRadar() {
			t.Errorf("merged=%v onRadar=%v, want retired merged", g.GitHub.Merged, g.OnRadar())
		}
		runMoveRefresh(t, s, []string{hit(101, tieLater)}, nil, nil, m)
		if g := getItem(s, key); g.OnRadar() {
			t.Error("a later open hit revived the merged PR")
		}
	})
	// An added PR whose repository was renamed: the direct read at the new address is
	// open (T2), the search's copy there closed (T1). The read wins the new path.
	t.Run("a renamed added item's open read beats a lagging close", func(t *testing.T) {
		s, a := seedMoved(t, false, false)
		a.GitHub.UpdatedAt = mustTime(tieEarlier)
		a.AddedAt = mustTime(tieLater)
		s.Seed("owner", a)
		next := moveHit(101, "o/new", 1, "Reopened", tieLater)
		stale := closeHit(moveHit(101, "o/new", 1, "Closed before add", tieAt))
		runMoveRefresh(t, s, []string{stale}, nil, map[string]string{"o/r": "o/new"}, map[string]string{"/repos/o/r/issues/1": next, "/repos/o/new/issues/1": next})
		if g := getItem(s, "github:o/new#1"); !g.OnRadar() || !g.IsAdded() || g.GitHub.State != "open" || len(g.Thread) != 1 {
			t.Errorf("new path onRadar=%v added=%v state=%s thread=%d, want open, added, with the conversation", g.OnRadar(), g.IsAdded(), g.GitHub.State, len(g.Thread))
		}
	})
}

// Which snapshot supplied a write's state is tracked apart from which item holds the
// path, the add is compared at GitHub's one-second precision, and an added item's
// read at a renamed repository's new path counts only for its own issue ID.
func TestClosedSearchHitStateSources(t *testing.T) {
	const dest = "github:o/new#1"
	aliases := map[string]string{"o/r": "o/new"}
	draft := func(raw string) string { return strings.Replace(raw, `"draft":false`, `"draft":true`, 1) }
	merge := func(raw string) string {
		return strings.Replace(closeHit(raw), `"pull_request":{`, `"pull_request":{"merged_at":"`+tieLater+`",`, 1)
	}
	reads := func(raw string) map[string]string {
		return map[string]string{"/repos/o/r/issues/1": raw, "/repos/o/new/issues/1": raw}
	}
	seedAdded := func(t *testing.T) (*worklist.MemoryStore, worklist.WorkItem) {
		s, a := seedMoved(t, false, false)
		a.GitHub.UpdatedAt = mustTime(tieEarlier)
		a.AddedAt = mustTime(tieEarlier)
		s.Seed("owner", a)
		return s, a
	}
	t.Run("a renamed added item's merge beats an older open hit", func(t *testing.T) {
		s, _ := seedAdded(t)
		runMoveRefresh(t, s, []string{moveHit(101, "o/new", 1, "Open before merge", tieAt)}, nil, aliases, reads(merge(moveHit(101, "o/new", 1, "Now merged", tieLater))))
		if g := getItem(s, dest); g.ID == "" || g.OnRadar() || !g.GitHub.Merged || !g.IsAdded() || len(g.Thread) != 1 {
			t.Errorf("exists=%v onRadar=%v merged=%v added=%v thread=%d, want retired merged, added, with the thread", g.ID != "", g.OnRadar(), g.GitHub.Merged, g.IsAdded(), len(g.Thread))
		}
	})
	t.Run("a renamed added draft stays at its new address", func(t *testing.T) {
		s, a := seedAdded(t)
		current := draft(moveHit(101, "o/new", 1, "Draft by Alice", tieLater))
		runMoveRefresh(t, s, []string{current}, nil, aliases, reads(current))
		g, old := getItem(s, dest), getItem(s, a.ID)
		if g.ID == "" || !g.OnRadar() || !g.GitHub.Draft || !g.IsAdded() || len(g.Thread) != 1 || old.OnRadar() {
			t.Errorf("new exists=%v onRadar=%v added=%v thread=%d, old live=%v", g.ID != "", g.OnRadar(), g.IsAdded(), len(g.Thread), old.OnRadar())
		}
	})
	// The owner added 101; the read at the new path names 202, another contributor's
	// draft. 202 is not the added item and gets no exception.
	t.Run("a redirected read of another item is not owner-added", func(t *testing.T) {
		s, _ := seedAdded(t)
		stale := closeHit(draft(moveHit(202, "o/new", 1, "B before reopen", tieAt)))
		runMoveRefresh(t, s, []string{stale}, nil, aliases, reads(draft(moveHit(202, "o/new", 1, "B, now a draft", tieLater))))
		if g := getItem(s, dest); g.ID != "" && g.OnRadar() {
			t.Errorf("202 live: added=%v draft=%v", g.IsAdded(), g.GitHub.Draft)
		}
	})
	// A stored close (101, at a former path) ties the search's open copy; the path
	// read is open but older. The state written is the search's, not the read's, so
	// relocation applies the search tie rule and the close stands.
	t.Run("a path check is not a read of the state", func(t *testing.T) {
		a := prItem(1, worklist.Message{ID: "a", Role: worklist.RoleUser, Content: "A's discussion"})
		a.ID, a.GitHub.Repo = "github:o/former#1", "o/former"
		a.GitHub.IssueID = 101
		a.GitHub.UpdatedAt = mustTime(tieAt)
		a.GitHub.State = "closed"
		a.Meta.CompletedAt = mustTime(tieAt)
		a.Signals.OpenedAt = mustTime(tieOpened)
		b := prItem(1)
		b.GitHub.IssueID = 202
		s := worklist.NewMemoryStore()
		s.Seed("owner", a, b)
		direct := map[string]string{"/repos/o/r/issues/1": moveHit(101, "o/r", 1, "Older open read", tieEarlier), "/repos/o/r/pulls/1": withIssueID(tiePull(1, "Older open read", tieOpened, tieEarlier, false), 1101)}
		runMoveRefresh(t, s, []string{moveHit(101, "o/r", 1, "Search open, tied with the close", tieAt)}, nil, nil, direct)
		if g := getItem(s, b.ID); g.GitHub.IssueID != 101 || g.OnRadar() || g.GitHub.State != "closed" {
			t.Errorf("id=%d onRadar=%v state=%q, want 101 closed", g.GitHub.IssueID, g.OnRadar(), g.GitHub.State)
		}
	})
	// A renamed added item stored closed; the read at the new path shows it reopened
	// at the same second: the read wins its tie through relocation.
	t.Run("a moved read wins its own tie", func(t *testing.T) {
		s, a := seedAdded(t)
		a.GitHub.State = "closed"
		a.GitHub.UpdatedAt = mustTime(tieAt)
		s.Seed("owner", a)
		runMoveRefresh(t, s, []string{closeHit(moveHit(101, "o/new", 1, "Lagging close", tieAt))}, nil, aliases, reads(moveHit(101, "o/new", 1, "Reopened", tieAt)))
		if g := getItem(s, dest); !g.OnRadar() || g.GitHub.State != "open" {
			t.Errorf("onRadar=%v state=%q, want open", g.OnRadar(), g.GitHub.State)
		}
	})
	// Add Work read version 00:00:00 open and saved the add at 00:00:00.100; the PR
	// closed later that second, which GitHub also dates 00:00:00. The fresh read ties
	// the version the owner saw and, current, decides: the close retires it.
	t.Run("a close in the add's second retires", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		rows, _ := worklist.AddItem(nil, addWorkRead(mustTime(tieAt)), mustTime(tieAt).Add(100*time.Millisecond))
		s.Seed("owner", rows...)
		closed := closeHit(moveHit(101, "o/r", 1, "Closed after the add, same second", tieAt))
		direct := map[string]string{"/repos/o/r/issues/1": closed, "/repos/o/r/pulls/1": closeHit(withIssueID(tiePull(1, "Closed after the add, same second", tieOpened, tieAt, false), 1101))}
		for range 2 {
			runMoveRefresh(t, s, []string{closed}, nil, nil, direct)
		}
		if g := getItem(s, rows[0].ID); g.OnRadar() {
			t.Errorf("live after two confirmed closes dated %s, added %s", tieAt, g.AddedAt)
		}
	})
	// No search returns the added item; its direct read is a close from a second
	// before the add: Add Work read it open after that, so it stays.
	t.Run("a direct close before the add leaves it", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		rows, _ := worklist.AddItem(nil, addWorkRead(mustTime(tieLater)), mustTime(tieLater))
		s.Seed("owner", rows...)
		runMoveRefresh(t, s, nil, nil, nil, map[string]string{"/repos/o/r/issues/1": closeHit(moveHit(101, "o/r", 1, "Closed before the add", tieAt))})
		if g := getItem(s, rows[0].ID); !g.OnRadar() {
			t.Errorf("added %s, retired by a close dated %s", g.AddedAt, g.GitHub.UpdatedAt)
		}
	})
}

// One order decides every copy, whichever stage meets it, and a snapshot's source
// travels with it: a direct read keeps a same-second tie only while its own fields
// are the ones written. The owner's add counts as GitHub's open version Add Work
// read (AddedSeen), never as gofer's save time.
func TestClosedSearchHitOneOrder(t *testing.T) {
	const dest = "github:o/new#1"
	aliases := map[string]string{"o/r": "o/new"}
	draft := func(raw string) string { return strings.Replace(raw, `"draft":false`, `"draft":true`, 1) }
	merge := func(raw string) string {
		return strings.Replace(raw, `"pull_request":{`, `"pull_request":{"merged_at":"`+tieAt+`",`, 1)
	}
	pull := func(repo string, id int64, when string, isDraft bool) string {
		return strings.ReplaceAll(withIssueID(tiePull(1, "Direct", tieOpened, when, isDraft), id+1000), "o/r", repo)
	}
	reads := func(raw string) map[string]string {
		return map[string]string{"/repos/o/r/issues/1": raw, "/repos/o/new/issues/1": raw}
	}
	seedAdded := func(t *testing.T, seen string) (*worklist.MemoryStore, worklist.WorkItem) {
		s, a := seedMoved(t, false, false)
		a.GitHub.UpdatedAt = mustTime(tieEarlier)
		a.AddedAt = mustTime(seen)
		a.AddedSeen = mustTime(seen)
		s.Seed("owner", a)
		return s, a
	}
	// Search open at T0, the redirected read a close at T1, Add Work read it open at
	// T2: the rename does not make the older close authoritative.
	t.Run("a renamed item's add beats an older redirected close", func(t *testing.T) {
		s, a := seedAdded(t, tieLater)
		runMoveRefresh(t, s, []string{moveHit(101, "o/new", 1, "Open from before the close", tieEarlier)}, nil, aliases,
			reads(closeHit(moveHit(101, "o/new", 1, "Closed before the add", tieAt))))
		if g := getItem(s, dest); g.ID == "" || !g.OnRadar() || !g.IsAdded() || len(g.Thread) != 1 {
			t.Errorf("exists=%v onRadar=%v state=%q added=%v thread=%d; former live=%v", g.ID != "", g.OnRadar(), g.GitHub.State, g.IsAdded(), len(g.Thread), getItem(s, a.ID).OnRadar())
		}
	})
	// A contested path's read is open at the same second as the search's close and
	// the stored close at the old path: it keeps the tie through relocation.
	t.Run("a contested read keeps its tie through relocation", func(t *testing.T) {
		a := prItem(1, worklist.Message{ID: "a", Role: worklist.RoleUser, Content: "A discussion"})
		a.GitHub.IssueID = 101
		a.GitHub.State = "closed"
		a.GitHub.UpdatedAt = mustTime(tieAt)
		a.Meta.CompletedAt = mustTime(tieAt)
		a.Signals.OpenedAt = mustTime(tieOpened)
		s := worklist.NewMemoryStore()
		s.Seed("owner", a)
		obs := moveHit(101, "o/new", 1, "A", tieAt)
		runMoveRefresh(t, s, []string{closeHit(obs)}, []string{moveHit(202, "o/new", 1, "Stale B", tieEarlier)}, nil, map[string]string{"/repos/o/new/issues/1": obs})
		if g := getItem(s, dest); g.GitHub.IssueID != 101 || !g.OnRadar() {
			t.Errorf("id=%d state=%q onRadar=%v, want 101 open", g.GitHub.IssueID, g.GitHub.State, g.OnRadar())
		}
	})
	// The moved read (open, T0) loses to a stored close at T1; the archive's open
	// copy at T1 ties that close. Neither stored copy is a direct read, so the close
	// wins the tie: the read's source does not pass to a snapshot that replaced it.
	t.Run("a read's source leaves with its snapshot", func(t *testing.T) {
		s, a := seedAdded(t, tieEarlier)
		a.GitHub.State = "closed"
		a.GitHub.UpdatedAt = mustTime(tieAt)
		arch := prItem(1)
		arch.ID, arch.GitHub.Repo = dest, "o/new"
		arch.GitHub.IssueID = 101
		arch.GitHub.UpdatedAt = mustTime(tieAt)
		arch.Signals.OpenedAt = mustTime(tieOpened)
		arch.Meta.CompletedAt = mustTime(tieAt)
		arch.ID = worklist.ArchivedID(arch)
		b := prItem(1)
		b.ID, b.GitHub.Repo = dest, "o/new"
		b.GitHub.IssueID = 202
		s.Seed("owner", a, arch, b)
		early := moveHit(101, "o/new", 1, "Earlier open A", tieEarlier)
		m := reads(early)
		m["/repos/o/new/pulls/1"] = pull("o/new", 101, tieEarlier, false)
		runMoveRefresh(t, s, []string{early}, nil, aliases, m)
		if g := getItem(s, dest); g.GitHub.IssueID != 101 || g.OnRadar() || g.GitHub.State != "closed" {
			t.Errorf("id=%d state=%q onRadar=%v, want 101 closed", g.GitHub.IssueID, g.GitHub.State, g.OnRadar())
		}
	})
	// The contested path's read shows the added item merged; the redirected read of
	// its old path is an older close. The merge is recorded at the new path, added.
	t.Run("a contested merge carries the add", func(t *testing.T) {
		s := worklist.NewMemoryStore()
		a := addedPR(1, mustTime(tieEarlier))
		a.GitHub.IssueID = 101
		a.GitHub.UpdatedAt = mustTime(tieEarlier)
		s.Seed("owner", a)
		m := map[string]string{"/repos/o/new/issues/1": merge(closeHit(moveHit(101, "o/new", 1, "A merged", tieLater))), "/repos/o/r/issues/1": closeHit(moveHit(101, "o/new", 1, "Older A", tieAt))}
		runMoveRefresh(t, s, []string{moveHit(101, "o/new", 1, "A", tieEarlier)}, []string{moveHit(202, "o/new", 1, "Stale B", tieEarlier)}, aliases, m)
		if g := getItem(s, dest); g.ID == "" || !g.GitHub.Merged || g.OnRadar() || !g.IsAdded() {
			t.Errorf("exists=%v merged=%v onRadar=%v added=%v, want retired merged and added", g.ID != "", g.GitHub.Merged, g.OnRadar(), g.IsAdded())
		}
	})
	// The added item's path now serves PR 202, merged: the added row is displaced,
	// never given 202's merge, so its real copy reopens freely at its new address.
	t.Run("a replacement's merge is not recorded on the added item", func(t *testing.T) {
		s, a := seedAdded(t, tieEarlier)
		b := merge(closeHit(moveHit(202, "o/r", 1, "B now owns this number", tieAt)))
		bp := strings.Replace(closeHit(pull("o/r", 202, tieAt, false)), `"state":"closed"`, `"state":"closed","merged_at":"`+tieAt+`"`, 1)
		runMoveRefresh(t, s, nil, nil, nil, map[string]string{"/repos/o/r/issues/1": b, "/repos/o/r/pulls/1": bp})
		if g := getItem(s, a.ID); g.GitHub.IssueID == 101 && g.GitHub.Merged {
			t.Errorf("202's merge stored on 101 (title %q)", g.GitHub.Title)
		}
		runMoveRefresh(t, s, []string{moveHit(101, "o/new", 1, "Real A is open", tieLater)}, nil, nil, nil)
		if g := getItem(s, dest); g.GitHub.IssueID != 101 || !g.OnRadar() || g.GitHub.Merged {
			t.Errorf("id=%d onRadar=%v merged=%v, want 101 open", g.GitHub.IssueID, g.OnRadar(), g.GitHub.Merged)
		}
	})
	// The new path held 202; the search and both reads show the added 101 there as
	// another contributor's draft. The owner added it, so it stays on the radar.
	t.Run("an added draft displaces another occupant", func(t *testing.T) {
		s, a := seedAdded(t, tieEarlier)
		b := prItem(1)
		b.ID, b.GitHub.Repo = dest, "o/new"
		b.GitHub.IssueID = 202
		s.Seed("owner", a, b)
		actual := draft(moveHit(101, "o/new", 1, "A is Alice's draft", tieLater))
		m := reads(actual)
		m["/repos/o/new/pulls/1"] = pull("o/new", 101, tieLater, true)
		runMoveRefresh(t, s, []string{actual}, nil, aliases, m)
		if g := getItem(s, dest); g.GitHub.IssueID != 101 || !g.IsAdded() || !g.GitHub.Draft || !g.OnRadar() {
			t.Errorf("id=%d added=%v draft=%v onRadar=%v, want the added 101 draft live", g.GitHub.IssueID, g.IsAdded(), g.GitHub.Draft, g.OnRadar())
		}
	})
}

// The same immutable PR has two producers in one run: the read settling two search
// candidates at its path, and readAdded's own read. Only the former saw its merge,
// and one write per item is chosen by the one order, never by batch order.
func TestClosedSearchHitOneWinnerAcrossWrites(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := addedPR(1, mustTime(tieEarlier))
	a.GitHub.IssueID = 101
	a.GitHub.UpdatedAt = mustTime(tieEarlier)
	s.Seed("owner", a)
	aHit := moveHit(101, "o/r", 1, "A from search", tieAt)
	bHit := moveHit(202, "o/r", 1, "B from search", tieEarlier)
	merge := strings.Replace(strings.Replace(moveHit(101, "o/r", 1, "A is merged", tieLater), `"state":"open"`, `"state":"closed"`, 1), `"pull_request":{`, `"pull_request":{"merged_at":"`+tieLater+`",`, 1)
	var issueReads atomic.Int32
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, moveSearch([]string{bHit}))
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
			fmt.Fprint(w, moveSearch([]string{aHit}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		case r.URL.Path == "/repos/o/r/issues/1":
			if issueReads.Add(1) == 1 {
				fmt.Fprint(w, merge)
			} else {
				fmt.Fprint(w, aHit)
			}
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	g := getItem(s, a.ID)
	if g.OnRadar() || !g.GitHub.Merged {
		t.Fatalf("direct reads=%d; returned merge(%s) and earlier open(%s) for 101; stored ID=%d live=%v merged=%v title=%s", issueReads.Load(), tieLater, tieAt, g.GitHub.IssueID, g.OnRadar(), g.GitHub.Merged, g.GitHub.Title)
	}
}

// A redirected read establishes where an added item moved even when its state is
// older than the store's; the search has the newest snapshot there, and the owner's
// add and conversation move to it.
func TestClosedSearchHitMovedReadProvesIdentity(t *testing.T) {
	s, a := seedMoved(t, false, false)
	a.GitHub.Draft = true
	a.GitHub.UpdatedAt = mustTime(tieAt)
	a.AddedAt = mustTime(tieEarlier)
	s.Seed("owner", a)
	draftAt := func(at string) string {
		return strings.Replace(moveHit(101, "o/new", 1, "A remains a draft", at), `"draft":false`, `"draft":true`, 1)
	}
	stale, latest := draftAt(tieEarlier), draftAt(tieLater)
	runMoveRefresh(t, s, []string{latest}, nil, map[string]string{"o/r": "o/new"}, map[string]string{"/repos/o/r/issues/1": stale, "/repos/o/new/issues/1": stale})
	dest, former := getItem(s, "github:o/new#1"), getItem(s, a.ID)
	if dest.ID == "" || !dest.OnRadar() || !dest.GitHub.Draft || !dest.IsAdded() || len(dest.Thread) != 1 || former.OnRadar() {
		t.Fatalf("always open/draft for same ID 101: new exists=%v active=%v added=%v draft=%v thread=%d; old active=%v added=%v", dest.ID != "", dest.ID != "" && dest.OnRadar(), dest.IsAdded(), dest.GitHub.Draft, len(dest.Thread), former.OnRadar(), former.IsAdded())
	}
}

// Two direct reads of one path can name different items (it changed hands between
// them): the latest read says which item holds the path, and only then are versions
// compared, within that item; the displaced item's retirement does not compete.
func TestClosedSearchHitLatestReadDecidesThePath(t *testing.T) {
	for _, name := range []string{"both reads identify the replacement", "last path read identifies the original"} {
		t.Run(name, func(t *testing.T) {
			s := worklist.NewMemoryStore()
			a := addedPR(1, mustTime(tieEarlier))
			a.GitHub.IssueID = 101
			a.GitHub.Title = "Original"
			a.GitHub.UpdatedAt = mustTime(tieEarlier)
			a.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "A's original discussion"}}
			s.Seed("owner", a)
			aHit := moveHit(101, "o/r", 1, "A from search", tieEarlier)
			bHit := moveHit(202, "o/r", 1, "B from search", tieAt)
			closedB := strings.Replace(strings.Replace(moveHit(202, "o/r", 1, "B, merged", tieLater), `"state":"open"`, `"state":"closed"`, 1), `"pull_request":{`, `"pull_request":{"merged_at":"`+tieLater+`",`, 1)
			currentA := moveHit(101, "o/r", 1, "A now at the path", "2026-03-01T00:00:00Z")
			var reads atomic.Int32
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"me"}`)
				case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
					fmt.Fprint(w, moveSearch([]string{bHit}))
				case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
					fmt.Fprint(w, moveSearch([]string{aHit}))
				case r.URL.Path == "/search/issues":
					fmt.Fprint(w, moveSearch(nil))
				case r.URL.Path == "/repos/o/r/issues/1":
					if reads.Add(1) == 1 || name == "both reads identify the replacement" {
						fmt.Fprint(w, closedB)
					} else {
						fmt.Fprint(w, currentA)
					}
				default:
					fmt.Fprint(w, `[]`)
				}
			}))
			defer srv.Close()
			if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
				t.Fatal(err)
			}
			g := getItem(s, a.ID)
			if reads.Load() != 2 {
				t.Fatalf("setup: expected two direct reads, got %d", reads.Load())
			}
			if name == "both reads identify the replacement" {
				if g.GitHub.IssueID != 202 || !g.GitHub.Merged || g.OnRadar() {
					t.Fatalf("both GETs returned merged 202; canonical row id=%d merged=%v live=%v thread=%d", g.GitHub.IssueID, g.GitHub.Merged, g.OnRadar(), len(g.Thread))
				}
			} else {
				if g.GitHub.IssueID != 101 || !g.OnRadar() {
					t.Fatalf("final GET returned current open 101; canonical row id=%d merged=%v live=%v", g.GitHub.IssueID, g.GitHub.Merged, g.OnRadar())
				}
			}
		})
	}
}

// As TestClosedSearchHitLatestReadDecidesThePath, but the item the last read finds
// at the path is closed: its retirement is built from the stored row, and still
// records that the read saw it there (SeenAt), so the latest read decides.
func TestClosedSearchHitLatestClosedReadDecidesThePath(t *testing.T) {
	s := worklist.NewMemoryStore()
	a := addedPR(1, mustTime(tieEarlier))
	a.GitHub.IssueID = 101
	a.GitHub.Title = "Original"
	a.GitHub.UpdatedAt = mustTime(tieEarlier)
	a.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "A's original discussion"}}
	s.Seed("owner", a)
	closed := func(raw string) string { return strings.Replace(raw, `"state":"open"`, `"state":"closed"`, 1) }
	aHit := moveHit(101, "o/r", 1, "A from search", tieEarlier)
	bHit := moveHit(202, "o/r", 1, "B from search", tieAt)
	earlier := closed(moveHit(202, "o/r", 1, "B earlier at the path", tieLater))
	latest := closed(moveHit(101, "o/r", 1, "A now at the path", "2026-03-01T00:00:00Z"))
	var reads atomic.Int32
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		switch {
		case r.URL.Path == "/user":
			fmt.Fprint(w, `{"login":"me"}`)
		case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
			fmt.Fprint(w, moveSearch([]string{bHit}))
		case r.URL.Path == "/search/issues" && strings.Contains(q, "is:pr"):
			fmt.Fprint(w, moveSearch([]string{aHit}))
		case r.URL.Path == "/search/issues":
			fmt.Fprint(w, moveSearch(nil))
		case r.URL.Path == "/repos/o/r/issues/1":
			if reads.Add(1) == 1 {
				fmt.Fprint(w, earlier)
			} else {
				fmt.Fprint(w, latest)
			}
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer srv.Close()
	if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
		t.Fatal(err)
	}
	g := getItem(s, a.ID)
	if reads.Load() != 2 {
		t.Fatalf("setup: expected exactly two direct reads, got %d", reads.Load())
	}
	if g.GitHub.IssueID != 101 || g.GitHub.Title != "A now at the path" || g.OnRadar() || !g.IsAdded() || len(g.Thread) != 1 {
		t.Errorf("both reads said closed, the later named 101: canonical ID=%d title=%q added=%v thread=%d", g.GitHub.IssueID, g.GitHub.Title, g.IsAdded(), len(g.Thread))
	}
}

// A contested path's read, then readAdded's read of the same path: the latest read
// says which item holds it even when its state is older than the store's (it writes
// nothing, but still counts), and a row stored before issue IDs were recorded is
// matched by type and creation time, so a replacement's read is never bound to it.
func TestClosedSearchHitPathIdentityIndependentOfState(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "newer stored reopen"
		if legacy {
			name = "legacy predecessor is not the replacement"
		}
		t.Run(name, func(t *testing.T) {
			a := addedPR(1, mustTime(tieEarlier))
			a.GitHub.IssueID = 101
			a.GitHub.UpdatedAt = mustTime(tieLater)
			a.GitHub.Title = "A"
			a.Signals.OpenedAt = mustTime(tieOpened)
			a.Thread = []worklist.Message{{ID: "q", Role: worklist.RoleUser, Content: "A's original discussion"}}
			if legacy {
				a.GitHub.IssueID = 0
				a.Type = worklist.TypeIssue
			}
			s := worklist.NewMemoryStore()
			s.Seed("owner", a)
			aHit := moveHit(101, "o/r", 1, "A", tieEarlier)
			bHit := moveHit(202, "o/r", 1, "B from search", tieAt)
			closed := func(s string) string { return strings.Replace(s, `"state":"open"`, `"state":"closed"`, 1) }
			firstB := closed(moveHit(202, "o/r", 1, "Verified B", tieLater))
			latest := closed(moveHit(101, "o/r", 1, "Old A close", tieEarlier))
			if legacy {
				aHit = strings.Replace(aHit, `,"pull_request":{"url":"x"}`, "", 1)
				latest = firstB
			}
			var reads atomic.Int32
			srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query().Get("q")
				switch {
				case r.URL.Path == "/user":
					fmt.Fprint(w, `{"login":"me"}`)
				case r.URL.Path == "/search/issues" && strings.Contains(q, "review-requested:@me"):
					fmt.Fprint(w, moveSearch([]string{bHit}))
				case r.URL.Path == "/search/issues" && ((legacy && strings.Contains(q, "is:issue")) || (!legacy && strings.Contains(q, "is:pr"))):
					fmt.Fprint(w, moveSearch([]string{aHit}))
				case r.URL.Path == "/search/issues":
					fmt.Fprint(w, moveSearch(nil))
				case r.URL.Path == "/repos/o/r/issues/1":
					if reads.Add(1) == 1 {
						fmt.Fprint(w, firstB)
					} else {
						fmt.Fprint(w, latest)
					}
				default:
					fmt.Fprint(w, `[]`)
				}
			}))
			defer srv.Close()
			if err := Run(context.Background(), Params{JobType: JobIngest, GitHubBaseURL: srv.URL, Client: srv.Client()}, fakeVendor{token: "tok"}, NewStoreSink(s, "owner")); err != nil {
				t.Fatal(err)
			}
			if reads.Load() != 2 {
				t.Fatalf("setup: expected 2 reads, got %d", reads.Load())
			}
			g := getItem(s, a.ID)
			if legacy {
				if g.GitHub.IssueID != 202 || g.Type != worklist.TypePullRequest || g.OnRadar() || len(g.Thread) != 0 {
					t.Errorf("both reads identified PR 202; canonical row id=%d type=%s title=%q thread length=%d", g.GitHub.IssueID, g.Type, g.GitHub.Title, len(g.Thread))
				}
			} else {
				if g.GitHub.IssueID != 101 || !g.OnRadar() || !g.IsAdded() || len(g.Thread) != 1 {
					t.Errorf("latest read identified 101, with a state older than its stored reopen; canonical id=%d state=%s added=%v", g.GitHub.IssueID, g.GitHub.State, g.IsAdded())
				}
			}
		})
	}
}
