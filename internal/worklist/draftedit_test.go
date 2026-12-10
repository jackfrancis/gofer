package worklist

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// draftEditFixture is a store holding one pull request whose thread offers an
// approving draft with two comments and a summary.
func draftEditFixture(t *testing.T) (Store, *DraftReview) {
	t.Helper()
	store := NewMemoryStore()
	draft := pinned("Add a test.", DraftComment{Path: "a.go", Line: 3, Side: SideRight, Body: "Rename x."}, DraftComment{Path: "b.go", Line: 9, Side: SideLeft, Body: "Why?"})
	draft.Approve, draft.Diff = true, testDiff
	store.Seed("o", draftPR(
		Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: draft},
	))
	return store, draft
}

func storedDraft(t *testing.T, store Store) *DraftReview {
	t.Helper()
	it, ok, err := store.Get(context.Background(), "o", "github:o/r#1")
	if err != nil || !ok {
		t.Fatalf("get: %v %v", ok, err)
	}
	return it.Thread[1].Draft
}

// An edit replaces only the text: every anchor, the pin, the patch digests and the
// approval stay; the draft counts the edit and gets a new digest, which the thread
// then offers (and the old one no longer); and it is a draft today's rules store.
func TestEditDraftReplacesOnlyTheText(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	summary := "Please add a test.\r\nThanks."
	res, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Comments: map[int]string{1: "\r\n  \r\nWhy remove this line?", 7: "ignored", -1: "ignored"}, Summary: &summary})
	if err != nil || !res.Changed || res.Adjusted {
		t.Fatalf("edit: %+v %v", res, err)
	}
	got := storedDraft(t, store)
	if got.Digest() != res.Digest || res.Digest == draft.Digest() || got.Edited != 1 || !got.Current() {
		t.Fatalf("stored %+v, result %+v", got, res)
	}
	if got.Body != "Please add a test.\nThanks." || got.Comments[0] != draft.Comments[0] || got.Comments[1].Body != "Why remove this line?" ||
		got.Comments[1].Path != "b.go" || got.Comments[1].Line != 9 || got.Comments[1].Side != SideLeft {
		t.Errorf("stored text = %+v", got)
	}
	if got.Repo != draft.Repo || got.Number != draft.Number || got.Commit != draft.Commit || got.BaseRef != draft.BaseRef || !got.Approve || got.Diff != testDiff || len(got.Patches) != 2 {
		t.Errorf("an edit changed more than the text: %+v", got)
	}
	if _, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Summary: &summary}); !errors.Is(err, ErrDraftNotOffered) {
		t.Errorf("an edit from a page rendered before the last one was saved: %v", err)
	}
	it, _, _ := store.Get(ctx, "o", "github:o/r#1")
	if _, ok := it.OfferedDraft("a", res.Digest); !ok {
		t.Error("the edited draft is not the one offered")
	}
	// A second edit counts again; one that changes nothing writes nothing.
	again := "Why remove it?"
	res2, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", res.Digest, DraftEdit{Comments: map[int]string{1: again}})
	if err != nil || !res2.Changed || storedDraft(t, store).Edited != 2 {
		t.Fatalf("second edit: %+v %v", res2, err)
	}
	res3, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", res2.Digest, DraftEdit{Comments: map[int]string{1: "\r\n" + again}})
	if err != nil || res3.Changed || res3.Adjusted || res3.Digest != res2.Digest || storedDraft(t, store).Edited != 2 {
		t.Fatalf("an edit that changed nothing: %+v %v", res3, err)
	}
}

// Edited text is bounded as drafted text is: a command line is made inert (the
// approval commands come from the checkbox alone), text past its bound is cut, and
// the result says gofer changed what was typed. An emptied comment goes, with its
// patch digest; an edit leaving nothing to post is refused.
func TestEditDraftIsBoundedLikeADraft(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	summary := "Looks good.\n/lgtm\n/approve"
	res, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Comments: map[int]string{0: "", 1: strings.Repeat("y", MaxDraftCommentBytes+10)}, Summary: &summary})
	if err != nil || !res.Adjusted || !res.Changed {
		t.Fatalf("edit: %+v %v", res, err)
	}
	got := storedDraft(t, store)
	if got.Body != "Looks good.\n`/lgtm`\n`/approve`" || strings.HasSuffix(ReviewBody(got.Body, false), ApprovalCommands) {
		t.Errorf("summary = %q: a command line survived", got.Body)
	}
	if len(got.Comments) != 1 || got.Comments[0].Path != "b.go" || len(got.Comments[0].Body) > MaxDraftCommentBytes {
		t.Errorf("comments = %+v", got.Comments)
	}
	if _, ok := got.Patches["a.go"]; ok || len(got.Patches) != 1 {
		t.Errorf("patches = %v, want b.go's only", got.Patches)
	}

	// Nothing left: the approval alone still counts, so take that away too.
	store2, d2 := draftEditFixture(t)
	_ = store2.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) {
		cur[0].Thread[1].Draft.Approve, cur[0].Thread[1].Draft.Diff = false, ""
		d2 = cur[0].Thread[1].Draft
		return cur, nil
	})
	empty := " "
	if _, err := EditDraft(ctx, store2, "o", "github:o/r#1", "a", d2.Digest(), DraftEdit{Comments: map[int]string{0: "", 1: "\n"}, Summary: &empty}); !errors.Is(err, ErrDraftEditEmpty) {
		t.Fatalf("an edit leaving nothing: %v", err)
	}
	if storedDraft(t, store2).Digest() != d2.Digest() {
		t.Error("a refused edit was written")
	}
}

