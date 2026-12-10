package worklist

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A run (an agent workload) reads the owner's items, works for seconds to minutes,
// and writes its results back. Anything the owner did in the meantime — a message
// posted, a turn hidden, conversations cleared — must survive that write. So a
// run's write-back is never applied as a whole item: the web tier merges it into
// the item as stored at write time, inside Store.Update, and these functions are
// the merge rules.
//
// A run OWNS what it derives from the source: the GitHub reference, type, signals,
// the scoring metadata, and whether the item is completed. The OWNER's state always
// comes from the stored item: the conversation thread (its messages and their hidden
// flags), the read cursor, the hidden-item flag, whether the owner added the item
// by hand (AddedAt), and when gofer first saw the item.
// A run adds to the thread only through AppendReply, and never changes the
// hidden-item flag. While an item is hidden, a write-back keeps only the run's
// GitHub fields, completion and labels: its signals and scoring are stripped
// (StripScoring), so a hidden item never carries a score (see hide.go).
//
// A pull request's CI summary (GitHubRef.CI) is kept like the model signals below:
// only enrich reads it, so a write-back that carries none keeps the stored one
// (KeepCI), and every other pass (refresh, retire, rank) sends none, never the copy
// it read. It is a GitHub field, so a hidden item keeps it (enrich skips hidden
// items, so it is the last one read). The user's review mark (GitHubRef.MyReview) is kept the same way
// (KeepReviewMark), applied only over the mark the run read; the two may still come
// apart (each lands alone), so the badge shows only while they name one head
// (WorkItem.ReviewState). A CI write made over a summary another run has since
// replaced with one for another head keeps the stored one, contested (SettleCI),
// and no badge shows beside a contested summary; only a write whose run read the
// contest clears it.
//
// An item's references (GitHubRef.BodyRefs, CommentRefs, RefInfo) are kept the same
// way (KeepReferences): only the refresh sends BodyRefs, only enrich the other two,
// and the details enrich sends are folded into the stored ones per reference.
//
// The model-derived signals are the exception to "the run owns its signals": a
// GitHub fetch cannot produce them, so a refresh sends none, and a scoring pass that
// failed for an item sends none either. A write-back that carries no model proposal
// (Signals.Proposed), research adjustment (Signals.Research) or turn reading
// (Signals.Turn) keeps the stored one; a write-back that carries one replaces it. A run that only re-derives the
// research adjustment writes it alone, through ApplyResearch, so it never carries the
// rest of an item it read before a refresh. Every workload pass sends only the
// model signal it derived (or none), so it never restores a stale copy it read.

