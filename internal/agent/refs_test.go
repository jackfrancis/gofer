package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// enrich records the references the comments make and reads the referenced items
// that are not on the radar (one on the radar is shown as its own row, a private one
// not at all). It sends neither the body's references, which a refresh may have
// replaced meanwhile, nor details it did not read.
func TestRunEnrichReadsReferences(t *testing.T) {
	var (
		mu      sync.Mutex
		lookups []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
			return
		case r.URL.Path == "/repos/secret/repo":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 9, "full_name": "secret/repo", "private": true})
			return
		case strings.Contains(r.URL.Path, "/timeline"):
			if strings.Contains(r.URL.Path, "/issues/1/") {
				_, _ = w.Write([]byte(`[{"event":"commented","created_at":"2026-01-02T00:00:00Z","actor":{"login":"bob"},"body":"see other/x#5 and secret/repo#6"}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
			return
		case strings.Contains(r.URL.Path, "/issues/"):
			mu.Lock()
			lookups = append(lookups, r.URL.Path)
			mu.Unlock()
			if strings.HasSuffix(r.URL.Path, "/issues/8") {
				http.Error(w, "refused", http.StatusForbidden) // a transient failure (a 5xx is retried, slowly)
				return
			}
			repo := strings.TrimPrefix(r.URL.Path[:strings.Index(r.URL.Path, "/issues/")], "/repos/")
			body := `{"repository_url":"http://` + r.Host + `/repos/` + repo + `","title":"T ` + r.URL.Path + `","state":"open"`
			if repo == "other/x" {
				body += `,"pull_request":{"merged_at":null}`
			}
			_, _ = w.Write([]byte(body + `}`))
			return
		}
		githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`[]`)) }).ServeHTTP(w, r)
	}))
	defer srv.Close()

	body := &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}, {Repo: "o/r", Number: 3}, {Repo: "o/r", Number: 8}}}
	sink := &memSink{items: []worklist.WorkItem{
		{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, BodyRefs: body}},
		{ID: "github:o/r#2", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2}},
	}}
	newer := &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}, {Repo: "o/r", Number: 3}, {Repo: "o/r", Number: 8}, {Repo: "o/r", Number: 7}}}
	sink.beforeIngest = func() { sink.items[0].GitHub.BodyRefs = newer } // a refresh lands meanwhile
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	g := sink.items[0].GitHub
	if !reflect.DeepEqual(g.BodyRefs, newer) {
		t.Fatalf("BodyRefs = %+v, want the refresh's", g.BodyRefs)
	}
	if want := []worklist.RefKey{{Repo: "other/x", Number: 5}, {Repo: "secret/repo", Number: 6}}; g.CommentRefs == nil || !reflect.DeepEqual(g.CommentRefs.Refs, want) {
		t.Fatalf("CommentRefs = %+v, want %v", g.CommentRefs, want)
	}
	// Every attempt is recorded with its time, whatever it found: the private
	// reference as Gone, the one that failed as Unread, so neither is tried first
	// again on every pass.
	var got []string
	for _, s := range g.RefInfo {
		v := s.Ref().ID() + " " + string(s.Type)
		if s.Gone {
			v += "gone"
		}
		if s.Unread {
			v += "unread"
		}
		if s.LastTried().IsZero() {
			v += " untried"
		}
		got = append(got, v)
	}
	if want := []string{"github:o/r#3 issue", "github:o/r#8 unread", "github:other/x#5 pull_request", "github:secret/repo#6 gone"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("RefInfo = %v, want %v", got, want)
	}
	for _, p := range lookups {
		if strings.HasSuffix(p, "/issues/2") {
			t.Errorf("looked up %s, which is on the radar", p)
		}
	}
}

// Every pass but the refresh (body) and enrich (comments, details) sends no
// references, so the merge keeps the stored ones rather than the copy the pass read.
func TestClearRefsOnRetire(t *testing.T) {
	it := worklist.WorkItem{GitHub: worklist.GitHubRef{
		BodyRefs:    &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}}},
		CommentRefs: &worklist.RefList{},
		RefInfo:     []worklist.RefSummary{{Repo: "o/r", Number: 2}},
	}}
	r := retire(it, it.CreatedAt)
	if r.GitHub.BodyRefs != nil || r.GitHub.CommentRefs != nil || r.GitHub.RefInfo != nil {
		t.Fatalf("retire sends references: %+v", r.GitHub)
	}
}

// A pass checks at most maxRefLookups references, those checked longest ago first,
// so successive passes rotate through more references than one pass reaches.
func TestRunEnrichRotatesReferenceChecks(t *testing.T) {
	var (
		mu     sync.Mutex
		looked map[string]bool
	)
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
		case strings.Contains(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(`[]`))
		case strings.HasPrefix(r.URL.Path, "/repos/ext/r/issues/"):
			mu.Lock()
			looked[strings.TrimPrefix(r.URL.Path, "/repos/ext/r/issues/")] = true
			mu.Unlock()
			_, _ = w.Write([]byte(`{"repository_url":"http://` + r.Host + `/repos/ext/r","title":"t","state":"open"}`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	// 4 items x 16 references: 64, all checked before, oldest first by number.
	base := time.Now().Add(-time.Hour)
	var items []worklist.WorkItem
	for i := 0; i < 4; i++ {
		it := worklist.WorkItem{ID: "github:o/r#" + strconv.Itoa(100+i), Source: "github",
			GitHub: worklist.GitHubRef{Repo: "o/r", Number: 100 + i, BodyRefs: &worklist.RefList{}}}
		for j := 0; j < 16; j++ {
			n := 1 + i*16 + j
			it.GitHub.BodyRefs.Refs = append(it.GitHub.BodyRefs.Refs, worklist.RefKey{Repo: "ext/r", Number: n})
			it.GitHub.RefInfo = append(it.GitHub.RefInfo, worklist.RefSummary{Repo: "ext/r", Number: n, Type: worklist.TypeIssue,
				Title: "t", State: "open", CheckedAt: base.Add(time.Duration(n) * time.Second)})
		}
		items = append(items, it)
	}
	sink := &memSink{items: items}
	run := func() map[string]bool {
		looked = map[string]bool{}
		if err := Run(context.Background(),
			Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()},
			fakeVendor{token: "t"}, sink); err != nil {
			t.Fatal(err)
		}
		return looked
	}
	first := run()
	if len(first) != maxRefLookups || first["61"] || !first["1"] {
		t.Fatalf("first pass checked %d (61: %v, 1: %v), want the %d checked longest ago", len(first), first["61"], first["1"], maxRefLookups)
	}
	second := run()
	for _, n := range []string{"61", "62", "63", "64"} {
		if !second[n] {
			t.Errorf("second pass did not check #%s, which the first pass left", n)
		}
	}
}

// refServer answers a referenced issue in ext/r through handle, which reports the
// issue number it was asked for.
func refServer(handle func(w http.ResponseWriter, r *http.Request, n string)) *httptest.Server {
	return httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		if n, ok := strings.CutPrefix(r.URL.Path, "/repos/ext/r/issues/"); ok {
			handle(w, r, n)
			return
		}
		http.NotFound(w, r)
	}))
}

func refItem(n ...int) worklist.WorkItem {
	it := worklist.WorkItem{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, BodyRefs: &worklist.RefList{}}}
	for _, v := range n {
		it.GitHub.BodyRefs.Refs = append(it.GitHub.BodyRefs.Refs, worklist.RefKey{Repo: "ext/r", Number: v})
	}
	return it
}

func refOK(w http.ResponseWriter, r *http.Request) {
	_, _ = w.Write([]byte(`{"repository_url":"http://` + r.Host + `/repos/ext/r","title":"t","state":"open"}`))
}

// Each lookup is stamped when it returns, not when the batch does: one that
// finished before a slow one is an earlier observation, so a deletion seen in
// between by another pass outranks it.
func TestReadRefInfoStampsEachLookup(t *testing.T) {
	srv := refServer(func(w http.ResponseWriter, r *http.Request, n string) {
		if n == "2" {
			time.Sleep(300 * time.Millisecond)
		}
		refOK(w, r)
	})
	defer srv.Close()
	it := refItem(1, 2)
	out, _ := readRefInfo(context.Background(), github.NewClient(srv.Client(), srv.URL), "t", []worklist.WorkItem{it}, []*worklist.RefList{nil}, 1)
	fast, slow := out["github:ext/r#1"], out["github:ext/r#2"]
	if fast.at.IsZero() || slow.at.Sub(fast.at) < 200*time.Millisecond {
		t.Fatalf("fast at %v, slow at %v: want each its own time", fast.at, slow.at)
	}
	upd := refInfoUpdate(it, nil, out)
	if len(upd) != 2 || !upd[0].CheckedAt.Equal(fast.at) || !upd[1].CheckedAt.Equal(slow.at) {
		t.Fatalf("update = %+v", upd)
	}
}

// A lookup the run's deadline cuts short is an attempt: the next pass tries the
// references it never reached before the slow ones again.
func TestReadRefInfoRotatesPastTimeouts(t *testing.T) {
	var (
		mu     sync.Mutex
		looked []string
	)
	srv := refServer(func(w http.ResponseWriter, r *http.Request, n string) {
		mu.Lock()
		looked = append(looked, n)
		mu.Unlock()
		if v, _ := strconv.Atoi(n); v <= enrichConcurrency {
			<-r.Context().Done() // slow: outlasts the run
			return
		}
		refOK(w, r)
	})
	defer srv.Close()
	gh := github.NewClient(srv.Client(), srv.URL)
	it := refItem(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
	for pass := 1; pass <= 2; pass++ {
		looked = nil
		ctx, cancel := context.WithTimeout(context.Background(), enrichReserve+400*time.Millisecond)
		out, _ := readRefInfo(ctx, gh, "t", []worklist.WorkItem{it}, []*worklist.RefList{nil}, 1)
		cancel()
		in := worklist.WorkItem{GitHub: worklist.GitHubRef{RefInfo: refInfoUpdate(it, nil, out)}}
		worklist.KeepReferences(&in, it)
		it.GitHub.RefInfo = in.GitHub.RefInfo
		if pass == 1 {
			if len(out) != enrichConcurrency {
				t.Fatalf("pass 1 recorded %d lookups, want the %d that timed out", len(out), enrichConcurrency)
			}
			for _, s := range it.GitHub.RefInfo {
				if !s.Unread || s.TriedAt.IsZero() || !s.CheckedAt.IsZero() {
					t.Fatalf("a timed-out lookup = %+v, want an attempt that read nothing", s)
				}
			}
		}
	}
	slices.Sort(looked)
	if !slices.Contains(looked, "9") || !slices.Contains(looked, "10") {
		t.Fatalf("pass 2 looked up %v, want #9 and #10, which pass 1 never reached", looked)
	}
}

// A reference whose transfer led to a deleted issue is written back Gone, naming
// that destination (Resolved), so the deletion counts against it wherever it is
// named.
func TestReadRefInfoRecordsGoneDestination(t *testing.T) {
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/ext/r/issues/12":
			http.Redirect(w, r, "http://"+r.Host+"/repos/new/r/issues/37", http.StatusMovedPermanently)
		case "/repos/new/r/issues/37":
			http.Error(w, "deleted", http.StatusGone)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	it := refItem(12)
	out, _ := readRefInfo(context.Background(), github.NewClient(srv.Client(), srv.URL), "t", []worklist.WorkItem{it}, []*worklist.RefList{nil}, 1)
	upd := refInfoUpdate(it, nil, out)
	if len(upd) != 1 || !upd[0].Gone || upd[0].Resolved == nil || *upd[0].Resolved != (worklist.RefKey{Repo: "new/r", Number: 37}) ||
		upd[0].Ref() != (worklist.RefKey{Repo: "ext/r", Number: 12}) || upd[0].CheckedAt.IsZero() {
		t.Fatalf("update = %+v, want ext/r#12 gone at new/r#37", upd)
	}
	g := worklist.GitHubRef{RefInfo: upd}
	worklist.BoundReferences(&g)
	if r := g.RefInfo[0].Resolved; r == nil || *r != (worklist.RefKey{Repo: "new/r", Number: 37}) {
		t.Fatalf("bounded = %+v, want the destination kept", g.RefInfo[0])
	}
}

// settled is items after settleRefInfo's write-backs are merged.
func settled(t *testing.T, items ...worklist.WorkItem) ([]worklist.WorkItem, [][]worklist.RefSummary) {
	t.Helper()
	upd := make([][]worklist.RefSummary, len(items))
	settleRefInfo(items, make([]*worklist.RefList, len(items)), upd)
	out := slices.Clone(items)
	for i := range out {
		inc := worklist.WorkItem{GitHub: worklist.GitHubRef{RefInfo: upd[i]}}
		worklist.KeepReferences(&inc, out[i])
		out[i].GitHub.RefInfo = inc.GitHub.RefInfo
	}
	return out, upd
}

// dropLinks is it after a refresh found its body names no reference.
func dropLinks(it worklist.WorkItem) worklist.WorkItem {
	inc := worklist.WorkItem{GitHub: worklist.GitHubRef{BodyRefs: &worklist.RefList{}}}
	worklist.KeepReferences(&inc, it)
	it.GitHub.BodyRefs, it.GitHub.RefInfo = inc.GitHub.BodyRefs, inc.GitHub.RefInfo
	return it
}

func parent(n int, ref worklist.RefKey, info worklist.RefSummary) worklist.WorkItem {
	return worklist.WorkItem{ID: "github:o/r#" + strconv.Itoa(n), Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: n,
		BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{ref}}, RefInfo: []worklist.RefSummary{info}}}
}

// Details a later check by another parent contradicts are superseded, never
// replaced by that check: the parent keeps its own observation of where GitHub
// answered from and when, and its own attempt time, so removing the other parent's
// link later brings nothing back, redirects keep their own times, and rotation still
// follows the address's own lookups. Settled items are written once.
func TestSettleRefInfoSupersedesOutdatedDetails(t *testing.T) {
	old, dest := worklist.RefKey{Repo: "old/r", Number: 12}, worklist.RefKey{Repo: "new/r", Number: 12}
	t1, tried, t2 := time.Unix(100, 0).UTC(), time.Unix(120, 0).UTC(), time.Unix(200, 0).UTC()
	p1 := parent(1, old, worklist.RefSummary{Repo: "old/r", Number: 12, Type: worklist.TypeIssue, Title: "Deleted", State: "open", Resolved: &dest, CheckedAt: t1, TriedAt: tried})
	p2 := parent(2, dest, worklist.RefSummary{Repo: "new/r", Number: 12, Gone: true, CheckedAt: t2})
	after, upd := settled(t, p1, p2)
	if len(upd[1]) != 0 || len(upd[0]) != 1 {
		t.Fatalf("updates = %+v, want one, for the first parent", upd)
	}
	got := upd[0][0]
	if got.Ref() != old || !got.Superseded || got.Displayable() || got.Shown() != dest || !got.CheckedAt.Equal(t1) || !got.LastTried().Equal(tried) ||
		!got.SupersededAt.Equal(t2) {
		t.Fatalf("update = %+v, want old/r#12 superseded by the t2 deletion, its redirect, check and attempt times its own", got)
	}
	if _, upd := settled(t, after...); len(upd[0])+len(upd[1]) != 0 {
		t.Fatalf("settled items written again: %+v", upd)
	}
	v := worklist.ResolveRefs(nil, worklist.WorkItem.OnRadar, []worklist.WorkItem{after[0], dropLinks(after[1])})
	if s, ok := v.Latest(v.Final(old)); !ok || s.Displayable() {
		t.Fatalf("after the deletion's link was removed: latest = %+v, %v; want nothing to show", s, ok)
	}

	// The same details checked later elsewhere change nothing.
	same := p1.GitHub.RefInfo[0]
	same.Repo, same.Resolved, same.CheckedAt = "new/r", nil, t2
	if _, upd := settled(t, p1, parent(2, dest, same)); len(upd[0])+len(upd[1]) != 0 {
		t.Fatalf("matching details superseded: %+v", upd)
	}
}

// Renamed A→B and back: the parent whose check found it at B is superseded, and the
// redirect it recorded keeps its own time, so both names still settle on A.
func TestSettleRefInfoRenameBack(t *testing.T) {
	a, b := worklist.RefKey{Repo: "a/r", Number: 5}, worklist.RefKey{Repo: "b/r", Number: 5}
	p1 := parent(1, a, worklist.RefSummary{Repo: "a/r", Number: 5, Type: worklist.TypeIssue, Title: "old", State: "open", Resolved: &b, CheckedAt: time.Unix(100, 0).UTC()})
	p2 := parent(2, b, worklist.RefSummary{Repo: "b/r", Number: 5, Type: worklist.TypeIssue, Title: "new", State: "open", Resolved: &a, CheckedAt: time.Unix(200, 0).UTC()})
	after, upd := settled(t, p1, p2)
	if len(upd[0]) != 1 || !upd[0][0].Superseded || len(upd[1]) != 0 {
		t.Fatalf("updates = %+v, want the first parent's check superseded", upd)
	}
	v := worklist.ResolveRefs(nil, worklist.WorkItem.OnRadar, after)
	if fa, fb := v.Final(a), v.Final(b); fa != a || fb != a {
		t.Fatalf("after settling: Final(a) = %v, Final(b) = %v; want both a/r#5", fa, fb)
	}
}

// A→B→C: the parent whose check found the issue at B is superseded once another
// shows it moved on to C, so removing that parent's link later shows nothing at B
// (C may be an item the owner hid, which enrich does not read).
func TestSettleRefInfoMovedOn(t *testing.T) {
	a, b, c := worklist.RefKey{Repo: "a/r", Number: 5}, worklist.RefKey{Repo: "b/r", Number: 5}, worklist.RefKey{Repo: "c/r", Number: 5}
	p1 := parent(1, a, worklist.RefSummary{Repo: "a/r", Number: 5, Type: worklist.TypeIssue, Title: "t", State: "open", Resolved: &b, CheckedAt: time.Unix(100, 0).UTC()})
	p2 := parent(2, b, worklist.RefSummary{Repo: "b/r", Number: 5, Type: worklist.TypeIssue, Title: "t", State: "open", Resolved: &c, CheckedAt: time.Unix(200, 0).UTC()})
	after, upd := settled(t, p1, p2)
	if len(upd[0]) != 1 || !upd[0][0].Superseded || len(upd[1]) != 0 {
		t.Fatalf("updates = %+v, want the first parent's check superseded", upd)
	}
	v := worklist.ResolveRefs(nil, worklist.WorkItem.OnRadar, []worklist.WorkItem{after[0], dropLinks(after[1])})
	if f := v.Final(a); f != b {
		t.Fatalf("Final(a) = %v, want b/r#5 (the move to C is forgotten)", f)
	}
	if s, ok := v.Latest(b); ok && s.Displayable() {
		t.Fatalf("Latest(b) = %+v, want nothing to show", s)
	}
}

// A→B→C where C has its own radar row: the details found at B are still superseded,
// so if C is later hidden and the link that recorded B→C removed, B shows nothing.
func TestSettleRefInfoMovedOnToRadarItem(t *testing.T) {
	a, b, c := worklist.RefKey{Repo: "a/r", Number: 5}, worklist.RefKey{Repo: "b/r", Number: 5}, worklist.RefKey{Repo: "c/r", Number: 5}
	p1 := parent(1, a, worklist.RefSummary{Repo: "a/r", Number: 5, Type: worklist.TypeIssue, Title: "t", State: "open", Resolved: &b, CheckedAt: time.Unix(100, 0).UTC()})
	p2 := parent(2, b, worklist.RefSummary{Repo: "b/r", Number: 5, Type: worklist.TypeIssue, Title: "t", State: "open", Resolved: &c, CheckedAt: time.Unix(200, 0).UTC()})
	cItem := worklist.WorkItem{ID: "github:c/r#5", Source: "github", GitHub: worklist.GitHubRef{Repo: "c/r", Number: 5}}
	after, upd := settled(t, p1, p2, cItem)
	if len(upd[0]) != 1 || !upd[0][0].Superseded || !upd[0][0].SupersededAt.Equal(time.Unix(200, 0).UTC()) {
		t.Fatalf("updates = %+v, want the first parent's check superseded at 200", upd)
	}
	cItem.Meta.HiddenAt = time.Unix(300, 0)
	v := worklist.ResolveRefs(nil, worklist.WorkItem.OnRadar, []worklist.WorkItem{after[0], dropLinks(after[1]), cItem})
	if s, ok := v.Latest(v.Final(a)); ok && s.Displayable() {
		t.Fatalf("Latest = %+v, want nothing to show at b", s)
	}
}

// oneItemRefs is a server answering every referenced issue 410 (recording the
// lookups) and two items naming ext/r#9 with cached details, the second also naming
// ext/r#10 and carrying a human override; the first names the second too.
func oneItemRefs(t *testing.T) (*httptest.Server, *memSink, func() []string) {
	t.Helper()
	var (
		mu      sync.Mutex
		lookups []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login":"me"}`))
			return
		case strings.Contains(r.URL.Path, "/timeline"):
			_, _ = w.Write([]byte(`[]`))
			return
		case strings.Contains(r.URL.Path, "/issues/"):
			mu.Lock()
			lookups = append(lookups, r.URL.Path)
			mu.Unlock()
			http.Error(w, "deleted", http.StatusGone)
			return
		}
		githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`[]`)) }).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	x, b := worklist.RefKey{Repo: "ext/r", Number: 9}, worklist.RefKey{Repo: "o/r", Number: 2}
	cached := worklist.RefSummary{Repo: "ext/r", Number: 9, Type: worklist.TypeIssue, Title: "Deleted", State: "open", CheckedAt: time.Unix(100, 0).UTC()}
	sink := &memSink{items: []worklist.WorkItem{
		{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1,
			BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{x, b}}, RefInfo: []worklist.RefSummary{cached}}},
		{ID: "github:o/r#2", Source: "github", Meta: worklist.Metadata{Origin: worklist.OriginUser, Priority: "P0"},
			GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2, Title: "B",
				BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{x, {Repo: "ext/r", Number: 10}}}, RefInfo: []worklist.RefSummary{cached}}},
	}}
	return srv, sink, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(lookups) }
}

