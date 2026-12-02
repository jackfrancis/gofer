package agent

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// maxRefLookups bounds the referenced items one enrich pass reads. References are
// display-only context, so they get a fixed share of the run rather than a cost that
// grows with every link in every body. Every attempt is recorded with its time
// (worklist.RefSummary.TriedAt), whatever came of it, a timeout included, and the
// references tried longest ago (never, first) go first, so successive passes rotate
// through them all, past any that are slow.
const maxRefLookups = 60

// refRead is what one lookup of a referenced item found: its details, that it cannot
// be shown (gone), or nothing (unread: a transient error or a timeout), and when the
// lookup returned (at), each its own time: a lookup that finishes early and one that
// waits on a slow server are two observations, ordered as they were made.
//
// A reference GitHub redirected to an issue that then answered 404 or 410 is gone
// at that destination (resolved, from github.RefGoneError): the Gone summary records
// it as Resolved, so the deletion counts against the destination wherever it is
// named. A failure at the address asked, before any redirect, names none.
type refRead struct {
	sum      worklist.RefSummary
	gone     bool
	unread   bool
	resolved *worklist.RefKey
	at       time.Time
}

// effectiveRefs is the item's references as this pass knows them: the body's as
// stored, and the comments' as the timeline read found them (cl, nil when not read),
// merged with the stored ones exactly as the store will merge them
// (worklist.MergeCommentRefs: joined, each once, capped, after a partial read), so no
// reference is looked up, or its details sent, that the store would drop.
func effectiveRefs(it worklist.WorkItem, cl *worklist.RefList) []worklist.RefKey {
	g := it.GitHub
	if cl != nil {
		g.CommentRefs = worklist.MergeCommentRefs(cl, g.CommentRefs)
	}
	return g.References()
}

// readRefInfo reads the details of the items' references that are not themselves on
// the radar (those are shown as their own rows), each once, at most maxRefLookups,
// those checked longest ago first, with whatever time the run has left before its
// reserve. It returns what each check found by reference key (worklist.RefIndexKey of
// its ID) and how many references it did not check. A lookup cut short by the run's
// own deadline is an attempt that read nothing (unread), so a slow reference goes
// to the back of the line; only a lookup never started records nothing.
//
// Only the first targets items' references are looked up; the rest only say which
// items are on the radar (a one-item refresh's view of the owner's radar).
func readRefInfo(ctx context.Context, gh *github.Client, token string, items []worklist.WorkItem, commentRefs []*worklist.RefList, targets int) (map[string]refRead, int) {
	onRadar := make(map[string]bool, len(items))
	for _, it := range items {
		if it.OnRadar() {
			onRadar[worklist.RefIndexKey(it.ID)] = true
		}
	}
	type candidate struct {
		ref     worklist.RefKey
		checked time.Time // the oldest attempt any item records; zero for never
	}
	var want []candidate
	at := map[string]int{}
	for i, it := range items[:targets] {
		if it.Source != "github" || !it.OnRadar() {
			continue
		}
		for _, r := range effectiveRefs(it, commentRefs[i]) {
			k := worklist.RefIndexKey(r.ID())
			if onRadar[k] {
				continue
			}
			var checked time.Time
			if s, ok := it.GitHub.RefSummaryFor(r); ok {
				checked = s.LastTried()
			}
			if j, ok := at[k]; ok {
				if checked.Before(want[j].checked) {
					want[j].checked = checked
				}
				continue
			}
			at[k] = len(want)
			want = append(want, candidate{r, checked})
		}
	}
	slices.SortStableFunc(want, func(a, b candidate) int { return a.checked.Compare(b.checked) })
	skipped := 0
	if len(want) > maxRefLookups {
		skipped = len(want) - maxRefLookups
		want = want[:maxRefLookups]
	}
	var (
		mu  sync.Mutex
		out = make(map[string]refRead, len(want))
		wg  sync.WaitGroup
		sem = make(chan struct{}, enrichConcurrency)
	)
	for i, c := range want {
		// Wait for a worker first, then judge the time left: a lookup that would start
		// past the reserve is not started, and so not recorded.
		sem <- struct{}{}
		if !hasBudget(ctx, enrichReserve) {
			<-sem
			skipped += len(want) - i
			break
		}
		wg.Add(1)
		go func(r worklist.RefKey) {
			defer wg.Done()
			defer func() { <-sem }()
			rctx, cancel := reserveContext(ctx, enrichReserve)
			sum, err := gh.RefSummary(rctx, token, r)
			at := time.Now().UTC() // this lookup's observation, not the batch's
			cancel()
			var (
				res refRead
				ge  *github.RefGoneError
			)
			switch {
			case errors.As(err, &ge):
				dest := ge.Resolved
				res = refRead{gone: true, resolved: &dest, at: at}
			case errors.Is(err, github.ErrRefGone):
				res = refRead{gone: true, at: at}
			case err != nil:
				// A transient error, or the run's deadline cut the lookup: an attempt
				// that read nothing. The stored details stand.
				res = refRead{unread: true, at: at}
			default:
				res = refRead{sum: boundSummary(sum), at: at}
			}
			mu.Lock()
			out[worklist.RefIndexKey(r.ID())] = res
			mu.Unlock()
		}(c.ref)
	}
	wg.Wait()
	return out, skipped
}