// A confirmed draft is what was sent: it cannot be edited. Nor can a draft the
// thread does not offer (an item off the radar included).
func TestEditDraftRefusesAConfirmedOrUnofferedDraft(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	s := "x"
	if _, _, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), "", "body", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Summary: &s}); !errors.Is(err, ErrDraftConfirmed) {
		t.Errorf("a confirmed draft: %v", err)
	}
	store, draft = draftEditFixture(t)
	if _, err := EditDraft(ctx, store, "o", "github:o/r#1", "d", draft.Digest(), DraftEdit{Summary: &s}); !errors.Is(err, ErrDraftNotOffered) {
		t.Errorf("another turn: %v", err)
	}
	_ = store.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) {
		cur[0].Meta.HiddenAt = time.Now()
		return cur, nil
	})
	if _, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Summary: &s}); !errors.Is(err, ErrDraftNotOffered) {
		t.Errorf("a hidden item: %v", err)
	}
}

// A run never claims the owner's edits.
func TestAppendReplyClearsEdited(t *testing.T) {
	item := draftPR(Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest})
	draft := pinned("x")
	draft.Edited = 3
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: "drafted", Draft: draft}); err != nil {
		t.Fatal(err)
	}
	if got := item.Thread[1].Draft; got == nil || got.Edited != 0 {
		t.Fatalf("draft = %+v", got)
	}
}

// Of two copies of one draft turn, the confirmed copy's draft is kept (its text is
// what was sent), else the more edited one.
func TestReconcileTurnKeepsTheEditedOrConfirmedDraft(t *testing.T) {
	drafted, edited := pinned("as drafted"), pinned("as edited")
	edited.Edited = 1
	turn := func(d *DraftReview, r *DraftReceipt) Message {
		return Message{ID: "a", Role: RoleAgent, Draft: d, DraftReceipt: r}
	}
	if got := reconcileTurn(turn(drafted, nil), turn(edited, nil)).Draft; got != edited {
		t.Errorf("kept %q, want the edited draft", got.Body)
	}
	if got := reconcileTurn(turn(edited, nil), turn(drafted, nil)).Draft; got != edited {
		t.Errorf("kept %q, want the edited draft", got.Body)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sent := &DraftReceipt{State: DraftCreated, Body: "as drafted", At: at}
	if got := reconcileTurn(turn(edited, nil), turn(drafted, sent)); got.Draft != drafted || got.DraftReceipt == nil {
		t.Errorf("kept %q (receipt %v), want the confirmed draft", got.Draft.Body, got.DraftReceipt)
	}
	if got := reconcileTurn(turn(drafted, sent), turn(edited, nil)); got.Draft != drafted {
		t.Errorf("kept %q, want the confirmed draft", got.Draft.Body)
	}
}

// An edit reports where each remaining comment came from, and whether the draft had
// a summary, so a selection can follow it.
func TestEditDraftReportsPositions(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	res, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Comments: map[int]string{0: " "}})
	if err != nil || len(res.Kept) != 1 || res.Kept[0] != 1 || !res.HadSummary {
		t.Fatalf("result %+v %v", res, err)
	}
	res, err = EditDraft(ctx, store, "o", "github:o/r#1", "a", res.Digest, DraftEdit{Comments: map[int]string{0: "Why remove it?"}})
	if err != nil || len(res.Kept) != 1 || res.Kept[0] != 0 {
		t.Fatalf("result %+v %v", res, err)
	}
}

// An edited draft is not redundant: drafting again is how a removed comment comes
// back.
func TestEditedDraftIsNotRedundant(t *testing.T) {
	item := draftPR(
		Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft", ReadRevKnown: true},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("x")},
	)
	if !item.RedraftRedundant() {
		t.Fatal("the fixture's draft is not redundant")
	}
	item.Thread[1].Draft.Edited = 1
	if item.RedraftRedundant() {
		t.Error("an edited draft counts as redundant")
	}
}