// MergeRunItems returns the items a run's write-back should store, given the
// owner's current items. An item that exists keeps the owner's state from its
// stored copy and takes everything else from the run. A new item carries no owner
// state: a run cannot create a thread. A field the run read cut to size (Project)
// and returned unchanged takes its stored value again.
//
// The owner's state belongs to one GitHub item, not to its ID (identity.go). A
// write-back of another GitHub item than the stored one (SameGitHubItem) is the item
// at that path now, whenever either was created, unless it is a write about an item
// already archived from this ID (FindArchive): a run that read that item before it
// was replaced, or a search lagging the path. That write is dropped unless the run
// read the item directly at its path just now (GitHubRef.AtPath); neither a later
// update time (activity proves nothing about the path) nor an unchanged one (a
// repository moved back onto a path updates none of its items) decides it. Otherwise the
// stored item is archived, its conversation and hidden flag with it, under
// ArchivedID, retired, and the incoming one takes the ID: as new, or, when it is an
// archived item returning (read at its path, AtPath), with its own owner state moved back from
// its archive (thread, read cursor, hidden flag, creation time), the archive left
// empty, so one conversation is never in two places nor lost to a later archiving.
// A write marked Relocate (GitHubRef.Relocate: its repository renamed, and maybe
// back) takes its item's owner state the same way from the stored row under another
// ID that holds it, found by GitHub issue ID here, in the store's transaction, when
// the write's own row holds no conversation of that item; the row is left retired
// and empty, or, when another item is written at its ID in the same batch (the path
// reused), archived empty. Whether the owner added the item (AddedAt) is owner
// state too, and moves with the rest.
//
// Whether the owner added an item (AddedAt) is theirs, and the "added" reason is
// derived from it here, whatever the run sent (SyncAddedReason). Two rules guard it:
// a write that would retire an added item stands only if its run read the add now
// stored (StaleRetirement), so a refresh that read the item before the owner added
// it cannot take it off the radar; and a retired added item that a search finds
// open again resumes being tracked only within MaxAddedItems, otherwise it comes
// back as an ordinary item.
func MergeRunItems(current, incoming []WorkItem) []WorkItem {
	stored := make(map[string]WorkItem, len(current))
	openAdded := 0
	for _, it := range current {
		stored[it.ID] = it
		if it.IsAdded() && it.Meta.CompletedAt.IsZero() {
			openAdded++
		}
	}
	incoming = lastPerID(incoming)
	// A retirement of an open added item in this write-back frees its slot before any
	// reopening below claims one, whatever their order in the batch.
	for _, it := range incoming {
		if old, ok := stored[it.ID]; ok && old.IsAdded() && old.Meta.CompletedAt.IsZero() &&
			!it.Meta.CompletedAt.IsZero() && !StaleRetirement(it, old) {
			openAdded--
		}
	}
	out := make([]WorkItem, 0, len(incoming))
	// moves are the owner-state moves the batch's Relocate writes get, by destination
	// ID: the source is the stored row, under another ID, of the same GitHub issue ID
	// that holds its conversation (HoldsOwnerState: the full rows are here, threads
	// and archives included, so a source archived by an earlier write-back of the
	// same refresh is found too), a live row before an archive, then the newest; the
	// destination holds no conversation of that item. A write about an item archived
	// from its own ID, while another item holds it, is left to the archive rules
	// below, unless that archive is empty (its state moved on), when the state comes
	// from the row holding it. movedOut names the sources, each given up once;
	// written names every ID the batch writes (a dropped stale move writes none).
	moves := make(map[string]WorkItem)
	movedOut := make(map[string]bool)
	staleMove := make(map[string]bool) // destinations whose write is dropped
	for _, it := range incoming {
		if !it.GitHub.Relocate || it.GitHub.IssueID == 0 {
			continue
		}
		if dest, ok := stored[it.ID]; ok {
			if SameGitHubItem(it, dest) && HoldsOwnerState(dest) {
				continue // one conversation is never overwritten by another
			}
			if a, _, was := OwnerArchives(current, it); was && !SameGitHubItem(it, dest) && (!it.GitHub.AtPath || HoldsOwnerState(a)) {
				// A write about the item archived from this ID: dropped unless read at
				// its path (below), and then its archive gives the owner state back,
				// unless the archive is empty (its state moved on): the archive
				// confirms the identity, and the state comes from the row holding it.
				continue
			}
		}
		var src WorkItem
		found := false
		for _, r := range current {
			if r.ID == it.ID || r.GitHub.IssueID != it.GitHub.IssueID || movedOut[r.ID] || !HoldsOwnerState(r) {
				continue
			}
			live, srcLive := !strings.Contains(r.ID, "@"), !strings.Contains(src.ID, "@")
			if !found || live && !srcLive || live == srcLive && r.GitHub.UpdatedAt.After(src.GitHub.UpdatedAt) {
				src, found = r, true
			}
		}
		// A write the move would make a stale retirement (it retires the added item
		// without the add stored now) is dropped whole: it moves nothing, so the source
		// keeps its owner state, and writes nothing at its destination, which stays as
		// stored (absent, or another item's live row).
		switch {
		case found && StaleRetirement(it, src):
			staleMove[it.ID] = true
		case found:
			moves[it.ID], movedOut[src.ID] = src, true
		}
	}
	// Only the writes that land count as written: a dropped stale move leaves its
	// destination as stored, so a valid move out of that row still retires it.
	written := make(map[string]bool, len(incoming))
	for _, it := range incoming {
		if !staleMove[it.ID] {
			written[it.ID] = true
		}
	}
	for _, it := range incoming {
		if staleMove[it.ID] {
			continue
		}
		atPath := it.GitHub.AtPath
		it.GitHub.AtPath, it.GitHub.Relocate = false, false // write-only: never stored
		it.GitHub.DirectAt, it.GitHub.SeenAt = time.Time{}, time.Time{}
		old, ok := stored[it.ID]
		if movedOut[it.ID] {
			old = emptyArchive(old) // its owner state moved to another ID in this batch
		}
		if ok && !SameGitHubItem(it, old) {
			a, archives, was := OwnerArchives(current, it)
			if was && !atPath {
				continue // about the item archived from this ID, not read at its path now
			}
			out = append(out, archiveOver(current, old))
			ok = false
			if was {
				// That item, back at its path: its owner state comes home, gathered from
				// every archive of it, and the archives keep none of it.
				out = append(out, emptied(archives)...)
				a.ID = it.ID
				old, ok = a, true
			}
		}
		if src, move := moves[it.ID]; move && (!ok || !HoldsOwnerState(old)) {
			// The item at its new path: its owner state comes from the row that held
			// it under another, which keeps none of it, retired, unless another item
			// written at that ID in this batch takes the row (archived empty above).
			if !written[src.ID] {
				out = append(out, movedAway(src))
			}
			src.ID = it.ID
			old, ok = src, true
		}
		if !ok {
			it.Thread = nil
			it.ThreadReadAt = time.Time{}
			it.ThreadReadThrough = ""
			it.Meta.HiddenAt = time.Time{}
			it.AddedAt, it.AddedSeen = time.Time{}, time.Time{}
			SyncAddedReason(&it)
			it.Projected = nil
			read, readBase, readRev := carriedCIRead(&it)
			SettleCI(&it, WorkItem{}, read, readBase, readRev)
			KeepReviewMark(&it, WorkItem{}) // a mark made over one never stored is dropped
			KeepSubmittedReview(&it, WorkItem{})
			KeepReferences(&it, WorkItem{})
			out = append(out, it)
			continue
		}
		if StaleRetirement(it, old) {
			continue // the item stays as stored
		}
		restoreProjected(&it, old)
		// The owner's newest review seen submitted, the run's and the stored one
		// (which keeps the larger): submitted stays submitted, so each is evidence
		// whatever order the runs land in.
		sent := it.GitHub.SubmittedReview
		KeepSubmittedReview(&it, old)
		it.Thread = SettleSubmittedReceipts(SettleSubmittedReceipts(old.Thread, sent), it.GitHub.SubmittedReview)
		it.ThreadReadAt = old.ThreadReadAt
		it.ThreadReadThrough = old.ThreadReadThrough
		it.Meta.HiddenAt = old.Meta.HiddenAt
		it.AddedAt, it.AddedSeen = old.AddedAt, old.AddedSeen
		if it.IsAdded() && !old.Meta.CompletedAt.IsZero() && it.Meta.CompletedAt.IsZero() {
			// A retired added item reopened, found by a search: it is tracked again
			// only while the owner has room for another added item. Past the limit it
			// comes back as an ordinary item, unless it is another contributor's draft,
			// which the searches keep off the radar: that one stays retired, still
			// added, until a refresh finds room for it.
			switch {
			case openAdded < MaxAddedItems:
				openAdded++
			case it.othersDraft():
				it.Meta.CompletedAt = old.Meta.CompletedAt
			default:
				it.AddedAt, it.AddedSeen = time.Time{}, time.Time{}
			}
		}
		SyncAddedReason(&it)
		if !old.CreatedAt.IsZero() {
			it.CreatedAt = old.CreatedAt
		}
		KeepModelSignals(&it.Signals, old.Signals)
		read, readBase, readRev := carriedCIRead(&it)
		SettleCI(&it, old, read, readBase, readRev)
		KeepCI(&it, old)
		KeepReviewMark(&it, old)
		KeepReferences(&it, old)
		if !old.Meta.CompletedAt.IsZero() && it.OnRadar() {
			// Reopened: enrich did not settle its references' details while it was
			// retired, so none shows until enrich checks them again.
			SupersedeRefInfo(&it.GitHub)
		}
		if it.IsHidden() {
			StripScoring(&it) // GitHub fields, the CI summary among them, stay
		}
		if !it.Meta.CompletedAt.IsZero() {
			// A retired item awaits no refresh: none revisits it until it reopens, and
			// a retirement may echo the flag from the copy it read.
			it.Meta.AwaitingRefresh = false
		}
		out = append(out, it)
	}
	return out
}

