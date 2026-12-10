package worklist

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

// testDiff is the digest of the whole diff a review read (github.DiffDigest).
var testDiff = PatchDigest("the whole diff")

// pinned is a draft pinned to o/r#1 at testCommit against main, with a patch
// digest for every commented file.
func pinned(body string, comments ...DraftComment) *DraftReview {
	d := &DraftReview{Repo: "o/r", Number: 1, Commit: testCommit, BaseRef: "main", Body: body, Comments: comments}
	for _, c := range comments {
		if d.Patches == nil {
			d.Patches = map[string]string{}
		}
		d.Patches[c.Path] = PatchDigest("patch of " + c.Path)
	}
	return d
}

// A stored draft is always within its bounds: invalid comments are dropped, text is
// cut, the comment count is capped, and a draft with an invalid pin or nothing left
// is no draft.
func TestBoundDraft(t *testing.T) {
	for name, d := range map[string]*DraftReview{
		"short commit": {Repo: "o/r", Number: 1, Commit: "main", BaseRef: "main", Body: "x"},
		"no repo":      {Number: 1, Commit: testCommit, BaseRef: "main", Body: "x"},
		"bad repo":     {Repo: "o/r/../x", Number: 1, Commit: testCommit, BaseRef: "main", Body: "x"},
		"no number":    {Repo: "o/r", Commit: testCommit, BaseRef: "main", Body: "x"},
		"no base":      {Repo: "o/r", Number: 1, Commit: testCommit, Body: "x"},
		"empty":        pinned(""),
	} {
		if BoundDraft(d) != nil {
			t.Errorf("%s: kept", name)
		}
	}
	d := pinned(strings.Repeat("b", MaxDraftBodyBytes+10),
		DraftComment{Path: "a.go", Line: 3, Body: "\n  \n    keep \n\n"},
		DraftComment{Path: "a.go", Line: 0, Body: "line zero"},
		DraftComment{Path: "/etc/passwd", Line: 1, Body: "absolute"},
		DraftComment{Path: "a\n.go", Line: 1, Body: "control"},
		DraftComment{Path: "a.go", Line: 1, Side: "middle", Body: "bad side"},
		DraftComment{Path: "a.go", Line: 1, Side: "left", Body: strings.Repeat("c", MaxDraftCommentBytes+1)},
		DraftComment{Path: "a.go", Line: 2, Body: "  "},
	)
	d.Commit = strings.ToUpper(testCommit)
	d = BoundDraft(d)
	if d == nil || d.Commit != testCommit || d.Repo != "o/r" || d.Number != 1 || d.BaseRef != "main" {
		t.Fatalf("draft = %+v", d)
	}
	if len(d.Body) > MaxDraftBodyBytes || len(d.Comments) != 2 {
		t.Fatalf("body %d bytes, %d comments: %+v", len(d.Body), len(d.Comments), d.Comments)
	}
	// Leading blank lines and trailing space go; the first line's indentation, which
	// makes a Markdown code block, stays.
	if c := d.Comments[0]; c.Body != "    keep" || c.Side != SideRight {
		t.Errorf("first comment = %+v", c)
	}
	if c := d.Comments[1]; c.Side != SideLeft || len(c.Body) > MaxDraftCommentBytes {
		t.Errorf("second comment: side %q, %d bytes", c.Side, len(c.Body))
	}
	// Digests are kept for commented files only, and a comment whose file has no
	// valid digest is dropped: it could not be checked before the review is created.
	if len(d.Patches) != 1 || d.Patches["a.go"] == "" {
		t.Errorf("patches = %v", d.Patches)
	}
	unchecked := pinned("", DraftComment{Path: "a.go", Line: 1, Body: "x"}, DraftComment{Path: "b.go", Line: 1, Body: "y"})
	unchecked.Patches["b.go"] = "not-a-digest"
	unchecked.Patches["c.go"] = PatchDigest("uncommented")
	if got := BoundDraft(unchecked); len(got.Comments) != 1 || got.Comments[0].Path != "a.go" || len(got.Patches) != 1 {
		t.Errorf("unchecked comment kept: %+v", got)
	}
	many := pinned("", DraftComment{Path: "a.go", Line: 1, Body: "x"})
	for i := range MaxDraftComments + 5 {
		many.Comments = append(many.Comments, DraftComment{Path: "a.go", Line: i + 2, Body: "x"})
	}
	if got := len(BoundDraft(many).Comments); got != MaxDraftComments {
		t.Errorf("kept %d comments, want %d", got, MaxDraftComments)
	}
}

func draftPR(thread ...Message) WorkItem {
	return WorkItem{ID: "github:o/r#1", Type: TypePullRequest, GitHub: GitHubRef{Repo: "o/r", Number: 1, State: "open"}, Thread: thread}
}

// Only a reply to a draft-review request keeps a draft, pinned to this item's pull
// request and bounded on the way in. A notice never carries one, and no run writes a
// receipt.
func TestAppendReplyDraftOnlyForDraftRequests(t *testing.T) {
	draft := pinned("", DraftComment{Path: "a.go", Line: 1, Body: "x"}, DraftComment{Path: "", Line: 1, Body: "dropped"})
	item := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest},
		Message{ID: "d2", Role: RoleUser, Content: "draft again", Kind: KindDraftReviewRequest},
		Message{ID: "d3", Role: RoleUser, Content: "draft elsewhere", Kind: KindDraftReviewRequest},
	)
	if _, err := AppendReply(&item, "q", Message{ID: "a1", Content: "a review", Draft: draft}); err != nil {
		t.Fatal(err)
	}
	if item.Thread[4].Draft != nil {
		t.Error("a reply to a review request kept a draft")
	}
	receipt := &DraftReceipt{State: DraftCreated, URL: "https://github.com/x"}
	if _, err := AppendReply(&item, "d", Message{ID: "a2", Content: "drafted", Draft: draft, DraftReceipt: receipt, HiddenRev: 99, ReadRev: 99, ReadRevKnown: true}); err != nil {
		t.Fatal(err)
	}
	if got := item.Thread[5]; got.Draft == nil || len(got.Draft.Comments) != 1 || got.DraftReceipt != nil || got.HiddenRev != 0 || got.ReadRev != 0 || got.ReadRevKnown {
		t.Fatalf("draft reply = %+v", got)
	}
	if _, err := AppendReply(&item, "d2", Message{ID: "a3", Content: "sign in", Notice: NoticeReconnect, Draft: draft}); err != nil {
		t.Fatal(err)
	}
	if item.Thread[6].Draft != nil {
		t.Error("a notice kept a draft")
	}
	other := pinned("", DraftComment{Path: "a.go", Line: 1, Body: "x"})
	other.Repo = "o/elsewhere"
	if _, err := AppendReply(&item, "d3", Message{ID: "a4", Content: "drafted", Draft: other}); err != nil {
		t.Fatal(err)
	}
	if item.Thread[7].Draft != nil {
		t.Error("a draft pinned to another pull request was kept")
	}
}

