package webui

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// refFixture is an item on the radar that references another item on the radar
// (b), one that is not but whose details enrich read (o/r#9), and one with no
// details (o/r#10), which is not shown.
func refFixture() (a, b worklist.WorkItem) {
	b = worklist.WorkItem{ID: "github:o/r#2", Source: "github", Type: worklist.TypePullRequest,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 2, Title: "Referenced PR", URL: "https://github.com/o/r/pull/2"}}
	a = worklist.WorkItem{ID: "github:o/r#1", Source: "github", Type: worklist.TypeIssue,
		GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1, Title: "Parent issue", URL: "https://github.com/o/r/issues/1",
			BodyRefs:    &worklist.RefList{Refs: []worklist.RefKey{{Repo: "O/R", Number: 2}, {Repo: "o/r", Number: 10}}},
			CommentRefs: &worklist.RefList{Refs: []worklist.RefKey{{Repo: "o/r", Number: 9}}},
			RefInfo: []worklist.RefSummary{{Repo: "o/r", Number: 9, Type: worklist.TypeIssue, Title: "Context <issue>", State: "closed",
				Labels: []string{"kind/bug"}, LabelColors: map[string]string{"kind/bug": "d73a4a"}}}}}
	return a, b
}

// An item's references are attached below its row in one group: one on the radar as
// its own full row, checkbox and all (naming the copy it is on), one that is not
// read-only from its details, with no controls.
func TestRadarAttachesReferences(t *testing.T) {
	a, b := refFixture()
	idx := refIndex([]worklist.WorkItem{a, b})
	out := renderPage(t, pageData{View: "worklist", User: &session.User{ID: "u1"}, ConvEnabled: true, CommentConnected: true,
		Items: []worklist.WorkItem{a, b}, RefIndex: idx})

	group := out[strings.Index(out, `data-search-title="Parent issue"`):]
	group = group[:strings.Index(group, `data-search-title="Referenced PR"`)]
	for _, want := range []string{
		`<div class="zz-refs" role="group"`,
		`<div class="zz-item zz-item--attached" id="` + copyAnchor(b.ID, a.ID) + `">`,
		`value="` + strings.ReplaceAll(selectionOn(b, a.ID), "&", "&amp;") + `"`,
		`data-item-id="github:o/r#2"`,
		`/items/thread?id=github%3Ao%2Fr%232`,
		`<div class="zz-item zz-item--attached zz-item--context" id="` + copyAnchor("github:o/r#9", a.ID) + `">`,
		`href="https://github.com/o/r/issues/9"`,
		`Context &lt;issue&gt;`,
		`Not on your radar`,
		`ghl-d73a4a`,
	} {
		if !strings.Contains(group, want) {
			t.Errorf("group lacks %q", want)
		}
	}
	if strings.Contains(group, "o/r/issues/10") || strings.Contains(group, "#10") {
		t.Error("a reference with no details is shown")
	}
	// The read-only row has no checkbox and no Hide: three Hide buttons would mean it
	// had one (the parent and the attached copy each have theirs).
	ctx := group[strings.Index(group, "zz-item--context"):]
	if strings.Contains(ctx, "data-comment-item") || strings.Contains(ctx, "/items/hide") || strings.Contains(ctx, "Discuss") {
		t.Error("the read-only reference row has controls")
	}
	// The referenced item still has its own row, unchanged, and only that row carries
	// its anchor: the attached copy repeats no id.
	if !strings.Contains(out, `<div class="zz-group" data-search-title="Referenced PR" data-key="group-`+b.ID+`" data-member="`) {
		t.Error("the referenced item lost its own row")
	}
	if n := strings.Count(out, `id="`+itemAnchor(b.ID)+`"`); n != 1 {
		t.Errorf("the referenced item's anchor appears %d times, want once", n)
	}
}

