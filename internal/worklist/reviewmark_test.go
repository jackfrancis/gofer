package worklist

import (
	"strings"
	"testing"
	"time"
)

var (
	reviewA = strings.Repeat("a", 40)
	reviewB = strings.Repeat("b", 40)
)

func reviewedPR(m *ReviewMark) WorkItem {
	return WorkItem{ID: "github:o/r#1", Type: TypePullRequest, GitHub: GitHubRef{Repo: "o/r", Number: 1, MyReview: m}}
}

func TestReviewState(t *testing.T) {
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	current := &ReviewMark{Commit: reviewA, At: at, Head: strings.ToUpper(reviewA)}
	stale := &ReviewMark{Commit: reviewA, At: at, Head: reviewB}
	hidden := reviewedPR(current)
	hidden.Meta.HiddenAt = at
	retired := reviewedPR(current)
	retired.Meta.CompletedAt = at
	issue := reviewedPR(current)
	issue.Type = TypeIssue
	for _, tc := range []struct {
		name string
		it   WorkItem
		want ReviewState
	}{
		{"never reviewed", reviewedPR(nil), ReviewNone},
		{"at the head", reviewedPR(current), ReviewCurrent},
		{"pushed since", reviewedPR(stale), ReviewStale},
		{"not a commit", reviewedPR(&ReviewMark{Commit: "main", Head: "main"}), ReviewNone},
		{"no head", reviewedPR(&ReviewMark{Commit: reviewA}), ReviewNone},
		{"hidden", hidden, ReviewNone},
		{"retired", retired, ReviewNone},
		{"issue", issue, ReviewNone},
	} {
		if got := tc.it.ReviewState(); got != tc.want {
			t.Errorf("%s: ReviewState = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Only enrich reads the mark: a write-back with none (a refresh, rank, retire) keeps
// the stored one, and one that carries a mark replaces it.
func TestMergeRunItemsKeepsReviewMark(t *testing.T) {
	stored := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA))
	got := MergeRunItems([]WorkItem{stored}, []WorkItem{reviewedPR(nil)})
	if len(got) != 1 || !got[0].GitHub.MyReview.Equal(stored.GitHub.MyReview) {
		t.Fatalf("a write-back with no mark must keep the stored one, got %+v", got[0].GitHub.MyReview)
	}
	if got[0].GitHub.MyReview == stored.GitHub.MyReview {
		t.Fatal("the kept mark must be a copy, not the stored pointer")
	}
	fresh := NewReviewMark(reviewA, time.Time{}, reviewB)
	got = MergeRunItems([]WorkItem{stored}, []WorkItem{reviewedPR(fresh)})
	if !got[0].GitHub.MyReview.Equal(fresh) {
		t.Fatalf("a write-back's mark must win, got %+v", got[0].GitHub.MyReview)
	}
}

func TestRunPolicyBoundsReviewMark(t *testing.T) {
	items := []WorkItem{
		reviewedPR(&ReviewMark{Commit: strings.ToUpper(reviewA), Head: reviewB}),
		reviewedPR(&ReviewMark{Commit: `"><script>`, Head: reviewB}),
	}
	NewRunPolicy(nil).Apply(items)
	if m := items[0].GitHub.MyReview; m == nil || m.Commit != reviewA || m.Head != reviewB {
		t.Fatalf("a valid mark is kept, lowercased: %+v", m)
	}
	if m := items[1].GitHub.MyReview; m != nil {
		t.Fatalf("a mark that names no commit is dropped: %+v", m)
	}
}

// Enrich skips a hidden item, so the mark it kept may name an old head: unhiding
// clears it until enrich reads it again.
func TestUnhideClearsReviewMark(t *testing.T) {
	it := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA))
	HideItem(&it, time.Now())
	if it.GitHub.MyReview == nil {
		t.Fatal("hiding keeps the GitHub fields, the mark among them")
	}
	UnhideItem(&it)
	if it.GitHub.MyReview != nil || it.ReviewState() != ReviewNone {
		t.Fatalf("unhide must clear the mark, got %+v", it.GitHub.MyReview)
	}
}