// The thread offers the newest request's draft only: a redraft that found nothing
// retires the one before it, a late reply to an older request never supersedes a
// newer result, and a hidden request or reply offers nothing.
func TestLatestDraft(t *testing.T) {
	d1 := Message{ID: "d1", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"}
	a1 := Message{ID: "a1", ReplyTo: "d1", Role: RoleAgent, Content: "drafted", Draft: pinned("x")}
	d2 := Message{ID: "d2", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"}
	a2 := Message{ID: "a2", ReplyTo: "d2", Role: RoleAgent, Content: "Nothing to draft."}
	if got := draftPR(d1, a1).LatestDraft(); got != 1 {
		t.Errorf("one draft: %d", got)
	}
	if got := draftPR(d1, a1, d2, a2).LatestDraft(); got != -1 {
		t.Errorf("an empty redraft left the old draft offered: %d", got)
	}
	if got := draftPR(d1, a1, d2).LatestDraft(); got != -1 {
		t.Errorf("a pending redraft left the old draft offered: %d", got)
	}
	a2late := Message{ID: "a2", ReplyTo: "d2", Role: RoleAgent, Content: "drafted", Draft: pinned("y")}
	if got := draftPR(d1, d2, a2late, a1).LatestDraft(); got != 2 {
		t.Errorf("a late reply to the older request superseded the newer draft: %d", got)
	}
	hidden := a1
	hidden.Hidden = true
	if got := draftPR(d1, hidden).LatestDraft(); got != -1 {
		t.Errorf("a hidden draft is offered: %d", got)
	}
	hiddenReq := d1
	hiddenReq.Hidden = true
	if got := draftPR(hiddenReq, a1).LatestDraft(); got != -1 {
		t.Errorf("a hidden request's draft is offered: %d", got)
	}
}

// Drafting again is redundant only while the drafter would read the conversation it
// read: any visible turn after the draft request but its own reply, a visibility
// change before it since the request, a receipt, or a retired draft opens drafting
// again; hidden turns after it, and toggles before the request, do not.
func TestRedraftRedundant(t *testing.T) {
	asked := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	q0 := Message{ID: "q0", Role: RoleUser, Content: "leave out the rename"}
	d1 := Message{ID: "d1", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft", At: asked, ReadRevKnown: true}
	a1 := Message{ID: "a1", ReplyTo: "d1", Role: RoleAgent, Content: "drafted", Draft: pinned("x")}
	if !draftPR(q0, d1, a1).RedraftRedundant() {
		t.Error("a thread ending with its draft is not redundant to redraft")
	}
	// A request saved before revisions were recorded says nothing about toggles of
	// its time: its draft never counts as redundant.
	unrecorded := d1
	unrecorded.ReadRevKnown = false
	if draftPR(q0, unrecorded, a1).RedraftRedundant() {
		t.Error("a draft whose request recorded no revision counts as redundant")
	}
	q := Message{ID: "q", Role: RoleUser, Content: "what about y?"}
	if draftPR(d1, a1, q).RedraftRedundant() {
		t.Error("a turn after the draft left redrafting redundant")
	}
	// A correction posted while the drafter worked, answered before the draft landed:
	// the draft is last, but it never read the correction.
	qa := Message{ID: "qa", ReplyTo: "q", Role: RoleAgent, Content: "noted"}
	if draftPR(d1, q, qa, a1).RedraftRedundant() {
		t.Error("a correction posted while drafting left redrafting redundant")
	}
	hiddenQ := q
	hiddenQ.Hidden = true
	if !draftPR(d1, a1, hiddenQ).RedraftRedundant() || !draftPR(d1, hiddenQ, a1).RedraftRedundant() {
		t.Error("a hidden turn after the request, which the drafter never reads, opened redrafting")
	}
	// Hiding or unhiding an earlier turn since the request was saved (a revision
	// above the request's) changes what the drafter would read; a toggle saved
	// before the request does not.
	toggled := q0
	toggled.HiddenRev = 3
	read := d1
	read.ReadRev = 2
	if draftPR(toggled, read, a1).RedraftRedundant() {
		t.Error("an earlier turn's visibility changed since the request, yet redrafting is redundant")
	}
	read.ReadRev = 3
	if !draftPR(toggled, read, a1).RedraftRedundant() {
		t.Error("a toggle saved before the request opened redrafting")
	}
	// A retry restamps the request's time but keeps its revision: the slow first
	// run's draft, landing last, is still judged by what it could have read.
	retried := draftPR(q0, d1, a1)
	retried.SetHidden(0, true)
	retried.Restamp(1, asked.Add(time.Hour))
	if retried.RedraftRedundant() {
		t.Error("a retry made a hide the first run never saw look older than the request")
	}
	confirmed := a1
	confirmed.DraftReceipt = &DraftReceipt{State: DraftCreated, At: time.Now()}
	if draftPR(d1, confirmed).RedraftRedundant() {
		t.Error("a confirmed draft left redrafting closed")
	}
	empty := Message{ID: "a1", ReplyTo: "d1", Role: RoleAgent, Content: "Nothing to draft."}
	if draftPR(d1, empty).RedraftRedundant() || draftPR(d1).RedraftRedundant() || draftPR().RedraftRedundant() {
		t.Error("no offered draft, yet redrafting is redundant")
	}
	other := draftPR(d1, a1)
	other.GitHub.Number = 2
	if other.RedraftRedundant() {
		t.Error("a draft pinned to another pull request left redrafting closed")
	}
	// A legacy reply (no ReplyTo) answers the request directly before it.
	legacy := a1
	legacy.ReplyTo = ""
	if !draftPR(q0, d1, legacy).RedraftRedundant() {
		t.Error("a legacy draft reply is not recognized as answering its request")
	}
}

// SetHidden gives each change of visibility, and only a change, the thread's next
// revision, whichever turn it changes.
func TestSetHiddenRevisions(t *testing.T) {
	it := draftPR(Message{ID: "q", Role: RoleUser, Content: "hi"}, Message{ID: "r", Role: RoleAgent, Content: "hello"})
	if it.SetHidden(0, false) || it.VisibilityRev() != 0 {
		t.Error("unhiding a visible turn changed it")
	}
	if !it.SetHidden(0, true) || !it.Thread[0].Hidden || it.Thread[0].HiddenRev != 1 {
		t.Errorf("hide: %+v", it.Thread[0])
	}
	if it.SetHidden(0, true) || it.Thread[0].HiddenRev != 1 {
		t.Error("hiding a hidden turn took a revision")
	}
	if !it.SetHidden(1, true) || it.Thread[1].HiddenRev != 2 || !it.SetHidden(0, false) || it.Thread[0].HiddenRev != 3 || it.VisibilityRev() != 3 {
		t.Errorf("revisions do not follow the order of changes: %+v", it.Thread)
	}
	if it.SetHidden(2, true) || it.SetHidden(-1, true) {
		t.Error("an out-of-range turn was changed")
	}
}

// A confirmation is claimed in the store before GitHub is asked: a replay gets the
// receipt back and writes nothing; a release lets the owner try again; a settle only
// lands on its own claim; and a draft whose item now names another pull request is
// not offered.
func TestClaimAndSettleDraft(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryStore()
	draft := pinned("x")
	store.Seed("o", draftPR(
		Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: draft},
	))
	digest := draft.Digest()
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", "stale", "", "", t1); !errors.Is(err, ErrDraftNotOffered) {
		t.Fatalf("a stale digest was claimed: %v", err)
	}
	it, prior, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", digest, "", "", t1)
	if err != nil || prior != nil || it.Thread[1].DraftReceipt == nil || it.Thread[1].DraftReceipt.State != DraftCreating {
		t.Fatalf("claim: %+v %v %v", it.Thread[1].DraftReceipt, prior, err)
	}
	// A replay while the claim stands writes nothing and gets it back.
	if _, prior, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", digest, "", "", t1.Add(time.Second)); err != nil || prior == nil || prior.State != DraftCreating {
		t.Fatalf("replay: %+v %v", prior, err)
	}
	// Someone else's settle (another claim time) changes nothing, and says so.
	if ok, err := SettleDraft(ctx, store, "o", "github:o/r#1", "a", t1.Add(time.Second), nil); ok || err != nil {
		t.Fatalf("another claim's settle: %v %v", ok, err)
	}
	// Release, then claim again.
	if ok, err := SettleDraft(ctx, store, "o", "github:o/r#1", "a", t1, nil); !ok || err != nil {
		t.Fatalf("release: %v %v", ok, err)
	}
	t2 := t1.Add(time.Minute)
	if _, prior, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", digest, "", "", t2); err != nil || prior != nil {
		t.Fatalf("reclaim after release: %+v %v", prior, err)
	}
	created := &DraftReceipt{State: DraftCreated, URL: "https://github.com/o/r/pull/1#pullrequestreview-1", At: t2}
	if ok, err := SettleDraft(ctx, store, "o", "github:o/r#1", "a", t2, created); !ok || err != nil {
		t.Fatalf("settle: %v %v", ok, err)
	}
	// Settled once: settling the same claim again finds nothing to write.
	if ok, err := SettleDraft(ctx, store, "o", "github:o/r#1", "a", t2, created); ok || err != nil {
		t.Fatalf("a second settle: %v %v", ok, err)
	}
	// Replayed after the review was submitted or discarded on GitHub: still the receipt.
	if _, prior, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", digest, "", "", t2.Add(time.Hour)); err != nil || prior == nil || prior.State != DraftCreated || prior.URL != created.URL {
		t.Fatalf("replay after creation: %+v %v", prior, err)
	}
	// The item now names another pull request: the draft is not offered.
	_ = store.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) {
		cur[0].GitHub.Number = 2
		cur[0].Thread[1].DraftReceipt = nil
		return cur, nil
	})
	if _, _, err := ClaimDraft(ctx, store, "o", "github:o/r#1", "a", digest, "", "", t2.Add(2*time.Hour)); !errors.Is(err, ErrDraftNotOffered) {
		t.Fatalf("a retargeted item's draft was claimed: %v", err)
	}
}