// HoldsOwnerState reports whether a stored row holds a conversation or the owner's
// choices about it: a thread, a read cursor, a hidden flag, or the owner's add
// (AddedAt).
func HoldsOwnerState(it WorkItem) bool {
	return len(it.Thread) > 0 || it.ThreadReadThrough != "" || !it.ThreadReadAt.IsZero() || it.IsHidden() || it.IsAdded()
}

// movedAway returns the row src after its item moved to a new path and took its owner
// state: retired under its former ID (no refresh finds it there again), with no
// conversation or hidden flag of its own.
func movedAway(src WorkItem) WorkItem {
	src = emptyArchive(src)
	if src.Meta.CompletedAt.IsZero() {
		src.Meta.CompletedAt = time.Now().UTC()
	}
	src.Meta.AwaitingRefresh = false
	return src
}

// emptyArchive returns the archive a after its item returned to its path and took its
// owner state back: still retired, with no conversation, hidden flag or add of its own.
func emptyArchive(a WorkItem) WorkItem {
	a.Thread = nil
	a.ThreadReadAt = time.Time{}
	a.ThreadReadThrough = ""
	a.Meta.HiddenAt = time.Time{}
	a.AddedAt, a.AddedSeen = time.Time{}, time.Time{}
	SyncAddedReason(&a)
	return a
}