// The same item checked on two copies of its row is one target, and the copy checked
// first is the one a comment offered back checks again.
func TestSelectionsDedupeCopies(t *testing.T) {
	a, b := refFixture()
	pins, ok := parseSelections([]string{selectionOn(b, a.ID), selectionValue(b), selectionValue(a)})
	if !ok || len(pins) != 2 || pins[0].ID != b.ID || pins[0].Via != a.ID || pins[1].Via != "" {
		t.Fatalf("pins = %+v ok=%v", pins, ok)
	}
	checked := map[string]comment.Target{b.ID: pins[0]}
	idx := refIndex([]worklist.WorkItem{a, b})
	if newItemRow(b, refsPage(checked, idx)).Checked {
		t.Error("the item's own row is checked again, but the copy was checked")
	}
	rows := newItemRow(a, refsPage(checked, idx)).Attachments()
	if len(rows) != 2 || !rows[0].Checked || rows[0].Item.ID != b.ID {
		t.Fatalf("attachments = %+v, want the checked copy first", rows)
	}
	// A copy name too long to keep is refilled on the item's own row.
	long := url.Values{"id": {b.ID}, "repo": {"o/r"}, "n": {"2"}, "via": {strings.Repeat("x", maxPinIDBytes+1)}}
	if pins, ok := parseSelections([]string{long.Encode()}); !ok || pins[0].Via != "" {
		t.Fatalf("pins = %+v ok=%v", pins, ok)
	}
}

// Atop a thread, the item's references are attached as on the radar, with Discuss
// but no checkbox and no Hide on the attached copies, and none on the header row.
func TestThreadAttachesReferences(t *testing.T) {
	a, b := refFixture()
	out := renderPage(t, pageData{View: "thread", User: &session.User{ID: "u1"}, ConvEnabled: true, Item: a,
		RefIndex: threadRefs(a, []worklist.WorkItem{a, b}, time.Now())})
	head := out[strings.Index(out, `zz-thread-head`):]
	head = head[:strings.Index(head, `zz-refs`)]
	if strings.Contains(head, "Discuss") {
		t.Error("the thread's own row offers Discuss")
	}
	refs := out[strings.Index(out, `<div class="zz-refs"`):]
	if !strings.Contains(refs, `/items/thread?id=github%3Ao%2Fr%232`) || !strings.Contains(refs, "Not on your radar") {
		t.Error("the thread's attachments are missing")
	}
	attached := refs[:strings.Index(refs, "zz-item--context")]
	if strings.Contains(attached, "data-comment-item") || strings.Contains(attached, "/items/hide") {
		t.Error("an attached copy atop a thread has a checkbox or Hide")
	}
}

// A referenced item the owner hid is not attached at all, even when the parent holds
// details of it: it stays in the hidden section, never shown again without Hide.
func TestAttachmentsLeaveOutHiddenTargets(t *testing.T) {
	a, b := refFixture()
	b.Meta.HiddenAt = time.Unix(1, 0)
	a.GitHub.RefInfo = append(a.GitHub.RefInfo, worklist.RefSummary{Repo: "o/r", Number: 2, Type: worklist.TypePullRequest, Title: "Referenced PR", State: "open"})
	rows := newItemRow(a, refsPage(nil, refIndex([]worklist.WorkItem{a, b}))).Attachments()
	for _, r := range rows {
		if r.Item.GitHub.Number == 2 {
			t.Fatalf("a hidden item is attached: %+v", r)
		}
	}
	if len(rows) != 1 || rows[0].Item.GitHub.Number != 9 {
		t.Fatalf("attachments = %+v, want only o/r#9", rows)
	}
}

// A parent no longer on the radar is not enriched, so its details of other items go
// stale: its thread attaches only items on the radar, none from details.
func TestAttachmentsOfRetiredParentShowNoDetails(t *testing.T) {
	a, b := refFixture()
	a.Meta.CompletedAt = time.Unix(1, 0)
	rows := threadRow(pageData{Item: a, RefIndex: refIndex([]worklist.WorkItem{b}), ConvEnabled: true}).Attachments()
	if len(rows) != 1 || rows[0].ReadOnly || rows[0].Item.ID != b.ID {
		t.Fatalf("attachments = %+v, want only the item on the radar", rows)
	}
}