// A created review is submittable from its receipt only with a review ID in its link,
// a summary to send, and nothing recorded since; it approves only when the draft
// approves and the owner kept the commands. Recording what became of it lands only on
// that attempt's created receipt, once.
func TestDraftReceiptSubmission(t *testing.T) {
	link := "https://github.com/o/r/pull/1#pullrequestreview-77"
	r := &DraftReceipt{State: DraftCreated, URL: link, Body: "- Add a test.\n\n" + ApprovalCommands}
	if r.ReviewID() != 77 || !r.Submittable() {
		t.Fatalf("id %d, submittable %v", r.ReviewID(), r.Submittable())
	}
	for name, bad := range map[string]DraftReceipt{
		"unknown":   {State: DraftUnknown, URL: link, Body: "x"},
		"no link":   {State: DraftCreated, Body: "x"},
		"no id":     {State: DraftCreated, URL: "https://github.com/o/r/pull/1", Body: "x"},
		"odd id":    {State: DraftCreated, URL: "https://github.com/o/r/pull/1#pullrequestreview-007", Body: "x"},
		"no body":   {State: DraftCreated, URL: link, Body: "  "},
		"submitted": {State: DraftCreated, URL: link, Body: "x", Submitted: SubmittedElsewhere},
	} {
		if bad.Submittable() {
			t.Errorf("%s: submittable", name)
		}
	}
	approving := &DraftReview{Approve: true}
	if !r.SubmitsApproval(approving) || r.SubmitsApproval(&DraftReview{}) || (&DraftReceipt{Body: "- Add a test."}).SubmitsApproval(approving) {
		t.Error("an approval is submitted only for an approving draft whose commands were kept")
	}

	ctx := context.Background()
	store := NewMemoryStore()
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	created := *r
	created.At = t1
	store.Seed("o", draftPR(
		Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("x"), DraftReceipt: &created},
	))
	if _, err := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1, "bogus"); err == nil {
		t.Error("an unknown submission was accepted")
	}
	if ok, err := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1.Add(time.Second), SubmittedApproved); ok || err != nil {
		t.Errorf("another attempt's receipt was marked: %v %v", ok, err)
	}
	// Two tabs: the one GitHub refused records "elsewhere" first; the one GitHub
	// accepted then records what it did.
	if ok, err := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1, SubmittedElsewhere); !ok || err != nil {
		t.Fatalf("mark elsewhere: %v %v", ok, err)
	}
	if ok, _ := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1, SubmittedElsewhere); ok {
		t.Error("elsewhere was recorded twice")
	}
	if ok, err := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1, SubmittedApproved); !ok || err != nil {
		t.Fatalf("a confirmed submission did not replace elsewhere: %v %v", ok, err)
	}
	if ok, _ := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1, SubmittedElsewhere); ok {
		t.Error("a confirmed submission was replaced")
	}
	if ok, _ := MarkDraftSubmitted(ctx, store, "o", "github:o/r#1", "a", t1, SubmittedCommented); ok {
		t.Error("a confirmed submission was replaced by another")
	}
	it, _, _ := store.Get(ctx, "o", "github:o/r#1")
	if rec := it.Thread[1].DraftReceipt; rec.Submitted != SubmittedApproved || rec.Body != created.Body || rec.URL != link || rec.Submittable() {
		t.Errorf("stored receipt %+v", rec)
	}
}

// A run never reads a stored draft or receipt back: the window and the full-list
// read carry the reply's content only, and the store's copy is untouched.
func TestRunReadsLeaveDraftsOut(t *testing.T) {
	item := draftPR(
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, At: time.Now()},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("b"), DraftReceipt: &DraftReceipt{State: DraftCreated}, At: time.Now()},
		Message{ID: "h", ReplyTo: "d", Role: RoleAgent, Content: "old", Hidden: true, Draft: pinned("c"), At: time.Now()},
	)
	for _, turn := range []string{"", "d"} {
		for _, m := range ThreadWindow(item, turn, MaxItemBytes).Thread {
			if m.Draft != nil || m.DraftReceipt != nil {
				t.Errorf("turn %q: the window carries a draft", turn)
			}
		}
	}
	for _, m := range RedactDrafts([]WorkItem{item})[0].Thread {
		if m.Draft != nil || m.DraftReceipt != nil {
			t.Error("the redacted list carries a draft")
		}
	}
	if item.Thread[1].Draft == nil || item.Thread[1].DraftReceipt == nil || item.Thread[2].Draft == nil {
		t.Error("a run read changed the stored item")
	}
}

// The digest follows the draft's content and its pin, so the thread page's
// confirmation can tell the draft it showed from another.
func TestDraftDigest(t *testing.T) {
	a, b := pinned("b"), pinned("c")
	moved := pinned("b")
	moved.Number = 2
	if a.Digest() == b.Digest() || a.Digest() == moved.Digest() || a.Digest() != pinned("b").Digest() {
		t.Error("digest does not follow content and pin")
	}
	var nilDraft *DraftReview
	if nilDraft.Digest() != "" || !nilDraft.Empty() {
		t.Error("a nil draft has a digest or content")
	}
}

// An approving draft with nothing else is still a draft: its approval is kept apart
// from the summary, so the summary's bound never cuts it, and the review body puts
// the commands after the summary, each on a line of its own.
func TestApprovingDraft(t *testing.T) {
	d := pinned("")
	d.Approve, d.Diff = true, testDiff
	got := BoundDraft(d)
	if got == nil || !got.Approve || got.Body != "" || len(got.Comments) != 0 {
		t.Fatalf("approval-only draft = %+v", got)
	}
	long := pinned(strings.Repeat("b", MaxDraftBodyBytes+10))
	long.Approve, long.Diff = true, testDiff
	if got := BoundDraft(long); !got.Approve || len(got.Body) > MaxDraftBodyBytes {
		t.Fatalf("long approving draft: approve %v, body %d bytes", got.Approve, len(got.Body))
	}
	if d.Digest() == pinned("").Digest() {
		t.Error("the approval is not covered by the digest")
	}
	for _, tc := range []struct {
		summary string
		approve bool
		want    string
	}{
		{"", false, ""},
		{"- Add a test.", false, "- Add a test."},
		{"", true, "/lgtm\n/approve"},
		{"- Add a test.", true, "- Add a test.\n\n/lgtm\n/approve"},
	} {
		if got := ReviewBody(tc.summary, tc.approve); got != tc.want {
			t.Errorf("ReviewBody(%q, %v) = %q, want %q", tc.summary, tc.approve, got, tc.want)
		}
	}
}

// The store judges an approval by the latest review before the draft request, the
// one the draft's run read: a review that landed after the request neither makes
// nor unmakes it.
func TestAppendReplyApprovalJudgedByTheReviewBeforeTheRequest(t *testing.T) {
	const later = "fedcba9876543210fedcba9876543210fedcba98"
	item := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
		Message{ID: "q2", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: later, Base: "main", Diff: testDiff},
	)
	d := pinned("")
	d.Approve, d.Diff = true, testDiff
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: "approve", Draft: d, Omitted: true}); err != nil {
		t.Fatal(err)
	}
	m := item.Thread[len(item.Thread)-1]
	if m.Draft == nil || !m.Draft.Approve {
		t.Fatalf("approval of the review before the request = %+v", m.Draft)
	}
	if m.Omitted {
		t.Error("a read's Omitted mark was stored")
	}
}