// A one-item enrich judges references owner-wide: a referenced item on the radar is
// not looked up, and what the item's lookups find reaches every other item naming
// the same issue, so a deletion found there leaves no other parent's cached details
// standing. Only the item's own references are looked up, and another item's write
// is reference-only: its override, and what landed on it meanwhile, stand.
func TestRunEnrichOneItemSettlesOwnerWide(t *testing.T) {
	srv, sink, lookups := oneItemRefs(t)
	x := worklist.RefKey{Repo: "ext/r", Number: 9}
	sink.beforeIngest = func() { // landed on B meanwhile: an unhide
		sink.items[1].Meta.AwaitingRefresh = true
		sink.items[1].Signals.Labels = []string{"fresh"}
	}
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client(), ItemID: "github:o/r#1"},
		fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	for i, it := range sink.items {
		if s, ok := it.GitHub.RefSummaryFor(x); !ok || s.Displayable() {
			t.Errorf("item %d: ext/r#9 = %+v, want the deletion to have reached it", i, s)
		}
	}
	if b := sink.items[1]; b.Meta.Origin != worklist.OriginUser || b.Meta.Priority != "P0" || !b.Meta.AwaitingRefresh ||
		!slices.Equal(b.Signals.Labels, []string{"fresh"}) || b.GitHub.Title != "B" {
		t.Errorf("the other item's write-back changed more than its references: %+v %+v", b.Meta, b.Signals)
	}
	for _, p := range lookups() {
		if strings.HasSuffix(p, "/issues/2") || strings.HasSuffix(p, "/issues/10") {
			t.Errorf("looked up %s: on the radar, or not the item's own reference", p)
		}
	}
}