// A head read that cannot confirm the latest review leaves the last known review in
// place, unconfirmed, so it never shows as current against a head it was not judged
// with; a head the mark already names changes nothing.
func TestReviewMarkObserve(t *testing.T) {
	m := NewReviewMark(reviewA, time.Time{}, reviewA).Of(7)
	if m.Observe(reviewA) != nil || m.Observe(strings.ToUpper(reviewA)) != nil {
		t.Fatal("the head the mark names changes nothing")
	}
	if (*ReviewMark)(nil).Observe(reviewB) != nil || m.Observe("main") != nil {
		t.Fatal("no mark, or no commit observed, changes nothing")
	}
	o := m.Observe(reviewB)
	if o == nil || !o.Unconfirmed || o.Commit != reviewA || o.ReviewID != 7 || o.Head != reviewB || o.Equal(m) {
		t.Fatalf("Observe = %+v, want the last known review against the new head, unconfirmed", o)
	}
	if st := reviewedPR(o).ReviewState(); st != ReviewNone {
		t.Fatalf("an unconfirmed mark shows %q, want nothing", st)
	}
	items := []WorkItem{reviewedPR(o)}
	NewRunPolicy(nil).Apply(items)
	if got := items[0].GitHub.MyReview; !got.Equal(o) || got.Over == nil || !got.Over.Equal(m) {
		t.Fatalf("the policy must keep the unconfirmed mark as sent, with the mark it was made over, got %+v", got)
	}
	if fresh := NewReviewMark(reviewB, time.Time{}, reviewB); fresh.Equal(o) {
		t.Fatal("a confirmed reading must replace an unconfirmed one")
	}
}

// An unconfirmed mark in a write-back is only an observation of the head, made over
// the mark the run read: the merge applies it only while that mark is still the one
// stored, since arrival order is not observation order.
func TestMergeRunItemsAppliesHeadObservationToStoredMark(t *testing.T) {
	reviewC := strings.Repeat("c", 40)
	confirmedA := NewReviewMark(reviewA, time.Time{}, reviewA)
	confirmedB := NewReviewMark(reviewB, time.Time{}, reviewB)
	observeB := confirmedA.Observe(reviewB) // built from the run's read of A at A
	for _, tc := range []struct {
		name   string
		stored *ReviewMark
		want   *ReviewMark
	}{
		{"stored as read", confirmedA, observeB},
		// Another writer confirmed a review since the run read A: of B, or of a newer C.
		{"confirmed since", confirmedB, confirmedB},
		{"confirmed on a newer head", NewReviewMark(reviewC, time.Time{}, reviewC), NewReviewMark(reviewC, time.Time{}, reviewC)},
		{"none stored", nil, nil},
		{"already unconfirmed at B", observeB, observeB},
		// Another writer saw the head at C after this run read A at A.
		{"another head stored", NewReviewMark(reviewA, time.Time{}, reviewC), NewReviewMark(reviewA, time.Time{}, reviewC)},
	} {
		got := MergeRunItems([]WorkItem{reviewedPR(tc.stored)}, []WorkItem{reviewedPR(observeB)})
		if m := got[0].GitHub.MyReview; !m.Equal(tc.want) || (m != nil && m.Over != nil) {
			t.Errorf("%s: merged mark %+v, want %+v, stored without Over", tc.name, m, tc.want)
		}
	}
}

// A review of another commit confirmed with no head read means the stored review is
// no longer the latest: the new one is kept unconfirmed until a head judges it.
func TestReviewMarkSupersede(t *testing.T) {
	m := NewReviewMark(reviewA, time.Time{}, reviewA).Of(7)
	if m.Supersede(reviewA, time.Now(), 8) != nil || (*ReviewMark)(nil).Supersede(reviewB, time.Time{}, 8) != nil || m.Supersede("main", time.Time{}, 8) != nil {
		t.Fatal("the same review, no stored mark, or no commit changes nothing")
	}
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	s := m.Supersede(reviewB, at, 8)
	if s == nil || !s.Unconfirmed || s.Commit != reviewB || !s.At.Equal(at) || s.ReviewID != 8 || s.Head != reviewA || s.Over == nil || !s.Over.Equal(m) {
		t.Fatalf("Supersede = %+v, want the review of B unconfirmed, made over the stored mark", s)
	}
	if st := reviewedPR(s).ReviewState(); st != ReviewNone {
		t.Fatalf("a superseded review shows %q, want nothing", st)
	}
}