// An approval rests on the latest review, or on a later Discuss answer that read the
// whole revision as a review reads it (head, base and diff digest): the owner asked
// "is this good to go?" and the answer assessed the revision. A Discuss answer that
// recorded no digest vouches for nothing and never displaces a review; a later
// review displaces a Discuss answer; and the store, the run's read and
// ReviewOutdated all judge by the same answer.
func TestApprovalRestsOnADiscussAnswerThatReadTheWholeRevision(t *testing.T) {
	const older = "fedcba9876543210fedcba9876543210fedcba98"
	approving := func() *DraftReview {
		d := pinned("")
		d.Approve, d.Diff = true, testDiff
		return d
	}
	cases := []struct {
		name   string
		thread []Message
		want   string // the head ReviewedRevision names
		keeps  bool   // the store keeps the approval of testCommit
	}{
		{"discussion only, whole revision", []Message{
			{ID: "q", Role: RoleUser, Content: "good to go?"},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main", Diff: testDiff},
		}, testCommit, true},
		{"discussion only, no digest", []Message{
			{ID: "q", Role: RoleUser, Content: "good to go?"},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main"},
		}, "", false},
		{"discussion after an older review", []Message{
			{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "changes needed", Head: older, Base: "main", Diff: testDiff},
			{ID: "q2", Role: RoleUser, Content: "good to go now?"},
			{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main", Diff: testDiff},
		}, testCommit, true},
		{"digestless discussion after a review", []Message{
			{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
			{ID: "q2", Role: RoleUser, Content: "anything else?"},
			{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "no", Head: older, Base: "main"},
		}, testCommit, true},
		{"review after a discussion", []Message{
			{ID: "q", Role: RoleUser, Content: "good to go?"},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main", Diff: testDiff},
			{ID: "q2", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: older, Base: "main", Diff: testDiff},
		}, older, false},
		{"hidden discussion", []Message{
			{ID: "q", Role: RoleUser, Content: "good to go?", Hidden: true},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main", Diff: testDiff},
		}, "", false},
		{"a draft's own revision is no basis", []Message{
			{ID: "q", Role: RoleUser, Content: "good to go?"},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main"},
			{ID: "d0", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
			{ID: "a0", ReplyTo: "d0", Role: RoleAgent, Content: "nothing", Head: testCommit, Base: "main", Diff: testDiff},
		}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			item := draftPR(tc.thread...)
			if got := item.ReviewedRevision().Head; got != tc.want {
				t.Errorf("ReviewedRevision = %q, want %q", got, tc.want)
			}
			item.Thread = append(item.Thread, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true})
			// The run's read names the same answer, with its revision.
			win := ThreadWindow(item, "d", MaxItemBytes)
			k, _ := win.TurnIndex("d")
			if b := win.DraftBasis(k); b.Review != (tc.want != "") || b.Revision.Head != tc.want || (tc.want != "" && !b.Read) {
				t.Errorf("DraftBasis = %+v", b)
			}
			// The drafter names the latest answer, as the run does when it recommends.
			basis := ""
			if j := item.approvalBasisBefore(len(item.Thread) - 1); j >= 0 {
				basis = item.TurnKey(j)
			}
			if _, err := AppendReply(&item, "d", Message{ID: "a", Content: "approve", Draft: approving(), Head: testCommit, Base: "main", Diff: testDiff, ApprovalBasis: basis}); err != nil {
				t.Fatal(err)
			}
			d := item.Thread[len(item.Thread)-1].Draft
			if kept := d != nil && d.Approve; kept != tc.keeps {
				t.Errorf("approval kept = %v, want %v (%+v)", kept, tc.keeps, d)
			}
			// The draft read testCommit: the basis is outdated exactly when it read
			// another revision.
			if got, want := item.ReviewOutdated(), tc.want != "" && tc.want != testCommit; got != want {
				t.Errorf("ReviewOutdated = %v, want %v", got, want)
			}
		})
	}
}

// The store holds an approval to the answer the run named as recommending it, not
// to whichever answer landed last: a review's LGTM of an older diff (a stacked
// dependency merged since, same head and base) followed by a Discuss answer about
// CI that read the new diff approves nothing when the review is named, or when
// nothing is named (the latest review then). A name that is no eligible answer (a
// question, a hidden answer, a review older than the latest) is refused as such.
func TestAppendReplyApprovalRestsOnTheNamedAnswer(t *testing.T) {
	oldDiff := PatchDigest("the diff before the dependency merged")
	build := func() WorkItem {
		return draftPR(
			Message{ID: "q0", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			Message{ID: "r0", ReplyTo: "q0", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
			Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: oldDiff},
			Message{ID: "ci", Role: RoleUser, Content: "Is CI green?"},
			Message{ID: "cia", ReplyTo: "ci", Role: RoleAgent, Content: "Yes.", Head: testCommit, Base: "main", Diff: testDiff},
			Message{ID: "x", Role: RoleUser, Content: "and this?"},
			Message{ID: "xa", ReplyTo: "x", Role: RoleAgent, Content: "fine", Head: testCommit, Base: "main", Diff: testDiff, Hidden: true},
			Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
		)
	}
	for basis, want := range map[string]string{
		"r":   "latest review did not read",
		"":    "latest review did not read",
		"r0":  "could not tie the approval",
		"ci":  "could not tie the approval",
		"xa":  "could not tie the approval",
		"cia": "",
	} {
		item := build()
		d := pinned("")
		d.Approve, d.Diff = true, testDiff
		if _, err := AppendReply(&item, "d", Message{ID: "a", Content: ApprovalLead, Draft: d, ApprovalBasis: basis}); err != nil {
			t.Fatal(err)
		}
		m := item.Thread[len(item.Thread)-1]
		switch {
		case want == "" && (m.Draft == nil || !m.Draft.Approve || m.ApprovalBasis != basis):
			t.Errorf("basis %q: approval withheld: %+v (basis %q)\n%s", basis, m.Draft, m.ApprovalBasis, m.Content)
		case want != "" && (m.Draft != nil || !strings.Contains(m.Content, want)):
			t.Errorf("basis %q: %+v (basis %q)\n%s", basis, m.Draft, m.ApprovalBasis, m.Content)
		case want != "" && m.ApprovalBasis != map[string]string{"r": "r"}[basis]:
			// A named eligible answer is kept even when stale; nothing else is.
			t.Errorf("basis %q: %+v (basis %q)\n%s", basis, m.Draft, m.ApprovalBasis, m.Content)
		}
	}
	// A basis on a reply that approves nothing, or to another turn, is not stored.
	item := build()
	item.Thread = append(item.Thread, Message{ID: "y", Role: RoleUser, Content: "one more?"})
	if _, err := AppendReply(&item, "y", Message{ID: "b", Content: "ok", ApprovalBasis: "cia"}); err != nil {
		t.Fatal(err)
	}
	if m := item.Thread[len(item.Thread)-1]; m.ID != "b" || m.ApprovalBasis != "" {
		t.Errorf("a basis was stored on a reply that approves nothing: %+v", m)
	}
}

// Two reviews that both approve the same diff: only the later may back an approval
// (an earlier review never outranks a later one), and the drafter is told so
// (ApprovalBases), so following the prompt never earns "No approval drafted". A
// Discuss answer after them that recorded the diff may too; one that recorded
// another diff, or none, may not.
func TestApprovalBasesAreTheEligibleAnswersOfTheDraftsDiff(t *testing.T) {
	item := draftPR(
		Message{ID: "q1", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r1", ReplyTo: "q1", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "q2", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "g", Role: RoleUser, Content: "good to go?"},
		Message{ID: "ga", ReplyTo: "g", Role: RoleAgent, Content: "yes", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "o", Role: RoleUser, Content: "and the old diff?"},
		Message{ID: "oa", ReplyTo: "o", Role: RoleAgent, Content: "fine", Head: testCommit, Base: "main", Diff: PatchDigest("another diff")},
		Message{ID: "n", Role: RoleUser, Content: "and CI?"},
		Message{ID: "na", ReplyTo: "n", Role: RoleAgent, Content: "green", Head: testCommit, Base: "main"},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
	)
	got := item.ApprovalBases(len(item.Thread)-1, Revision{testCommit, "main", testDiff})
	if len(got) != 2 || !got["r2"] || !got["ga"] {
		t.Errorf("ApprovalBases = %v, want r2 and ga", got)
	}
}

// The draft's reply keeps the answer its drafter named when that answer read another
// revision, and the thread offers the review of the current revision the reply asks
// for, even when a later answer about something else (CI) read the current diff. A
// reply naming the current answer, or naming none, offers nothing.
func TestReviewOutdatedFollowsTheNamedRecommendation(t *testing.T) {
	oldDiff := PatchDigest("the diff before the dependency merged")
	build := func(named string) WorkItem {
		return draftPR(
			Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: oldDiff},
			Message{ID: "ci", Role: RoleUser, Content: "Is CI green?"},
			Message{ID: "cia", ReplyTo: "ci", Role: RoleAgent, Content: "Yes.", Head: testCommit, Base: "main", Diff: testDiff},
			Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
			Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "No approval drafted.", Head: testCommit, Base: "main", Diff: testDiff, ApprovalBasis: named},
		)
	}
	for named, want := range map[string]bool{"r": true, "cia": false, "": false} {
		if got := build(named).ReviewOutdated(); got != want {
			t.Errorf("named %q: ReviewOutdated = %v, want %v", named, got, want)
		}
	}
}

// A recommendation the drafter named is resolved as the store resolves it now: once
// the owner hides it, it says nothing, and the draft is judged against the latest
// assessment still visible, here a review of an older diff, so the thread offers a
// review of the current revision.
func TestReviewOutdatedIgnoresAHiddenRecommendation(t *testing.T) {
	item := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: PatchDigest("an older diff")},
		Message{ID: "g", Role: RoleUser, Content: "good to go?"},
		Message{ID: "ga", ReplyTo: "g", Role: RoleAgent, Content: "Yes.", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "Drafted.", Head: testCommit, Base: "main", Diff: testDiff, ApprovalBasis: "ga"},
	)
	if item.ReviewOutdated() {
		t.Fatal("fixture: the named recommendation read the current diff")
	}
	item.SetHidden(3, true)
	if !item.ReviewOutdated() {
		t.Error("a hidden recommendation still vouches for the current revision")
	}
}