// emptied returns the archives that hold owner state, emptied (emptyArchive): their
// item took it home.
func emptied(archives []WorkItem) []WorkItem {
	var out []WorkItem
	for _, a := range archives {
		if HoldsOwnerState(a) {
			out = append(out, emptyArchive(a))
		}
	}
	return out
}

// archiveOver returns the stored item it archived (archive) under a key no other
// item's conversation holds, over whatever current already keeps there: its usual key
// (ArchivedID), or, when a row of current there is not positively the same item
// (KnownSameGitHubItem), that key with the first "~n" suffix that is free or holds
// that item. Rows stored before identities were recorded share a type-only key, and
// the archive found there may hold another item's conversation, which is never
// overwritten. A row of the same item at the key (an earlier archiving of it) has its
// owner state gathered in (OwnerStateOf), so archiving never overwrites a
// conversation kept there either; OwnerArchives finds every key.
func archiveOver(current []WorkItem, it WorkItem) WorkItem {
	a := archive(it)
	rows := make(map[string]WorkItem)
	for _, r := range current {
		if r.ID != it.ID {
			rows[r.ID] = r
		}
	}
	base := a.ID
	for n := 2; ; n++ {
		r, ok := rows[a.ID]
		switch {
		case !ok:
			return a
		case KnownSameGitHubItem(r, it):
			if HoldsOwnerState(r) {
				return OwnerStateOf(a, []WorkItem{r})
			}
			return a
		}
		a.ID = base + "~" + strconv.Itoa(n)
	}
}

// archive returns the stored item it, replaced at its ID by a later GitHub item, as it
// is kept: under ArchivedID, retired (no refresh finds it again), with everything
// else, its conversation included, as stored.
func archive(it WorkItem) WorkItem {
	it.ID = ArchivedID(it)
	if it.Meta.CompletedAt.IsZero() {
		it.Meta.CompletedAt = time.Now().UTC()
	}
	it.Meta.AwaitingRefresh = false
	return it
}

// lastPerID keeps, of several writes of one item, only the last, as the store would
// apply them, so each item's change is judged (and counted against MaxAddedItems)
// once. The writes kept stay in their order.
func lastPerID(items []WorkItem) []WorkItem {
	last := make(map[string]int, len(items))
	for i, it := range items {
		last[it.ID] = i
	}
	if len(last) == len(items) {
		return items
	}
	out := make([]WorkItem, 0, len(last))
	for i, it := range items {
		if last[it.ID] == i {
			out = append(out, it)
		}
	}
	return out
}

// othersDraft reports whether the item is a draft pull request the owner did not
// author, which the searches leave off the radar.
func (w WorkItem) othersDraft() bool {
	return w.Type == TypePullRequest && w.GitHub.Draft && !slices.Contains(w.Signals.Reasons, ReasonAuthor)
}