// failSelect is a sink whose owner-wide selections fail: the radar cannot be read,
// though the enriched item's own read (a selection naming it) still works.
type failSelect struct{ *memSink }

func (f failSelect) Select(ctx context.Context, sel worklist.Selection) ([]worklist.WorkItem, string, error) {
	if len(sel.IDs) > 0 {
		return f.memSink.Select(ctx, sel)
	}
	return nil, "", errors.New("store unavailable")
}

// When the radar cannot be read, a one-item enrich leaves references to a later
// pass rather than record a result on its item alone.
func TestRunEnrichOneItemDefersRefsWithoutRadar(t *testing.T) {
	srv, sink, lookups := oneItemRefs(t)
	if err := Run(context.Background(),
		Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client(), ItemID: "github:o/r#1"},
		fakeVendor{token: "t"}, failSelect{sink}); err != nil {
		t.Fatal(err)
	}
	if got := lookups(); len(got) != 0 {
		t.Errorf("looked up %v without the radar", got)
	}
	for i, it := range sink.items {
		if s, _ := it.GitHub.RefSummaryFor(worklist.RefKey{Repo: "ext/r", Number: 9}); !s.Displayable() || !s.CheckedAt.Equal(time.Unix(100, 0).UTC()) {
			t.Errorf("item %d: ext/r#9 = %+v, want it untouched", i, s)
		}
	}
}