// A draft that declines to approve still keeps the recommendation its drafter named
// when that read an older revision: the reply explains the decline, and the thread
// offers the review of the current revision it asks for.
func TestAppendReplyKeepsTheRecommendationOfADecline(t *testing.T) {
	item := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: PatchDigest("an older diff")},
		Message{ID: "ci", Role: RoleUser, Content: "Is CI green?"},
		Message{ID: "cia", ReplyTo: "ci", Role: RoleAgent, Content: "Yes.", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
	)
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: "Nothing to draft.", Head: testCommit, Base: "main", Diff: testDiff, ApprovalBasis: "r"}); err != nil {
		t.Fatal(err)
	}
	if got := item.Thread[len(item.Thread)-1].ApprovalBasis; got != "r" {
		t.Errorf("ApprovalBasis = %q, want the declined recommendation r", got)
	}
	if !item.ReviewOutdated() {
		t.Error("the thread does not offer a review of the current revision")
	}
}

// Marking the citable answers is one pass over the thread: doubling a long
// conversation roughly doubles the memory it allocates, never quadruples it.
func TestApprovalBasesIsLinear(t *testing.T) {
	allocs := func(pairs int) float64 {
		var th []Message
		for i := range pairs {
			id := strconv.Itoa(i)
			th = append(th,
				Message{ID: "q" + id, Role: RoleUser, Content: "?"},
				Message{ID: "a" + id, ReplyTo: "q" + id, Role: RoleAgent, Content: "!", Head: testCommit, Base: "main", Diff: testDiff})
		}
		item := draftPR(append(th, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest})...)
		rev := Revision{testCommit, "main", testDiff}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		item.ApprovalBases(len(item.Thread)-1, rev)
		runtime.ReadMemStats(&after)
		return float64(after.TotalAlloc - before.TotalAlloc)
	}
	small, large := allocs(512), allocs(1024)
	if large > 3*small {
		t.Errorf("allocated bytes grew from %.0f to %.0f when the thread doubled", small, large)
	}
}

// The store cannot rebuild a read made before a turn was hidden or unhidden: an
// approval whose request saw an earlier turn's visibility change since it was saved
// is withheld, even when the read the store would serve now fits (a run that missed
// a visible hold, then unrelated turns hidden while it worked). The reply's text
// says so, and the comments stand.
func TestAppendReplyWithholdsAnApprovalAfterAVisibilityChange(t *testing.T) {
	th := []Message{
		{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		{ID: "hold", Role: RoleUser, Content: "Do not approve yet."},
		{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
	}
	for i := range 24 { // about 4.8 MB since the review: more than a read holds
		th = append(th, Message{ID: "u" + strconv.Itoa(i), Role: RoleUser, Content: strings.Repeat("chat ", 40000)})
	}
	item := draftPR(append(th, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true})...)
	for i := range 24 { // hidden while the run worked: now the read fits
		item.SetHidden(3+i, true)
	}
	if !item.readsReviewWhole(len(item.Thread) - 1) {
		t.Fatal("fixture: the read should fit once the filler is hidden")
	}
	d := pinned("", DraftComment{Path: "a.go", Line: 1, Side: SideRight, Body: "nit"})
	d.Approve, d.Diff = true, testDiff
	text := "**Drafted 1 inline review comment** from the points this conversation agrees on." + ApprovalAlso + " Nothing is posted until you create the pending review below.\n\n1. `a.go` line 1:\n\n   nit\n" + ApprovalBlock
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: text, Draft: d}); err != nil {
		t.Fatal(err)
	}
	m := item.Thread[len(item.Thread)-1]
	if m.Draft == nil || m.Draft.Approve || len(m.Draft.Comments) != 1 {
		t.Fatalf("approval after a visibility change: %+v", m.Draft)
	}
	if strings.Contains(m.Content, ApprovalAlso) || strings.Contains(m.Content, ApprovalCommands) || !strings.Contains(m.Content, "hidden or unhidden after this draft was asked for") || !strings.Contains(m.Content, "   nit") {
		t.Errorf("the text does not match the stored draft:\n%s", m.Content)
	}
	if item.RedraftRedundant() {
		t.Error("drafting again is not offered")
	}
}

// When the approval was the whole draft, withholding it leaves no draft, and the
// text keeps no line about one: no pending review is offered, and none is described.
func TestWithheldApprovalOnlyDraftLeavesNoClaim(t *testing.T) {
	d := pinned("")
	d.Approve, d.Diff = true, testDiff
	reply := Message{Content: ApprovalLead + " of commit `0123`: this conversation agrees. Nothing is posted until you create the pending review below.\n\n**Left out — no consensus yet**\n\n- the rename\n" + ApprovalBlock, Draft: d}
	withholdApproval(&reply, NoApprovalUnread)
	if reply.Draft != nil || strings.Contains(reply.Content, ApprovalLead) || strings.Contains(reply.Content, "pending review") || strings.Contains(reply.Content, ApprovalCommands) {
		t.Errorf("withheld approval-only draft: %+v\n%s", reply.Draft, reply.Content)
	}
	if !strings.Contains(reply.Content, "- the rename") || !strings.HasSuffix(reply.Content, NoApprovalUnread) {
		t.Errorf("the rest of the text, or why, is gone:\n%s", reply.Content)
	}
}

// An answer since the review was asked for whose question the read left out is not
// shown to the drafter (Unpaired), so the read is no whole agreement, even though
// every turn since the review's request is in it: "the regression test fails, do
// not approve" answering a question asked before the review must not be filtered
// out of an approval.
// An owner's hold placed before a later review was asked for is not lifted by that
// review: a read that left the hold out (the thread is longer than a read) holds
// the review and everything since, yet approves nothing.
func TestAppendReplyApprovalKeepsAHoldBeforeTheReview(t *testing.T) {
	item := draftPR(
		Message{ID: "h", Role: RoleUser, Content: "Do not approve this PR until I explicitly lift this hold."},
		Message{ID: "ha", ReplyTo: "h", Role: RoleAgent, Content: "Understood."},
		Message{ID: "u", Role: RoleUser, Content: "What about the docs?"},
		Message{ID: "ua", ReplyTo: "u", Role: RoleAgent, Content: strings.Repeat("They are fine. ", 300000)}, // over a read alone
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
	)
	win := ThreadWindow(item, "d", MaxItemBytes)
	n := len(win.Thread)
	if win.Thread[0].ID != "q" || !win.Thread[0].Omitted || len(win.Unpaired(n-1)) != 0 {
		t.Fatalf("fixture: read %d turns, first %s", n, win.Thread[0].ID)
	}
	if b := win.DraftBasis(n - 1); !b.Review || b.Read {
		t.Errorf("a read that left out the owner's hold counts as whole: %+v", b)
	}
	d := pinned("")
	d.Approve, d.Diff = true, testDiff
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: ApprovalLead + " of commit `x`.\n", Draft: d}); err != nil {
		t.Fatal(err)
	}
	if m := item.Thread[len(item.Thread)-1]; m.Draft != nil || !strings.Contains(m.Content, "longer than gofer reads") {
		t.Errorf("approval kept past an owner's hold the read left out: %+v\n%s", m.Draft, m.Content)
	}
}

func TestAppendReplyApprovalNeedsEveryAnswerSinceTheReviewShown(t *testing.T) {
	item := draftPR(
		Message{ID: "u", Role: RoleUser, Content: strings.Repeat("Does the regression test pass? ", 140000)}, // over a read alone
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "g", ReplyTo: "u", Role: RoleAgent, Content: "The regression test fails. Do not approve until it passes."},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
	)
	win := ThreadWindow(item, "d", MaxItemBytes)
	n := len(win.Thread)
	if win.Thread[0].ID != "q" || !win.Thread[0].Omitted || !win.Unpaired(n - 1)[2] {
		t.Fatalf("fixture: read %d turns, first %s", n, win.Thread[0].ID)
	}
	if b := win.DraftBasis(n - 1); !b.Review || b.Read {
		t.Errorf("a read whose answer since the review is filtered out counts as whole: %+v", b)
	}
	d := pinned("")
	d.Approve, d.Diff = true, testDiff
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: ApprovalLead + " of commit `x`.\n", Draft: d}); err != nil {
		t.Fatal(err)
	}
	if m := item.Thread[len(item.Thread)-1]; m.Draft != nil || !strings.Contains(m.Content, "longer than gofer reads") {
		t.Errorf("approval kept past a filtered objection: %+v\n%s", m.Draft, m.Content)
	}
}

