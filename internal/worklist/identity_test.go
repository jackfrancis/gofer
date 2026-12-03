package worklist

import (
	"context"
	"slices"
	"testing"
	"time"
)

// A write-back of another GitHub item at a reused ID archives the stored item, its
// conversation and hidden flag with it, retired under ArchivedID, and stores the other
// item as new, whichever was created first; a write-back about the archived item, not
// updated on GitHub since, is dropped; copies whose identities are unknown merge as
// before.
func TestMergeRunItemsReplacement(t *testing.T) {
	jan, mar := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	hidden := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	old := WorkItem{ID: "github:o/r#1", Source: "github", Type: TypePullRequest,
		GitHub:  GitHubRef{Repo: "o/r", Number: 1, Title: "Old", Merged: true},
		Signals: Signals{OpenedAt: jan},
		Thread:  []Message{{ID: "m1", Role: RoleUser, Content: "about the old one"}},
		Meta:    Metadata{HiddenAt: hidden},
	}
	later := WorkItem{ID: old.ID, Source: "github", Type: TypeIssue,
		GitHub: GitHubRef{Repo: "o/r", Number: 1, Title: "New"}, Signals: Signals{OpenedAt: mar},
		Thread: []Message{{ID: "forged", Role: RoleUser, Content: "a run cannot write a thread"}}}

	out := MergeRunItems([]WorkItem{old}, []WorkItem{later})
	if len(out) != 2 {
		t.Fatalf("wrote %d items, want the archived and the new", len(out))
	}
	archived, fresh := out[0], out[1]
	if archived.ID != ArchivedID(old) || archived.ID == old.ID || archived.Meta.CompletedAt.IsZero() ||
		len(archived.Thread) != 1 || !archived.Meta.HiddenAt.Equal(hidden) || archived.GitHub.Title != "Old" {
		t.Fatalf("archived = %+v", archived)
	}
	if fresh.ID != old.ID || fresh.GitHub.Title != "New" || len(fresh.Thread) != 0 || fresh.IsHidden() {
		t.Fatalf("the later item carried the old owner state: %+v", fresh)
	}

	// The earlier item's write-back, from a run that read it before the replacement:
	// it finds that item archived, and GitHub has not updated it since.
	stale := old
	stale.Thread, stale.Meta = nil, Metadata{}
	if out := MergeRunItems([]WorkItem{archived, fresh}, []WorkItem{stale}); len(out) != 0 {
		t.Fatalf("a write-back about the archived item was stored: %+v", out)
	}
	// Nor does a later update time make it the item at the path: activity proves
	// nothing about the path.
	later2 := stale
	later2.GitHub.UpdatedAt = time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	if out := MergeRunItems([]WorkItem{archived, fresh}, []WorkItem{later2}); len(out) != 0 {
		t.Fatalf("a later write about the archived item, not read at its path, was stored: %+v", out)
	}
	// The same item read at its path just now (AtPath; its repository renamed back
	// onto the path): the item there now, whenever it was created, and its owner
	// state comes back from its archive, which keeps none of it.
	back := later2
	back.GitHub.AtPath = true
	out = MergeRunItems([]WorkItem{archived, fresh}, []WorkItem{back})
	if len(out) != 3 || out[0].ID != ArchivedID(fresh) || out[1].ID != ArchivedID(old) || out[2].ID != old.ID {
		t.Fatalf("writes = %+v; want the replacement archived, the old archive emptied, the item back", out)
	}
	if emptied := out[1]; len(emptied.Thread) != 0 || emptied.IsHidden() || emptied.Meta.CompletedAt.IsZero() {
		t.Fatalf("the archive kept the returning item's owner state: %+v", emptied)
	}
	if home := out[2]; home.GitHub.Title != "Old" || len(home.Thread) != 1 || !home.Meta.HiddenAt.Equal(hidden) {
		t.Fatalf("the returning item lost its owner state: %+v", home)
	}
	// Another GitHub item created BEFORE the stored one (a repository renamed onto the
	// path) is the item there now too.
	earlier := later
	earlier.Type, earlier.Signals.OpenedAt = TypePullRequest, jan.AddDate(-1, 0, 0)
	if out := MergeRunItems([]WorkItem{old}, []WorkItem{earlier}); len(out) != 2 || out[1].ID != old.ID || out[1].Signals.OpenedAt != earlier.Signals.OpenedAt {
		t.Fatalf("an earlier-created item now at the path was dropped: %+v", out)
	}
	// GitHub's own ID decides when both copies record it, whatever the creation times.
	a, b := old, old
	a.GitHub.IssueID, b.GitHub.IssueID = 1, 2
	if SameGitHubItem(a, b) {
		t.Fatal("two GitHub IDs read as one item")
	}
	b.GitHub.IssueID, b.Signals.OpenedAt = 1, mar
	if !SameGitHubItem(a, b) {
		t.Fatal("one GitHub ID read as two items")
	}

	// Unknown creation times: the same item, as before.
	unknown := later
	unknown.Type, unknown.Signals.OpenedAt = TypePullRequest, time.Time{}
	if out := MergeRunItems([]WorkItem{old}, []WorkItem{unknown}); len(out) != 1 || out[0].ID != old.ID || len(out[0].Thread) != 1 {
		t.Fatalf("a copy with no creation time was treated as a replacement: %+v", out)
	}
}

