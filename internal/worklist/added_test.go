package worklist

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func freshAdded(n int) WorkItem {
	return WorkItem{
		ID: GitHubItemID("o/r", n), Source: "github", Type: TypePullRequest,
		GitHub:  GitHubRef{Repo: "o/r", Number: n, IssueID: int64(1000 + n), Title: "fresh", State: "open"},
		Signals: Signals{Reasons: []Reason{ReasonAuthor}, Labels: []string{"bug"}},
	}
}

func TestAddItemNew(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	out, got := AddItem(nil, freshAdded(1), at)
	if got != AddNew || len(out) != 1 {
		t.Fatalf("outcome %v, %d items", got, len(out))
	}
	it := out[0]
	if !it.AddedAt.Equal(at) || !it.Meta.AwaitingRefresh || !it.OnRadar() || !it.CreatedAt.Equal(at) {
		t.Errorf("new added item: %+v", it)
	}
	if !slices.Equal(it.Signals.Reasons, []Reason{ReasonAuthor, ReasonAdded}) || !slices.Equal(it.Signals.Labels, []string{"bug"}) {
		t.Errorf("signals: %+v", it.Signals)
	}
	// Awaiting its refresh, it carries no score.
	if r := Rescore(it, at); r.Rank != 0 {
		t.Errorf("an item awaiting its refresh was scored: %v", r.Rank)
	}
}

func TestAddItemExisting(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	thread := []Message{{Role: RoleUser, Content: "hi"}}

	onRadar := freshAdded(1)
	onRadar.Thread = thread
	onRadar.Meta.Rank = 0.5
	out, got := AddItem([]WorkItem{onRadar}, freshAdded(1), at)
	if got != AddKept || len(out) != 1 || !out[0].AddedAt.Equal(at) || out[0].Meta.Rank != 0.5 ||
		!slices.Contains(out[0].Signals.Reasons, ReasonAdded) || len(out[0].Thread) != 1 {
		t.Fatalf("on the radar: %v %+v", got, out)
	}
	if out, got := AddItem(out, freshAdded(1), at.Add(time.Hour)); got != AddAlready || out != nil {
		t.Errorf("already added: %v %+v", got, out)
	}

	hidden := freshAdded(2)
	hidden.Meta.HiddenAt = at
	if out, got := AddItem([]WorkItem{hidden}, freshAdded(2), at); got != AddHidden || out != nil {
		t.Errorf("hidden: %v %+v", got, out)
	}

	retired := freshAdded(3)
	retired.Thread = thread
	retired.Meta.CompletedAt = at.Add(-time.Hour)
	retired.CreatedAt = at.Add(-48 * time.Hour)
	retired.GitHub.CI = &CISummary{SHA: "abc", Passed: 1}
	retired.GitHub.MyReview = &ReviewMark{}
	out, got = AddItem([]WorkItem{retired}, freshAdded(3), at)
	if got != AddReturned || len(out) != 1 {
		t.Fatalf("retired: %v %+v", got, out)
	}
	it := out[0]
	if !it.OnRadar() || !it.Meta.AwaitingRefresh || len(it.Thread) != 1 || !it.CreatedAt.Equal(retired.CreatedAt) ||
		it.GitHub.Title != "fresh" || it.GitHub.CI == nil || !it.GitHub.CI.Stale || it.GitHub.MyReview != nil {
		t.Errorf("returned item: %+v", it)
	}
}

func TestAddItemLimit(t *testing.T) {
	at := time.Now()
	var current []WorkItem
	for i := range MaxAddedItems {
		it := freshAdded(1000 + i)
		it.AddedAt = at
		current = append(current, it)
	}
	if _, got := AddItem(current, freshAdded(1), at); got != AddFull {
		t.Errorf("past the limit: %v", got)
	}
	// A retired added item does not count.
	current[0].Meta.CompletedAt = at
	if _, got := AddItem(current, freshAdded(1), at); got != AddNew {
		t.Errorf("under the limit: %v", got)
	}
}