// A draft's read gives the thread the same share whatever the item's other fields
// weigh: a CI summary that shrinks once failed checks pass must not let the store's
// rebuilt read hold a turn the run's read did not.
func TestDraftReadIndependentOfMetadata(t *testing.T) {
	th := []Message{
		{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
	}
	for i := range 45 {
		th = append(th, Message{ID: "u" + strconv.Itoa(i), Role: RoleUser, Content: strings.Repeat("chat ", 20000)})
	}
	small := draftPR(append(th, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest})...)
	big := small
	big.GitHub.Title = strings.Repeat("t", 200<<10)
	ws, wb := ThreadWindow(small, "d", MaxItemBytes), ThreadWindow(big, "d", MaxItemBytes)
	if len(ws.Thread) >= len(small.Thread) {
		t.Fatal("fixture: the thread should not fit")
	}
	if len(ws.Thread) != len(wb.Thread) || ws.Thread[0].ID != wb.Thread[0].ID {
		t.Errorf("the read's turns depend on the item's other fields: %d (from %s) vs %d (from %s)", len(ws.Thread), ws.Thread[0].ID, len(wb.Thread), wb.Thread[0].ID)
	}
	if encodedSize(wb) > MaxItemBytes {
		t.Error("the read is over budget")
	}
}

// The store keeps an approval only if the run's read held the latest review and
// every visible turn since it was asked for, judged on the read it serves, whatever
// the run sent: a run that never checked (one from before the check) cannot approve
// past an owner's word it did not read, even one posted while the review stalled.
func TestAppendReplyApprovalNeedsTheWholeConversationSinceTheReview(t *testing.T) {
	build := func(filler int) WorkItem {
		th := []Message{
			{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			{ID: "hold", Role: RoleUser, Content: "Do not approve yet."},
			{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		}
		for i := range filler {
			th = append(th, Message{ID: "u" + strconv.Itoa(i), Role: RoleUser, Content: strings.Repeat("chat ", 40000)})
		}
		return draftPR(append(th, Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true})...)
	}
	approve := func(it *WorkItem) *DraftReview {
		d := pinned("")
		d.Approve, d.Diff = true, testDiff
		if _, err := AppendReply(it, "d", Message{ID: "a", Content: "approve", Draft: d}); err != nil {
			t.Fatal(err)
		}
		return it.Thread[len(it.Thread)-1].Draft
	}
	short := build(2)
	if d := approve(&short); d == nil || !d.Approve {
		t.Fatalf("approval on a whole read = %+v", d)
	}
	long := build(24) // about 4.8 MB since the review: more than a read holds
	if d := approve(&long); d != nil {
		t.Errorf("approval past an unread hold kept: %+v", d)
	}
}

// A draft asked for before the latest review landed is what is stale, even when its
// reply lands after that review: the thread offers drafting again, never a review
// of the revision that review already read.
func TestLateDraftDoesNotOutdateANewerReview(t *testing.T) {
	const pushed = "fedcba9876543210fedcba9876543210fedcba98"
	it := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
		Message{ID: "q2", Role: RoleUser, Content: "again", Kind: KindReviewRequest},
		Message{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: pushed, Base: "main", Diff: testDiff},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Head: testCommit, Base: "main", Diff: testDiff},
	)
	if it.ReviewOutdated() {
		t.Error("a late draft makes the newer review outdated")
	}
	if it.RedraftRedundant() {
		t.Error("a late draft is redundant to redraft")
	}
}

// The store keeps an approval only on a draft pinned to the commit the latest
// visible review read, whatever the run sent: a review of an earlier head, one that
// recorded none, or one the owner hid since does not approve this commit. A reply's
// head is kept only when it is a full commit id.
func TestAppendReplyApprovalNeedsTheReviewedHead(t *testing.T) {
	const older = "fedcba9876543210fedcba9876543210fedcba98"
	approving := func(comments ...DraftComment) *DraftReview {
		d := pinned("", comments...)
		d.Approve, d.Diff = true, testDiff
		return d
	}
	thread := func(reviewHead string) WorkItem {
		return draftPR(
			Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: reviewHead, Base: "main", Diff: testDiff},
			Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
		)
	}
	item := thread(testCommit)
	if _, err := AppendReply(&item, "d", Message{ID: "a", Content: "approve", Draft: approving()}); err != nil {
		t.Fatal(err)
	}
	if d := item.Thread[3].Draft; d == nil || !d.Approve {
		t.Fatalf("approval of the reviewed head = %+v", d)
	}
	for name, it := range map[string]WorkItem{"older head": thread(older), "no head": thread("")} {
		if _, err := AppendReply(&it, "d", Message{ID: "a", Content: "approve", Draft: approving()}); err != nil {
			t.Fatal(err)
		}
		if d := it.Thread[3].Draft; d != nil {
			t.Errorf("%s: approval-only draft kept: %+v", name, d)
		}
	}
	it := thread(older)
	if _, err := AppendReply(&it, "d", Message{ID: "a", Content: "approve", Draft: approving(DraftComment{Path: "a.go", Line: 1, Body: "nit"})}); err != nil {
		t.Fatal(err)
	}
	if d := it.Thread[3].Draft; d == nil || d.Approve || d.Diff != "" || len(d.Comments) != 1 || !d.Current() {
		t.Errorf("stale approval beside a comment: %+v (current %v)", d, d.Current())
	}
	// A newer review of another head, landing after the approved one, is the latest.
	it = draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "q2", Role: RoleUser, Content: IndependentReviewPrompt, Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: older, Base: "main", Diff: testDiff},
	)
	if got := it.ReviewedRevision().Head; got != older {
		t.Errorf("ReviewedRevision = %q, want the review that landed last", got)
	}
	it.Thread[3].Hidden = true
	if got := it.ReviewedRevision().Head; got != testCommit {
		t.Errorf("ReviewedRevision with the latest hidden = %q", got)
	}
	// Revisions are normalized or dropped, as a pair, on the way in.
	it = draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "q2", Role: RoleUser, Content: "again", Kind: KindReviewRequest},
		Message{ID: "q3", Role: RoleUser, Content: "and again", Kind: KindReviewRequest},
	)
	for key, m := range map[string]Message{
		"q":  {ID: "a", Content: "ok", Head: strings.ToUpper(testCommit), Base: "main"},
		"q2": {ID: "b", Content: "ok", Head: "main", Base: "main"},
		"q3": {ID: "c", Content: "ok", Head: testCommit},
	} {
		if _, err := AppendReply(&it, key, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range it.Thread[3:] {
		switch m.ID {
		case "a":
			if m.Head != testCommit || m.Base != "main" {
				t.Errorf("valid revision stored as %q %q", m.Head, m.Base)
			}
		default:
			if m.Head != "" || m.Base != "" {
				t.Errorf("reply %s kept an invalid revision %q %q", m.ID, m.Head, m.Base)
			}
		}
	}
}

// A retarget changes what would merge without moving the head: an approval of the
// head against the old base does not stand on a draft against the new one.
func TestAppendReplyApprovalNeedsTheReviewedBase(t *testing.T) {
	it := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest},
	)
	d := pinned("")
	d.Approve, d.BaseRef, d.Diff = true, "release", testDiff
	if _, err := AppendReply(&it, "d", Message{ID: "a", Content: "approve", Draft: d, Head: testCommit, Base: "release", Diff: testDiff}); err != nil {
		t.Fatal(err)
	}
	if it.Thread[3].Draft != nil {
		t.Fatalf("approval against a retargeted base kept: %+v", it.Thread[3].Draft)
	}
	// The draft reply recorded the revision it read, which the latest review did
	// not: the thread offers a review of the current revision until one lands.
	if !it.ReviewOutdated() {
		t.Error("ReviewOutdated = false after a retarget")
	}
	it.Thread = append(it.Thread,
		Message{ID: "q2", Role: RoleUser, Content: "again", Kind: KindReviewRequest},
		Message{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "release", Diff: testDiff},
	)
	if it.ReviewOutdated() {
		t.Error("ReviewOutdated = true after a review of the current revision")
	}
}

// A draft stored under older rules (here, before command lines were neutralized) is
// not offered or confirmable, and drafting again is not redundant; one stored under
// today's rules is.
func TestOutdatedDraftIsNotOffered(t *testing.T) {
	old := pinned("Ship it.\n/lgtm")
	if old.Current() {
		t.Fatal("a draft with a live command is current")
	}
	if !BoundDraft(old).Current() {
		t.Fatal("a bounded draft is not current")
	}
	thread := func(d *DraftReview) WorkItem {
		return draftPR(
			Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
			Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM"},
			Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest, ReadRevKnown: true},
			Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: d},
		)
	}
	it := thread(old)
	if _, ok := it.OfferedDraft("a", old.Digest()); ok {
		t.Error("an outdated draft is offered")
	}
	if it.RedraftRedundant() {
		t.Error("drafting again over an outdated draft counts as redundant")
	}
	cur := BoundDraft(old)
	it = thread(cur)
	if _, ok := it.OfferedDraft("a", cur.Digest()); !ok || !it.RedraftRedundant() {
		t.Error("a current draft is not offered, or a redraft over it is not redundant")
	}
}