// Every write made over a read mark, confirmed or not, applies only while that mark
// is still stored; one made over none applies only while none is stored, a new item
// included. Nothing stored keeps Over.
func TestMergeRunItemsConditionalWrites(t *testing.T) {
	read := NewReviewMark(reviewA, time.Time{}, reviewA)
	staleLater := NewReviewMark(reviewA, time.Time{}, reviewB) // another run judged A against a later head
	merged := func(stored *ReviewMark, in *ReviewMark) *ReviewMark {
		return MergeRunItems([]WorkItem{reviewedPR(stored)}, []WorkItem{reviewedPR(in)})[0].GitHub.MyReview
	}
	if got := merged(staleLater, NewReviewMark(reviewA, time.Time{}, reviewC()).OverRead(read)); !got.Equal(staleLater) {
		t.Fatalf("a confirmed write over a mark no longer stored must not apply, got %+v", got)
	}
	fresh := NewReviewMark(reviewB, time.Time{}, reviewB).OverRead(read)
	if got := merged(read, fresh); !got.Equal(fresh) || got.Over != nil {
		t.Fatalf("a confirmed write over the stored mark applies, stored without Over: %+v", got)
	}
	overNone := NewReviewMark(reviewA, time.Time{}, reviewA).OverRead(nil)
	if got := merged(staleLater, overNone); !got.Equal(staleLater) {
		t.Fatalf("a write made over no mark must not replace one stored since, got %+v", got)
	}
	if got := merged(nil, overNone); !got.Equal(overNone) || got.Over != nil {
		t.Fatalf("a write made over no mark applies while none is stored: %+v", got)
	}

	newItem := func(m *ReviewMark) *ReviewMark {
		in := []WorkItem{reviewedPR(m)}
		NewRunPolicy(nil).Apply(in)
		return MergeRunItems(nil, in)[0].GitHub.MyReview
	}
	if got := newItem(read.Observe(reviewB)); got != nil {
		t.Fatalf("a new item keeps no mark made over one never stored, got %+v", got)
	}
	if got := newItem(overNone); !got.Equal(overNone) || got.Over != nil {
		t.Fatalf("a new item keeps a mark made over none, without Over: %+v", got)
	}
	if got := newItem(&ReviewMark{Commit: reviewA, Head: reviewA, Over: &ReviewMark{Commit: "x", Head: "y"}}); got != nil {
		t.Fatalf("a precondition no mark can meet drops the write, never the precondition: %+v", got)
	}
}

func reviewC() string { return strings.Repeat("c", 40) }

