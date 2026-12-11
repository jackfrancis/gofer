package worklist

import (
	"context"
	"fmt"
	"reflect"
	"slices"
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

// A repository renamed and renamed back leaves a cycle of aliases: followed forward
// in time, every address in it names the destination of the rename observed last,
// whichever the walk began at.
func TestRefResolverSettlesCycles(t *testing.T) {
	a, b := RefKey{Repo: "a/r", Number: 5}, RefKey{Repo: "b/r", Number: 5}
	items := []WorkItem{{GitHub: GitHubRef{RefInfo: []RefSummary{
		{Repo: "a/r", Number: 5, Title: "old", State: "open", Resolved: &b, CheckedAt: time.Unix(100, 0)},
		{Repo: "b/r", Number: 5, Title: "new", State: "open", Resolved: &a, CheckedAt: time.Unix(200, 0)},
	}}}}
	v := ResolveRefs(nil, nil, items)
	if fa, fb := v.Final(a), v.Final(b); fa != a || fb != a {
		t.Fatalf("Final(a) = %v, Final(b) = %v; want both a/r#5", fa, fb)
	}
	if s, ok := v.Latest(a); !ok || s.Title != "new" {
		t.Fatalf("Latest = %+v, %v; want the later check", s, ok)
	}
	// GitHub answered from a at 200, which retires a's older redirect to b.
	if _, ok := v.alias[a.key()]; ok {
		t.Fatalf("a's redirect to b, older than a answering itself, is still followed")
	}
	// A stop on the walk still wins.
	v = ResolveRefs(func(k string) bool { return k == b.key() }, nil, items)
	if f := v.Final(b); f != b {
		t.Fatalf("Final(b) with b held = %v, want b/r#5", f)
	}
}

// Superseding drops a check's details but keeps what it observed of GitHub (where it
// answered from, when) and its attempt time; the same check's details never undo it,
// and an item coming back onto the radar (unhidden, reopened) has its details
// superseded, since enrich never settled them while it was away.
func TestSupersededReferences(t *testing.T) {
	dest := RefKey{Repo: "new/r", Number: 3}
	t1, t2 := time.Unix(100, 0).UTC(), time.Unix(150, 0).UTC()
	det := RefSummary{Repo: "old/r", Number: 3, Type: TypeIssue, Title: "x", State: "open", Resolved: &dest, CheckedAt: t1, TriedAt: t2}
	sup := det.Supersede(time.Time{})
	if sup.Displayable() || !sup.Superseded || sup.Title != "" || sup.Shown() != dest || !sup.CheckedAt.Equal(t1) || !sup.LastTried().Equal(t2) {
		t.Fatalf("Supersede = %+v", sup)
	}
	g := GitHubRef{RefInfo: []RefSummary{sup}}
	BoundReferences(&g)
	if got := g.RefInfo[0]; !got.Superseded || got.Shown() != dest || !got.CheckedAt.Equal(t1) {
		t.Fatalf("bounded = %+v, want it kept superseded with its redirect", got)
	}

	refs := &RefList{Refs: []RefKey{{Repo: "old/r", Number: 3}}}
	stored := WorkItem{GitHub: GitHubRef{BodyRefs: refs, RefInfo: []RefSummary{sup}}}
	in := WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{det}}}
	KeepReferences(&in, stored)
	if got := in.GitHub.RefInfo[0]; !got.Superseded {
		t.Fatalf("the same check's details undid the supersession: %+v", got)
	}
	later := det
	later.CheckedAt, later.TriedAt = t2, t2
	in = WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{later}}}
	KeepReferences(&in, stored)
	if got := in.GitHub.RefInfo[0]; !got.Displayable() || !got.CheckedAt.Equal(t2) {
		t.Fatalf("a later check of its own = %+v, want its details", got)
	}

	hidden := WorkItem{ID: "github:o/r#1", Meta: Metadata{HiddenAt: t1}, GitHub: GitHubRef{BodyRefs: refs, RefInfo: []RefSummary{det}}}
	UnhideItem(&hidden)
	if got := hidden.GitHub.RefInfo[0]; !got.Superseded {
		t.Fatalf("unhidden: %+v, want superseded", got)
	}
	retired := WorkItem{ID: "github:o/r#1", Source: "github", Meta: Metadata{CompletedAt: t1}, GitHub: GitHubRef{BodyRefs: refs, RefInfo: []RefSummary{det}}}
	reopened := WorkItem{ID: "github:o/r#1", Source: "github"}
	if got := MergeRunItems([]WorkItem{retired}, []WorkItem{reopened})[0].GitHub.RefInfo; len(got) != 1 || !got[0].Superseded {
		t.Fatalf("reopened: %+v, want superseded", got)
	}
	still := retired
	if got := MergeRunItems([]WorkItem{retired}, []WorkItem{still})[0].GitHub.RefInfo; len(got) != 1 || !got[0].Displayable() {
		t.Fatalf("still retired: %+v, want its details kept", got)
	}
}