// Newer evidence against details already superseded advances SupersededAt, its
// check and attempt times untouched, so a delayed read made before that evidence
// cannot restore them after the evidence's holder drops its link.
func TestSettleRefInfoAdvancesSupersession(t *testing.T) {
	x := worklist.RefKey{Repo: "ext/r", Number: 9}
	at := func(m int) time.Time { return time.Date(2026, 1, 1, 10, m, 0, 0, time.UTC) }
	det := worklist.RefSummary{Repo: "ext/r", Number: 9, Type: worklist.TypeIssue, Title: "Old", State: "open", CheckedAt: at(-10), TriedAt: at(-5)}
	p1 := parent(1, x, det.Supersede(at(0))) // a title change, at 10:00
	p2 := parent(2, x, worklist.RefSummary{Repo: "ext/r", Number: 9, Gone: true, CheckedAt: at(10)})
	after, upd := settled(t, p1, p2)
	if len(upd[0]) != 1 || !upd[0][0].SupersededAt.Equal(at(10)) || !upd[0][0].CheckedAt.Equal(at(-10)) || !upd[0][0].LastTried().Equal(at(-5)) {
		t.Fatalf("updates = %+v, want the supersession advanced to 10:10, check and attempt times kept", upd)
	}
	if _, upd := settled(t, after...); len(upd[0])+len(upd[1]) != 0 {
		t.Fatalf("written again: %+v", upd)
	}
	delayed := det
	delayed.CheckedAt, delayed.TriedAt, delayed.Title = at(5), at(5), "Old"
	inc := worklist.WorkItem{GitHub: worklist.GitHubRef{RefInfo: []worklist.RefSummary{delayed}}}
	worklist.KeepReferences(&inc, after[0])
	if s := inc.GitHub.RefInfo[0]; s.Displayable() {
		t.Fatalf("a delayed 10:05 read restored the details: %+v", s)
	}
}