func TestSameGitHubItem(t *testing.T) {
	jan, mar := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	pr := WorkItem{Type: TypePullRequest, Signals: Signals{OpenedAt: jan}}
	for _, tc := range []struct {
		name string
		b    WorkItem
		want bool
	}{
		{"same", WorkItem{Type: TypePullRequest, Signals: Signals{OpenedAt: jan}}, true},
		{"created later", WorkItem{Type: TypePullRequest, Signals: Signals{OpenedAt: mar}}, false},
		{"other type", WorkItem{Type: TypeIssue, Signals: Signals{OpenedAt: jan}}, false},
		{"creation unknown", WorkItem{Type: TypePullRequest}, true},
	} {
		if got := SameGitHubItem(pr, tc.b); got != tc.want {
			t.Errorf("%s: SameGitHubItem = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// archiveDay is a day in January 2026.
func archiveDay(d int) time.Time { return time.Date(2026, 1, d, 0, 0, 0, 0, time.UTC) }

// pathItem is GitHub issue identity at o/r#1, created and updated on those days.
func pathItem(identity int64, title string, created, updated int) WorkItem {
	return WorkItem{ID: "github:o/r#1", Source: "github", Type: TypePullRequest,
		GitHub:  GitHubRef{IssueID: identity, Repo: "o/r", Number: 1, Title: title, State: "open", UpdatedAt: archiveDay(updated)},
		Signals: Signals{OpenedAt: archiveDay(created)}}
}

func writeRun(t *testing.T, s Store, it WorkItem) {
	t.Helper()
	if err := s.Update(context.Background(), "owner", func(current []WorkItem) ([]WorkItem, error) {
		return MergeRunItems(current, []WorkItem{it}), nil
	}); err != nil {
		t.Fatal(err)
	}
}

func mustGet(t *testing.T, s Store, id string) WorkItem {
	t.Helper()
	it, ok, err := s.Get(context.Background(), "owner", id)
	if !ok || err != nil {
		t.Fatalf("get %q: found=%t err=%v", id, ok, err)
	}
	return it
}

// An archived item returning to its path takes its own conversation, read cursor and
// hidden flag back, and archiving it again keeps them: no copy is ever overwritten
// by an empty one. (Reproduced in the PR #70 review.)
func TestReturningItemKeepsItsOwnConversation(t *testing.T) {
	a := pathItem(101, "A", 1, 2)
	a.Thread = []Message{{ID: "turn", Role: RoleUser, Content: "Conversation belonging to A"}}
	HideItem(&a, archiveDay(3))
	b := pathItem(202, "B", 4, 5)
	s := NewMemoryStore()
	s.Seed("owner", a)
	writeRun(t, s, b)
	if got := mustGet(t, s, ArchivedID(a)); !got.IsHidden() || len(got.Thread) != 1 {
		t.Fatalf("bad archive precondition: %+v", got)
	}
	returned := pathItem(101, "A has returned", 1, 6)
	returned.GitHub.AtPath = true // read at its path just now
	writeRun(t, s, returned)
	if cur := mustGet(t, s, a.ID); !cur.IsHidden() || len(cur.Thread) != 1 || cur.GitHub.Title != "A has returned" {
		t.Fatalf("returning issue: hidden=%v thread=%d title=%q", cur.IsHidden(), len(cur.Thread), cur.GitHub.Title)
	}
	if arch := mustGet(t, s, ArchivedID(a)); len(arch.Thread) != 0 {
		t.Fatal("the conversation is in two places: the archive kept a copy")
	}
	b.GitHub.UpdatedAt = archiveDay(7)
	b.GitHub.AtPath = true
	writeRun(t, s, b)
	if again := mustGet(t, s, ArchivedID(a)); len(again.Thread) != 1 || !again.IsHidden() {
		t.Fatalf("archiving A again lost its conversation: thread=%d hidden=%v", len(again.Thread), again.IsHidden())
	}
	if cur := mustGet(t, s, a.ID); cur.GitHub.IssueID != 202 || len(cur.Thread) != 0 {
		t.Fatalf("B back at the path: id=%d thread=%d", cur.GitHub.IssueID, len(cur.Thread))
	}
}

// An archive made before GitHub's issue ID was recorded (keyed by type and creation
// time) still catches a stale write of that item that now carries the ID.
// (Reproduced in the PR #70 review.)
func TestLegacyArchiveMatchesOnceTheIDIsKnown(t *testing.T) {
	legacy := pathItem(0, "A", 1, 2)
	s := NewMemoryStore()
	s.Seed("owner", legacy)
	writeRun(t, s, pathItem(202, "B", 3, 4))
	oldHit := legacy
	oldHit.GitHub.IssueID = 101
	writeRun(t, s, oldHit)
	if cur := mustGet(t, s, legacy.ID); cur.GitHub.IssueID != 202 {
		t.Fatalf("an unchanged stale hit with its newly supplied issue ID replaced B: id=%d title=%q", cur.GitHub.IssueID, cur.GitHub.Title)
	}
}

// Owner state moves between rows only on a positive identity match: an archive with no
// GitHub ID and no creation time (hidden before either was kept) matches nothing, not
// every item of its type, so a new PR at the path starts clean and the archive keeps
// its conversation. (Reproduced in the PR #70 review.)
func TestArchiveRequiresPositiveIdentity(t *testing.T) {
	a := pathItem(0, "A", 1, 2)
	a.Signals = Signals{}
	a.Meta.HiddenAt = archiveDay(2)
	a.Thread = []Message{{ID: "A-message", Role: RoleUser, Content: "notes for A"}}
	s := NewMemoryStore()
	s.Seed("owner", a)
	b := pathItem(202, "B", 3, 4)
	b.Type = TypeIssue
	writeRun(t, s, b)
	if archived := mustGet(t, s, ArchivedID(a)); len(archived.Thread) != 1 {
		t.Fatal("A was not archived")
	}
	writeRun(t, s, pathItem(303, "C", 5, 6))
	cur, arch := mustGet(t, s, a.ID), mustGet(t, s, ArchivedID(a))
	if len(cur.Thread) != 0 || cur.IsHidden() || len(arch.Thread) != 1 {
		t.Fatalf("PR %d (%s): hidden=%v thread=%d; A's archive thread=%d", cur.GitHub.IssueID, cur.GitHub.Title, cur.IsHidden(), len(cur.Thread), len(arch.Thread))
	}
}

// A write marked AtPath (the run read the item at its path just now) brings an
// archived item back even though GitHub has not updated it since; the mark is never
// stored.
func TestAtPathBringsBackAnUnchangedItem(t *testing.T) {
	a := pathItem(101, "A", 1, 2)
	a.Thread = []Message{{ID: "a", Role: RoleUser, Content: "A's conversation"}}
	s := NewMemoryStore()
	s.Seed("owner", a)
	writeRun(t, s, pathItem(202, "B", 3, 4))
	stale := pathItem(101, "A", 1, 2)
	writeRun(t, s, stale)
	if cur := mustGet(t, s, a.ID); cur.GitHub.IssueID != 202 {
		t.Fatal("an unmarked unchanged write of A was taken for its return")
	}
	stale.GitHub.AtPath = true
	writeRun(t, s, stale)
	cur := mustGet(t, s, a.ID)
	if cur.GitHub.IssueID != 101 || len(cur.Thread) != 1 || cur.GitHub.AtPath {
		t.Fatalf("A at its path: id=%d thread=%d atPath stored=%v", cur.GitHub.IssueID, len(cur.Thread), cur.GitHub.AtPath)
	}
}

// A write of an item at its new path (its repository renamed) naming the row under its
// former path (Relocate, the source found by issue ID) takes that row's owner state when the row records the same
// GitHub issue ID, and the row keeps none of it, retired; a row of another issue, or
// one recording no issue ID, gives up nothing.
func TestMergeRunItemsRelocate(t *testing.T) {
	hidden := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	src := WorkItem{ID: "github:o/r#1", Source: "github", Type: TypePullRequest, CreatedAt: created,
		GitHub: GitHubRef{Repo: "o/r", Number: 1, IssueID: 101},
		Thread: []Message{{ID: "m1", Role: RoleUser, Content: "notes"}},
		Meta:   Metadata{HiddenAt: hidden}}
	moved := WorkItem{ID: "github:o/new#1", Source: "github", Type: TypePullRequest,
		GitHub: GitHubRef{Repo: "o/new", Number: 1, IssueID: 101, Relocate: true}}

	out := MergeRunItems([]WorkItem{src}, []WorkItem{moved})
	if len(out) != 2 {
		t.Fatalf("wrote %d items, want the former row and the moved one", len(out))
	}
	former, at := out[0], out[1]
	if former.ID != src.ID || former.Meta.CompletedAt.IsZero() || len(former.Thread) != 0 || former.IsHidden() {
		t.Fatalf("the former row kept owner state or stayed open: %+v", former)
	}
	if at.ID != moved.ID || len(at.Thread) != 1 || !at.Meta.HiddenAt.Equal(hidden) || !at.CreatedAt.Equal(created) || at.GitHub.Relocate {
		t.Fatalf("the moved item did not take its owner state: %+v", at)
	}

	for name, other := range map[string]WorkItem{
		"another issue": func() WorkItem { o := src; o.GitHub.IssueID = 202; return o }(),
		"no issue id":   func() WorkItem { o := src; o.GitHub.IssueID = 0; return o }(),
	} {
		out := MergeRunItems([]WorkItem{other}, []WorkItem{moved})
		if len(out) != 1 || out[0].ID != moved.ID || len(out[0].Thread) != 0 || out[0].IsHidden() {
			t.Fatalf("%s: a row gave up its owner state: %+v", name, out)
		}
	}
}

// A move holds when the destination row is the same item holding no conversation (a
// rename and back), and when another item takes the source's ID in the same batch
// (the path reused): the source is then archived empty, its conversation moved. A
// destination holding its own conversation is never overwritten.
func TestMergeRunItemsRelocateAtomic(t *testing.T) {
	hidden := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	held := WorkItem{ID: "github:o/new#1", Source: "github", Type: TypePullRequest,
		GitHub: GitHubRef{Repo: "o/new", Number: 1, IssueID: 101},
		Thread: []Message{{ID: "m1", Role: RoleUser, Content: "notes"}},
		Meta:   Metadata{HiddenAt: hidden}}

	// Back at its original path, whose row was left empty by the first move.
	emptied := WorkItem{ID: "github:o/r#1", Source: "github", Type: TypePullRequest,
		GitHub: GitHubRef{Repo: "o/r", Number: 1, IssueID: 101}, Meta: Metadata{CompletedAt: hidden}}
	back := WorkItem{ID: emptied.ID, Source: "github", Type: TypePullRequest,
		GitHub: GitHubRef{Repo: "o/r", Number: 1, IssueID: 101, Relocate: true}}
	out := MergeRunItems([]WorkItem{held, emptied}, []WorkItem{back})
	if len(out) != 2 || out[0].ID != held.ID || len(out[0].Thread) != 0 || out[1].ID != back.ID || len(out[1].Thread) != 1 || !out[1].IsHidden() {
		t.Fatalf("rename and back: %+v", out)
	}

	// Renamed, and another item takes the old path in the same refresh.
	src := held
	src.ID, src.GitHub.Repo = "github:o/r#1", "o/r"
	moved := WorkItem{ID: "github:o/new#1", Source: "github", Type: TypePullRequest,
		GitHub: GitHubRef{Repo: "o/new", Number: 1, IssueID: 101, Relocate: true}}
	other := WorkItem{ID: src.ID, Source: "github", Type: TypePullRequest, GitHub: GitHubRef{Repo: "o/r", Number: 1, IssueID: 202}}
	for _, batch := range [][]WorkItem{{moved, other}, {other, moved}} {
		out := MergeRunItems([]WorkItem{src}, batch)
		byID := map[string]WorkItem{}
		for _, it := range out {
			byID[it.ID] = it
		}
		arch, at, repl := byID[ArchivedID(src)], byID[moved.ID], byID[src.ID]
		if len(out) != 3 || arch.ID == "" || len(arch.Thread) != 0 || arch.IsHidden() ||
			len(at.Thread) != 1 || !at.IsHidden() || repl.GitHub.IssueID != 202 || len(repl.Thread) != 0 {
			t.Fatalf("rename with the path reused: %+v", out)
		}
	}

	// A destination holding its own conversation of the item keeps it.
	own := held
	own.ID, own.GitHub.Repo = "github:o/r#1", "o/r"
	own.Thread = []Message{{ID: "m2", Role: RoleUser, Content: "its own"}}
	own.Meta = Metadata{}
	out = MergeRunItems([]WorkItem{held, own}, []WorkItem{back})
	if len(out) != 1 || out[0].ID != own.ID || len(out[0].Thread) != 1 || out[0].Thread[0].ID != "m2" {
		t.Fatalf("a held conversation was overwritten: %+v", out)
	}
}

// A reply addressed to the row its conversation left (moved by a rename while the run
// was in flight) lands in the moved thread. (Reproduced in the PR #70 review.)
func TestApplyReplyFollowsAMovedConversation(t *testing.T) {
	s := NewMemoryStore()
	a := pathItem(101, "A", 1, 2)
	a.Thread = []Message{{ID: "q", Role: RoleUser, Content: "Open question"}}
	s.Seed("owner", a)
	b := a
	b.ID = "github:o/new#1"
	b.GitHub.Repo = "o/new"
	b.GitHub.Relocate = true
	b.Thread = nil
	writeRun(t, s, b)
	if err := ApplyReply(context.Background(), s, "owner", a.ID, "q", Message{ID: "r", Role: RoleAgent, Content: "Answer"}); err != nil {
		t.Fatal(err)
	}
	v := mustGet(t, s, b.ID)
	if len(v.Thread) != 2 {
		t.Errorf("reply acknowledged, new path has %d turn(s), old path has %d", len(v.Thread), len(mustGet(t, s, a.ID).Thread))
	}
}

// An archive keeps its turns, but its path is another item's now: no run reads it,
// even one addressed to the archive by ID with a turn it holds (a synthesis chained
// from a late reply, say), since the run would read that item's GitHub context.
func TestReadItemServesNoArchive(t *testing.T) {
	s := NewMemoryStore()
	a := pathItem(101, "A", 1, 2)
	a.ID = ArchivedID(a)
	a.Thread = []Message{{ID: "q", Role: RoleUser, Content: "Open question"}}
	s.Seed("owner", a)
	if _, ok, err := ReadItem(context.Background(), s, "owner", a.ID, "q"); err != nil || ok {
		t.Fatalf("read of archive %s: ok=%v err=%v; want not served", a.ID, ok, err)
	}
}

// The owner's add is owner state: an added item whose repository was renamed stays
// added under its new name, even with no conversation, and the row it left keeps no
// add of its own.
func TestRelocateMovesTheAdd(t *testing.T) {
	s := NewMemoryStore()
	a := pathItem(101, "A", 1, 2)
	a.AddedAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	a.AddedSeen = time.Date(2026, 10, 31, 23, 59, 0, 0, time.UTC)
	SyncAddedReason(&a)
	s.Seed("owner", a)
	b := a
	b.ID = "github:o/new#1"
	b.GitHub.Repo = "o/new"
	b.GitHub.Relocate = true
	b.AddedAt, b.AddedSeen = time.Time{}, time.Time{}
	writeRun(t, s, b)
	if got := mustGet(t, s, b.ID); !got.IsAdded() || !got.AddedSeen.Equal(a.AddedSeen) {
		t.Errorf("renamed added item: added %v, seen %v, reasons %v", got.IsAdded(), got.AddedSeen, got.Signals.Reasons)
	}
	if old := mustGet(t, s, a.ID); old.IsAdded() || !old.AddedSeen.IsZero() || old.Meta.CompletedAt.IsZero() {
		t.Errorf("former address: added %v, retired %v", old.IsAdded(), !old.Meta.CompletedAt.IsZero())
	}
}

// A move whose write retires the added item without the add stored now is a stale
// retirement, dropped whole: the row it would have emptied keeps its conversation and
// add, and its destination stays as stored, absent or another item's live row.
func TestRelocateDroppedStaleRetirementMovesNothing(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		a := pathItem(101, "A", 1, 2)
		a.AddedAt = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
		a.Thread = []Message{{ID: "q", Role: RoleUser, Content: "Open question"}}
		SyncAddedReason(&a)
		b := a
		b.ID = "github:o/new#1"
		b.GitHub.Repo = "o/new"
		b.GitHub.State = "closed"
		b.GitHub.Relocate = true
		b.AddedAt = time.Time{}
		b.Thread = nil
		b.Meta.CompletedAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		seed := []WorkItem{a}
		if occupied {
			other := pathItem(202, "B", 1, 2)
			other.ID, other.GitHub.Repo = b.ID, b.GitHub.Repo
			seed = append(seed, other)
		}
		s := NewMemoryStore()
		s.Seed("owner", seed...) // Seed replaces the owner's items
		writeRun(t, s, b)
		if old := mustGet(t, s, a.ID); !old.IsAdded() || len(old.Thread) != 1 || !old.Meta.CompletedAt.IsZero() {
			t.Errorf("occupied=%v source: added %v, thread %d, retired %v; want it as stored", occupied, old.IsAdded(), len(old.Thread), !old.Meta.CompletedAt.IsZero())
		}
		dest, ok, _ := s.Get(context.Background(), "owner", b.ID)
		if ok != occupied || ok && (dest.GitHub.IssueID != 202 || !dest.Meta.CompletedAt.IsZero()) {
			t.Errorf("occupied=%v destination: found %v, issue %d, retired %v; want it as stored", occupied, ok, dest.GitHub.IssueID, !dest.Meta.CompletedAt.IsZero())
		}
	}
}

// A dropped stale move writes nothing at its destination, so a valid move out of that
// row in the same batch still retires it: one conversation is never live at two
// paths, in either batch order.
func TestRelocateStaleMoveLeavesAValidMoveWhole(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		a := pathItem(101, "A", 1, 2)
		a.AddedAt = archiveDay(3)
		a.Thread = []Message{{ID: "au", Role: RoleUser, Content: "A's thread"}}
		b := pathItem(202, "B", 1, 2)
		b.ID, b.GitHub.Repo = "github:o/middle#1", "o/middle"
		b.Thread = []Message{{ID: "bu", Role: RoleUser, Content: "B's thread"}}
		s := NewMemoryStore()
		s.Seed("owner", a, b)
		stale := a // retires A at B's old path without the add stored now
		stale.ID, stale.GitHub.Repo = b.ID, b.GitHub.Repo
		stale.GitHub.Relocate, stale.GitHub.AtPath = true, true
		stale.GitHub.State = "closed"
		stale.Meta.CompletedAt = archiveDay(4)
		stale.AddedAt = time.Time{}
		stale.Thread = nil
		good := b // B moving on to its new path
		good.ID, good.GitHub.Repo = "github:o/new#1", "o/new"
		good.GitHub.Relocate = true
		good.Thread = nil
		batch := []WorkItem{stale, good}
		if reverse {
			batch[0], batch[1] = batch[1], batch[0]
		}
		if err := s.Update(context.Background(), "owner", func(cur []WorkItem) ([]WorkItem, error) { return MergeRunItems(cur, batch), nil }); err != nil {
			t.Fatal(err)
		}
		a0, b0, b1 := mustGet(t, s, a.ID), mustGet(t, s, b.ID), mustGet(t, s, good.ID)
		if !a0.IsAdded() || len(a0.Thread) != 1 || len(b1.Thread) != 1 || len(b0.Thread) != 0 || b0.Meta.CompletedAt.IsZero() {
			t.Errorf("reversed=%v: A added=%v turns=%d; B old path active=%v turns=%d; B new path active=%v turns=%d",
				reverse, a0.IsAdded(), len(a0.Thread), b0.OnRadar(), len(b0.Thread), b1.OnRadar(), len(b1.Thread))
		}
	}
}

// A and B have both held this path. After a refresh archives A, the owner adds A,
// back at the path, and a later refresh finds B there again. Add Work brings A's
// archive home, as the merge does, so A's discussion is kept in exactly one place
// throughout. (Reproduced in the PR #82 review.)
func TestAddItemRestoresAReturningItemsArchive(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	a := pathItem(101, "A", 1, 2)
	a.Thread = []Message{{ID: "saved", Role: RoleUser, Content: "Keep this discussion of A"}}
	a.ThreadReadThrough = "saved"
	s.Seed("owner", a)
	b := pathItem(202, "B", 3, 4)
	b.GitHub.AtPath = true
	writeRun(t, s, b)
	if archived := mustGet(t, s, ArchivedID(a)); len(archived.Thread) != 1 {
		t.Fatal("setup: the original thread was not archived")
	}
	fresh := pathItem(101, "A (returned)", 1, 5)
	if err := s.Update(ctx, "owner", func(current []WorkItem) ([]WorkItem, error) {
		rows, _ := AddItem(current, fresh, archiveDay(6))
		return rows, nil
	}); err != nil {
		t.Fatal(err)
	}
	current := mustGet(t, s, a.ID)
	t.Logf("after adding A back: canonical ID=%d, canonical turns=%d", current.GitHub.IssueID, len(current.Thread))
	b.GitHub.AtPath = true
	writeRun(t, s, b)
	all, err := s.List(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, it := range all {
		for _, m := range it.Thread {
			if m.ID == "saved" && m.Content == "Keep this discussion of A" {
				n++
			}
		}
	}
	if n != 1 {
		t.Errorf("after B returned, A's message exists on %d rows; its archive now has %d turns (want exactly one copy)", n, len(mustGet(t, s, ArchivedID(a)).Thread))
	}
}

// An item archived under two keys (before and after GitHub's issue ID was recorded)
// can keep its conversation on one and a hidden flag on the other: a return gathers
// each piece from the row holding it and empties both, and archiving onto a key that
// already keeps a conversation never overwrites it.
func TestReturnGathersOwnerStateFromEveryArchive(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const key = "github:o/r#7"
	a := WorkItem{ID: key, Source: "github", Type: TypePullRequest, GitHub: GitHubRef{Repo: "o/r", Number: 7, State: "open", UpdatedAt: at}, Signals: Signals{OpenedAt: at}}
	legacy := a // keyed by type and creation time, hidden on its read-only page
	legacy.ID = ArchivedID(a)
	legacy.Meta = Metadata{CompletedAt: at, HiddenAt: at.Add(time.Minute)}
	withID := a // keyed by the issue ID, holding the conversation
	withID.GitHub.IssueID = 101
	withID.ID = ArchivedID(withID)
	withID.Meta = Metadata{CompletedAt: at}
	withID.Thread = []Message{{ID: "saved", Role: RoleUser, Content: "Original A"}}
	withID.ThreadReadThrough = "saved"
	b := WorkItem{ID: key, Source: "github", Type: TypePullRequest, GitHub: GitHubRef{Repo: "o/r", Number: 7, IssueID: 202, State: "open", UpdatedAt: at}, Signals: Signals{OpenedAt: at.Add(time.Hour)}}

	ret := a
	ret.GitHub.IssueID, ret.GitHub.AtPath = 101, true
	out := MergeRunItems([]WorkItem{b, legacy, withID}, []WorkItem{ret})
	got := map[string]WorkItem{}
	for _, it := range out {
		got[it.ID] = it
	}
	live := got[key]
	if len(live.Thread) != 1 || live.ThreadReadThrough != "saved" || !live.IsHidden() {
		t.Errorf("returned item: turns=%d cursor=%q hidden=%v, want the conversation and the hidden flag", len(live.Thread), live.ThreadReadThrough, live.IsHidden())
	}
	for _, id := range []string{legacy.ID, withID.ID} {
		if r, ok := got[id]; !ok || HoldsOwnerState(r) {
			t.Errorf("archive %s: written=%v, still holds owner state=%v", id, ok, HoldsOwnerState(r))
		}
	}

	// Archiving a row onto a key whose archive already keeps the conversation keeps it.
	again := archiveOver([]WorkItem{withID}, func() WorkItem { w := a; w.GitHub.IssueID = 101; return w }())
	if again.ID != withID.ID || len(again.Thread) != 1 {
		t.Errorf("archiveOver: id=%s turns=%d, want the kept conversation", again.ID, len(again.Thread))
	}
}

// Two copies' conversations merge turn by turn: a turn either holds is kept once,
// turns interleave by time with each thread's own order kept, turns stored before IDs
// are given stable IDs with their links stated, and the merged thread reads as read
// only when a copy's cursor names its latest reply.
func TestOwnerStateOfMergesConversations(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m := func(id, role string, min int, text string) Message {
		return Message{ID: id, Role: role, At: at.Add(time.Duration(min) * time.Minute), Content: text}
	}
	keys := func(th []Message) []string {
		var out []string
		for _, x := range th {
			out = append(out, x.Content)
		}
		return out
	}
	a := WorkItem{Thread: []Message{m("q1", RoleUser, 1, "q1"), m("r1", RoleAgent, 2, "r1"), m("q3", RoleUser, 5, "q3")}, ThreadReadThrough: "r1"}
	b := WorkItem{Thread: []Message{m("q1", RoleUser, 1, "q1"), m("q2", RoleUser, 3, "q2"), m("r2", RoleAgent, 6, "r2")}, ThreadReadThrough: "r2"}
	got := OwnerStateOf(a, []WorkItem{b})
	if want := []string{"q1", "r1", "q2", "q3", "r2"}; !slices.Equal(keys(got.Thread), want) {
		t.Errorf("merged thread %v, want %v", keys(got.Thread), want)
	}
	if got.ThreadReadThrough != "r2" {
		t.Errorf("cursor %q, want r2 (b's cursor names the merged latest reply)", got.ThreadReadThrough)
	}
	b.ThreadReadThrough = ""
	if got := OwnerStateOf(a, []WorkItem{b}); got.ThreadReadThrough != "r1" || !got.HasUnreadReply() {
		t.Errorf("cursor %q unread=%v, want a's cursor and the unseen reply unread", got.ThreadReadThrough, got.HasUnreadReply())
	}

	legacy := WorkItem{Thread: []Message{m("", RoleUser, 0, "old q"), m("", RoleAgent, 0, "old r")}, ThreadReadThrough: "pos:1"}
	withIDs := WorkItem{Thread: []Message{m("n1", RoleUser, 9, "new q")}}
	got = OwnerStateOf(legacy, []WorkItem{withIDs, legacy})
	if want := []string{"old q", "old r", "new q"}; !slices.Equal(keys(got.Thread), want) {
		t.Errorf("legacy merge %v, want %v", keys(got.Thread), want)
	}
	// Merging gives legacy turns stable IDs: the cursor follows the reply it named, and
	// the legacy reply names its question rather than relying on position.
	if got.ThreadReadThrough != got.Thread[1].ID || got.Thread[1].ID == "" || got.HasUnreadReply() {
		t.Errorf("legacy cursor %q (reply %q) unread=%v, want the cursor still naming the read reply", got.ThreadReadThrough, got.Thread[1].ID, got.HasUnreadReply())
	}
	if got.Thread[0].ID == "" || got.Thread[1].ReplyTo != got.Thread[0].ID {
		t.Errorf("legacy reply names %q, want its question %q", got.Thread[1].ReplyTo, got.Thread[0].ID)
	}
}