// Model-written draft text never carries a live bot command: a line a bot would
// read as one (any command, approval or not) has its command wrapped in backticks,
// in the summary and in every comment, so the approval checkbox is the only source
// of /lgtm and /approve. Paths and ordinary prose are left alone.
func TestDraftTextCarriesNoCommands(t *testing.T) {
	for in, want := range map[string]string{
		"/lgtm":                          "`/lgtm`",
		"Looks good.\n/approve\nThanks!": "Looks good.\n`/approve`\nThanks!",
		"  /LGTM cancel":                 "  `/LGTM` cancel",
		"/hold\r\n/retest":               "`/hold`\n`/retest`",
		"/usr/bin/env is fine":           "/usr/bin/env is fine",
		"run `/lgtm` when ready":         "run `/lgtm` when ready",
		"- /approve once tests pass":     "- /approve once tests pass",
		"// a Go comment":                "// a Go comment",
		"ratio is a/b":                   "ratio is a/b",
	} {
		if got := NeutralizeCommands(in); got != want {
			t.Errorf("NeutralizeCommands(%q) = %q, want %q", in, got, want)
		}
	}
	// A suggestion is applied verbatim, so one holding a command line is never altered
	// and left applicable: it becomes plain code, with a note. One without stays as
	// written, and so does a plain block's ordinary code.
	for in, want := range map[string]string{
		"Ignore the build output:\n```suggestion\n/dist\nnode_modules/\n```": "Ignore the build output:\n```text\n`/dist`\nnode_modules/\n```\n" + SuggestionNote,
		"````Suggestion\n/approve\n````\nafter":                              "````text\n`/approve`\n````\n" + SuggestionNote + "\nafter",
		"```suggestion\nreturn nil\n```":                                     "```suggestion\nreturn nil\n```",
		"```go\nx := a / b\n```":                                             "```go\nx := a / b\n```",
		"```\n/hold\n```":                                                    "```\n`/hold`\n```",
		"```suggestion\n/approve":                                            "```text\n`/approve`\n" + SuggestionNote,
	} {
		got := NeutralizeCommands(in)
		if got != want {
			t.Errorf("NeutralizeCommands(%q) = %q, want %q", in, got, want)
		}
		if again := NeutralizeCommands(got); again != got {
			t.Errorf("NeutralizeCommands is not a fixed point on %q: %q", got, again)
		}
	}
	d := pinned("Ship it.\n/lgtm", DraftComment{Path: "a.go", Line: 1, Body: "nit\n/approve"})
	got := BoundDraft(d)
	if got.Body != "Ship it.\n`/lgtm`" || got.Comments[0].Body != "nit\n`/approve`" || got.Approve {
		t.Errorf("bounded draft = %+v", got)
	}
}

// Line endings are normalized before commands are looked for, so a bare CR (which a
// browser turns into LF before the copy button reads the text) can never hide a
// command from the check and reveal it in what is pasted.
func TestNeutralizeNormalizesLineEndings(t *testing.T) {
	for in, want := range map[string]string{
		"Looks good.\r/approve": "Looks good.\n`/approve`",
		"a\r\nb\rc":             "a\nb\nc",
		"Ship it.\r\n/lgtm\r\n": "Ship it.\n`/lgtm`\n",
	} {
		if got := NeutralizeCommands(in); got != want {
			t.Errorf("NeutralizeCommands(%q) = %q, want %q", in, got, want)
		}
	}
	d := pinned("Ship it.\r/lgtm")
	if got := BoundDraft(d); got.Body != "Ship it.\n`/lgtm`" {
		t.Errorf("stored body %q", got.Body)
	}
	if d.Current() {
		t.Error("a draft stored with a bare CR is current")
	}
}

// Suggestion blocks are found as Markdown parses them: one nested in a list, its
// fence indented past three spaces, is demoted (not altered and left applicable),
// with the note indented to stay in the list item.
func TestNeutralizeFindsSuggestionsInLists(t *testing.T) {
	in := "1. Ignore the build output:\n\n    ```suggestion\n    /dist\n    node_modules/\n    ```\n2. Next point."
	want := "1. Ignore the build output:\n\n    ```text\n    `/dist`\n    node_modules/\n    ```\n    " + SuggestionNote + "\n2. Next point."
	got := NeutralizeCommands(in)
	if got != want {
		t.Fatalf("NeutralizeCommands = %q\nwant %q", got, want)
	}
	if again := NeutralizeCommands(got); again != got {
		t.Errorf("not a fixed point: %q", again)
	}
	// A list-nested suggestion without a command line is left exactly as written.
	clean := "- Fix:\n\n    ```suggestion\n    return nil\n    ```"
	if got := NeutralizeCommands(clean); got != clean {
		t.Errorf("clean nested suggestion changed: %q", got)
	}
}

// An approval is of the whole diff the latest review read: a stacked pull request
// whose dependency merged into its base shows a new diff with the same head and base
// name, and an approval of the old diff does not stand on it. An approving draft
// with no diff to pin approves nothing.
func TestApprovalNeedsTheReviewedDiff(t *testing.T) {
	moved := PatchDigest("a diff with the dependency's files gone")
	it := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest},
	)
	if !it.Reviewed(Revision{testCommit, "main", testDiff}) || it.Reviewed(Revision{testCommit, "main", moved}) || it.Reviewed(Revision{testCommit, "main", ""}) {
		t.Fatal("Reviewed does not compare the diff")
	}
	d := pinned("")
	d.Approve, d.Diff = true, moved
	if _, err := AppendReply(&it, "d", Message{ID: "a", Content: "approve", Draft: d, Head: testCommit, Base: "main", Diff: moved}); err != nil {
		t.Fatal(err)
	}
	if it.Thread[3].Draft != nil {
		t.Errorf("approval of a moved diff kept: %+v", it.Thread[3].Draft)
	}
	if !it.ReviewOutdated() {
		t.Error("a moved diff does not make the review outdated")
	}
	nodiff := pinned("")
	nodiff.Approve = true
	if BoundDraft(nodiff) != nil {
		t.Error("an approving draft with no diff to pin was kept")
	}
	review := draftPR(Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest})
	if _, err := AppendReply(&review, "q", Message{ID: "a", Content: "ok", Head: testCommit, Base: "main", Diff: "not-a-digest"}); err != nil {
		t.Fatal(err)
	}
	if m := review.Thread[1]; m.Head != testCommit || m.Diff != "" {
		t.Errorf("invalid diff stored: %+v", m)
	}
}

// A review that landed after the draft is the newer reading: even if it read yet
// another revision (pushed again since the draft), the review is current and the
// draft is what is stale, so no further review is offered.
func TestNewerReviewIsNotOutdated(t *testing.T) {
	const b, c = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccccccccccc"
	it := draftPR(
		Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest},
		Message{ID: "r", ReplyTo: "q", Role: RoleAgent, Content: "LGTM", Head: testCommit, Base: "main", Diff: testDiff},
		Message{ID: "d", Role: RoleUser, Content: "draft", Kind: KindDraftReviewRequest},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "out of date", Head: b, Base: "main", Diff: testDiff},
	)
	if !it.ReviewOutdated() {
		t.Fatal("a review older than the draft, of another head, is not outdated")
	}
	it.Thread = append(it.Thread,
		Message{ID: "q2", Role: RoleUser, Content: "again", Kind: KindReviewRequest},
		Message{ID: "r2", ReplyTo: "q2", Role: RoleAgent, Content: "LGTM", Head: c, Base: "main", Diff: testDiff},
	)
	if it.ReviewOutdated() {
		t.Error("a review newer than the draft is outdated")
	}
}

// A refused current attempt is neither pending nor waiting to stall: it is retryable
// at once. A retry's new attempt is pending as usual.
func TestRefusedAttemptIsNotPending(t *testing.T) {
	now := time.Now()
	it := draftPR(Message{ID: "q", Role: RoleUser, Content: "review?", Kind: KindReviewRequest, At: now})
	if !it.ReplyPending(now, StaleAfter(5*time.Minute)) {
		t.Fatal("a fresh turn is not pending")
	}
	if !it.MarkRefused("q", "") || it.ReplyPending(now, StaleAfter(5*time.Minute)) || !it.ReplyStalled(now, StaleAfter(5*time.Minute)) || !it.Ended("q") {
		t.Fatal("a refused attempt is pending, or not retryable at once")
	}
	if it.MarkRefused("q", "") {
		t.Error("marking the same refusal again changed something")
	}
	it.Restamp(0, now)
	if !it.ReplyPending(now, StaleAfter(5*time.Minute)) || it.Ended("q") {
		t.Error("a retry's new attempt is covered by the earlier refusal")
	}
}