// Two copies whose receipts record different confirmations keep the draft of the
// confirmation kept: the later claim's.
func TestReconcileTurnKeepsTheDraftOfTheKeptConfirmation(t *testing.T) {
	early, late := pinned("first text"), pinned("edited, then confirmed again")
	late.Edited = 1
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r1 := &DraftReceipt{State: DraftCreated, Body: "first text", At: t1}
	r2 := &DraftReceipt{State: DraftCreated, Body: "edited, then confirmed again", At: t1.Add(time.Hour)}
	a := Message{ID: "a", Role: RoleAgent, Draft: early, DraftReceipt: r1}
	b := Message{ID: "a", Role: RoleAgent, Draft: late, DraftReceipt: r2}
	for _, got := range []Message{reconcileTurn(a, b), reconcileTurn(b, a)} {
		if got.Draft != late || got.DraftReceipt == nil || !got.DraftReceipt.At.Equal(r2.At) {
			t.Errorf("kept draft %q with receipt %+v", got.Draft.Body, got.DraftReceipt)
		}
	}
}

// An edit keeps the first line's indentation, which makes a Markdown code block, so
// gofer never sends prose for code without saying so; space around the text that
// means nothing in Markdown goes without counting as an adjustment.
func TestEditDraftKeepsIndentation(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	res, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Comments: map[int]string{0: "\r\n  \r\n    x := 1"}})
	if err != nil || !res.Changed || res.Adjusted {
		t.Fatalf("edit: %+v %v", res, err)
	}
	if got := storedDraft(t, store); got.Comments[0].Body != "    x := 1" || !got.Current() {
		t.Errorf("stored %q", got.Comments[0].Body)
	}
}

// An edit keeps the end of the text whole: a fence left open runs to the end, so its
// trailing blank lines and spaces can be data (an example's empty last records, a
// TSV example's empty final field), and gofer never drops them unseen.
func TestEditDraftKeepsTrailingSpace(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	res, err := EditDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Comments: map[int]string{0: "```tsv\r\na\tb\r\nc\t\r\n\r\n\r\n"}})
	if err != nil || !res.Changed || res.Adjusted {
		t.Fatalf("edit: %+v %v", res, err)
	}
	if got := storedDraft(t, store); got.Comments[0].Body != "```tsv\na\tb\nc\t\n\n\n" || !got.Current() {
		t.Errorf("stored %q", got.Comments[0].Body)
	}
	for in, want := range map[string]string{"": "", " \t\n ": "", "x": "x", "\n\n x \n": " x \n", "a \n\t\n": "a \n\t\n",
		// Blank as Markdown counts it: spaces and tabs alone. A nonbreaking space is
		// text, and keeps the indented line after it a paragraph.
		" \t\r\n\r\n\n    x": "    x", "\u00a0\n    x": "\u00a0\n    x", "\r  \ry": "y"} {
		if got := trimDraftText(in); got != want {
			t.Errorf("trimDraftText(%q) = %q, want %q", in, got, want)
		}
	}
}

// EditAndClaimDraft saves the edit and claims the draft as edited in one update: the
// claim sees the edited text, records the revision the page named (Form), and no
// read can find the edited draft unclaimed. A claim declining only saves the edit.
func TestEditAndClaimDraft(t *testing.T) {
	ctx := context.Background()
	store, draft := draftEditFixture(t)
	old := draft.Digest()
	var seen string
	at := time.Now().UTC()
	res, it, claimed, err := EditAndClaimDraft(ctx, store, "o", "github:o/r#1", "a", old, DraftEdit{Comments: map[int]string{0: "Rename x to count."}}, at, func(d *DraftReview, res EditResult) (string, bool) {
		seen = d.Comments[0].Body
		return "the body", true
	})
	if err != nil || !claimed || !res.Changed || seen != "Rename x to count." {
		t.Fatalf("res %+v, claimed %v, saw %q, err %v", res, claimed, seen, err)
	}
	stored, _, _ := store.Get(ctx, "o", "github:o/r#1")
	rec := stored.Thread[1].DraftReceipt
	if rec == nil || rec.State != DraftCreating || rec.Form != old || rec.Body != "the body" || !rec.At.Equal(at) ||
		stored.Thread[1].Draft.Digest() != res.Digest || it.Thread[1].DraftReceipt == nil {
		t.Fatalf("stored %+v, receipt %+v", stored.Thread[1].Draft, rec)
	}
	// Claimed: no more edits or claims.
	if _, _, _, err := EditAndClaimDraft(ctx, store, "o", "github:o/r#1", "a", res.Digest, DraftEdit{Comments: map[int]string{0: "later"}}, at, nil); !errors.Is(err, ErrDraftConfirmed) {
		t.Errorf("an edit of a claimed draft: %v", err)
	}

	store, draft = draftEditFixture(t)
	res, _, claimed, err = EditAndClaimDraft(ctx, store, "o", "github:o/r#1", "a", draft.Digest(), DraftEdit{Comments: map[int]string{0: "Fine.\n/lgtm"}}, at, func(*DraftReview, EditResult) (string, bool) { return "", false })
	stored, _, _ = store.Get(ctx, "o", "github:o/r#1")
	if err != nil || claimed || !res.Changed || !res.Adjusted || stored.Thread[1].DraftReceipt != nil || stored.Thread[1].Draft.Digest() != res.Digest {
		t.Errorf("a declined claim: res %+v, claimed %v, err %v, receipt %+v", res, claimed, err, stored.Thread[1].DraftReceipt)
	}
}
