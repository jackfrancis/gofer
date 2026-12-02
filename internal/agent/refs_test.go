package agent

import (
	"context"
	"encoding/json"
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
	out, _ := readRefInfo(context.Background(), github.NewClient(srv.Client(), srv.URL), "t", []worklist.WorkItem{it}, []*worklist.RefList{nil})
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
		out, _ := readRefInfo(ctx, gh, "t", []worklist.WorkItem{it}, []*worklist.RefList{nil})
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
	out, _ := readRefInfo(context.Background(), github.NewClient(srv.Client(), srv.URL), "t", []worklist.WorkItem{it}, []*worklist.RefList{nil})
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

// A deletion one parent saw is copied onto every other parent's older copy of the
// issue, under that parent's own address and alias, so removing the first parent's
// link cannot bring the older details back. Settled copies are written once.
func TestSettleRefInfoCopiesLatestCheck(t *testing.T) {
	old, dest := worklist.RefKey{Repo: "old/r", Number: 12}, worklist.RefKey{Repo: "new/r", Number: 12}
	t1, t2 := time.Unix(100, 0).UTC(), time.Unix(200, 0).UTC()
	p1 := worklist.WorkItem{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1,
		BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{old}},
		RefInfo:  []worklist.RefSummary{{Repo: "old/r", Number: 12, Type: worklist.TypeIssue, Title: "Deleted", State: "open", Resolved: &dest, CheckedAt: t1}}}}
	p2 := worklist.WorkItem{ID: "github:o/r#2", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2,
		BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{dest}},
		RefInfo:  []worklist.RefSummary{{Repo: "new/r", Number: 12, Gone: true, CheckedAt: t2}}}}
	items := []worklist.WorkItem{p1, p2}
	upd := make([][]worklist.RefSummary, 2)
	settleRefInfo(items, make([]*worklist.RefList, 2), upd)
	if len(upd[1]) != 0 || len(upd[0]) != 1 {
		t.Fatalf("updates = %+v, want one, for the first parent", upd)
	}
	got := upd[0][0]
	if got.Ref() != old || !got.Gone || got.Resolved == nil || *got.Resolved != dest || !got.CheckedAt.Equal(t2) {
		t.Fatalf("copy = %+v, want Gone under old/r#12, resolved to new/r#12, checked at t2", got)
	}

	// Apply it, then the second parent drops its link (its copy is pruned).
	inc := worklist.WorkItem{GitHub: worklist.GitHubRef{RefInfo: upd[0]}}
	worklist.KeepReferences(&inc, p1)
	p1.GitHub.RefInfo = inc.GitHub.RefInfo
	inc = worklist.WorkItem{GitHub: worklist.GitHubRef{BodyRefs: &worklist.RefList{}}}
	worklist.KeepReferences(&inc, p2)
	p2.GitHub.BodyRefs, p2.GitHub.RefInfo = inc.GitHub.BodyRefs, inc.GitHub.RefInfo
	v := worklist.ResolveRefs(nil, []worklist.WorkItem{p1, p2})
	if s, ok := v.Latest(v.Final(old)); !ok || !s.Gone {
		t.Fatalf("after the link was removed: latest = %+v, %v; want the deletion", s, ok)
	}
	upd = make([][]worklist.RefSummary, 2)
	settleRefInfo([]worklist.WorkItem{p1, p2}, make([]*worklist.RefList, 2), upd)
	if len(upd[0])+len(upd[1]) != 0 {
		t.Fatalf("settled copies written again: %+v", upd)
	}
}