// Only items kept current decide what a reference shows; every item's redirects
// count.
func TestRefResolverContentFromCurrentItems(t *testing.T) {
	x, y := RefKey{Repo: "o/x", Number: 1}, RefKey{Repo: "o/y", Number: 1}
	sup := RefSummary{Repo: "o/x", Number: 1, Superseded: true, CheckedAt: time.Unix(100, 0), SupersededAt: time.Unix(160, 0)}
	old := RefSummary{Repo: "o/x", Number: 1, Type: TypeIssue, Title: "deleted", State: "open", Resolved: &y, CheckedAt: time.Unix(150, 0)}
	items := []WorkItem{
		{ID: "github:o/r#1", GitHub: GitHubRef{RefInfo: []RefSummary{sup}}},
		{ID: "github:o/r#2", Meta: Metadata{CompletedAt: time.Unix(1, 0)}, GitHub: GitHubRef{RefInfo: []RefSummary{old}}},
	}
	v := ResolveRefs(nil, WorkItem.OnRadar, items)
	if f := v.Final(x); f != y {
		t.Fatalf("Final = %v, want the retired item's redirect followed to o/y#1", f)
	}
	if s, ok := v.Latest(y); !ok || s.Displayable() {
		t.Fatalf("Latest = %+v, %v; want the current item's superseded check, not the retired item's later details", s, ok)
	}
}

// A supersession is ordered by the evidence that made it: a delayed read made before
// that evidence restores nothing, in the item's own merge or against another item's
// copy, and only a read after it does. A supersession that is no evidence counts
// against nothing.
func TestSupersessionEvidence(t *testing.T) {
	x := RefKey{Repo: "ext/r", Number: 9}
	at := func(m int) time.Time { return time.Date(2026, 1, 1, 10, m, 0, 0, time.UTC) }
	det := func(m int) RefSummary {
		return RefSummary{Repo: "ext/r", Number: 9, Type: TypeIssue, Title: "deleted", State: "open", CheckedAt: at(m)}
	}
	sup := det(0).Supersede(at(10))
	refs := &RefList{Refs: []RefKey{x}}
	stored := WorkItem{GitHub: GitHubRef{BodyRefs: refs, RefInfo: []RefSummary{sup}}}
	in := WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{det(5)}}}
	KeepReferences(&in, stored)
	if got := in.GitHub.RefInfo[0]; got.Displayable() || !got.SupersededAt.Equal(at(10)) || !got.CheckedAt.Equal(at(5)) {
		t.Fatalf("a delayed 10:05 read = %+v, want it superseded by the 10:10 evidence, its redirect time kept", got)
	}
	in = WorkItem{GitHub: GitHubRef{RefInfo: []RefSummary{det(15)}}}
	KeepReferences(&in, stored)
	if got := in.GitHub.RefInfo[0]; !got.Displayable() {
		t.Fatalf("a 10:15 read = %+v, want its details", got)
	}

	p1 := WorkItem{ID: "github:o/r#1", GitHub: GitHubRef{RefInfo: []RefSummary{sup}}}
	p2 := WorkItem{ID: "github:o/r#2", GitHub: GitHubRef{RefInfo: []RefSummary{det(5)}}}
	if s, _ := ResolveRefs(nil, nil, []WorkItem{p1, p2}).Latest(x); s.Displayable() {
		t.Fatalf("another item's delayed read outranked the evidence: %+v", s)
	}
	p1.GitHub.RefInfo = []RefSummary{det(5).Supersede(time.Time{})}
	if s, _ := ResolveRefs(nil, nil, []WorkItem{p1, p2}).Latest(x); !s.Displayable() {
		t.Fatalf("a supersession with no evidence hid another item's details: %+v", s)
	}
}

