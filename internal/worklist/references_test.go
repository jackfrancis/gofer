package worklist

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseReferences(t *testing.T) {
	text := strings.Join([]string{
		"Fixes #12 and relates to kubernetes/kubernetes#99.",
		"See https://github.com/other/repo/pull/7#issuecomment-1 and https://github.com/o/r/issues/12.",
		"(#13), #14.",
		"Not refs: abc#15, x/y#16abc, &#17;, #18abc, issue#19, `#20`, http://example.com/a#21",
		"> quoted #22",
		"```",
		"#23 in code",
		"```",
		"Self: #5 and o/r#5 are this item; O/R#12 repeats #12.",
		"",
		"A link is read by its destination: [#42](https://github.com/upstream/lib/pull/42), [see](https://example.com/#43).",
		"",
		"<!-- template: #50 -->",
		"",
		"Inline <!-- #51 --> and `` #52 `` and ![#53](https://github.com/o/r/issues/54) are not refs.",
		"",
		`Use <code>#60</code> as an example, <KBD>a <b>#61</b></KBD> too, and <a href="https://github.com/upstream/lib/issues/62">#63</a>; then #64.`,
		"",
		`<a title="e.g. href=https://github.com/o/r/issues/70" href="https://github.com/o/r/issues/71">this</a>.`,
	}, "\n")
	got := ParseReferences(text, "o/r", 5)
	want := []RefKey{
		{"o/r", 12}, {"kubernetes/kubernetes", 99}, {"other/repo", 7}, {"o/r", 13}, {"o/r", 14}, {"upstream/lib", 42},
		{"upstream/lib", 62}, {"o/r", 64}, {"o/r", 71},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ParseReferences = %v, want %v", got, want)
	}
}

func TestParseReferencesBounded(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 3*MaxRefs; i++ {
		fmt.Fprintf(&b, "#%d ", i)
	}
	if got := ParseReferences(b.String(), "o/r", 0); len(got) != MaxRefs || got[0].Number != 1 {
		t.Fatalf("got %d refs starting %v, want the first %d", len(got), got[:1], MaxRefs)
	}
}

// The bound counts distinct references: repeats of one never crowd out the next.
func TestParseReferencesDistinctLimit(t *testing.T) {
	text := strings.Repeat("#42 ", 80) + "\n\n#43"
	if got := ParseReferences(text, "o/r", 1); !reflect.DeepEqual(got, []RefKey{{"o/r", 42}, {"o/r", 43}}) {
		t.Fatalf("got %v", got)
	}
}

func refList(refs ...RefKey) *RefList { return &RefList{Refs: refs} }

// A write-back that carries no references keeps the stored ones: only the refresh
// sends the body's and only enrich the comments' and the details.
func TestKeepReferencesKeepsWhatIsNotSent(t *testing.T) {
	stored := WorkItem{GitHub: GitHubRef{
		BodyRefs:    refList(RefKey{"o/r", 1}),
		CommentRefs: refList(RefKey{"o/r", 2}),
		RefInfo:     []RefSummary{{Repo: "o/r", Number: 1, Title: "one"}, {Repo: "o/r", Number: 2, Title: "two"}},
	}}
	in := WorkItem{}
	KeepReferences(&in, stored)
	if !reflect.DeepEqual(in.GitHub.BodyRefs, stored.GitHub.BodyRefs) || !reflect.DeepEqual(in.GitHub.CommentRefs, stored.GitHub.CommentRefs) ||
		!reflect.DeepEqual(in.GitHub.RefInfo, stored.GitHub.RefInfo) {
		t.Fatalf("kept %+v, want the stored references", in.GitHub)
	}
}

// A fresh body list replaces the stored one, and details of a reference no list names
// any more go.
func TestKeepReferencesReplacesAndPrunes(t *testing.T) {
	stored := WorkItem{GitHub: GitHubRef{
		BodyRefs: refList(RefKey{"o/r", 1}),
		RefInfo:  []RefSummary{{Repo: "o/r", Number: 1, Title: "one"}},
	}}
	in := WorkItem{GitHub: GitHubRef{BodyRefs: refList(RefKey{"o/r", 3})}}
	KeepReferences(&in, stored)
	if got := in.GitHub.References(); !reflect.DeepEqual(got, []RefKey{{"o/r", 3}}) {
		t.Fatalf("references = %v", got)
	}
	if len(in.GitHub.RefInfo) != 0 {
		t.Fatalf("details of a dropped reference kept: %v", in.GitHub.RefInfo)
	}
}

