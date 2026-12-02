package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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
	// Every check is recorded with its time, whatever it found: the private
	// reference as Gone, the one that failed as Unread, so neither is checked first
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
		if s.CheckedAt.IsZero() {
			v += " unchecked"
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