// AddedAt is the owner's: a run can neither set nor clear it.
func TestMergeKeepsAddedAt(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	stored := freshAdded(1)
	stored.AddedAt = at
	run := freshAdded(1)
	if got := MergeRunItems([]WorkItem{stored}, []WorkItem{run}); !got[0].AddedAt.Equal(at) {
		t.Errorf("a write-back cleared AddedAt: %v", got[0].AddedAt)
	}
	claim := freshAdded(2)
	claim.AddedAt = at
	if got := MergeRunItems(nil, []WorkItem{claim}); !got[0].AddedAt.IsZero() {
		t.Errorf("a run added an item: %v", got[0].AddedAt)
	}
	plain := freshAdded(3)
	run3 := freshAdded(3)
	run3.AddedAt = at
	if got := MergeRunItems([]WorkItem{plain}, []WorkItem{run3}); !got[0].AddedAt.IsZero() {
		t.Errorf("a run marked an item added: %v", got[0].AddedAt)
	}
}

func TestAddedReasonScores(t *testing.T) {
	var c []Contribution
	if got := relevanceScore(Signals{Reasons: []Reason{ReasonAdded}}, &c); got != 0.7 || len(c) != 1 || c[0].Detail != "on your radar as work you added" {
		t.Errorf("relevance %v, %+v", got, c)
	}
}

// A refresh that read an item before the owner added it cannot retire it: the
// write is dropped. A run that read the add can (GitHub showed it closed).
func TestMergeDropsStaleRetirementOfAddedItem(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	before := freshAdded(1) // what the run read: not added yet
	current, got := AddItem([]WorkItem{before}, freshAdded(1), at)
	if got != AddKept {
		t.Fatalf("setup: %v", got)
	}
	stale := before
	stale.Meta.CompletedAt = at.Add(time.Minute)
	if out := MergeRunItems(current, []WorkItem{stale}); len(out) != 0 {
		t.Errorf("a retirement made before the add was applied: %+v", out)
	}
	// An earlier add's AddedAt is not this add's either.
	earlier := stale
	earlier.AddedAt = at.Add(-time.Hour)
	if out := MergeRunItems(current, []WorkItem{earlier}); len(out) != 0 {
		t.Errorf("a retirement made before a re-add was applied: %+v", out)
	}
	current2 := current[0]
	current2.AddedAt = at
	informed := current2
	informed.Meta.CompletedAt = at.Add(time.Minute)
	if out := MergeRunItems([]WorkItem{current2}, []WorkItem{informed}); len(out) != 1 || out[0].Meta.CompletedAt.IsZero() {
		t.Errorf("a retirement made over the add was dropped: %+v", out)
	}
	// Items nobody added retire as before.
	plain := freshAdded(2)
	gone := plain
	gone.Meta.CompletedAt = at
	if out := MergeRunItems([]WorkItem{plain}, []WorkItem{gone}); len(out) != 1 || out[0].Meta.CompletedAt.IsZero() {
		t.Errorf("an ordinary retirement was dropped: %+v", out)
	}
}

// The "added" reason follows AddedAt, whatever a run sends.
func TestMergeDerivesAddedReason(t *testing.T) {
	at := time.Now()
	stored := freshAdded(1)
	stored.AddedAt = at
	hit := freshAdded(1) // a search hit: author only
	if out := MergeRunItems([]WorkItem{stored}, []WorkItem{hit}); !slices.Contains(out[0].Signals.Reasons, ReasonAdded) {
		t.Errorf("a search hit of an added item lost the reason: %v", out[0].Signals.Reasons)
	}
	claim := freshAdded(2)
	claim.Signals.Reasons = []Reason{ReasonAdded}
	if out := MergeRunItems([]WorkItem{freshAdded(2)}, []WorkItem{claim}); slices.Contains(out[0].Signals.Reasons, ReasonAdded) {
		t.Errorf("a run claimed the reason: %v", out[0].Signals.Reasons)
	}
	if out := MergeRunItems(nil, []WorkItem{claim}); slices.Contains(out[0].Signals.Reasons, ReasonAdded) {
		t.Errorf("a new item claimed the reason: %v", out[0].Signals.Reasons)
	}
}