// KeepCI fills in a pull request's CI summary from the stored item when the
// write-back carries none. Only enrich reads CI; a refresh's search hits carry none,
// and copying the stored summary into the refresh would copy whatever the run read,
// which may be a projection (cut, and without its marker once copied). A summary the
// write-back carries wins.
func KeepCI(incoming *WorkItem, stored WorkItem) {
	if incoming.GitHub.CI == nil && incoming.Type == TypePullRequest {
		incoming.GitHub.CI = cloneCI(stored.GitHub.CI)
	}
}

// SettleCI decides a CI write against the summary stored now (before KeepCI), given
// the summary the write's run read: its commit (ciRead, the write's CIRead; nil when
// the write carries none, as only enrich sends one), base branch (readBase,
// CIReadBase) and contest revision (readRev, CIReadRev). Another run may have stored
// CI since that read, and arrival order is not observation order. A revision is the
// head commit and base branch together: a retarget is a change like a push.
//
// The stored summary is the one read (same revision and ContestRev): the write stands
// and clears any contest, since its run read the summary it replaces, contest
// included. CI stored since for the same revision as the write: the write stands, a
// newer reading of that revision, and a standing contest is kept. CI stored since for
// another revision: two runs read different ones and which is the later is unknown, so
// the stored summary is kept, never rolled back, and marked Contested under a new
// ContestRev, which only a write whose run read that revision clears, and beside
// which no review badge shows, since the stored head may be the older one. A write
// with no CIRead (from an older runtime) stands as sent but cannot touch the
// contest. Whatever the run sent as Contested or ContestRev is replaced: only this
// function sets them.
func SettleCI(incoming *WorkItem, stored WorkItem, ciRead *string, readBase string, readRev uint64) {
	ci := incoming.GitHub.CI
	if ci == nil {
		return
	}
	s := stored.GitHub.CI
	now, nowBase, rev, contested := "", "", uint64(0), false
	if s != nil {
		now, nowBase, rev, contested = s.SHA, s.Base, s.ContestRev, s.Contested
	}
	c := *ci
	c.Contested, c.ContestRev = contested, rev
	switch {
	case ciRead == nil:
		// stands as sent; the contest is the store's
	case strings.EqualFold(now, *ciRead) && nowBase == readBase && readRev == rev:
		c.Contested = false
	case strings.EqualFold(now, c.SHA) && nowBase == c.Base:
		// a newer reading of the stored revision; a contest stands
	case s != nil:
		c = *cloneCI(s)
		c.Contested, c.ContestRev = true, rev+1
	default:
		c.Contested, c.ContestRev = true, rev+1 // nothing stored to keep: the write's own, still in doubt
	}
	incoming.GitHub.CI = &c
}

// KeepModelSignals fills in the model-derived signals an incoming write-back does not
// carry — the model proposal, the research adjustment and the turn reading — from the
// stored signals. A value the write-back carries wins.
func KeepModelSignals(incoming *Signals, stored Signals) {
	if incoming.Proposed == nil {
		incoming.Proposed = stored.Proposed
	}
	if incoming.Research == nil {
		incoming.Research = stored.Research
	}
	if incoming.Turn == nil {
		incoming.Turn = stored.Turn
	}
}

// ErrUnstampedResearch is returned by ApplyResearch for an adjustment with no
// AppliedAt: without it a replayed write could not be told from a newer one.
var ErrUnstampedResearch = errors.New("worklist: research adjustment has no applied_at")

// ApplyResearch sets ownerID's item itemID's research adjustment, and nothing else,
// in one Store.Update. A research pass reads the item, asks the model for minutes,
// and writes back only what it derived: the GitHub fields, the other signals and
// the thread are left as stored now, so a refresh that landed meanwhile stands.
//
// An adjustment is dropped if the item is hidden (a hidden item carries no score),
// or if any turn it read (ResearchAdjustment.Turns) is no longer in the stored
// thread: the owner cleared the conversation, and research on the old one must not
// outlive it. Then AppliedAt orders adjustments: one older than
// the stored adjustment is dropped, so a resent write cannot undo a later result. It
// writes nothing, and returns no error, when the item is gone or the adjustment is
// dropped.
func ApplyResearch(ctx context.Context, store Store, ownerID, itemID string, adj ResearchAdjustment) error {
	if adj.AppliedAt.IsZero() {
		return ErrUnstampedResearch
	}
	return store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		for i := range current {
			if current[i].ID != itemID {
				continue
			}
			changed, err := SetResearch(&current[i], adj)
			if err != nil || !changed {
				return nil, err
			}
			return current[i : i+1], nil
		}
		return nil, nil // item gone
	})
}