// A check that found GitHub answering from B itself retires B's older redirect, from
// whichever address the walk begins.
func TestRefResolverServedRetiresRedirect(t *testing.T) {
	a, b, c := RefKey{Repo: "a/r", Number: 5}, RefKey{Repo: "b/r", Number: 5}, RefKey{Repo: "c/r", Number: 5}
	items := []WorkItem{{GitHub: GitHubRef{RefInfo: []RefSummary{
		{Repo: "b/r", Number: 5, Title: "obsolete", State: "open", Resolved: &c, CheckedAt: time.Unix(100, 0)},
		{Repo: "a/r", Number: 5, Title: "current", State: "open", Resolved: &b, CheckedAt: time.Unix(200, 0)},
	}}}}
	v := ResolveRefs(nil, nil, items)
	if fa, fb := v.Final(a), v.Final(b); fa != b || fb != b {
		t.Fatalf("Final(a) = %v, Final(b) = %v; want both b/r#5", fa, fb)
	}
	if s, _ := v.Latest(b); s.Title != "current" {
		t.Fatalf("Latest(b) = %+v, want the later check", s)
	}
}

// ApplyRefInfo folds referenced-item details into the stored rows of the same
// GitHub items, all in one update, and nothing else: the override, the
// awaiting-refresh flag, the signals, the thread and the GitHub fields stored since
// stand. An update for another GitHub item at that ID, or for no stored row, writes
// nothing.
func TestApplyRefInfo(t *testing.T) {
	ctx := context.Background()
	x := RefKey{Repo: "ext/r", Number: 9}
	stored := WorkItem{ID: "github:o/r#2", Source: "github", Type: TypeIssue,
		Meta:    Metadata{Origin: OriginUser, Priority: "P0", AwaitingRefresh: true},
		Signals: Signals{Labels: []string{"fresh"}},
		Thread:  []Message{{ID: "t1", Role: RoleUser, Content: "hi"}},
		GitHub: GitHubRef{Repo: "o/r", Number: 2, IssueID: 7, Title: "Now", BodyRefs: &RefList{Refs: []RefKey{x}},
			RefInfo: []RefSummary{{Repo: "ext/r", Number: 9, Type: TypeIssue, Title: "Deleted", State: "open", CheckedAt: time.Unix(100, 0)}}}}
	gone := []RefSummary{{Repo: "ext/r", Number: 9, Gone: true, CheckedAt: time.Unix(200, 0)}}
	store := NewMemoryStore()
	if err := store.Upsert(ctx, "o", stored); err != nil {
		t.Fatal(err)
	}
	read := stored
	read.Meta, read.Signals = Metadata{}, Signals{}
	if err := ApplyRefInfo(ctx, store, "o", []ItemRefInfo{RefInfoFor(read, gone), {ID: "github:o/r#404", RefInfo: gone}}); err != nil {
		t.Fatal(err)
	}
	all, _ := store.List(ctx, "o")
	if len(all) != 1 {
		t.Fatalf("rows = %+v, want the one stored", all)
	}
	got := all[0]
	if !reflect.DeepEqual(got.Meta, stored.Meta) || !slices.Equal(got.Signals.Labels, []string{"fresh"}) || got.GitHub.Title != "Now" || len(got.Thread) != 1 {
		t.Fatalf("stored = %+v, want only its references' details changed", got)
	}
	if s, ok := got.GitHub.RefSummaryFor(x); !ok || !s.Gone {
		t.Fatalf("ext/r#9 = %+v, want the deletion", s)
	}

	other := RefInfoFor(stored, []RefSummary{{Repo: "ext/r", Number: 9, Type: TypeIssue, Title: "Other", State: "open", CheckedAt: time.Unix(300, 0)}})
	other.IssueID = 8 // another GitHub item at the path now
	if err := ApplyRefInfo(ctx, store, "o", []ItemRefInfo{other}); err != nil {
		t.Fatal(err)
	}
	all, _ = store.List(ctx, "o")
	if s, _ := all[0].GitHub.RefSummaryFor(x); !s.Gone {
		t.Fatalf("another item's update was applied: %+v", s)
	}
}

