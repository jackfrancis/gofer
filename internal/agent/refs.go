package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// maxRefLookups bounds the referenced items one enrich pass reads. References are
// display-only context, so they get a fixed share of the run rather than a cost that
// grows with every link in every body; those with no stored details go first, so a
// reference waits at most a few refreshes to be shown.
const maxRefLookups = 60

// refRead is what one lookup of a referenced item found: its details, or that it
// cannot be shown (gone).
type refRead struct {
	sum  worklist.RefSummary
	gone bool
}

// effectiveRefs is the item's references as this pass knows them: the body's as
// stored, and the comments' as the timeline read found them (cl, nil when not read),
// joined with the stored ones when the read was partial, as the merge will join them.
func effectiveRefs(it worklist.WorkItem, cl *worklist.RefList) []worklist.RefKey {
	g := it.GitHub
	if cl != nil {
		if cl.Partial && g.CommentRefs != nil {
			joined := slices.Concat(cl.Refs, g.CommentRefs.Refs)
			g.CommentRefs = &worklist.RefList{Refs: joined}
		} else {
			g.CommentRefs = cl
		}
	}
	return g.References()
}

// readRefInfo reads the details of the items' references that are not themselves on
// the radar (those are shown as their own rows), each once, at most maxRefLookups,
// with whatever time the run has left before its reserve. It returns what it read
// by reference key (worklist.RefIndexKey of its ID) and how many references it did
// not read. A lookup that fails for any reason but ErrRefGone reads nothing, so the
// stored details stand.
func readRefInfo(ctx context.Context, gh *github.Client, token string, items []worklist.WorkItem, commentRefs []*worklist.RefList) (map[string]refRead, int) {
	onRadar := make(map[string]bool, len(items))
	for _, it := range items {
		if it.OnRadar() {
			onRadar[worklist.RefIndexKey(it.ID)] = true
		}
	}
	var unknown, known []worklist.RefKey
	seen := map[string]bool{}
	hasInfo := map[string]bool{}
	for i, it := range items {
		if it.Source != "github" || !it.OnRadar() {
			continue
		}
		for _, r := range effectiveRefs(it, commentRefs[i]) {
			k := worklist.RefIndexKey(r.ID())
			if _, ok := it.GitHub.RefSummaryFor(r); ok {
				hasInfo[k] = true
			}
			if onRadar[k] || seen[k] {
				continue
			}
			seen[k] = true
			unknown = append(unknown, r)
		}
	}
	// Details already stored (by any item) can wait for a later pass; new ones first.
	unknown = slices.DeleteFunc(unknown, func(r worklist.RefKey) bool {
		if hasInfo[worklist.RefIndexKey(r.ID())] {
			known = append(known, r)
			return true
		}
		return false
	})
	want := slices.Concat(unknown, known)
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
	for i, r := range want {
		if !hasBudget(ctx, enrichReserve) {
			skipped += len(want) - i
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(r worklist.RefKey) {
			defer wg.Done()
			defer func() { <-sem }()
			rctx, cancel := reserveContext(ctx, enrichReserve)
			sum, err := gh.RefSummary(rctx, token, r)
			cancel()
			var res refRead
			switch {
			case errors.Is(err, github.ErrRefGone):
				res = refRead{sum: worklist.RefSummary{Repo: r.Repo, Number: r.Number}, gone: true}
			case err != nil:
				return // best-effort: the stored details stand
			default:
				res = refRead{sum: boundSummary(sum)}
			}
			mu.Lock()
			out[worklist.RefIndexKey(r.ID())] = res
			mu.Unlock()
		}(r)
	}
	wg.Wait()
	return out, skipped
}

// boundSummary is s as the store would keep it (worklist.BoundReferences), so a
// fresh read compares equal to the stored copy of the same details.
func boundSummary(s worklist.RefSummary) worklist.RefSummary {
	g := worklist.GitHubRef{RefInfo: []worklist.RefSummary{s}}
	worklist.BoundReferences(&g)
	if len(g.RefInfo) == 0 {
		return worklist.RefSummary{Repo: s.Repo, Number: s.Number, Gone: true}
	}
	return g.RefInfo[0]
}

// refInfoUpdate is the details to write back for an item: for each of its references
// this pass read, the fresh details where they differ from the stored ones, or a Gone
// entry where stored details must go. Nothing else is sent, so the merge keeps the
// rest as stored (worklist.KeepReferences).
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
		stored, has := it.GitHub.RefSummaryFor(r)
		sum := res.sum
		sum.Repo, sum.Number = r.Repo, r.Number // as this item names it
		switch {
		case res.gone || sum.Gone:
			if has {
				upd = append(upd, worklist.RefSummary{Repo: r.Repo, Number: r.Number, Gone: true})
			}
		case !has || !reflect.DeepEqual(stored, sum):
			upd = append(upd, sum)
		}
	}
	return upd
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