// The badge shows only beside CI for the head its mark was judged against, however
// the two were stored: a write carrying both, a write carrying only one of them, or a
// first insert. An item that is not a pull request keeps no review mark at all.
func TestReviewStatePairsWithCI(t *testing.T) {
	withCI := func(it WorkItem, sha string) WorkItem {
		it.GitHub.CI = &CISummary{SHA: sha, Passed: 1}
		return it
	}
	stored := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA))
	for _, tc := range []struct {
		name string
		it   WorkItem
		want ReviewState
	}{
		{"CI on the head", withCI(stored, strings.ToUpper(reviewA)), ReviewCurrent},
		{"CI on another head", withCI(stored, reviewB), ReviewNone},
		{"stale beside CI on its head", withCI(reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewB)), reviewB), ReviewStale},
		{"stale beside CI on another head", withCI(reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewB)), reviewA), ReviewNone},
		{"CI naming no commit", withCI(stored, ""), ReviewCurrent},
	} {
		if got := tc.it.ReviewState(); got != tc.want {
			t.Errorf("%s: ReviewState = %q, want %q", tc.name, got, tc.want)
		}
	}

	// The write's mark loses the conflict but its CI lands: the stored review stays,
	// confirmed, and shows nothing beside CI for B.
	in := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewB).OverRead(nil))
	in.GitHub.CI = &CISummary{SHA: reviewB, Passed: 1}
	got := MergeRunItems([]WorkItem{stored}, []WorkItem{in})[0]
	if !got.GitHub.MyReview.Equal(stored.GitHub.MyReview) || got.ReviewState() != ReviewNone {
		t.Fatalf("mark = %+v (%q), want the stored review kept and hidden beside CI for B", got.GitHub.MyReview, got.ReviewState())
	}
	// A write carrying only a mark lands beside CI another run stored for B.
	ciB := withCI(reviewedPR(nil), reviewB)
	markOnly := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA).OverRead(nil))
	if got := MergeRunItems([]WorkItem{ciB}, []WorkItem{markOnly})[0]; got.GitHub.MyReview == nil || got.ReviewState() != ReviewNone {
		t.Fatalf("mark-only write beside CI for B: %+v (%q), want it kept and hidden", got.GitHub.MyReview, got.ReviewState())
	}
	// A first insert carrying both.
	first := withCI(reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA).OverRead(nil)), reviewB)
	if got := MergeRunItems(nil, []WorkItem{first})[0]; got.ReviewState() != ReviewNone {
		t.Fatalf("first insert with CI for B shows %q", got.ReviewState())
	}

	for _, current := range [][]WorkItem{nil, {{ID: "issue", Type: TypeIssue}}} {
		issue := []WorkItem{{ID: "issue", Type: TypeIssue, GitHub: GitHubRef{MyReview: NewReviewMark(reviewA, time.Time{}, reviewA).Observe(reviewB)}}}
		NewRunPolicy(nil).Apply(issue)
		if m := MergeRunItems(current, issue)[0].GitHub.MyReview; m != nil {
			t.Fatalf("an issue kept a review mark: %+v", m)
		}
	}
}

// A CI write made over a summary another run has since replaced with one for another
// head keeps the stored summary, contested, and no badge shows beside it. CIRead
// itself is never stored.
func TestSettleCIKeepsAContestedSummary(t *testing.T) {
	sha := func(s string) *string { return &s }
	write := func(ciRead *string) WorkItem {
		in := reviewedPR(NewReviewMark(reviewA, time.Time{}, reviewA).OverRead(nil))
		in.GitHub.CI = &CISummary{SHA: reviewA, Passed: 2}
		in.GitHub.CIRead = ciRead
		return in
	}
	storedCI := func(s string, contested bool) WorkItem {
		it := reviewedPR(nil)
		if s != "" {
			it.GitHub.CI = &CISummary{SHA: s, Passed: 1, Contested: contested}
			if contested {
				it.GitHub.CI.ContestRev = 1
			}
		}
		return it
	}
	readRev := func(in WorkItem, rev uint64) WorkItem {
		in.GitHub.CIReadRev = rev
		return in
	}
	for _, tc := range []struct {
		name          string
		stored        []WorkItem
		in            WorkItem
		wantSHA       string
		wantContested bool
		want          ReviewState
	}{
		{"would roll CI back from B", []WorkItem{storedCI(reviewB, false)}, write(sha("")), reviewB, true, ReviewNone},
		{"would roll CI back from B, read another", []WorkItem{storedCI(reviewB, false)}, write(sha(strings.ToUpper(reviewC()))), reviewB, true, ReviewNone},
		{"CI unchanged since read", []WorkItem{storedCI(reviewB, false)}, write(sha(reviewB)), reviewA, false, ReviewCurrent},
		{"made over a contested summary", []WorkItem{storedCI(reviewB, true)}, readRev(write(sha(reviewB)), 1), reviewA, false, ReviewCurrent},
		// Read the same summary before the contest: the SHA matches, the revision does not.
		{"read before the contest, other head", []WorkItem{storedCI(reviewB, true)}, write(sha(reviewB)), reviewB, true, ReviewNone},
		{"read before the contest, same head", []WorkItem{storedCI(reviewA, true)}, write(sha(reviewA)), reviewA, true, ReviewNone},
		{"no CIRead sent, contest stands", []WorkItem{storedCI(reviewA, true)}, write(nil), reviewA, true, ReviewNone},
		{"CI stored meanwhile for the same head", []WorkItem{storedCI(reviewA, false)}, write(sha("")), reviewA, false, ReviewCurrent},
		{"same head, contest stands", []WorkItem{storedCI(reviewA, true)}, write(sha("")), reviewA, true, ReviewNone},
		{"nothing stored since", []WorkItem{storedCI("", false)}, write(sha("")), reviewA, false, ReviewCurrent},
		{"no CIRead sent", []WorkItem{storedCI(reviewB, false)}, write(nil), reviewA, false, ReviewCurrent},
		{"first insert", nil, write(sha("")), reviewA, false, ReviewCurrent},
	} {
		in := []WorkItem{tc.in}
		NewRunPolicy(nil).Apply(in)
		got := MergeRunItems(tc.stored, in)[0]
		if ci := got.GitHub.CI; ci == nil || ci.SHA != tc.wantSHA || ci.Contested != tc.wantContested {
			t.Errorf("%s: CI = %+v, want %s contested=%v", tc.name, ci, tc.wantSHA, tc.wantContested)
		}
		if st := got.ReviewState(); st != tc.want {
			t.Errorf("%s: ReviewState = %q (mark %+v), want %q", tc.name, st, got.GitHub.MyReview, tc.want)
		}
		if got.GitHub.CIRead != nil {
			t.Errorf("%s: CIRead stored", tc.name)
		}
	}
	// A bad CIRead is recorded as none, never dropped (which would skip the check).
	in := []WorkItem{write(sha("main"))}
	NewRunPolicy(nil).Apply(in)
	if r := in[0].GitHub.CIRead; r == nil || *r != "" {
		t.Fatalf("CIRead = %v, want none", r)
	}
}