// A compact write is held to the stored bounds once per distinct summary, before any
// item gets a copy: an oversized summary shared by many items reaches each bounded,
// and a write naming a summary it does not hold, or too many per item, is refused
// whole.
func TestApplyRefUpdatesBoundsSharedSummaries(t *testing.T) {
	ctx := context.Background()
	x := RefKey{Repo: "ext/r", Number: 9}
	var labels []string
	for i := 0; i < 10000; i++ {
		labels = append(labels, fmt.Sprintf("label-%d", i))
	}
	big := RefSummary{Repo: "ext/r", Number: 9, Type: TypeIssue, Title: strings.Repeat("t", 100000), State: "open", Labels: labels, CheckedAt: time.Unix(100, 0)}
	store := NewMemoryStore()
	w := RefUpdates{Summaries: []RefSummary{big}}
	for n := 1; n <= 50; n++ {
		it := WorkItem{ID: fmt.Sprintf("github:o/r#%d", n), Source: "github", GitHub: GitHubRef{Repo: "o/r", Number: n, BodyRefs: &RefList{Refs: []RefKey{x}}}}
		if err := store.Upsert(ctx, "o", it); err != nil {
			t.Fatal(err)
		}
		w.Items = append(w.Items, ItemRefRefs{ID: it.ID, Refs: []int{0}})
	}
	if err := ApplyRefUpdates(ctx, store, "o", w); err != nil {
		t.Fatal(err)
	}
	all, _ := store.List(ctx, "o")
	for _, it := range all {
		s, ok := it.GitHub.RefSummaryFor(x)
		if !ok || len(s.Labels) > MaxRefLabels || len(s.Title) > MaxRefTitleBytes {
			t.Fatalf("%s: %d labels, %d-byte title; want them bounded", it.ID, len(s.Labels), len(s.Title))
		}
	}
	for _, bad := range []RefUpdates{
		{Summaries: []RefSummary{big}, Items: []ItemRefRefs{{ID: "github:o/r#1", Refs: []int{1}}}},
		{Summaries: []RefSummary{big}, Items: []ItemRefRefs{{ID: "github:o/r#1", Refs: make([]int, MaxRefInfo+1)}}},
		{Summaries: []RefSummary{big}, Items: []ItemRefRefs{{Refs: []int{0}}}},
	} {
		if bad.Validate() == nil || ApplyRefUpdates(ctx, store, "o", bad) == nil {
			t.Errorf("a malformed write was accepted: %+v", bad.Items)
		}
	}
}

// captureStore records the rows each Update writes, before the store copies them.
type captureStore struct {
	*MemoryStore
	written []WorkItem
}

func (c *captureStore) Update(ctx context.Context, ownerID string, fn func([]WorkItem) ([]WorkItem, error)) error {
	return c.MemoryStore.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		out, err := fn(current)
		c.written = out
		return out, err
	})
}

// The rows one reference write changes share each bounded summary rather than
// holding a copy per row, and a write counting more summaries per item than
// MaxRefEntries is refused.
func TestApplyRefUpdatesSharesSummaries(t *testing.T) {
	ctx := context.Background()
	x := RefKey{Repo: "ext/r", Number: 9}
	store := &captureStore{MemoryStore: NewMemoryStore()}
	w := RefUpdates{Summaries: []RefSummary{{Repo: "ext/r", Number: 9, Type: TypeIssue, Title: "t", State: "open",
		Labels: []string{"a", "b"}, LabelColors: map[string]string{"a": "d73a4a"}, CheckedAt: time.Unix(100, 0)}}}
	for n := 1; n <= 3; n++ {
		it := WorkItem{ID: fmt.Sprintf("github:o/r#%d", n), Source: "github", GitHub: GitHubRef{Repo: "o/r", Number: n, BodyRefs: &RefList{Refs: []RefKey{x}}}}
		_ = store.MemoryStore.Upsert(ctx, "o", it)
		w.Items = append(w.Items, ItemRefRefs{ID: it.ID, Refs: []int{0}})
	}
	if err := ApplyRefUpdates(ctx, store, "o", w); err != nil {
		t.Fatal(err)
	}
	if len(store.written) != 3 {
		t.Fatalf("wrote %d rows, want 3", len(store.written))
	}
	first := &store.written[0].GitHub.RefInfo[0].Labels[0]
	for _, r := range store.written[1:] {
		if &r.GitHub.RefInfo[0].Labels[0] != first {
			t.Fatal("a row holds its own copy of a shared summary")
		}
	}

	var many RefUpdates
	many.Summaries = w.Summaries
	for n := 0; n <= MaxRefEntries/MaxRefInfo; n++ {
		many.Items = append(many.Items, ItemRefRefs{ID: fmt.Sprintf("github:o/r#%d", n), Refs: make([]int, MaxRefInfo)})
	}
	if many.Validate() == nil {
		t.Fatal("a write over MaxRefEntries was accepted")
	}
}