// A partial comment read adds to the stored list; details are folded in per
// reference, a Gone entry replaces them with a record of the check.
func TestKeepReferencesPartialAndDetails(t *testing.T) {
	stored := WorkItem{GitHub: GitHubRef{
		CommentRefs: refList(RefKey{"o/r", 2}, RefKey{"o/r", 4}),
		RefInfo:     []RefSummary{{Repo: "o/r", Number: 2, Title: "old"}, {Repo: "o/r", Number: 4, Title: "four"}},
	}}
	in := WorkItem{GitHub: GitHubRef{
		CommentRefs: &RefList{Refs: []RefKey{{"o/r", 9}, {"O/R", 2}}, Partial: true},
		RefInfo:     []RefSummary{{Repo: "o/r", Number: 2, Title: "new"}, {Repo: "o/r", Number: 4, Gone: true}, {Repo: "o/r", Number: 9, Title: "nine"}},
	}}
	KeepReferences(&in, stored)
	if got := in.GitHub.CommentRefs; got.Partial || !reflect.DeepEqual(got.Refs, []RefKey{{"o/r", 9}, {"O/R", 2}, {"o/r", 4}}) {
		t.Fatalf("comment refs = %+v", got)
	}
	want := []RefSummary{{Repo: "o/r", Number: 9, Title: "nine"}, {Repo: "o/r", Number: 2, Title: "new"}, {Repo: "o/r", Number: 4, Gone: true}}
	if !reflect.DeepEqual(in.GitHub.RefInfo, want) {
		t.Fatalf("details = %+v, want %+v", in.GitHub.RefInfo, want)
	}
}

// The merge applies KeepReferences to every write-back, a new item's included.
func TestMergeRunItemsKeepsReferences(t *testing.T) {
	stored := WorkItem{ID: "a", GitHub: GitHubRef{BodyRefs: refList(RefKey{"o/r", 1})}}
	out := MergeRunItems([]WorkItem{stored}, []WorkItem{{ID: "a"}, {ID: "b", GitHub: GitHubRef{CommentRefs: &RefList{Refs: []RefKey{{"o/r", 2}}, Partial: true}}}})
	if got := out[0].GitHub.References(); !reflect.DeepEqual(got, []RefKey{{"o/r", 1}}) {
		t.Fatalf("existing item's references = %v", got)
	}
	if got := out[1].GitHub.CommentRefs; got == nil || got.Partial || len(got.Refs) != 1 {
		t.Fatalf("new item's comment refs = %+v", got)
	}
}

// RunPolicy.Apply holds what a run writes to the stored bounds and the forms the page
// admits.
func TestBoundReferences(t *testing.T) {
	var refs []RefKey
	for i := 1; i <= MaxRefs+5; i++ {
		refs = append(refs, RefKey{"o/r", i})
	}
	refs = append([]RefKey{{"bad repo", 1}, {"o/r", 0}, {"o/r", 1}}, refs...)
	g := GitHubRef{
		BodyRefs: &RefList{Refs: refs},
		RefInfo: []RefSummary{
			{Repo: "o/r", Number: 1, Type: "weird", State: "merged", Draft: true, Title: strings.Repeat("t", 2*MaxRefTitleBytes),
				AuthorAvatar: "https://evil.example/x", Labels: []string{"bug", "bug", ""}, LabelColors: map[string]string{"bug": "url(x)"}},
			{Repo: "../x", Number: 2},
			{Repo: "o/r", Number: 3, Gone: true, Title: "dropped"},
		},
	}
	items := []WorkItem{{GitHub: g}}
	RunPolicy{}.Apply(items)
	b := items[0].GitHub
	if len(b.BodyRefs.Refs) != MaxRefs || b.BodyRefs.Refs[0] != (RefKey{"o/r", 1}) {
		t.Fatalf("body refs = %v", b.BodyRefs.Refs)
	}
	if len(b.RefInfo) != 2 {
		t.Fatalf("details = %+v", b.RefInfo)
	}
	s := b.RefInfo[0]
	if s.Type != TypeIssue || s.Draft || s.State != "open" || len(s.Title) != MaxRefTitleBytes || s.AuthorAvatar != "" ||
		!reflect.DeepEqual(s.Labels, []string{"bug"}) || s.LabelColors != nil {
		t.Fatalf("bounded summary = %+v", s)
	}
	if g := b.RefInfo[1]; !g.Gone || g.Title != "" {
		t.Fatalf("gone entry = %+v", g)
	}
}

func TestRefSummaryURLAndItem(t *testing.T) {
	s := RefSummary{Repo: "o/r", Number: 7, Type: TypePullRequest, Title: "t", State: "open", Labels: []string{"x"}}
	if got := s.URL(); got != "https://github.com/o/r/pull/7" {
		t.Fatalf("URL = %q", got)
	}
	if it := s.Item(); it.ID != "github:o/r#7" || it.GitHub.URL != s.URL() || it.Type != TypePullRequest || it.OnRadar() && it.Meta.Rank != 0 {
		t.Fatalf("Item = %+v", it)
	}
	if (RefSummary{Repo: "o/r/../x", Number: 1}).URL() != "" {
		t.Fatal("URL built from an invalid repository")
	}
}