// boundSummary is s as the store would keep it (worklist.BoundReferences), so what a
// page shows is what was read.
func boundSummary(s worklist.RefSummary) worklist.RefSummary {
	g := worklist.GitHubRef{RefInfo: []worklist.RefSummary{s}}
	worklist.BoundReferences(&g)
	if len(g.RefInfo) == 0 {
		return worklist.RefSummary{Repo: s.Repo, Number: s.Number, Gone: true}
	}
	return g.RefInfo[0]
}

// refInfoUpdate is the summaries to write back for an item: one for each of its
// references this pass tried, stamped with that lookup's own time: the details read
// or Gone (a conclusive check, CheckedAt and TriedAt), or Unread (an attempt only,
// TriedAt: the merge keeps the stored details and their check time). Nothing else is
// sent, so the merge keeps the rest as stored (worklist.KeepReferences).
func refInfoUpdate(it worklist.WorkItem, cl *worklist.RefList, fresh map[string]refRead) []worklist.RefSummary {
	if len(fresh) == 0 || it.Source != "github" || !it.OnRadar() {
		return nil
	}
	var upd []worklist.RefSummary
	for _, r := range effectiveRefs(it, cl) {
		res, ok := fresh[worklist.RefIndexKey(r.ID())]
		if !ok {
			continue
		}
		sum := worklist.RefSummary{Repo: r.Repo, Number: r.Number, Gone: res.gone || res.sum.Gone, Unread: res.unread}
		if res.gone && res.resolved != nil {
			dest := *res.resolved
			sum.Resolved = &dest
		}
		if sum.Displayable() {
			sum = res.sum
			sum.Repo, sum.Number = r.Repo, r.Number // as this item names it
		}
		sum.TriedAt = res.at
		if !sum.Unread {
			sum.CheckedAt = res.at
		}
		upd = append(upd, sum)
	}
	return upd
}