// An item GitHub moved is found on the radar where it answered from, and attached as
// that item's own row, once.
func TestAttachmentsFindMovedItems(t *testing.T) {
	moved := worklist.WorkItem{ID: "github:new/r#37", Source: "github", Type: worklist.TypeIssue,
		GitHub: worklist.GitHubRef{Repo: "new/r", Number: 37, Title: "Moved"}}
	a := worklist.WorkItem{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1,
		BodyRefs: &worklist.RefList{Refs: []worklist.RefKey{{Repo: "old/r", Number: 12}, {Repo: "new/r", Number: 37}}},
		RefInfo: []worklist.RefSummary{{Repo: "old/r", Number: 12, Type: worklist.TypeIssue, Title: "Moved", State: "open",
			Resolved: &worklist.RefKey{Repo: "new/r", Number: 37}}}}}
	rows := newItemRow(a, refsPage(nil, refIndex([]worklist.WorkItem{a, moved}))).Attachments()
	if len(rows) != 1 || rows[0].ReadOnly || rows[0].Item.ID != moved.ID {
		t.Fatalf("attachments = %+v, want the moved item's own row once", rows)
	}
}

// A moved item named by both its old and its new address is settled as one item
// before it is shown, whichever is listed first: the latest conclusive check of
// either decides, so a deletion seen at the new address hides the old alias's
// details, and a new address with no details of its own leaves the alias's.
func TestAttachmentsSettleMovedAliasesInAnyOrder(t *testing.T) {
	old, dest := worklist.RefKey{Repo: "old/r", Number: 12}, worklist.RefKey{Repo: "new/r", Number: 37}
	alias := worklist.RefSummary{Repo: "old/r", Number: 12, Type: worklist.TypeIssue, Title: "Moved", State: "open",
		Resolved: &dest, CheckedAt: time.Unix(100, 0)}
	parent := func(info []worklist.RefSummary, refs ...worklist.RefKey) worklist.WorkItem {
		return worklist.WorkItem{ID: "github:o/r#1", Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: 1,
			BodyRefs: &worklist.RefList{Refs: refs}, RefInfo: info}}
	}
	gone := worklist.RefSummary{Repo: "new/r", Number: 37, Gone: true, CheckedAt: time.Unix(200, 0)}
	for _, refs := range [][]worklist.RefKey{{old, dest}, {dest, old}} {
		p := parent([]worklist.RefSummary{alias, gone}, refs...)
		if rows := newItemRow(p, refsPage(nil, refIndex([]worklist.WorkItem{p}))).Attachments(); len(rows) != 0 {
			t.Errorf("refs %v: attachments = %+v, want none (the new address was found gone later)", refs, rows)
		}
		p = parent([]worklist.RefSummary{alias}, refs...)
		rows := newItemRow(p, refsPage(nil, refIndex([]worklist.WorkItem{p}))).Attachments()
		if len(rows) != 1 || !rows[0].ReadOnly || rows[0].Item.ID != "github:new/r#37" {
			t.Errorf("refs %v: attachments = %+v, want the alias's details once", refs, rows)
		}
	}
}

func refParent(id string, n int, refs []worklist.RefKey, info ...worklist.RefSummary) worklist.WorkItem {
	return worklist.WorkItem{ID: id, Source: "github", GitHub: worklist.GitHubRef{Repo: "o/r", Number: n,
		BodyRefs: &worklist.RefList{Refs: refs}, RefInfo: info}}
}