// A link destination names an item only as a github.com issue or pull request URL,
// whatever follows its number.
func TestItemLinkRef(t *testing.T) {
	for _, tc := range []struct {
		dest string
		want RefKey
		ok   bool
	}{
		{"https://github.com/o/r/pull/42", RefKey{"o/r", 42}, true},
		{"https://github.com/O/R.go/issues/7#issuecomment-1", RefKey{"O/R.go", 7}, true},
		{"http://github.com/o/r/pull/42/files?w=1", RefKey{"o/r", 42}, true},
		{"https://github.com/o/r/pull/42x", RefKey{}, false},
		{"https://github.com/o/r/commit/abc", RefKey{}, false},
		{"https://example.com/o/r/pull/42", RefKey{}, false},
		{"https://github.com/o/../pull/1", RefKey{}, false},
		{"https://github.com/o/r/pull/0", RefKey{}, false},
		{"/items/thread?id=github:o/r%2342", RefKey{}, false},
		{"https://GitHub.com/o/r/pull/5", RefKey{"o/r", 5}, true},
		{"https://www.github.com/o/r/issues/6", RefKey{"o/r", 6}, true},
		{"HTTPS://WWW.GITHUB.COM/o/r/pull/7", RefKey{"o/r", 7}, true},
		{"https://gist.github.com/o/r/pull/8", RefKey{}, false},
		{"https://notgithub.com/o/r/pull/8", RefKey{}, false},
		{"http\u017f://github.com/o/r/pull/8", RefKey{}, false},
		{"https://github.\u212aom/o/r/pull/8", RefKey{}, false},
		{"https://github.com/o/r/pull/9.patch", RefKey{"o/r", 9}, true},
		{"https://github.com/o/r/pull/9.diff?w=1", RefKey{"o/r", 9}, true},
		{"https://github.com/o/r/pull/9.patches", RefKey{}, false},
	} {
		got, ok := ItemLinkRef(tc.dest)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ItemLinkRef(%q) = %v, %v; want %v, %v", tc.dest, got, ok, tc.want, tc.ok)
		}
	}
}

// URLs in plain text end at a space or markup, less sentence punctuation; one whose
// number runs on names nothing.
func TestItemURLs(t *testing.T) {
	text := "See https://github.com/o/r/pull/42. Also (https://github.com/o/r/issues/7#issuecomment-9), " +
		"https://github.com/o/r/pull/8/files, not https://github.com/o/r/pull/9x or https://github.com/o/r/pull/1?\n" +
		"<https://github.com/a/b/issues/3>"
	var got []string
	for _, u := range ItemURLs(text) {
		got = append(got, text[u.Start:u.End]+" → "+u.Ref.ID())
	}
	want := []string{
		"https://github.com/o/r/pull/42 → github:o/r#42",
		"https://github.com/o/r/issues/7#issuecomment-9 → github:o/r#7",
		"https://github.com/o/r/pull/8/files → github:o/r#8",
		"https://github.com/o/r/pull/1 → github:o/r#1",
		"https://github.com/a/b/issues/3 → github:a/b#3",
	}
	if !slices.Equal(got, want) {
		t.Errorf("ItemURLs:\n got %q\nwant %q", got, want)
	}
}