// Each summary a write-back carries is a check at its time: an older check than the
// stored one is dropped, and one that read nothing only records the attempt, keeping
// the stored details and the time they were checked.
func TestKeepReferencesOrdersChecks(t *testing.T) {
	t1, t2, t3 := time.Unix(100, 0), time.Unix(200, 0), time.Unix(300, 0)
	stored := WorkItem{GitHub: GitHubRef{
		BodyRefs: refList(RefKey{"o/r", 1}, RefKey{"o/r", 2}),
		RefInfo:  []RefSummary{{Repo: "o/r", Number: 1, Title: "one", CheckedAt: t2}, {Repo: "o/r", Number: 2, Title: "two", CheckedAt: t1}},
	}}
	in := WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{
		{Repo: "o/r", Number: 1, Gone: true, CheckedAt: t1}, // older than the stored check
		{Repo: "o/r", Number: 2, Unread: true, CheckedAt: t3},
	}}}
	KeepReferences(&in, stored)
	got := in.GitHub.RefInfo
	if got[0].Title != "one" || got[0].Gone || got[0].CheckedAt != t2 {
		t.Errorf("an older check replaced the stored one: %+v", got[0])
	}
	if got[1].Title != "two" || got[1].Unread || got[1].CheckedAt != t1 || got[1].TriedAt != t3 {
		t.Errorf("an unread check = %+v, want the details kept, checked at t1, tried at t3", got[1])
	}
}

// A summary of an item GitHub moved shows, and links, where it answered from.
func TestRefSummaryResolved(t *testing.T) {
	s := RefSummary{Repo: "old/r", Number: 12, Type: TypeIssue, Resolved: &RefKey{"new/r", 37}}
	if s.URL() != "https://github.com/new/r/issues/37" || s.Item().ID != "github:new/r#37" || s.Ref() != (RefKey{"old/r", 12}) {
		t.Fatalf("URL %q, item %q, ref %v", s.URL(), s.Item().ID, s.Ref())
	}
	if (RefSummary{Gone: true}).Displayable() || (RefSummary{Unread: true}).Displayable() || !s.Displayable() {
		t.Fatal("Displayable")
	}
}

// A failed attempt records only that it was tried: it never advances the time of the
// last conclusive check, so a deletion observed before it, written after it, still
// removes the older details.
func TestKeepReferencesAttemptsNeverMaskChecks(t *testing.T) {
	t1, t2, t3 := time.Unix(100, 0), time.Unix(200, 0), time.Unix(300, 0)
	item := WorkItem{GitHub: GitHubRef{
		BodyRefs: refList(RefKey{"o/r", 1}),
		RefInfo:  []RefSummary{{Repo: "o/r", Number: 1, Title: "one", CheckedAt: t1, TriedAt: t1}},
	}}
	timeout := WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{{Repo: "o/r", Number: 1, Unread: true, TriedAt: t3}}}}
	KeepReferences(&timeout, item)
	if s := timeout.GitHub.RefInfo[0]; s.Title != "one" || s.CheckedAt != t1 || s.TriedAt != t3 {
		t.Fatalf("after the timeout: %+v, want the details checked at t1, tried at t3", s)
	}
	gone := WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{{Repo: "o/r", Number: 1, Gone: true, CheckedAt: t2, TriedAt: t2}}}}
	KeepReferences(&gone, timeout)
	if s := gone.GitHub.RefInfo[0]; !s.Gone || s.Title != "" || s.CheckedAt != t2 || s.TriedAt != t3 {
		t.Fatalf("after the deletion: %+v, want Gone checked at t2, tried at t3", s)
	}
	if s := gone.GitHub.RefInfo[0]; s.LastTried() != t3 {
		t.Fatalf("LastTried = %v, want t3", s.LastTried())
	}
}

// A repository renamed and renamed back leaves a cycle of aliases: every address in
// it names the destination of the rename observed last, whichever the walk began at.
func TestRefResolverSettlesCycles(t *testing.T) {
	a, b := RefKey{Repo: "a/r", Number: 5}, RefKey{Repo: "b/r", Number: 5}
	items := []WorkItem{{GitHub: GitHubRef{RefInfo: []RefSummary{
		{Repo: "a/r", Number: 5, Title: "old", State: "open", Resolved: &b, CheckedAt: time.Unix(100, 0)},
		{Repo: "b/r", Number: 5, Title: "new", State: "open", Resolved: &a, CheckedAt: time.Unix(200, 0)},
	}}}}
	v := ResolveRefs(nil, items)
	if fa, fb := v.Final(a), v.Final(b); fa != a || fb != a {
		t.Fatalf("Final(a) = %v, Final(b) = %v; want both a/r#5", fa, fb)
	}
	if s, ok := v.Latest(a); !ok || s.Title != "new" {
		t.Fatalf("Latest = %+v, %v; want the later check", s, ok)
	}
	// A stop on the cycle still wins.
	v = ResolveRefs(func(k string) bool { return k == b.key() }, items)
	if f := v.Final(a); f != b {
		t.Fatalf("Final(a) with b held = %v, want b/r#5", f)
	}
}