// SetResearch sets item's research adjustment unless the item is hidden, a turn it
// read is gone from the thread, or the stored adjustment is newer (by AppliedAt), and
// reports whether it did. An adjustment with no AppliedAt is ErrUnstampedResearch.
func SetResearch(item *WorkItem, adj ResearchAdjustment) (bool, error) {
	if adj.AppliedAt.IsZero() {
		return false, ErrUnstampedResearch
	}
	if item.IsHidden() {
		return false, nil // a hidden item carries no score
	}
	if !turnsInThread(*item, adj.Turns) {
		return false, nil // read a conversation since cleared
	}
	if old := item.Signals.Research; old != nil && adj.AppliedAt.Before(old.AppliedAt) {
		return false, nil // a newer adjustment is already stored
	}
	item.Signals.Research = &adj
	return true, nil
}

// turnsInThread reports whether every key in turns names a turn in item's thread,
// hidden or not: hiding a turn keeps it in the conversation (Discuss refuses research
// that read one at read time, ResearchReflectsVisibleThread), while clearing the
// conversation removes it.
func turnsInThread(item WorkItem, turns []string) bool {
	if len(turns) == 0 {
		return true
	}
	have := make(map[string]bool, len(item.Thread))
	for i := range item.Thread {
		have[item.TurnKey(i)] = true
	}
	for _, k := range turns {
		if !have[k] {
			return false
		}
	}
	return true
}

// ErrEmptyReply is returned by AppendReply for a reply with no content.
var ErrEmptyReply = errors.New("worklist: reply has no content")