// A retired added item a search finds open again is tracked again only within the
// limit; past it, it comes back as an ordinary item.
func TestMergeReopenedAddedItemRespectsLimit(t *testing.T) {
	at := time.Now()
	var current []WorkItem
	for i := range MaxAddedItems {
		it := freshAdded(1000 + i)
		it.AddedAt = at
		current = append(current, it)
	}
	retired := freshAdded(1)
	retired.AddedAt = at
	retired.Meta.CompletedAt = at
	current = append(current, retired)
	out := MergeRunItems(current, []WorkItem{freshAdded(1)})
	if out[0].IsAdded() || slices.Contains(out[0].Signals.Reasons, ReasonAdded) || !out[0].Meta.CompletedAt.IsZero() {
		t.Errorf("past the limit: added %v, reasons %v", out[0].AddedAt, out[0].Signals.Reasons)
	}
	current[0].Meta.CompletedAt = at // room for one
	if out := MergeRunItems(current, []WorkItem{freshAdded(1)}); !out[0].IsAdded() {
		t.Error("within the limit, a reopened added item must be tracked again")
	}
}

// A hidden item gofer retired, confirmed open by Add Work, goes back to the hidden
// section (still hidden, unscored) so its Unhide is reachable.
func TestAddItemHiddenReopened(t *testing.T) {
	at := time.Now()
	hidden := freshAdded(1)
	HideItem(&hidden, at.Add(-time.Hour))
	hidden.Meta.CompletedAt = at.Add(-time.Minute)
	out, got := AddItem([]WorkItem{hidden}, freshAdded(1), at)
	if got != AddHiddenReopened || len(out) != 1 {
		t.Fatalf("%v %+v", got, out)
	}
	it := out[0]
	if !it.InHiddenList() || !it.IsAdded() || !it.Meta.HiddenAt.Equal(hidden.Meta.HiddenAt) || len(it.Signals.Reasons) != 0 {
		t.Errorf("reopened hidden item: %+v", it)
	}
	if out, got := AddItem(out, freshAdded(1), at); got != AddHidden || out != nil {
		t.Errorf("in the hidden section: %v %+v", got, out)
	}
}

// A closure and a reopening in one write-back, at the limit: the closure frees its
// slot first, whatever their order, so the reopened item stays tracked.
func TestMergeClosureFreesSlotForReopening(t *testing.T) {
	at := time.Now()
	var current []WorkItem
	for i := range MaxAddedItems {
		it := freshAdded(1000 + i)
		it.AddedAt = at
		current = append(current, it)
	}
	retired := freshAdded(1)
	retired.AddedAt = at
	retired.Meta.CompletedAt = at
	current = append(current, retired)
	closure := current[0]
	closure.GitHub.State = "closed"
	closure.Meta.CompletedAt = at.Add(time.Minute)
	out := MergeRunItems(current, []WorkItem{freshAdded(1), closure})
	if !out[0].IsAdded() {
		t.Error("a reopening must take the slot a closure in the same write freed")
	}
	// A stale retirement frees nothing: it is dropped.
	stale := closure
	stale.AddedAt = time.Time{}
	out = MergeRunItems(current, []WorkItem{freshAdded(1), stale})
	if len(out) != 1 || out[0].IsAdded() {
		t.Errorf("a dropped retirement freed a slot: %+v", out)
	}
}

// A hidden retired pull request confirmed open keeps its last known CI (the hidden
// row shows it, and enrich reads no hidden item), but not its review mark.
func TestAddItemHiddenReopenedKeepsCI(t *testing.T) {
	at := time.Now()
	hidden := freshAdded(1)
	hidden.GitHub.CI = &CISummary{SHA: "abc", Failed: []string{"lint"}}
	hidden.GitHub.MyReview = &ReviewMark{Commit: "abc", Head: "abc"}
	HideItem(&hidden, at.Add(-time.Hour))
	hidden.Meta.CompletedAt = at.Add(-time.Minute)
	out, got := AddItem([]WorkItem{hidden}, freshAdded(1), at)
	if got != AddHiddenReopened {
		t.Fatalf("%v", got)
	}
	c := out[0].GitHub.CI
	if c == nil || c.SHA != "abc" || !slices.Equal(c.Failed, []string{"lint"}) || out[0].GitHub.MyReview != nil {
		t.Errorf("CI %+v, review %+v", c, out[0].GitHub.MyReview)
	}
	if c == hidden.GitHub.CI {
		t.Error("the CI summary must be a copy")
	}
}