// Three runs start with no CI and no mark. Whichever of the two CI writes lands
// first, the other is refused and the contest is remembered on the CI, so a
// delayed mark-only write confirming the review of A never shows green, nor does a
// delayed write whose run read the same summary before the contest; a later write
// made over the contested summary, contest revision included, settles it.
func TestContestedCIOutlivesLaterMarkWrites(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, order := range [][]string{{reviewB, reviewA}, {reviewA, reviewB}} {
		state := []WorkItem{reviewedPR(nil)}
		merge := func(ci *CISummary, ciRead *string, mark *ReviewMark) {
			in := reviewedPR(mark)
			in.GitHub.CI, in.GitHub.CIRead = ci, ciRead
			batch := []WorkItem{in}
			NewRunPolicy(nil).Apply(batch)
			state = MergeRunItems(state, batch)
		}
		read := ""
		for i, head := range order {
			merge(&CISummary{SHA: head, Passed: 2 + i}, &read, nil)
		}
		if ci := state[0].GitHub.CI; ci.SHA != order[0] || !ci.Contested {
			t.Fatalf("%s then %s: CI = %+v, want the first kept, contested", order[0][:1], order[1][:1], ci)
		}
		merge(nil, nil, NewReviewMark(reviewA, at, reviewA).OverRead(nil))
		if st := state[0].ReviewState(); st != ReviewNone {
			t.Fatalf("%s then %s: badge %q beside contested CI for %s", order[0][:1], order[1][:1], st, state[0].GitHub.CI.SHA[:1])
		}
		readNow, revNow := state[0].GitHub.CI.SHA, state[0].GitHub.CI.ContestRev
		// A delayed write whose run read the same summary before the contest leaves
		// it standing: the SHA it read matches, the contest revision does not.
		stale := state[0].GitHub.CI.SHA
		merge(&CISummary{SHA: stale, Passed: 9}, &stale, NewReviewMark(reviewA, at, reviewA).OverRead(state[0].GitHub.MyReview))
		if ci := state[0].GitHub.CI; !ci.Contested || ci.ContestRev != revNow || state[0].ReviewState() != ReviewNone {
			t.Fatalf("%s then %s: a write that never saw the contest cleared it: CI %+v", order[0][:1], order[1][:1], ci)
		}
		// The next refresh reads the contested summary, contest revision included, and
		// writes over it.
		in := reviewedPR(NewReviewMark(reviewA, at, reviewA).OverRead(state[0].GitHub.MyReview))
		in.GitHub.CI, in.GitHub.CIRead, in.GitHub.CIReadRev = &CISummary{SHA: reviewA, Passed: 3}, &readNow, revNow
		batch := []WorkItem{in}
		NewRunPolicy(nil).Apply(batch)
		state = MergeRunItems(state, batch)
		if state[0].GitHub.CIReadRev != 0 || state[0].GitHub.CIRead != nil {
			t.Fatal("CIRead or CIReadRev stored")
		}
		if state[0].GitHub.CI.ContestRev != revNow {
			t.Fatalf("contest revision moved on a clear: %d, want %d", state[0].GitHub.CI.ContestRev, revNow)
		}
		if st := state[0].ReviewState(); st != ReviewCurrent || state[0].GitHub.CI.Contested {
			t.Fatalf("%s then %s: after a write over the contested CI, badge %q, CI %+v", order[0][:1], order[1][:1], st, state[0].GitHub.CI)
		}
	}
}