// settleRefInfo adds to each item's write-back (upd, as refInfoUpdate made it) a
// Superseded summary (worklist.RefSummary.Supersede) for each of its references
// whose details no longer stand against every check the items hold
// (worklist.RefResolver, over every item as its write-back will leave it): another
// check of the issue it names now, made later, found it gone or found other details,
// or the issue has moved on from where this check found it. The item's own check is
// never replaced by another's: only its details are dropped, keeping where and when
// it observed GitHub answering, so every redirect keeps its own observation time and
// rotation its own attempts. Nothing shows the reference under that item until it
// checks it again, so removing the link that holds a deletion later cannot bring the
// deleted details back. The supersession records when the contradicting observation
// was made (SupersededAt), so a delayed read made before it restores nothing, and
// it stands as that evidence against other items' older details after the
// observation itself is gone. This holds for a reference that now names an item on
// the radar too, which is shown as that item's row while it stays there.
//
// It returns the resolver it judged by, whose final items group the writes
// (refBatches).
func settleRefInfo(items []worklist.WorkItem, commentRefs []*worklist.RefList, upd [][]worklist.RefSummary) *worklist.RefResolver {
	onRadar := map[string]bool{}
	for _, it := range items {
		if it.OnRadar() {
			onRadar[worklist.RefIndexKey(it.ID)] = true
		}
	}
	after := make([]worklist.WorkItem, len(items))
	for i, it := range items {
		inc := worklist.WorkItem{GitHub: worklist.GitHubRef{RefInfo: upd[i]}}
		if l := commentRefs[i]; l != nil {
			inc.GitHub.CommentRefs = &worklist.RefList{Refs: slices.Clone(l.Refs), Partial: l.Partial}
		}
		worklist.KeepReferences(&inc, it)
		after[i] = it
		after[i].GitHub.BodyRefs, after[i].GitHub.CommentRefs, after[i].GitHub.RefInfo =
			inc.GitHub.BodyRefs, inc.GitHub.CommentRefs, inc.GitHub.RefInfo
	}
	v := worklist.ResolveRefs(func(k string) bool { return onRadar[k] }, worklist.WorkItem.OnRadar, after)
	for i, it := range after {
		if it.Source != "github" || !it.OnRadar() {
			continue
		}
		for _, r := range it.GitHub.References() {
			own, ok := it.GitHub.RefSummaryFor(r)
			if !ok || (!own.Displayable() && !own.Superseded) {
				continue
			}
			// Even when the issue now has its own radar row (shown instead), outdated
			// details are superseded: that row may be hidden or retire later, and the
			// details must not stand in for it.
			f, movedAt := v.FinalAt(r)
			moved := !sameRef(own.Shown(), f)
			l, hasLatest := v.Latest(f)
			if own.Superseded {
				// Its details are gone already, but newer evidence against them (a
				// deletion, a later supersession, a later move) advances when they were
				// superseded, so a delayed read made before that evidence still cannot
				// restore them once the evidence's holder drops its link. Its own
				// check and attempt times stay.
				at := own.SupersededAt
				if moved && movedAt.After(at) {
					at = movedAt
				}
				if hasLatest && !l.Displayable() && l.ObservedAt().After(at) {
					at = l.ObservedAt()
				}
				if !at.After(own.SupersededAt) || !at.After(own.CheckedAt) {
					continue
				}
				own.SupersededAt = at
				upd[i] = replaceRef(upd[i], r, own)
				continue
			}
			var at time.Time
			if moved {
				at = movedAt // the issue moved on from where this check found it
			} else if hasLatest && l.ObservedAt().After(own.CheckedAt) && !sameDetails(l, own) {
				at = l.ObservedAt() // a later check contradicts the details
			} else {
				continue
			}
			if !at.After(own.CheckedAt) {
				at = own.CheckedAt
			}
			upd[i] = replaceRef(upd[i], r, own.Supersede(at))
		}
	}
	return v
}

// refBatchBudget is the encoded size refBatches packs one Sink.Refs write to, below
// the plane's limit (MaxRefsBody), leaving room for the encoding's own overhead.
var refBatchBudget = MaxRefsBody * 3 / 4