// Past the limit, a retired added pull request a search finds reopened as another
// contributor's draft stays retired (and added), as the searches keep such a draft
// off the radar; one the owner authored comes back as an ordinary item.
func TestMergeReopenedOthersDraftPastLimitStaysRetired(t *testing.T) {
	at := time.Now()
	var current []WorkItem
	for i := range MaxAddedItems {
		it := freshAdded(1000 + i)
		it.AddedAt = at
		current = append(current, it)
	}
	retired := freshAdded(1)
	retired.AddedAt = at
	retired.Meta.CompletedAt = at
	current = append(current, retired)
	draft := freshAdded(1)
	draft.GitHub.Draft = true
	draft.Signals.Reasons = []Reason{ReasonReviewRequested}
	out := MergeRunItems(current, []WorkItem{draft})
	if out[0].OnRadar() || !out[0].IsAdded() || !out[0].Meta.CompletedAt.Equal(at) || !out[0].GitHub.Draft {
		t.Errorf("another contributor's draft past the limit: on radar %v, added %v, completed %v", out[0].OnRadar(), out[0].IsAdded(), out[0].Meta.CompletedAt)
	}
	own := freshAdded(1) // ReasonAuthor
	own.GitHub.Draft = true
	if out := MergeRunItems(current, []WorkItem{own}); !out[0].OnRadar() || out[0].IsAdded() {
		t.Errorf("the owner's draft past the limit: on radar %v, added %v", out[0].OnRadar(), out[0].IsAdded())
	}
}

// Several writes of one item in a write-back count once against the limit: only the
// last, as the store applies them.
func TestMergeCountsEachItemOnce(t *testing.T) {
	at := time.Now()
	var current []WorkItem
	for i := range MaxAddedItems - 1 {
		it := freshAdded(1000 + i)
		it.AddedAt = at
		current = append(current, it)
	}
	retired := freshAdded(1)
	retired.AddedAt = at
	retired.Meta.CompletedAt = at
	current = append(current, retired)
	out := MergeRunItems(current, []WorkItem{freshAdded(1), freshAdded(1)})
	if len(out) != 1 || !out[0].IsAdded() {
		t.Errorf("a repeated reopening within the limit: %d writes, added %v", len(out), len(out) == 1 && out[0].IsAdded())
	}
	// A closure reported twice frees one slot, not two.
	full := append(slices.Clone(current[:len(current)-1]), func() WorkItem { it := freshAdded(999); it.AddedAt = at; return it }(), retired)
	other := freshAdded(2)
	other.AddedAt = at
	other.Meta.CompletedAt = at
	full = append(full, other)
	closure := full[0]
	closure.Meta.CompletedAt = at.Add(time.Minute)
	out = MergeRunItems(full, []WorkItem{closure, closure, freshAdded(1), freshAdded(2)})
	tracked := 0
	for _, it := range out {
		if it.ID != closure.ID && it.IsAdded() {
			tracked++
		}
	}
	if len(out) != 3 || tracked != 1 {
		t.Errorf("a closure reported twice: %d writes, %d reopenings tracked, want 3 and 1", len(out), tracked)
	}
}