// The latest conclusive check of an item counts wherever the item is named: a
// deletion one parent saw hides the details another parent holds, a deletion found
// at a transfer's destination hides the destination's cached details, and aliases
// are followed through every transfer to an item the owner hid.
func TestAttachmentsUseTheOwnersLatestCheck(t *testing.T) {
	old, dest := worklist.RefKey{Repo: "old/r", Number: 12}, worklist.RefKey{Repo: "new/r", Number: 37}
	t1, t2 := time.Unix(100, 0), time.Unix(200, 0)
	alias := worklist.RefSummary{Repo: "old/r", Number: 12, Type: worklist.TypeIssue, Title: "Moved", State: "open", Resolved: &dest, CheckedAt: t1}

	// Another parent saw the destination gone later.
	p1 := refParent("github:o/r#1", 1, []worklist.RefKey{old}, alias)
	p2 := refParent("github:o/r#2", 2, []worklist.RefKey{dest}, worklist.RefSummary{Repo: "new/r", Number: 37, Gone: true, CheckedAt: t2})
	if rows := newItemRow(p1, refsPage(nil, refIndex([]worklist.WorkItem{p1, p2}))).Attachments(); len(rows) != 0 {
		t.Errorf("another parent's later deletion: attachments = %+v, want none", rows)
	}

	// The old address redirected to a destination that answered 410; the parent's
	// cached details of the destination are older.
	p := refParent("github:o/r#1", 1, []worklist.RefKey{dest, old},
		worklist.RefSummary{Repo: "new/r", Number: 37, Type: worklist.TypeIssue, Title: "Deleted", State: "open", CheckedAt: t1},
		worklist.RefSummary{Repo: "old/r", Number: 12, Gone: true, Resolved: &dest, CheckedAt: t2})
	if rows := newItemRow(p, refsPage(nil, refIndex([]worklist.WorkItem{p}))).Attachments(); len(rows) != 0 {
		t.Errorf("gone at the destination: attachments = %+v, want none", rows)
	}

	// Two transfers: old -> new (this parent's check), new -> final (another's).
	final := worklist.RefKey{Repo: "final/r", Number: 5}
	hidden := worklist.WorkItem{ID: "github:final/r#5", Source: "github", GitHub: worklist.GitHubRef{Repo: "final/r", Number: 5, Title: "Final"}}
	hidden.Meta.HiddenAt = time.Unix(1, 0)
	p2 = refParent("github:o/r#2", 2, []worklist.RefKey{dest},
		worklist.RefSummary{Repo: "new/r", Number: 37, Type: worklist.TypeIssue, Title: "Moved again", State: "open", Resolved: &final, CheckedAt: t2})
	if rows := newItemRow(p1, refsPage(nil, refIndex([]worklist.WorkItem{p1, p2, hidden}))).Attachments(); len(rows) != 0 {
		t.Errorf("hidden final destination: attachments = %+v, want none", rows)
	}
	hidden.Meta.HiddenAt = time.Time{}
	rows := newItemRow(p1, refsPage(nil, refIndex([]worklist.WorkItem{p1, p2, hidden}))).Attachments()
	if len(rows) != 1 || rows[0].ReadOnly || rows[0].Item.ID != hidden.ID {
		t.Errorf("final destination on the radar: attachments = %+v, want its own row", rows)
	}
	// Not on the radar: the latest details, linked where the item is now.
	rows = newItemRow(p1, refsPage(nil, refIndex([]worklist.WorkItem{p1, p2}))).Attachments()
	if len(rows) != 1 || !rows[0].ReadOnly || rows[0].Item.ID != "github:final/r#5" || rows[0].Item.GitHub.Title != "Moved again" ||
		rows[0].Item.GitHub.URL != "https://github.com/final/r/issues/5" {
		t.Errorf("final destination off the radar: attachments = %+v", rows)
	}
}

// A parent naming both names of a repository renamed and renamed back shows the
// issue once, with its latest details, linked where it is now.
func TestAttachmentsSettleRenameCycle(t *testing.T) {
	a, b := worklist.RefKey{Repo: "a/r", Number: 5}, worklist.RefKey{Repo: "b/r", Number: 5}
	p := refParent("github:o/r#1", 1, []worklist.RefKey{b, a},
		worklist.RefSummary{Repo: "a/r", Number: 5, Type: worklist.TypeIssue, Title: "old", State: "open", Resolved: &b, CheckedAt: time.Unix(100, 0)},
		worklist.RefSummary{Repo: "b/r", Number: 5, Type: worklist.TypeIssue, Title: "new", State: "open", Resolved: &a, CheckedAt: time.Unix(200, 0)})
	rows := newItemRow(p, refsPage(nil, refIndex([]worklist.WorkItem{p}))).Attachments()
	if len(rows) != 1 || rows[0].Item.GitHub.Title != "new" || rows[0].Item.GitHub.Repo != "a/r" {
		t.Fatalf("attachments = %+v, want one row: a/r#5, titled new", rows)
	}
}