// A retirement from a fresh read keeps the body references that read parsed (an
// empty list too, which clears the stored ones); one inferred from absence sends
// none, so the merge keeps the stored list.
func TestRetireKeepsReadBodyRefs(t *testing.T) {
	now := time.Now().UTC()
	stored := worklist.WorkItem{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, State: "open",
		BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 2}}}}}
	fresh := stored
	fresh.GitHub.State = "closed"
	fresh.GitHub.BodyRefs = &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 3}}}
	if got := retireItem(fresh, stored, now).GitHub.BodyRefs; got == nil || !reflect.DeepEqual(got.Refs, fresh.GitHub.BodyRefs.Refs) {
		t.Fatalf("retired from a read: BodyRefs = %+v, want the read's", got)
	}
	fresh.GitHub.BodyRefs = &worklist.RefList{Refs: []worklist.RefKey{}}
	if got := retireItem(fresh, stored, now).GitHub.BodyRefs; got == nil || len(got.Refs) != 0 {
		t.Fatalf("retired from a read naming none: BodyRefs = %+v, want an empty list", got)
	}
	if got := retire(stored, now).GitHub.BodyRefs; got != nil {
		t.Fatalf("retired from absence: BodyRefs = %+v, want none sent", got)
	}
}

// Every item's referenced-item details from one pass land in one write, however many
// items the item write-back takes batches for, so a failure partway can never leave
// one parent holding the deletion while another still shows the deleted details; a
// failed write records none of them.
func TestRunEnrichWritesRefsAtomically(t *testing.T) {
	srv, _, _ := oneItemRefs(t)
	x := worklist.RefKey{Repo: "ext/r", Number: 9}
	cached := worklist.RefSummary{Repo: "ext/r", Number: 9, Type: worklist.TypeIssue, Title: "Deleted", State: "open", CheckedAt: time.Unix(100, 0).UTC()}
	parents := func() []worklist.WorkItem {
		var items []worklist.WorkItem
		for n := 1; n <= writeBackChunk+5; n++ {
			items = append(items, worklist.WorkItem{ID: fmt.Sprintf("github:o/r#%d", n), Source: "github",
				GitHub: worklist.GitHubRef{Repo: "o/r", Number: n, BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{x}}, RefInfo: []worklist.RefSummary{cached}}})
		}
		return items
	}
	params := Params{JobType: JobEnrich, Provider: "github", GitHubBaseURL: srv.URL, Client: srv.Client()}

	failing := &memSink{items: parents(), refsErr: errors.New("store unavailable")}
	if err := Run(context.Background(), params, fakeVendor{token: "t"}, failing); err == nil {
		t.Fatal("a failed details write was reported as success")
	}
	for _, it := range failing.items {
		if s, _ := it.GitHub.RefSummaryFor(x); !s.Displayable() || !s.CheckedAt.Equal(cached.CheckedAt) {
			t.Fatalf("%s: ext/r#9 = %+v after a failed write, want it as stored", it.ID, s)
		}
	}

	sink := &memSink{items: parents()}
	if err := Run(context.Background(), params, fakeVendor{token: "t"}, sink); err != nil {
		t.Fatal(err)
	}
	if sink.refWrites != 1 {
		t.Errorf("details written in %d writes, want one", sink.refWrites)
	}
	for _, it := range sink.items {
		if s, _ := it.GitHub.RefSummaryFor(x); s.Displayable() {
			t.Errorf("%s: ext/r#9 = %+v, want the deletion", it.ID, s)
		}
	}
}