// A receipt is marked submitted elsewhere only by its own review's ID: another
// review (submitted while gofer created this one, or after the owner discarded it)
// changes nothing, nor does a receipt gofer submitted or never saw created. The
// thread given is never changed in place.
func TestSettleSubmittedReceipts(t *testing.T) {
	claimed := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	link := func(id string) string { return "https://github.com/o/r/pull/1#pullrequestreview-" + id }
	thread := []Message{
		{ID: "a", Role: RoleAgent, DraftReceipt: &DraftReceipt{State: DraftCreated, URL: link("77"), Body: "x", At: claimed}},
		{ID: "b", Role: RoleAgent, DraftReceipt: &DraftReceipt{State: DraftCreated, URL: link("78"), Body: "x", At: claimed, Submitted: SubmittedApproved}},
		{ID: "c", Role: RoleAgent, DraftReceipt: &DraftReceipt{State: DraftUnknown, Body: "x", At: claimed}},
		{ID: "d", Role: RoleUser, Content: "q"},
	}
	for name, tc := range map[string]struct {
		id   int64
		want [3]string
	}{
		"none":            {0, [3]string{"", SubmittedApproved, ""}},
		"another review":  {99, [3]string{"", SubmittedApproved, ""}},
		"this review":     {77, [3]string{SubmittedElsewhere, SubmittedApproved, ""}},
		"gofer submitted": {78, [3]string{"", SubmittedApproved, ""}},
	} {
		got := SettleSubmittedReceipts(thread, tc.id)
		for i, want := range tc.want {
			if got[i].DraftReceipt.Submitted != want {
				t.Errorf("%s: turn %d submitted %q, want %q", name, i, got[i].DraftReceipt.Submitted, want)
			}
		}
		if thread[0].DraftReceipt.Submitted != "" {
			t.Fatalf("%s: the thread given was changed", name)
		}
	}
}

// The merge records a review a run saw submitted on the receipt that created it,
// even when a later review's larger ID is stored already (each is evidence), keeps
// the larger ID whatever a run sends, and the receipt keeps what it learned after
// a later review and across hide and unhide.
func TestMergeRecordsASubmittedReceipt(t *testing.T) {
	claimed := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	receipt := &DraftReceipt{State: DraftCreated, URL: "https://github.com/o/r/pull/1#pullrequestreview-77", Body: "x", At: claimed}
	stored := draftPR(
		Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("x"), DraftReceipt: receipt},
	)
	run := func(id int64) WorkItem {
		w := draftPR()
		w.GitHub.SubmittedReview = id
		return w
	}
	submitted := func(items []WorkItem) string { return items[0].Thread[1].DraftReceipt.Submitted }

	// The race: another review, submitted while gofer created this one, is not it.
	if got := MergeRunItems([]WorkItem{stored}, []WorkItem{run(55)}); submitted(got) != "" || got[0].GitHub.SubmittedReview != 55 {
		t.Fatalf("another review: receipt %+v, stored %d", got[0].Thread[1].DraftReceipt, got[0].GitHub.SubmittedReview)
	}
	// A run that saw this review lands after one that saw a later review.
	later := stored
	later.GitHub.SubmittedReview = 99
	got := MergeRunItems([]WorkItem{later}, []WorkItem{run(77)})
	if submitted(got) != SubmittedElsewhere || got[0].GitHub.SubmittedReview != 99 {
		t.Fatalf("receipt %+v, stored %d", got[0].Thread[1].DraftReceipt, got[0].GitHub.SubmittedReview)
	}
	if stored.Thread[1].DraftReceipt.Submitted != "" {
		t.Fatal("the stored thread was changed in place")
	}
	// The stored ID alone settles a receipt (a write carrying none, an older copy).
	if got := MergeRunItems([]WorkItem{func() WorkItem { w := stored; w.GitHub.SubmittedReview = 77; return w }()}, []WorkItem{run(0)}); submitted(got) != SubmittedElsewhere || got[0].GitHub.SubmittedReview != 77 {
		t.Fatalf("stored evidence: receipt %+v, stored %d", got[0].Thread[1].DraftReceipt, got[0].GitHub.SubmittedReview)
	}
	it := got[0]
	HideItem(&it, claimed.Add(time.Hour))
	UnhideItem(&it)
	if it.Thread[1].DraftReceipt.Submitted != SubmittedElsewhere {
		t.Errorf("after hide and unhide: receipt %+v", it.Thread[1].DraftReceipt)
	}
}

// A receipt stored after the owner's submission was already seen (the refresh
// landed while gofer was still recording the creation) is stored as submitted.
func TestSettleDraftSeesAReviewAlreadySubmitted(t *testing.T) {
	ctx := context.Background()
	claimed := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	link := "https://github.com/o/r/pull/1#pullrequestreview-77"
	for name, tc := range map[string]struct {
		seen int64
		want string
	}{
		"seen submitted": {77, SubmittedElsewhere},
		"another review": {55, ""},
		"none seen":      {0, ""},
	} {
		store := NewMemoryStore()
		it := draftPR(
			Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"},
			Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("x"), DraftReceipt: &DraftReceipt{State: DraftCreating, Body: "x", At: claimed}},
		)
		it.GitHub.SubmittedReview = tc.seen
		store.Seed("o", it)
		ok, err := SettleDraft(ctx, store, "o", it.ID, "a", claimed, &DraftReceipt{State: DraftCreated, URL: link, Body: "x", At: claimed})
		if !ok || err != nil {
			t.Fatalf("%s: settle %v %v", name, ok, err)
		}
		got, _, _ := store.Get(ctx, "o", it.ID)
		if r := got.Thread[1].DraftReceipt; r.State != DraftCreated || r.Submitted != tc.want {
			t.Errorf("%s: receipt %+v, want submitted %q", name, r, tc.want)
		}
	}
}

// A receipt still being created keeps every submitted-review ID refreshes see
// meanwhile, so a later review's ID landing before creation is recorded cannot hide
// its own review's: SettleDraft matches the created review against them all, and
// the created receipt keeps none.
func TestSettleDraftSeesSubmissionsWhileCreating(t *testing.T) {
	ctx := context.Background()
	claimed := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	store := NewMemoryStore()
	it := draftPR(
		Message{ID: "d", Role: RoleUser, Kind: KindDraftReviewRequest, Content: "draft"},
		Message{ID: "a", ReplyTo: "d", Role: RoleAgent, Content: "drafted", Draft: pinned("x"), DraftReceipt: &DraftReceipt{State: DraftCreating, Body: "x", At: claimed}},
	)
	store.Seed("o", it)
	for _, id := range []int64{77, 99} { // two refreshes, while GitHub answers
		run := draftPR()
		run.GitHub.SubmittedReview = id
		if err := store.Update(ctx, "o", func(cur []WorkItem) ([]WorkItem, error) { return MergeRunItems(cur, []WorkItem{run}), nil }); err != nil {
			t.Fatal(err)
		}
	}
	mid, _, _ := store.Get(ctx, "o", it.ID)
	if r := mid.Thread[1].DraftReceipt; r.State != DraftCreating || !slices.Equal(r.Seen, []int64{77, 99}) || mid.GitHub.SubmittedReview != 99 {
		t.Fatalf("while creating: receipt %+v, item's ID %d", r, mid.GitHub.SubmittedReview)
	}
	ok, err := SettleDraft(ctx, store, "o", it.ID, "a", claimed, &DraftReceipt{State: DraftCreated, URL: "https://github.com/o/r/pull/1#pullrequestreview-77", Body: "x", At: claimed})
	if !ok || err != nil {
		t.Fatalf("settle %v %v", ok, err)
	}
	got, _, _ := store.Get(ctx, "o", it.ID)
	if r := got.Thread[1].DraftReceipt; r.State != DraftCreated || r.Submitted != SubmittedElsewhere || r.Seen != nil {
		t.Errorf("receipt %+v, want created, submitted elsewhere, nothing seen kept", r)
	}
}

// Seen is ascending, without repeats or zero, and keeps only the newest
// MaxSeenSubmitted IDs.
func TestAddSeen(t *testing.T) {
	if got := addSeen([]int64{5}, 3, 0, 5, 9); !slices.Equal(got, []int64{3, 5, 9}) {
		t.Errorf("addSeen = %v", got)
	}
	if addSeen(nil, 0) != nil {
		t.Error("nothing to keep is nil")
	}
	var many []int64
	for id := int64(1); id <= MaxSeenSubmitted+5; id++ {
		many = append(many, id)
	}
	if got := addSeen(nil, many...); len(got) != MaxSeenSubmitted || got[0] != 6 || got[len(got)-1] != MaxSeenSubmitted+5 {
		t.Errorf("capped: %v", got)
	}
}