// Each URL's span is its own: one never runs into the next (so a thread link lands
// beside the URL it names), nor past a space of any kind into the prose after it.
func TestItemURLsKeepEachSpan(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"comma pair", "https://github.com/o/r/pull/1,https://github.com/o/r/pull/2",
			[]string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"suffix then comma pair", "https://github.com/o/r/pull/1/files,https://github.com/o/r/pull/2#x",
			[]string{"https://github.com/o/r/pull/1/files", "https://github.com/o/r/pull/2#x"}},
		{"a scheme after URL text is that URL's", "https://github.com/o/r/pull/1/https://github.com/o/r/pull/2",
			[]string{"https://github.com/o/r/pull/1/https://github.com/o/r/pull/2"}},
		{"a URL in the query", "See https://github.com/o/r/pull/1?ref=https://example.org/news today",
			[]string{"https://github.com/o/r/pull/1?ref=https://example.org/news"}},
		{"an item URL in the query", "https://github.com/o/r/pull/1?next=https://github.com/o/r/pull/2&x=1",
			[]string{"https://github.com/o/r/pull/1?next=https://github.com/o/r/pull/2&x=1"}},
		{"a quoted URL after a fragment", `https://github.com/o/r/pull/1#a"https://github.com/o/r/pull/2"`,
			[]string{"https://github.com/o/r/pull/1#a", "https://github.com/o/r/pull/2"}},
		{"ideographic full stop", "https://github.com/o/r/pull/1/files\u3002\u6b21\u306b\u9032\u3080\u3002",
			[]string{"https://github.com/o/r/pull/1/files"}},
		{"closing quotes", "\u201chttps://github.com/o/r/issues/1#r\u00e9sum\u00e9\u201d and \u300chttps://github.com/o/r/pull/2/files\u300d",
			[]string{"https://github.com/o/r/issues/1#r\u00e9sum\u00e9", "https://github.com/o/r/pull/2/files"}},
		{"ideographic comma before the next URL", "https://github.com/o/r/pull/1/files\u3001https://github.com/o/r/pull/2",
			[]string{"https://github.com/o/r/pull/1/files", "https://github.com/o/r/pull/2"}},
		{"Unicode case folding is no host", "https://github.com/o/r/pull/1?x=http\u017f://github.com/o/r/pull/2 https://github.com/o/r/pull/3",
			[]string{"https://github.com/o/r/pull/1?x=http\u017f://github.com/o/r/pull/2", "https://github.com/o/r/pull/3"}},
		{"nonbreaking space", "https://github.com/o/r/pull/1/files\u00a0and more",
			[]string{"https://github.com/o/r/pull/1/files"}},
		{"ideographic space", "https://github.com/o/r/pull/1#x\u3000next",
			[]string{"https://github.com/o/r/pull/1#x"}},
		{"a letter glued after the number", "https://github.com/o/r/pull/1\u00e9t\u00e9", nil},
		{"patch and diff", "Get https://github.com/o/r/pull/1.patch or https://github.com/o/r/pull/2.diff.",
			[]string{"https://github.com/o/r/pull/1.patch", "https://github.com/o/r/pull/2.diff"}},
		{"patch with a query", "https://github.com/o/r/pull/1.patch?full_index=1 ok",
			[]string{"https://github.com/o/r/pull/1.patch?full_index=1"}},
		{"not an extension", "https://github.com/o/r/pull/1.patches https://github.com/o/r/pull/2.diff_x", nil},
		{"a search for an item", "https://github.com/search?q=https://github.com/o/r/pull/1&type=code", nil},
		{"a redirect to an item", "https://example.com/go?to=https://github.com/o/r/pull/1 and https://github.com/o/r/pull/2",
			[]string{"https://github.com/o/r/pull/2"}},
		{"pasted Markdown link", "[https://github.com/o/r/pull/1/files](https://github.com/o/r/pull/1/files)",
			[]string{"https://github.com/o/r/pull/1/files", "https://github.com/o/r/pull/1/files"}},
		{"parenthesized", "(see https://github.com/o/r/pull/1/files)",
			[]string{"https://github.com/o/r/pull/1/files"}},
		{"balanced parentheses in a fragment", "(see https://github.com/o/r/issues/1#:~:text=run())",
			[]string{"https://github.com/o/r/issues/1#:~:text=run()"}},
		{"balanced brackets in a query", "[https://github.com/o/r/pull/1?a[0]=1].",
			[]string{"https://github.com/o/r/pull/1?a[0]=1"}},
		{"an unbalanced closer", "https://github.com/o/r/pull/1/files)",
			[]string{"https://github.com/o/r/pull/1/files"}},
		{"strong emphasis", "**https://github.com/o/r/pull/1**",
			[]string{"https://github.com/o/r/pull/1"}},
		{"emphasis then a full stop", "See _https://github.com/o/r/pull/1/files_.",
			[]string{"https://github.com/o/r/pull/1/files"}},
		{"strikethrough", "~~https://github.com/o/r/issues/1#x~~",
			[]string{"https://github.com/o/r/issues/1#x"}},
		{"no opening marker keeps the URL's own", "https://github.com/o/r/issues/1#a_b_",
			[]string{"https://github.com/o/r/issues/1#a_b_"}},
		{"another marker is no close", "*https://github.com/o/r/issues/1#x_",
			[]string{"https://github.com/o/r/issues/1#x_"}},
		{"key=URL lines", "a=https://github.com/o/r/pull/1\nb=https://github.com/o/r/pull/2",
			[]string{"https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"}},
		{"next URL is not an item", "https://github.com/o/r/pull/1/files,https://github.com/o/r/actions/runs/123",
			[]string{"https://github.com/o/r/pull/1/files"}},
		{"next URL on another host", "https://github.com/o/r/issues/1#x;ftp://example.com/y",
			[]string{"https://github.com/o/r/issues/1#x"}},
		{"non-ASCII fragment", "https://github.com/o/r/issues/1#r\u00e9sum\u00e9 next",
			[]string{"https://github.com/o/r/issues/1#r\u00e9sum\u00e9"}},
		{"non-ASCII fragment ends a sentence", "See https://github.com/o/r/issues/1#\u65e5\u672c\u8a9e.",
			[]string{"https://github.com/o/r/issues/1#\u65e5\u672c\u8a9e"}},
		{"quote after a query", `"https://github.com/o/r/pull/1?w=1"`,
			[]string{"https://github.com/o/r/pull/1?w=1"}},
		{"number runs on", "https://github.com/o/r/pull/1-2 https://github.com/o/r/pull/3_", nil},
		{"host case and www", "https://GitHub.com/o/r/pull/1 and http://www.github.com/o/r/issues/2.",
			[]string{"https://GitHub.com/o/r/pull/1", "http://www.github.com/o/r/issues/2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			prev := 0
			for _, u := range ItemURLs(tc.text) {
				if u.Start < prev {
					t.Fatalf("spans overlap at %d", u.Start)
				}
				prev = u.End
				got = append(got, tc.text[u.Start:u.End])
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// Whatever the text, ItemURLs' spans are in bounds, in order and never overlap, each
// exactly the link it names: the thread page slices the text by them.
func FuzzItemURLs(f *testing.F) {
	for _, seed := range []string{
		"https://github.com/o/r/pull/1,https://github.com/o/r/pull/2",
		"https://github.com/o/r/pull/1?ref=https://github.com/o/r/pull/2",
		"https://github.com/o/r/pull/1?x=httpſ://github.com/o/r/pull/2 https://GITHUB.com/o/r/pull/3",
		"https://github.com/o/r/pull/1.patch。https://www.github.com/o/r/issues/2#résumé”",
		"http://github.com/a/b/issues/1/https://github.com/a/b/issues/1",
		"https://github.com/search?q=https://github.com/o/r/pull/1&type=code",
		"[https://github.com/o/r/pull/1/files](https://github.com/o/r/pull/1/files)",
		"(**https://github.com/o/r/issues/1#:~:text=run()**)",
		"***https://github.com/o/r/pull/1***)]",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, text string) {
		prev := 0
		for _, u := range ItemURLs(text) {
			if u.Start < prev || u.End < u.Start || u.End > len(text) {
				t.Fatalf("span [%d,%d) after %d in %q", u.Start, u.End, prev, text)
			}
			if r, ok := ItemLinkRef(text[u.Start:u.End]); !ok || r != u.Ref {
				t.Fatalf("span %q is not the link to %v", text[u.Start:u.End], u.Ref)
			}
			prev = u.End
		}
	})
}