// One write sends each shared observation once: 350 parents naming the same 20
// issues fit one request with room to spare (repeating each summary per parent took
// over 10 MiB).
func TestRefWritesShareObservations(t *testing.T) {
	var sums []worklist.RefSummary
	for n := 1; n <= 20; n++ {
		sums = append(sums, worklist.RefSummary{Repo: "ext/r", Number: n, Type: worklist.TypePullRequest, Title: strings.Repeat("t", worklist.MaxRefTitleBytes),
			State: "open", Author: "someone", Labels: []string{"kind/bug", "area/x", "priority/p1"}, CheckedAt: time.Unix(100, 0).UTC(), TriedAt: time.Unix(100, 0).UTC()})
	}
	var updates []worklist.ItemRefInfo
	for p := 1; p <= 350; p++ {
		updates = append(updates, worklist.ItemRefInfo{ID: fmt.Sprintf("github:o/r#%d", p), IssueID: int64(p), RefInfo: sums})
	}
	w := worklist.PackRefUpdates(updates)
	b, _ := json.Marshal(w)
	if len(w.Summaries) != 20 || len(b) > MaxRefsBody/4 {
		t.Fatalf("%d summaries, %d bytes; want 20, well under %d", len(w.Summaries), len(b), MaxRefsBody)
	}
	if err := w.Validate(); err != nil {
		t.Fatalf("Validate = %v", err)
	}
	for _, it := range w.Items {
		if len(it.Refs) != 20 {
			t.Fatalf("%s names %d summaries, want 20", it.ID, len(it.Refs))
		}
	}
}