// refBatches splits the details a pass settled (upd, per item of items) into the
// writes Sink.Refs takes, each atomic. A contradiction is only ever between copies of
// one issue, so the unit kept whole is the issue: every item's summaries of
// addresses that name one final item (v, the resolver settleRefInfo judged by) go in
// one write. Issues are packed into writes up to refBatchBudget (as
// worklist.PackRefUpdates encodes them, each shared observation once),
// worklist.MaxRefInfoBatch distinct items and worklist.MaxRefEntries summaries
// counted per item, in a stable order; an issue too large
// alone is still its own write, which the sink may refuse.
func refBatches(items []worklist.WorkItem, upd [][]worklist.RefSummary, v *worklist.RefResolver) [][]worklist.ItemRefInfo {
	type entry struct {
		item int
		sum  worklist.RefSummary
	}
	byIssue := map[string][]entry{}
	for i := range items {
		for _, s := range upd[i] {
			k := worklist.RefIndexKey(v.Final(s.Ref()).ID())
			byIssue[k] = append(byIssue[k], entry{i, s})
		}
	}
	collect := func(es []entry) []worklist.ItemRefInfo {
		var out []worklist.ItemRefInfo
		at := map[int]int{}
		for _, e := range es {
			j, ok := at[e.item]
			if !ok {
				j = len(out)
				at[e.item] = j
				out = append(out, worklist.RefInfoFor(items[e.item], nil))
			}
			out[j].RefInfo = append(out[j].RefInfo, e.sum)
		}
		return out
	}
	size := func(es []entry) int {
		b, _ := json.Marshal(worklist.PackRefUpdates(collect(es)))
		return len(b)
	}
	var (
		batches [][]worklist.ItemRefInfo
		cur     []entry
	)
	parents := func(es []entry) int {
		seen := map[int]bool{}
		for _, e := range es {
			seen[e.item] = true
		}
		return len(seen)
	}
	for _, k := range slices.Sorted(maps.Keys(byIssue)) {
		next := append(slices.Clone(cur), byIssue[k]...)
		if len(cur) > 0 && (parents(next) > worklist.MaxRefInfoBatch || len(next) > worklist.MaxRefEntries || size(next) > refBatchBudget) {
			batches = append(batches, collect(cur))
			next = slices.Clone(byIssue[k])
		}
		cur = next
	}
	if len(cur) > 0 {
		batches = append(batches, collect(cur))
	}
	return batches
}

// replaceRef is upd with s as the summary of r, in place of any it held.
func replaceRef(upd []worklist.RefSummary, r worklist.RefKey, s worklist.RefSummary) []worklist.RefSummary {
	upd = slices.DeleteFunc(upd, func(o worklist.RefSummary) bool { return sameRef(o.Ref(), r) })
	return append(upd, s)
}

// sameDetails reports whether a and b show the same thing: both details, alike in
// everything a read-only row draws.
func sameDetails(a, b worklist.RefSummary) bool {
	return a.Displayable() && b.Displayable() && a.Type == b.Type && a.Title == b.Title && a.State == b.State &&
		a.StateReason == b.StateReason && a.Draft == b.Draft && a.Merged == b.Merged && a.Author == b.Author &&
		a.AuthorAvatar == b.AuthorAvatar && slices.Equal(a.Labels, b.Labels) && maps.Equal(a.LabelColors, b.LabelColors)
}

// withRadar is the items a pass judges references against: its targets (items, with
// the comment references it read) first, then every other item on the radar, which
// no read of this pass touched (nil comment references).
func withRadar(items []worklist.WorkItem, commentRefs []*worklist.RefList, radar []worklist.WorkItem) ([]worklist.WorkItem, []*worklist.RefList) {
	all, refs := slices.Clone(items), slices.Clone(commentRefs)
	have := make(map[string]bool, len(items))
	for _, it := range items {
		have[it.ID] = true
	}
	for _, it := range radar {
		if !have[it.ID] {
			all, refs = append(all, it), append(refs, nil)
		}
	}
	return all, refs
}

// sameRefs reports whether writing the comments' references l over the stored list
// would change nothing: the same references in the same order, or, for a partial
// read (which the merge joins with the stored list), only references already stored.
func sameRefs(l, stored *worklist.RefList) bool {
	var have []worklist.RefKey
	if stored != nil {
		have = stored.Refs
	}
	if l.Partial {
		for _, r := range l.Refs {
			if !slices.ContainsFunc(have, func(k worklist.RefKey) bool { return sameRef(k, r) }) {
				return false
			}
		}
		return true
	}
	return slices.EqualFunc(l.Refs, have, sameRef) && (stored != nil || len(l.Refs) == 0)
}

func sameRef(a, b worklist.RefKey) bool {
	return a.Number == b.Number && strings.EqualFold(a.Repo, b.Repo)
}