// A parent hidden while another confirmed the issue gone keeps its old details (enrich
// does not read hidden items), but they decide nothing while it is hidden, and
// unhiding supersedes them: once the other parent drops its link, the deleted title
// does not come back before a new check. A retired parent's details never decide
// what another parent shows.
func TestAttachmentsIgnoreUnsettledParents(t *testing.T) {
	x := worklist.RefKey{Repo: "ext/r", Number: 9}
	det := worklist.RefSummary{Repo: "ext/r", Number: 9, Type: worklist.TypeIssue, Title: "Deleted", State: "open", CheckedAt: time.Unix(100, 0)}
	hidden := refParent("github:o/r#1", 1, []worklist.RefKey{x}, det)
	hidden.Meta.HiddenAt = time.Unix(50, 0)
	gone := refParent("github:o/r#2", 2, []worklist.RefKey{x}, worklist.RefSummary{Repo: "ext/r", Number: 9, Gone: true, CheckedAt: time.Unix(200, 0)})
	gone.GitHub.BodyRefs, gone.GitHub.RefInfo = &worklist.RefList{}, nil // its link removed
	worklist.UnhideItem(&hidden)
	if rows := newItemRow(hidden, refsPage(nil, refIndex([]worklist.WorkItem{hidden, gone}))).Attachments(); len(rows) != 0 {
		t.Fatalf("unhidden parent: attachments = %+v, want none before a new check", rows)
	}

	sup := refParent("github:o/r#3", 3, []worklist.RefKey{x}, det.Supersede(time.Unix(200, 0)))
	retired := refParent("github:o/r#4", 4, []worklist.RefKey{x}, worklist.RefSummary{Repo: "ext/r", Number: 9, Type: worklist.TypeIssue, Title: "Deleted", State: "open", CheckedAt: time.Unix(150, 0)})
	retired.Meta.CompletedAt = time.Unix(160, 0)
	if rows := newItemRow(sup, refsPage(nil, refIndex([]worklist.WorkItem{sup, retired}))).Attachments(); len(rows) != 0 {
		t.Fatalf("a retired parent's details: attachments = %+v, want none", rows)
	}
}

// Two parents share one lookup of an issue; unhiding one asks it to check again,
// which is no evidence against the other's details: they still show under both.
func TestAttachmentsUnhideIsNoEvidence(t *testing.T) {
	x := worklist.RefKey{Repo: "ext/r", Number: 9}
	det := worklist.RefSummary{Repo: "ext/r", Number: 9, Type: worklist.TypeIssue, Title: "Live", State: "open", CheckedAt: time.Unix(100, 0)}
	p1 := refParent("github:o/r#1", 1, []worklist.RefKey{x}, det)
	p1.Meta.HiddenAt = time.Unix(50, 0)
	p2 := refParent("github:o/r#2", 2, []worklist.RefKey{x}, det)
	worklist.UnhideItem(&p1)
	view := refIndex([]worklist.WorkItem{p1, p2})
	for _, p := range []worklist.WorkItem{p1, p2} {
		if rows := newItemRow(p, refsPage(nil, view)).Attachments(); len(rows) != 1 || rows[0].Item.GitHub.Title != "Live" {
			t.Fatalf("%s: attachments = %+v, want the live details", p.ID, rows)
		}
	}
}

// B once redirected to C, but a later lookup of A found GitHub answering from B: a
// parent naming A and B shows the issue once, at B, with the later details.
func TestAttachmentsServedDestination(t *testing.T) {
	a, b, c := worklist.RefKey{Repo: "a/r", Number: 5}, worklist.RefKey{Repo: "b/r", Number: 5}, worklist.RefKey{Repo: "c/r", Number: 5}
	p := refParent("github:o/r#1", 1, []worklist.RefKey{a, b},
		worklist.RefSummary{Repo: "b/r", Number: 5, Type: worklist.TypeIssue, Title: "obsolete", State: "open", Resolved: &c, CheckedAt: time.Unix(100, 0)},
		worklist.RefSummary{Repo: "a/r", Number: 5, Type: worklist.TypeIssue, Title: "current", State: "open", Resolved: &b, CheckedAt: time.Unix(200, 0)})
	rows := newItemRow(p, refsPage(nil, refIndex([]worklist.WorkItem{p}))).Attachments()
	if len(rows) != 1 || rows[0].Item.GitHub.Title != "current" || rows[0].Item.GitHub.Repo != "b/r" {
		t.Fatalf("attachments = %+v, want one row: b/r#5, titled current", rows)
	}
}

// refsPage is a radar page with Discuss and commenting on, offering checked back,
// whose references are refs.
func refsPage(checked map[string]comment.Target, refs *refView) pageData {
	return pageData{ConvEnabled: true, CommentConnected: true, CommentChecked: checked, RefIndex: refs}
}