// Adding an item at a path a retired item of another GitHub issue holds archives
// that item with its conversation and starts the new one clean; adding the first
// one again brings it back from its archive, conversation and all.
func TestAddItemAtReusedPath(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	first := freshAdded(1)
	first.GitHub.IssueID = 101
	retired := first
	retired.AddedAt, retired.Meta.CompletedAt = at.Add(-48*time.Hour), at.Add(-24*time.Hour)
	retired.Thread = []Message{{ID: "t1", Role: RoleUser, Content: "about 101"}}
	second := freshAdded(1)
	second.GitHub.IssueID = 202

	out, got := AddItem([]WorkItem{retired}, second, at)
	if got != AddNew || len(out) != 2 {
		t.Fatalf("outcome %v, %d items: %+v", got, len(out), out)
	}
	arch, row := out[0], out[1]
	if arch.ID != ArchivedID(retired) || len(arch.Thread) != 1 || arch.GitHub.IssueID != 101 {
		t.Fatalf("archive = %+v, want issue 101 with its conversation under its archived ID", arch)
	}
	if row.ID != second.ID || row.GitHub.IssueID != 202 || len(row.Thread) != 0 {
		t.Fatalf("new row = %+v, want issue 202 with no conversation", row)
	}

	// Issue 101 is added again, at the path 202 holds: 202 is archived, and 101
	// comes back from its archive with its conversation, its archive left empty.
	row.Meta.CompletedAt = at.Add(time.Hour) // 202 retired since
	again := first
	out, got = AddItem([]WorkItem{arch, row}, again, at.Add(2*time.Hour))
	if got != AddReturned || len(out) != 3 {
		t.Fatalf("outcome %v, %d items: %+v", got, len(out), out)
	}
	if out[0].ID != ArchivedID(row) || out[1].ID != arch.ID || len(out[1].Thread) != 0 ||
		out[2].ID != first.ID || out[2].GitHub.IssueID != 101 || len(out[2].Thread) != 1 {
		t.Fatalf("writes = %+v, want 202 archived, 101's archive emptied, 101 back with its conversation", out)
	}
}

// A retired row stored before its identity was recorded hands its conversation to
// no one: re-adding its path archives it, thread kept apart, and the added item
// starts clean, since nothing shows it is the same issue.
func TestAddItemLegacyRetiredRow(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	legacy := freshAdded(1)
	legacy.GitHub.IssueID = 0
	legacy.Meta.CompletedAt = at.Add(-time.Hour)
	legacy.Thread = []Message{{ID: "t1", Role: RoleUser, Content: "about the old issue"}}
	fresh := freshAdded(1)
	fresh.GitHub.IssueID = 202
	out, got := AddItem([]WorkItem{legacy}, fresh, at)
	if got != AddNew || len(out) != 2 || len(out[0].Thread) != 1 || out[0].ID == fresh.ID ||
		out[1].ID != fresh.ID || len(out[1].Thread) != 0 || out[1].GitHub.IssueID != 202 {
		t.Fatalf("outcome %v: %+v, want the legacy row archived with its thread and 202 clean", got, out)
	}
}

// Rows stored before identities were recorded share one archive key: archiving a
// second legacy row at a path whose key already holds an earlier conversation takes
// a free key, so neither conversation is overwritten.
func TestAddItemKeepsOccupiedLegacyArchive(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	legacy := freshAdded(5)
	legacy.GitHub.IssueID = 0
	legacy.Meta.CompletedAt = at.Add(-time.Hour)
	legacy.Thread = []Message{{ID: "t2", Role: RoleUser, Content: "second conversation"}}
	earlier := legacy
	earlier.ID = ArchivedID(legacy)
	earlier.Thread = []Message{{ID: "t1", Role: RoleUser, Content: "first conversation"}}
	fresh := freshAdded(5)
	fresh.GitHub.IssueID = 303

	out, got := AddItem([]WorkItem{earlier, legacy}, fresh, at)
	if got != AddNew || len(out) != 2 {
		t.Fatalf("outcome %v: %+v", got, out)
	}
	if arch := out[0]; arch.ID == earlier.ID || !strings.HasPrefix(arch.ID, earlier.ID+"~") || arch.Thread[0].Content != "second conversation" {
		t.Fatalf("archive = %q %+v, want the second conversation under a free key", arch.ID, arch.Thread)
	}
	for _, w := range out {
		if w.ID == earlier.ID {
			t.Fatalf("the earlier archive was overwritten: %+v", w)
		}
	}
}

// A Dependabot update is the weakest relationship, and says why it is on the radar.
func TestRelevanceDependabot(t *testing.T) {
	var c []Contribution
	if got := relevanceScore(Signals{Reasons: []Reason{ReasonDependabot}}, &c); got != 0.3 || len(c) != 1 || c[0].Detail != "on your radar as a Dependabot update in your project" {
		t.Fatalf("relevance %v, contributions %+v", got, c)
	}
}