// AppendReply adds an agent's reply to item's thread, answering the user turn
// whose key (WorkItem.TurnKey) is replyTo, and records that link on the reply (Message.ReplyTo). It
// reports whether the thread changed:
//
//   - The reply is always a visible agent turn with no request kind, whatever it
//     claims, so a run cannot put words in the owner's mouth. It gets an ID if it has
//     none. It keeps a Notice only if it is one gofer knows (NoticeReconnect,
//     NoticePanelInputs). It never carries Reviews, which mark user turns only.
//   - If the answered turn is no longer in the thread (the owner cleared the
//     conversation), the reply is dropped.
//   - A reply already in the thread (same ID, or for a reply without one the same
//     time and model — a resent request) is not added twice.
//   - A user turn keeps at most one answer: once an answer to it is stored (see
//     replies), any later reply to it is dropped, answer or notice. The first answer
//     stored wins, so a retry is safe even when the first run finishes late or gofer
//     restarts between them. A system notice is not an answer (see noticed), so a
//     turn answered only by a notice still accepts its answer. A hidden answer still
//     counts: hiding does not reopen the turn.
//   - A reply to a turn Hide all hid (Message.HiddenByAll) is stored hidden as well,
//     at that turn's revision, so a late answer never reenters the conversation the
//     owner cleared. The owner can unhide it like any turn.
//
// The reply goes at the end of the thread, after any turns posted while the run
// worked; ReplyTo, not position, says which turn it answers.
func AppendReply(item *WorkItem, replyTo string, reply Message) (bool, error) {
	if reply.Content == "" {
		return false, ErrEmptyReply
	}
	reply.Role = RoleAgent
	reply.Kind = "" // request kinds mark user turns only
	reply.Reviews = nil
	reply.Hidden, reply.HiddenByAll = false, false
	reply.HiddenRev, reply.ReadRev, reply.ReadRevKnown = 0, 0, false // the web tier's revisions, never a run's
	reply.Omitted, reply.BasisNamed = false, false                   // a read's marks, never stored
	reply.Refused, reply.RefusedAttempt = false, ""                  // the web tier's record of a refusal, never a run's
	reply.Comment = nil                                              // the web tier's record of a posted comment, never a run's
	reply.Effort = ""                                                // a user turn's request, never a run's
	if !knownNotice(reply.Notice) {
		reply.Notice = "" // only notices gofer knows
	}
	if reply.Notice == "" {
		reply.Attempt = "" // only a notice names the attempt it ended
	}
	reply.ReplyTo = replyTo
	if validCommit(reply.Head) && validRef(reply.Base) {
		reply.Head = strings.ToLower(reply.Head)
		if !validDigest(reply.Diff) {
			reply.Diff = ""
		}
		reply.Diff = strings.ToLower(reply.Diff)
	} else {
		reply.Head, reply.Base, reply.Diff = "", "", ""
	}
	found := false // the answered turn is still in the thread
	for i, m := range item.Thread {
		if reply.ID != "" && m.ID == reply.ID {
			return false, nil // already recorded
		}
		if reply.ID == "" && m.Role == RoleAgent && m.At.Equal(reply.At) && m.Model == reply.Model {
			return false, nil // already recorded
		}
		if m.Role == RoleUser && item.TurnKey(i) == replyTo {
			found = true
		}
	}
	if !found {
		return false, nil
	}
	if _, done := item.replies()[replyTo]; done {
		return false, nil // the turn already has its answer
	}
	if i, _ := item.TurnIndex(replyTo); item.Thread[i].Hidden && item.Thread[i].HiddenByAll {
		// The owner cleared the conversation with Hide all while this run answered.
		reply.Hidden, reply.HiddenRev, reply.HiddenByAll = true, item.Thread[i].HiddenRev, true
	}
	// Only a draft-review request is answered with a draft, pinned to this item's
	// pull request, and a stored draft is always within its bounds, whatever the run
	// sent. A run never writes a receipt: that is the owner's confirmation.
	reply.DraftReceipt = nil
	if i, _ := item.TurnIndex(replyTo); item.IsDraftReviewRequest(i) && reply.Notice == "" {
		proposed := reply.Draft != nil && reply.Draft.Approve
		if reply.Draft = BoundDraft(reply.Draft); !reply.Draft.For(*item) {
			reply.Draft = nil
		}
		if reply.Draft != nil {
			reply.Draft.Edited = 0 // the owner's edits are the web tier's (EditDraft), never a run's
		}
		// An approval approves the revision the answer it rests on read: the one the
		// drafter named (Message.ApprovalBasis: a review no older than the latest
		// before the request, or a later Discuss answer that read the whole revision),
		// or with none named the latest review before the request (ApprovalBasis; an
		// answer landing after the request never counts), so it stands only on a
		// draft pinned to that head, base and diff; only if no turn before the request was hidden or unhidden since it was saved, so
		// the read the store can rebuild now is the one the run got (toggledSince:
		// the store keeps no copy of a read); and only if that read held that review
		// and every visible turn before the request (DraftBasis.Read). Each is judged
		// here whatever the run decided: a run from before these checks, or one that
		// ignored them, never approves past an owner's word it did not read. The
		// reply's text then says the approval was withheld, and why
		// (withholdApproval), and keeps the comments.
		if proposed {
			d := reply.Draft
			_, read, named := item.ApprovalBasis(reply.ApprovalBasis, i)
			switch {
			case d != nil && d.Approve && reply.ApprovalBasis != "" && !named:
				withholdApproval(&reply, NoApprovalUnnamed)
			case d == nil || !d.Approve || !named || !read.Covers(Revision{d.Commit, d.BaseRef, d.Diff}):
				withholdApproval(&reply, noApprovalStale)
			case item.toggledSince(i):
				withholdApproval(&reply, noApprovalToggled)
			case !item.readsReviewWhole(i):
				withholdApproval(&reply, NoApprovalUnread)
			}
		}
		// The named answer is kept whether or not the approval stood, but only as an
		// eligible answer, canonical: one that read another revision is how the thread
		// knows the reply asks for a review of the current revision (ReviewOutdated).
		if j, _, ok := item.ApprovalBasis(reply.ApprovalBasis, i); ok && reply.ApprovalBasis != "" {
			reply.ApprovalBasis = item.TurnKey(j)
		} else {
			reply.ApprovalBasis = ""
		}
	} else {
		reply.Draft, reply.ApprovalBasis = nil, ""
	}
	if reply.ID == "" {
		reply.ID = NewMessageID()
	}
	item.Thread = append(item.Thread, reply)
	return true, nil
}