// Writes are split only between issues: every item's summaries of addresses naming
// one final item (a transfer's old address and its destination included) go in one
// write, so each issue's results and supersessions land together.
func TestRefBatchesKeepIssuesWhole(t *testing.T) {
	old, dest, other := worklist.RefKey{Repo: "old/r", Number: 1}, worklist.RefKey{Repo: "new/r", Number: 1}, worklist.RefKey{Repo: "ext/r", Number: 2}
	at := time.Unix(100, 0).UTC()
	moved := worklist.RefSummary{Repo: "old/r", Number: 1, Type: worklist.TypeIssue, Title: "t", State: "open", Resolved: &dest, CheckedAt: at}
	items := []worklist.WorkItem{parent(1, old, moved), parent(2, dest, moved), parent(3, other, moved)}
	upd := [][]worklist.RefSummary{
		{moved.Supersede(at.Add(time.Hour))},
		{{Repo: "new/r", Number: 1, Gone: true, CheckedAt: at.Add(time.Hour)}, {Repo: "ext/r", Number: 2, Gone: true, CheckedAt: at}},
		{{Repo: "ext/r", Number: 2, Gone: true, CheckedAt: at}},
	}
	v := worklist.ResolveRefs(nil, nil, items)
	defer func(b int) { refBatchBudget = b }(refBatchBudget)
	refBatchBudget = 1 // every issue its own write
	batches := refBatches(items, upd, v)
	if len(batches) != 2 {
		t.Fatalf("%d writes, want one per issue: %+v", len(batches), batches)
	}
	names := func(b []worklist.ItemRefInfo) (out []string) {
		for _, u := range b {
			for _, s := range u.RefInfo {
				out = append(out, u.ID+" "+s.Ref().ID())
			}
		}
		slices.Sort(out)
		return out
	}
	want := [][]string{
		{"github:o/r#2 github:ext/r#2", "github:o/r#3 github:ext/r#2"},
		{"github:o/r#1 github:old/r#1", "github:o/r#2 github:new/r#1"},
	}
	for i, b := range batches {
		if got := names(b); !slices.Equal(got, want[i]) {
			t.Errorf("write %d = %v, want %v", i, got, want[i])
		}
	}
	refBatchBudget = MaxRefsBody
	if batches := refBatches(items, upd, v); len(batches) != 1 {
		t.Errorf("%d writes under a roomy budget, want one", len(batches))
	}
}