// Review P2 (third round): the base branch is part of the revision a CI write is
// judged by. Two runs that read the same head on either side of a retarget conflict
// like two that read different heads, so the older can never replace the newer base
// unnoticed; the write-only CIReadBase is never stored, and a run's base is bounded.
func TestSettleCIBaseIsPartOfTheRevision(t *testing.T) {
	sha := func(s string) *string { return &s }
	pr := func(base string) WorkItem {
		it := WorkItem{ID: "pr", Type: TypePullRequest}
		it.GitHub.CI = &CISummary{SHA: reviewA, Base: base, Passed: 1}
		return it
	}
	write := func(base, readBase string) WorkItem {
		it := pr(base)
		it.GitHub.CIRead, it.GitHub.CIReadBase = sha(reviewA), readBase
		return it
	}
	for _, tc := range []struct {
		name          string
		stored, in    WorkItem
		wantBase      string
		wantContested bool
	}{
		{"older read lands after a retarget", pr("release"), write("main", "main"), "release", true},
		{"retarget over the summary read", pr("main"), write("release", "main"), "release", false},
		{"same revision stored meanwhile", pr("release"), write("release", "main"), "release", false},
	} {
		in := []WorkItem{tc.in}
		NewRunPolicy(nil).Apply(in)
		got := MergeRunItems([]WorkItem{tc.stored}, in)[0]
		if ci := got.GitHub.CI; ci == nil || ci.Base != tc.wantBase || ci.Contested != tc.wantContested {
			t.Errorf("%s: CI = %+v, want base %s contested=%v", tc.name, ci, tc.wantBase, tc.wantContested)
		}
		if got.GitHub.CIReadBase != "" {
			t.Errorf("%s: CIReadBase stored", tc.name)
		}
	}
	long := write(strings.Repeat("b", MaxCIBaseBytes+1), "a b")
	held := long.GitHub.CI
	in := []WorkItem{long}
	NewRunPolicy(nil).Apply(in)
	if in[0].GitHub.CI.Base != "" || in[0].GitHub.CIReadBase != "" {
		t.Fatalf("an unbounded base was kept: %q / %q", in[0].GitHub.CI.Base, in[0].GitHub.CIReadBase)
	}
	if held.Base == "" {
		t.Fatal("Apply changed the caller's summary in place")
	}
}

// A mark names its review's GitHub ID: compared, so a mark stored before IDs is
// written again once a read names its review, and kept by the policy's bound, on
// the mark and on the one it was made over.
func TestReviewMarkID(t *testing.T) {
	m := NewReviewMark(reviewA, time.Time{}, reviewA)
	if m.Equal(NewReviewMark(reviewA, time.Time{}, reviewA).Of(7)) {
		t.Error("a mark with no ID equals one naming its review")
	}
	if NewReviewMark(reviewA, time.Time{}, reviewA).Of(-1).ReviewID != 0 || (*ReviewMark)(nil).Of(7) != nil {
		t.Error("a negative ID, or a nil mark")
	}
	b := boundReviewMark(NewReviewMark(reviewB, time.Time{}, reviewB).Of(8).OverRead(m.Of(7)))
	if b == nil || b.ReviewID != 8 || b.Over == nil || b.Over.ReviewID != 7 {
		t.Fatalf("bounded %+v", b)
	}
}