// ApplyReply appends reply to ownerID's item itemID in one Store.Update (see
// AppendReply). It writes nothing, and returns no error, when the item or the
// answered turn is gone. The agent plane's reply handler and the in-process sink
// both use it.
func ApplyReply(ctx context.Context, store Store, ownerID, itemID, replyTo string, reply Message) error {
	_, err := applyReply(ctx, store, ownerID, itemID, replyTo, reply, false, time.Time{})
	return err
}

// applyReply is ApplyReply, chaining the review panel's synthesis when chain is set
// (ApplyReplyAndChain).
func applyReply(ctx context.Context, store Store, ownerID, itemID, replyTo string, reply Message, chain bool, at time.Time) (TurnRef, error) {
	var synth TurnRef
	err := store.Update(ctx, ownerID, func(current []WorkItem) ([]WorkItem, error) {
		synth = TurnRef{}
		target := replyTarget(current, itemID, replyTo)
		for i := range current {
			if current[i].ID != target {
				continue
			}
			changed, err := AppendReply(&current[i], replyTo, reply)
			if err != nil || !changed {
				return nil, err
			}
			// A reply that landed on an archive is kept, but chains no synthesis: its run
			// would read GitHub at a path another item took (IsArchivedID).
			if chain && !IsArchivedID(target) {
				if key, _ := ChainSynthesis(&current[i], replyTo, at); key != "" {
					synth = TurnRef{Item: target, Turn: key}
				}
			}
			return current[i : i+1], nil
		}
		return nil, nil // item gone
	})
	if err != nil {
		return TurnRef{}, err
	}
	return synth, nil
}

// replyTarget is the ID of the row a reply to turn replyTo, addressed to itemID,
// belongs on: itemID, unless its row does not hold that turn and the turn, named by
// its own ID, is in the thread of a row movedTurnCandidates names: the conversation
// moved there (MergeRunItems, Relocate) while the run that answers it was in flight.
// One conversation is in one place, and a reply is never attached to another item,
// whatever took the path since.
func replyTarget(current []WorkItem, itemID, replyTo string) string {
	for _, it := range current {
		if it.ID == itemID {
			if _, ok := it.TurnIndex(replyTo); ok {
				return itemID
			}
		}
	}
	if !movableTurn(replyTo) {
		return itemID
	}
	byID := make(map[string]WorkItem, len(current))
	for _, it := range current {
		byID[it.ID] = it
	}
	for _, id := range movedTurnCandidates(current, itemID) {
		if holdsTurnID(byID[id], replyTo) {
			return id
		}
	}
	return itemID
}

// movableTurn reports whether turn names a turn by its own ID, so it can be looked
// for in another row (never a legacy position key, which every thread repeats, nor
// the LatestUserTurn placeholder).
func movableTurn(turn string) bool {
	return turn != "" && turn != LatestUserTurn && !strings.HasPrefix(turn, "pos:")
}

// holdsTurnID reports whether it's thread holds a turn whose own ID is turn.
func holdsTurnID(it WorkItem, turn string) bool {
	for _, m := range it.Thread {
		if m.ID == turn {
			return true
		}
	}
	return false
}

// movedTurnCandidates names the rows a conversation addressed to itemID may have moved
// to: every other row recording a GitHub issue ID that itemID's row, or an item
// archived from it, records. rows need not carry threads.
func movedTurnCandidates(rows []WorkItem, itemID string) []string {
	issues := make(map[int64]bool)
	for _, it := range rows {
		if (it.ID == itemID || strings.HasPrefix(it.ID, itemID+"@")) && it.GitHub.IssueID != 0 {
			issues[it.GitHub.IssueID] = true
		}
	}
	var out []string
	for _, it := range rows {
		if it.ID != itemID && issues[it.GitHub.IssueID] {
			out = append(out, it.ID)
		}
	}
	return out
}

// carriedCIRead takes the write-only CIRead, CIReadBase and CIReadRev off a
// write-back, so they are never stored, and returns them when the write carries CI
// for them to describe (nil, "" and 0 otherwise).
func carriedCIRead(it *WorkItem) (*string, string, uint64) {
	read, base, rev := it.GitHub.CIRead, it.GitHub.CIReadBase, it.GitHub.CIReadRev
	it.GitHub.CIRead, it.GitHub.CIReadBase, it.GitHub.CIReadRev = nil, "", 0
	if it.GitHub.CI == nil {
		return nil, "", 0
	}
	return read, base, rev
}