// After a partial timeline read, the references a pass judges are the ones the
// store will keep: the found comment references joined with the stored ones, each
// once, capped as KeepReferences caps them, so no write carries more details than
// an item may hold.
func TestEffectiveRefsMatchTheStore(t *testing.T) {
	var body, comments []worklist.RefKey
	for n := 1; n <= worklist.MaxRefs; n++ {
		body = append(body, worklist.RefKey{Repo: "b/r", Number: n})
		comments = append(comments, worklist.RefKey{Repo: "c/r", Number: n})
	}
	it := worklist.WorkItem{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1,
		BodyRefs: &worklist.RefList{Refs: body}, CommentRefs: &worklist.RefList{Refs: comments}}}
	found := &worklist.RefList{Refs: []worklist.RefKey{{Repo: "new/r", Number: 1}, comments[0]}, Partial: true}
	got := effectiveRefs(it, found)
	inc := worklist.WorkItem{GitHub: worklist.GitHubRef{CommentRefs: &worklist.RefList{Refs: found.Refs, Partial: true}}}
	worklist.KeepReferences(&inc, it)
	if want := inc.GitHub.References(); len(got) > worklist.MaxRefInfo || !slices.Equal(got, want) {
		t.Fatalf("effective refs = %d %v, want the store's %d %v", len(got), got, len(want), want)
	}
}

// Writes are bounded by the items they touch as well as by bytes: two issues whose
// parents together exceed worklist.MaxRefInfoBatch go in two writes, each of which
// the plane accepts.
func TestRefBatchesBoundParents(t *testing.T) {
	n := worklist.MaxRefInfoBatch/2 + 1
	var items []worklist.WorkItem
	var upd [][]worklist.RefSummary
	for p := 0; p < 2*n; p++ {
		ref := worklist.RefKey{Repo: "ext/r", Number: 1 + p%2}
		items = append(items, worklist.WorkItem{ID: fmt.Sprintf("github:o/r#%d", p+1)})
		upd = append(upd, []worklist.RefSummary{{Repo: ref.Repo, Number: ref.Number, Gone: true, CheckedAt: time.Unix(100, 0)}})
	}
	batches := refBatches(items, upd, worklist.ResolveRefs(nil, nil))
	if len(batches) != 2 {
		t.Fatalf("%d writes, want two", len(batches))
	}
	for i, b := range batches {
		if len(b) != n || len(b) > worklist.MaxRefInfoBatch {
			t.Errorf("write %d touches %d items, want %d", i, len(b), n)
		}
	}
}
