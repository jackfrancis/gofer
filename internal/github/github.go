// Package github is the GitHub provider client. It is imported only by agent
// runtimes — never by gofer core packages — because gofer is a credential broker,
// not a data broker: the agent connects to GitHub directly with a vended token.
//
// It retrieves a user's work via the search API using the user's own vended
// token, so `@me` resolves to that user. Results map to worklist.WorkItem with
// default gofer metadata; scoring decorates the axes later.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

const (
	defaultBaseURL = "https://api.github.com"
	searchPerPage  = 100     // the search API's maximum, so a full walk costs the fewest calls
	maxBody        = 8 << 20 // 8 MiB
	// searchResultCap is GitHub's hard ceiling on a single search query: it refuses
	// to page past 1000 results. Pagination stops there rather than erroring.
	searchResultCap = 1000
	// maxSearchWait bounds one pause for the search rate limit, so a wrong or stale
	// reset time can never park a run until its deadline.
	maxSearchWait = 90 * time.Second
	// searchTimeReserve is the slice of the run's remaining time pagination refuses to
	// spend, leaving room for the rest of the pipeline: persisting the fetch, then the
	// chained enrich and rank. Paging the whole result set is best-effort against the
	// clock — an expired run persists NOTHING, so a walk that stops early and returns
	// what it has always beats one that runs out of budget mid-flight. Because results
	// are ordered by recency, stopping early keeps the freshest ones.
	searchTimeReserve = 90 * time.Second
)

// Client retrieves work signals from GitHub.
type Client struct {
	http    *http.Client
	baseURL string
	search  searchBudget

	// blob downloads Actions job logs from the pre-signed URL the API redirects to.
	// It never carries the token (actions.go); built on first use.
	blobOnce sync.Once
	blob     *http.Client

	// repos caches the public-only gate's answers. A Client serves one run, so this is
	// the per-run cache ADR 0007 calls for.
	repos repoGate
}

// NewClient returns a GitHub client. A nil httpClient uses http.DefaultClient; an
// empty baseURL uses the public API (tests point it at a stub).
func NewClient(httpClient *http.Client, baseURL string) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{http: httpClient, baseURL: strings.TrimRight(baseURL, "/")}
}

// signals are the (reason, query) pairs retrieved for the authenticated user.
// archived:false keeps stale archived-repo items out of the worklist, and
// searchIssues adds is:public to each (ADR 0007's public-only guard).
//
// MEMBERSHIP IS ONE UNION QUALIFIER. involves:@me is author ∪ assignee ∪ mentions ∪
// commenter, so it replaces four separate per-relationship queries. That is not just
// tidier: the individual qualifiers are not reliable — a PR the user was tagged in and
// replied to has been observed matching involves: while matching neither commenter:
// nor any other single qualifier. Chasing those quirks one at a time is a losing game;
// asking the broad question is not.
//
// It runs as two queries, issues and PRs, because a GitHub App user token answers 422
// to a search without is:issue or is:pr (ADR 0007). Together they match exactly what
// the unsplit query did.
//
// review-requested: is NOT part of involves:, and it is gofer's most important
// relationship, so it stays a query of its own.
//
// The reason attached here is only a starting point: because a union query cannot say
// WHICH member matched, reasonsFor derives what the payload proves (authored,
// assigned) and enrich later upgrades the rest from the item's timeline.
var signals = []struct {
	reason worklist.Reason
	query  string
}{
	{worklist.ReasonInvolved, "is:issue is:open involves:@me archived:false"},
	{worklist.ReasonInvolved, "is:pr is:open involves:@me archived:false"},
	{worklist.ReasonReviewRequested, "is:pr is:open review-requested:@me archived:false"},
}

// projectQuery finds the open pull requests a project author's search qualifier
// (worklist.ProjectAuthor.Search) names; projectQueries adds the repositories to
// search.
func projectQuery(search string) string {
	return "is:pr is:open " + search + " archived:false"
}

// maxSearchQuery is the longest query GitHub's search accepts, in characters.
const maxSearchQuery = 256

// projectQueries returns the searches for the open pull requests of one project
// author (search, its qualifier) in repos: projectQuery with as many repo:
// qualifiers (which GitHub ORs) as fit in maxSearchQuery once publicQuery has added
// is:public, so every repository is in exactly one query, in the order given. Each
// author has searches of its own: GitHub does not OR author: qualifiers.
func projectQueries(search string, repos []string) []string {
	var out []string
	q := ""
	for _, repo := range repos {
		term := " repo:" + repo
		if q != "" && len(publicQuery(q+term)) > maxSearchQuery {
			out = append(out, q)
			q = ""
		}
		if q == "" {
			q = projectQuery(search)
		}
		q += term
	}
	if q != "" {
		out = append(out, q)
	}
	return out
}

// FetchWorklist retrieves the issues and pull requests on the user's radar —
// everything they are involved in, plus everything awaiting their review —
// deduplicated by item ID. When an item surfaces under more than one query, the
// reasons are merged onto a single work item, and its newest copy decides its state.
// Another contributor's draft pull request is left out (searchItem.othersDraft)
// without making the fetch partial, and reported in Fetch.OthersDrafts.
//
// Each query is paged to exhaustion rather than sampled: a long-running
// contributor's involvement runs to hundreds of open items, and taking one arbitrary
// page silently drops work off the radar. See searchIssues for the two bounds GitHub
// imposes on that walk (a per-query result ceiling and a small per-minute request
// budget).
//
// complete reports that every query was walked to its last page with no early stop
// and GitHub did not flag the results as incomplete — so the result is the WHOLE open
// set, and an item missing from it is genuinely no longer open (merged, closed, or no
// longer involving the user). The ingest relies on that to retire stale items; on a
// partial walk it must not, since a missing item may simply not have been reached.
//
// Every hit's repository must pass the public-only gate (publicHits). A hit from a
// repository that is not confirmed public is left out; one whose check had no answer
// also makes the result incomplete, since its item may still be open.
func (c *Client) FetchWorklist(ctx context.Context, token string) (items []worklist.WorkItem, complete bool, err error) {
	f, err := c.FetchWorklistDetail(ctx, token)
	return f.Items, f.Complete, err
}

// Fetch is FetchWorklist's result with the completeness of the review-request
// search reported on its own.
type Fetch struct {
	Items    []worklist.WorkItem
	Complete bool // see FetchWorklist
	// ReviewRequestsComplete reports that the review-requested search was walked
	// whole. Only then does an item without ReasonReviewRequested prove that no
	// review is requested: when that search is partial, an item may arrive through
	// involves: alone while its request is still pending.
	ReviewRequestsComplete bool
	// OthersDrafts maps, by item ID, the hits whose current state (the newest copy
	// across the searches) is another contributor's draft pull request, left out of
	// Items, to that copy as a work item (Draft set; ingest stores it only retired,
	// never on the radar, to remember the state). Unlike an absence, this is positive
	// evidence, so ingest retires a stored copy of each even when the fetch is
	// partial, unless the stored copy is a ready pull request GitHub updated later
	// than the draft result (the search index can lag the item). Only observations
	// from a repository the public-only gate confirms are listed; one from a
	// repository that is private, gone or unanswered is evidence of nothing, and an
	// unanswered check also makes the fetch incomplete, as for a hit.
	OthersDrafts map[string]worklist.WorkItem
	// Renamed maps each repository a hit named by a former name (lower-cased) to the
	// canonical name the public-only gate confirmed it has now, under which its hits
	// are kept. A stored row under the former name is that item's old address
	// (agent.relocate).
	Renamed map[string]string
	// Closed maps, by item ID, the paths a direct read settled (two GitHub items
	// claimed them) to the item there, which the read found closed, newer than the
	// search's copy: positive evidence, recorded as such by ingest (not an absence).
	// A search hit whose own payload says closed or merged (GitHub's index can match
	// an item as open for a while after it closed) is not here: it is in Items as the
	// payload shows it, for ingest to reconcile as any hit and then retire
	// (agent.retireClosed).
	Closed map[string]worklist.WorkItem
	// InvolvesComplete reports that the involves: pull request search was walked
	// whole (the issue search's says nothing about a pull request). Only then does a
	// pull request without ReasonInvolved prove the user is not involved: after a
	// partial one, a project author's pull request may arrive through its own search alone,
	// and the involvement a store recorded on it is kept (agent.withInvolvement).
	InvolvesComplete bool
	// ProjectOnly names, by ID, the Items and OthersDrafts only a project author
	// search (worklist.ProjectAuthors: Dependabot, the cherry-pick robot) returned: on the radar for their project alone. Whether that project
	// still is one is judged by ingest (agent.settleProjects), from the final state of
	// the user's own work; a closed or merged update is positive evidence either way.
	ProjectOnly map[string]bool
	// ProjectSearched holds the projects searched for project authors' pull requests,
	// lower-cased: a project ingest finds that is not here was never searched, so its
	// updates are missing and nothing may be retired by their absence.
	ProjectSearched map[string]bool
	// Viewer is the signed-in user's login the fetch judged relationships against,
	// also for reading the items the owner added by hand (Client.Item) the way a hit
	// is read.
	Viewer string
}

// FetchWorklistDetail is FetchWorklist, also reporting whether the review-request
// search was complete (Fetch.ReviewRequestsComplete).
func (c *Client) FetchWorklistDetail(ctx context.Context, token string) (Fetch, error) {
	now := time.Now().UTC()
	// The relationship a union query cannot report is derived from each item's payload,
	// which needs the viewer's own login to compare against.
	viewer, err := c.Login(ctx, token)
	if err != nil {
		return Fetch{}, fmt.Errorf("github login: %w", err)
	}
	// Every observation is collected first: whether its repository is public decides
	// whether it is evidence of anything, before any copy is chosen over another.
	var seen []observation
	var repos []string // every repository name a hit used, former names included
	seenRepo := make(map[string]bool)
	complete, reviewsComplete, involvesComplete := true, true, true
	for _, s := range signals {
		found, whole, err := c.searchIssues(ctx, token, s.query)
		if err != nil {
			return Fetch{}, fmt.Errorf("github %s search: %w", s.reason, err)
		}
		complete = complete && whole
		if s.reason == worklist.ReasonReviewRequested {
			reviewsComplete = reviewsComplete && whole
		}
		if s.reason == worklist.ReasonInvolved && strings.Contains(s.query, "is:pr") {
			involvesComplete = involvesComplete && whole
		}
		for _, it := range found {
			if !seenRepo[it.repo()] {
				seenRepo[it.repo()] = true
				repos = append(repos, it.repo())
			}
			seen = append(seen, observation{it, s.reason})
		}
	}
	// Every observation, hit or another contributor's draft, passes the public-only
	// gate: one from a repository not confirmed public is evidence of nothing (a
	// definite private verdict overrides it), so it can neither stand for its item
	// nor keep another copy of it out. The gate also names each repository
	// canonically: an item seen under a repository's former name is kept under its
	// current one, so one GitHub item is one row. A repository left unconfirmed makes
	// the fetch incomplete, so nothing is retired by its absence, including the
	// project authors' updates of a project it would have made (below).
	_, verdicts, confirmed := c.publicHits(ctx, token, nil, repos)
	complete = complete && confirmed
	reads := &pathReads{done: make(map[string]pathRead)}
	// Every open pull request a project author (worklist.ProjectAuthors: Dependabot,
	// the cherry-pick robot) opened in a project on the radar is on the radar too. A project is a repository the relationship searches above put the user's
	// own open work on the radar in: chosen from those hits reconciled as the fetch
	// reconciles them (a newer closed copy, another contributor's draft or an
	// unsettled path makes none), never from a project author's hit, so an update alone
	// never keeps its project on the radar.
	base := c.reconcileHits(ctx, token, viewer, seen, verdicts, now, reads)
	// A path left unsettled here may hide a project: nothing may be retired by its
	// absence, the final pass's own judgement notwithstanding.
	complete = complete && base.Complete
	reviewsComplete = reviewsComplete && base.ReviewRequestsComplete
	// The project author searches are optional: they stop gateTimeReserve before the
	// run's deadline, as the gate and the path reads do, and a search that would
	// start inside searchTimeReserve of that is not started, so the fetch's own work
	// is still gated and written. One that fails, is cut short or is never started
	// leaves the fetch incomplete (nothing is retired by its absence), keeping every
	// hit it found; it never fails the fetch.
	dctx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		dctx, cancel = context.WithDeadline(ctx, deadline.Add(-gateTimeReserve))
		defer cancel()
	}
	var newRepos []string
	var queries []observationQuery
	for _, a := range worklist.ProjectAuthors() {
		for _, q := range projectQueries(a.Search, base.projects) {
			queries = append(queries, observationQuery{a.Reason, q})
		}
	}
	for _, pq := range queries {
		if dctx.Err() != nil || !fitsBudget(dctx, searchTimeReserve) {
			complete = false
			break
		}
		found, whole, err := c.searchIssues(dctx, token, pq.query)
		complete = complete && whole && err == nil
		for _, it := range found {
			if !seenRepo[it.repo()] {
				seenRepo[it.repo()] = true
				repos = append(repos, it.repo())
				newRepos = append(newRepos, it.repo())
			}
			seen = append(seen, observation{it, pq.reason})
		}
	}
	// A project author's hit under a name the gate has not judged (a rename since the
	// searches above) is checked like any other; every verdict already given stands.
	if len(newRepos) > 0 {
		_, more, confirmed := c.publicHits(ctx, token, nil, newRepos)
		maps.Copy(verdicts, more)
		complete = complete && confirmed
	}
	f := c.reconcileHits(ctx, token, viewer, seen, verdicts, now, reads)
	// Which projects the updates belong to is ingest's to judge, once it has
	// reconciled the user's own work with the store and its direct reads (a tie a
	// read settles open, say): every update is reported, with the projects searched.
	f.ProjectSearched = make(map[string]bool, len(base.projects))
	for _, p := range base.projects {
		f.ProjectSearched[strings.ToLower(p)] = true
	}
	f.Complete = f.Complete && complete
	f.InvolvesComplete = involvesComplete
	f.ReviewRequestsComplete = f.ReviewRequestsComplete && reviewsComplete
	return f.Fetch, nil
}

// observationQuery is a search and the reason its hits are observed with.
type observationQuery struct {
	reason worklist.Reason
	query  string
}

// observation is one search's copy of an item, with the reason that search gives.
type observation struct {
	item   searchItem
	reason worklist.Reason
}

// pathRead is a direct read of a path two GitHub items claimed (issueAt), kept for
// the rest of the fetch: both of reconcileHits's passes settle a path by one read.
type pathRead struct {
	item searchItem
	ok   bool
}

// pathReads are a fetch's path reads, and how many it made: maxPathReads bounds
// them across both of reconcileHits's passes.
type pathReads struct {
	done map[string]pathRead
	n    int
}

// reconciled is reconcileHits's result: the Fetch it builds (its Complete and
// ReviewRequestsComplete false only for a contested path left unsettled), and the
// projects, the canonical names of the repositories its open, non-draft work is in.
type reconciled struct {
	Fetch
	projects []string
}

// reconcileHits builds the fetch from the observations of every search, given the
// gate's verdicts on their repositories. A path two GitHub items claim is settled
// by a direct read, at most once a fetch, within the fetch's maxPathReads (reads).
// Its projects are the repositories of the open work a relationship search
// returned, as reconciled here; the items only a project author search returned are
// named (Fetch.ProjectOnly), for ingest to judge once it has reconciled the rest.
func (c *Client) reconcileHits(ctx context.Context, token, viewer string, seen []observation, verdicts map[string]verdict, now time.Time, reads *pathReads) reconciled {
	complete, reviewsComplete := true, true
	var repos []string
	seenRepo := make(map[string]bool)
	for _, o := range seen {
		if !seenRepo[o.item.repo()] {
			seenRepo[o.item.repo()] = true
			repos = append(repos, o.item.repo())
		}
	}
	var renamed map[string]string
	for _, repo := range repos {
		if verdicts[repo] != verdictPublic {
			continue
		}
		if canon := c.checkRepo(ctx, token, repo).fullName; canon != "" && !strings.EqualFold(canon, repo) {
			if renamed == nil {
				renamed = make(map[string]string)
			}
			renamed[strings.ToLower(repo)] = canon
		}
	}
	// The public observations are reconciled by GitHub item (its immutable issue ID):
	// the same item can come back from two queries walked at different moments, and
	// the copy GitHub updated last is its current state (a pull request marked draft,
	// or ready, between the two walks), and from two paths (a repository renamed
	// between the walks). The searches' membership is merged across every copy of
	// that item, never across two items, and what the payload proves is read from
	// the copy that won (reasonsFrom). A hit with no issue ID (an older fixture) is
	// grouped by its path, as before IDs were read.
	type hit struct {
		item  searchItem
		froms []worklist.Reason // the reason of every search that returned it
		// related: a relationship search (not a project author's) returned it, so it
		// is the user's own work and its repository can be a project.
		related bool
	}
	groups := make(map[string]*hit)
	var order []string
	// reviewIDs are the issue IDs the review-requested search returned, whatever path
	// it returned them under: the membership belongs to the item.
	reviewIDs := make(map[int64]bool)
	for _, o := range seen {
		it := o.item
		if verdicts[it.repo()] != verdictPublic {
			continue
		}
		key := it.id()
		if it.IssueID != 0 {
			key = "gh-" + strconv.FormatInt(it.IssueID, 10)
			if o.reason == worklist.ReasonReviewRequested {
				reviewIDs[it.IssueID] = true
			}
		}
		h, dup := groups[key]
		if !dup {
			h = &hit{item: it}
			groups[key] = h
			order = append(order, key)
		}
		h.froms = appendReason(h.froms, o.reason)
		h.related = h.related || !worklist.IsProjectReason(o.reason)
		if dup && newerState(it, h.item) {
			h.item = it
		}
	}
	type candidate struct {
		h    *hit
		repo string // canonical
	}
	byPath := make(map[string][]candidate)
	var paths []string
	for _, k := range order {
		h := groups[k]
		repo := h.item.repo()
		if canon, ok := renamed[strings.ToLower(repo)]; ok {
			repo = canon // renamed or transferred; the hit's own spelling otherwise
		}
		path := "github:" + repo + "#" + strconv.Itoa(h.item.Number)
		if _, ok := byPath[path]; !ok {
			paths = append(paths, path)
		}
		byPath[path] = append(byPath[path], candidate{h, repo})
	}
	// The reads that settle a contested path are optional: they stop gateTimeReserve
	// before the run's deadline, as the gate does, so the rest of the fetch is still
	// written; a path left unread stays unsettled.
	rctx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		rctx, cancel = context.WithDeadline(ctx, deadline.Add(-gateTimeReserve))
		defer cancel()
	}
	out := make([]worklist.WorkItem, 0, len(paths))
	var projects []string
	projectSeen := make(map[string]bool)
	var drafts, closed map[string]worklist.WorkItem
	var byProject map[string]bool // the IDs in out no relationship search returned
	for _, path := range paths {
		cands := byPath[path]
		if len(cands) > 1 {
			// Two GitHub items claim one path (it was reused, and the searches were
			// walked at different moments): which is there now is a fact only a read
			// of the path tells, never which was updated last, and the read is also a
			// copy of that item, which may be newer than the hit (closed since).
			// Unsettled, neither is kept and the fetch is incomplete, so nothing is
			// retired or concluded from its absence.
			var read searchItem
			ok := false
			if pr, done := reads.done[path]; done {
				read, ok = pr.item, pr.ok
			} else if reads.n < maxPathReads && rctx.Err() == nil {
				reads.n++
				read, ok = c.issueAt(rctx, token, cands[0].repo, cands[0].h.item.Number)
				reads.done[path] = pathRead{read, ok}
			}
			kept := cands[:0]
			for _, cd := range cands {
				if ok && cd.h.item.IssueID == read.IssueID {
					kept = append(kept, cd)
				}
			}
			if len(kept) != 1 {
				complete, reviewsComplete = false, false
				continue
			}
			cands = kept
			if h := cands[0].h; newerState(read, h.item) {
				read.RepositoryURL = h.item.RepositoryURL // the search's spelling; the path is canonical below
				if read.closed() {
					// Not open work: no hit stands for it. The confirmed close is
					// reported (Fetch.Closed), so ingest records it and an older open
					// hit later cannot undo it.
					wi := read.workItem(reasonsFrom(h.froms, read, viewer), now)
					wi.ID, wi.GitHub.Repo = path, cands[0].repo
					if closed == nil {
						closed = make(map[string]worklist.WorkItem)
					}
					closed[path] = wi
					continue
				}
				// What the payload proves (author, assignee) comes from the copy that
				// won, as its title and time do; the searches' membership is separate
				// evidence (reasonsFrom).
				h.item = read
			}
		}
		h, repo := cands[0].h, cands[0].repo
		rs := reasonsFrom(h.froms, h.item, viewer)
		if reviewIDs[h.item.IssueID] && !slices.Contains(rs, worklist.ReasonReviewRequested) {
			rs = append([]worklist.Reason{worklist.ReasonReviewRequested}, slices.DeleteFunc(slices.Clone(rs), func(r worklist.Reason) bool {
				return r == worklist.ReasonInvolved // kept only when nothing else applies (reasonsFor)
			})...)
		}
		wi := h.item.workItem(rs, now)
		wi.ID, wi.GitHub.Repo = path, repo
		// A hit whose payload says closed or merged (the index lagged the close) stays a
		// hit, as the payload shows it: ingest reconciles it with the store like any
		// other (a newer stored state, a contested path, a rename) and then retires it
		// (agent.retireClosed).
		if !h.item.closed() && h.item.othersDraft(viewer) {
			if drafts == nil {
				drafts = make(map[string]worklist.WorkItem)
			}
			drafts[path] = wi
		} else {
			out = append(out, wi)
		}
		if !h.related {
			if byProject == nil {
				byProject = make(map[string]bool)
			}
			byProject[wi.ID] = true
		} else if !h.item.othersDraft(viewer) && !h.item.closed() && !projectSeen[strings.ToLower(repo)] {
			projectSeen[strings.ToLower(repo)] = true
			projects = append(projects, repo)
		}
	}
	// Deduplication runs through a map, so without this the result order is Go's
	// randomized map iteration — and every downstream "first N" (the rank cap, any
	// paging) would pick a different arbitrary subset on each run, reshuffling the
	// radar for no reason. Order by most recently active, with the ID as a stable
	// tiebreak, so a truncation keeps the freshest work and repeated ingests agree.
	slices.SortFunc(out, func(a, b worklist.WorkItem) int {
		if c := b.GitHub.UpdatedAt.Compare(a.GitHub.UpdatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.SortFunc(projects, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return reconciled{
		Fetch:    Fetch{Items: out, Complete: complete, ReviewRequestsComplete: reviewsComplete, OthersDrafts: drafts, Renamed: renamed, Closed: closed, Viewer: viewer, ProjectOnly: byProject},
		projects: projects,
	}
}

// ErrItemChanged reports that the issue and pull request reads of one path named two
// different items (the path changed hands between them): nothing was combined.
var ErrItemChanged = errors.New("github served different items at one path between two reads")

// maxPathReads caps the direct reads one fetch makes to settle a path two GitHub
// items claim (FetchWorklistDetail).
const maxPathReads = 20

// issueAt reads the issue GitHub serves at repo's number now, as a search hit reads
// it (its immutable ID, state and update time), through the gate every issue read
// takes (getIssue, which refuses an answer naming another repository not confirmed
// public), or ok false when the read fails, is refused, names another repository
// (the item moved away: not what holds this path) or another number, or no ID.
func (c *Client) issueAt(ctx context.Context, token, repo string, number int) (it searchItem, ok bool) {
	body, err := c.getIssue(ctx, token, repo, number)
	if err != nil {
		return searchItem{}, false
	}
	if json.Unmarshal(body, &it) != nil || it.Number != number || it.IssueID == 0 || it.State == "" {
		return searchItem{}, false
	}
	it.directAt = time.Now()
	if at := c.repoFromAPIURL(it.RepositoryURL); at == "" || !strings.EqualFold(at, repo) {
		return searchItem{}, false
	}
	return it, true
}

// newerState reports whether copy a of an item, for the same item as b, holds its
// newer state, by the one order every stage applies (agent.newerState mirrors it):
//  1. a merge is final: a merged copy beats an unmerged one, whatever the times;
//  2. otherwise the later updated_at wins;
//  3. on a same-second tie (GitHub reports times to the second) a direct read
//     (issueAt) beats a search copy, since it is current: it tells a close the
//     search lagged from a reopen within the second, and confirms a close itself;
//  4. between two copies of one kind, a closed copy beats an open one, then a draft
//     beats a ready copy, so the answer never depends on which search returned
//     first, and the item stays off the worklist until a later read shows it open
//     or ready.
func newerState(a, b searchItem) bool {
	if am, bm := a.merged(), b.merged(); am != bm {
		return am
	}
	if c := a.UpdatedAt.Compare(b.UpdatedAt); c != 0 {
		return c > 0
	}
	if ad, bd := !a.directAt.IsZero(), !b.directAt.IsZero(); ad != bd {
		return ad
	}
	if ac, bc := a.closed(), b.closed(); ac != bc {
		return ac
	}
	return a.Draft && !b.Draft
}

// merged reports a pull request hit whose payload records a merge.
func (it searchItem) merged() bool {
	return it.PullRequest != nil && it.PullRequest.MergedAt != nil
}

// closed reports a hit whose payload says the item is closed or merged. The search
// asks for is:open, but GitHub's index can keep matching an item as open for a while
// after it closed, while the payload it returns is current.
func (it searchItem) closed() bool {
	return strings.EqualFold(it.State, "closed") || it.merged()
}

// appendReason adds r to rs if not already present, keeping reasons unique and in
// first-seen order.
func appendReason(rs []worklist.Reason, r worklist.Reason) []worklist.Reason {
	for _, x := range rs {
		if x == r {
			return rs
		}
	}
	return append(rs, r)
}

// reasonsFor derives the user's relationship to an item. A union membership query
// (involves:) reports only THAT the user is involved, so the relationships the item
// payload can prove — they authored it, they are assigned — are read from the item
// itself and the generic reason is kept only when neither applies. enrich upgrades
// that residue to ReasonCommented once the timeline shows the user actually spoke.
// A targeted query (review-requested:) already knows its own answer, and still
// records what the payload proves: when the union search is partial, an item may
// arrive only from the targeted one, and an assignment it carries must not be lost.
//
// A project author's pull request (worklist.ProjectAuthors: Dependabot's,
// ReasonDependabot; the cherry-pick robot's, ReasonCherryPick) carries its reason
// whichever search or read returned it, since the payload proves it. That is not
// involvement: an involves: hit still keeps ReasonInvolved beside it when nothing
// else applies, while the project author search and a direct read (readFrom), which
// prove no involvement, do not.
func reasonsFor(from worklist.Reason, it searchItem, viewer string) []worklist.Reason {
	return reasonsFrom([]worklist.Reason{from}, it, viewer)
}

// reasonsFrom is reasonsFor for an item several searches returned, each with the
// reason it gives (froms, the searches' membership), and it the copy whose state
// won: what the payload proves (author, assignee, project author) is read from that
// copy alone, so an older copy's assignment never outlives a newer copy without it.
func reasonsFrom(froms []worklist.Reason, it searchItem, viewer string) []worklist.Reason {
	var out []worklist.Reason
	involves := false
	for _, from := range froms {
		if from == worklist.ReasonInvolved {
			involves = true
			continue
		}
		out = appendReason(out, from)
	}
	// involves:'s residue is what its payload cannot prove: author and assignee
	// replace it, while another search's membership stands beside it.
	proven := false
	if it.User != nil && strings.EqualFold(it.User.Login, viewer) {
		out = appendReason(out, worklist.ReasonAuthor)
		proven = true
	}
	for _, a := range it.Assignees {
		if strings.EqualFold(a.Login, viewer) {
			out = appendReason(out, worklist.ReasonAssignee)
			proven = true
			break
		}
	}
	if r, ok := it.projectReason(); ok {
		out = appendReason(out, r)
	}
	if (involves && !proven) || len(out) == 0 {
		out = append([]worklist.Reason{worklist.ReasonInvolved}, out...)
	}
	return out
}

// readFrom is the reason a direct read of it starts from (reasonsFor): a read proves
// no relationship of its own, so a project author's pull request is on the radar
// as one, and any other item as work the user is involved in.
func readFrom(it searchItem) worklist.Reason {
	if r, ok := it.projectReason(); ok {
		return r
	}
	return worklist.ReasonInvolved
}

type searchResponse struct {
	Items      []searchItem `json:"items"`
	TotalCount int          `json:"total_count"`
	// IncompleteResults is GitHub's own flag that the search timed out server-side
	// and the items are not the full match set.
	IncompleteResults bool `json:"incomplete_results"`
}

type searchItem struct {
	// directAt is when the item was read directly (issueAt, FetchItem, Item), zero
	// for a search hit: its work item carries it as GitHubRef.DirectAt.
	directAt time.Time
	// IssueID is GitHub's immutable ID for the issue (a pull request's issue): the
	// item's identity (worklist.Identity). A pull's own "id" is another number.
	IssueID       int64     `json:"id"`
	Number        int       `json:"number"`
	Title         string    `json:"title"`
	Body          string    `json:"body"` // read only for the references it holds (worklist.ParseReferences)
	HTMLURL       string    `json:"html_url"`
	State         string    `json:"state"`
	StateReason   string    `json:"state_reason"`
	Draft         bool      `json:"draft"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
	Comments      int       `json:"comments"`
	RepositoryURL string    `json:"repository_url"`
	// User and Assignees let gofer prove the specific relationship a union membership
	// query cannot report.
	User *struct {
		Login     string `json:"login"`
		AvatarURL string `json:"avatar_url"`
	} `json:"user"`
	Assignees []struct {
		Login string `json:"login"`
	} `json:"assignees"`
	Labels []struct {
		Name  string `json:"name"`
		Color string `json:"color"`
	} `json:"labels"`
	Milestone *struct {
		DueOn time.Time `json:"due_on"`
	} `json:"milestone"`
	Reactions *struct {
		TotalCount int `json:"total_count"`
	} `json:"reactions"`
	PullRequest *struct {
		URL      string     `json:"url"`
		MergedAt *time.Time `json:"merged_at"`
	} `json:"pull_request"`
}

// projectReason returns the reason of a pull request a project author opened
// (worklist.ProjectAuthorReason): Dependabot, the cherry-pick robot.
func (it searchItem) projectReason() (worklist.Reason, bool) {
	if it.PullRequest == nil || it.User == nil {
		return "", false
	}
	return worklist.ProjectAuthorReason(it.User.Login)
}

// othersDraft reports a draft pull request someone other than the viewer opened.
// Its author is still working on it, so it is not the viewer's work yet, whatever
// their relationship to it (mentioned, assigned, even asked to review): it stays off
// the worklist until it is marked ready for review. A hit with no author is not
// proven to be the viewer's, so it is treated as someone else's.
func (it searchItem) othersDraft(viewer string) bool {
	if it.PullRequest == nil || !it.Draft {
		return false
	}
	return it.User == nil || !strings.EqualFold(it.User.Login, viewer)
}

// repo is the hit's "owner/name".
func (it searchItem) repo() string {
	return strings.TrimPrefix(it.RepositoryURL, defaultBaseURL+"/repos/")
}

// id is the work item ID the hit maps to.
func (it searchItem) id() string {
	return "github:" + it.repo() + "#" + strconv.Itoa(it.Number)
}

// toWorkItem maps a single search hit to a work item. ok is false for a hit that
// does not belong on the worklist: another contributor's draft pull request
// (othersDraft). Ingest retires a stored copy of one (a pull request converted back
// to draft), keeping its thread, and it resurfaces once it is marked ready for
// review. FetchWorklistDetail reconciles hits across searches first and maps the
// result with workItem.
func (it searchItem) toWorkItem(reason worklist.Reason, viewer string, now time.Time) (worklist.WorkItem, bool) {
	if it.othersDraft(viewer) {
		return worklist.WorkItem{}, false
	}
	return it.workItem(reasonsFor(reason, it, viewer), now), true
}

// workItem maps a search hit, already judged to belong on the worklist, to a work
// item with the given reasons.
func (it searchItem) workItem(reasons []worklist.Reason, now time.Time) worklist.WorkItem {
	// The search/issues endpoint returns both issues and PRs; a pull_request
	// object marks a PR. Both belong on the radar, so map the type instead of
	// dropping issues.
	itemType := worklist.TypeIssue
	merged := false
	if it.PullRequest != nil {
		itemType = worklist.TypePullRequest
		merged = it.PullRequest.MergedAt != nil
	}
	repo := it.repo()
	var author, avatar string
	if it.User != nil {
		author = it.User.Login
		avatar = avatarPath(it.User.AvatarURL)
	}

	sig := worklist.Signals{
		Reasons:        reasons,
		Comments:       it.Comments,
		OpenedAt:       it.CreatedAt,
		LastActivityAt: it.UpdatedAt,
		ObservedAt:     now,
	}
	if it.Reactions != nil {
		sig.Reactions = it.Reactions.TotalCount
	}
	if it.Milestone != nil {
		sig.DeadlineAt = it.Milestone.DueOn
	}
	var colors map[string]string
	for _, l := range it.Labels {
		sig.Labels = append(sig.Labels, l.Name)
		if c := worklist.NormalizeLabelColor(l.Color); c != "" {
			if colors == nil {
				colors = map[string]string{}
			}
			colors[l.Name] = c
		}
	}

	return worklist.WorkItem{
		ID:     it.id(),
		Source: "github",
		Type:   itemType,
		GitHub: worklist.GitHubRef{
			DirectAt:    it.directAt,
			SeenAt:      it.directAt,
			IssueID:     it.IssueID,
			Number:      it.Number,
			Repo:        repo,
			Title:       it.Title,
			URL:         it.HTMLURL,
			State:       it.State,
			UpdatedAt:   it.UpdatedAt,
			LabelColors: colors,

			Draft:       it.Draft && itemType == worklist.TypePullRequest,
			Merged:      merged,
			StateReason: it.StateReason,
			Author:      author,

			AuthorAvatar: avatar,

			// The body is not stored; only what it refers to is (an empty list when it
			// names nothing, so a body edited to drop a reference drops it).
			BodyRefs: &worklist.RefList{Refs: worklist.ParseReferences(it.Body, repo, it.Number)},
		},
		Signals: sig,
		Meta:    worklist.Metadata{Origin: worklist.OriginAgent},
	}
}

// avatarHost serves GitHub avatars; a user's avatar_url points there.
const avatarHost = "https://avatars.githubusercontent.com/"

// avatarPath reduces a user's avatar_url to its path on GitHub's avatar host
// ("u/<id>" for a user, "in/<id>" for an app's bot), dropping the query, or ""
// for a URL on any other host or of any other form (worklist.NormalizeAvatarPath).
func avatarPath(avatarURL string) string {
	rest, ok := strings.CutPrefix(avatarURL, avatarHost)
	if !ok {
		return ""
	}
	path, _, _ := strings.Cut(rest, "?")
	return worklist.NormalizeAvatarPath(path)
}

// searchIssues walks a search query page by page. whole reports that the walk saw
// the query's entire match set, so an item missing from it is no longer a match.
//
// That takes more than reaching the last page. GitHub stops serving pages at the
// 1,000-result ceiling, and the match set can change while the walk runs: an item
// updated mid-walk moves to the front (sort=updated) and is served twice while
// another slips behind a page boundary; one that closes shifts the rest up a row. So
// a walk is whole only if it reached the last page with no early stop (time budget,
// rate-limit wait), GitHub never flagged a page incomplete, no page counted more
// matches than the ceiling, total_count was the same on every page, no item came
// back twice, and the distinct items collected reach that count. Anything else is
// partial: everything found is still returned, and the caller skips retirement. A
// page that fails returns the error with the pages already read.
func (c *Client) searchIssues(ctx context.Context, token, q string) (out []searchItem, whole bool, err error) {
	unsure := false // something says the walk may have missed a match
	total := -1
	seen := make(map[string]bool)
	for page := 1; page*searchPerPage <= searchResultCap; page++ {
		// Never spend the time the rest of the run still needs. The first page is always
		// attempted (an empty fetch is worse than a late one); every page after it is a
		// nice-to-have that yields to the budget.
		if page > 1 && !fitsBudget(ctx, searchTimeReserve) {
			break
		}
		if !c.search.wait(ctx, searchTimeReserve) {
			break
		}
		sr, more, err := c.searchPage(ctx, token, q, page, searchPerPage)
		if err != nil {
			return out, false, err // the pages already read, for a caller that keeps them
		}
		out = append(out, sr.Items...)
		if sr.IncompleteResults || sr.TotalCount > searchResultCap || (total >= 0 && sr.TotalCount != total) {
			unsure = true
		}
		total = sr.TotalCount
		for _, it := range sr.Items {
			key := it.RepositoryURL + "#" + strconv.Itoa(it.Number)
			if seen[key] {
				unsure = true // the set shifted between pages
			}
			seen[key] = true
		}
		if !more || len(sr.Items) == 0 {
			// The last page GitHub will serve.
			return out, !unsure && len(seen) >= total, nil
		}
	}
	// Left the loop early: the budget broke it, or the result ceiling ended it with
	// pages still to come. Either way the set is partial.
	return out, false, nil
}

// searchPage fetches one page of a search, restricted to public repositories
// (publicQuery). more reports that the API advertises a further page.
func (c *Client) searchPage(ctx context.Context, token, q string, page, per int) (sr searchResponse, more bool, err error) {
	u := fmt.Sprintf("%s/search/issues?per_page=%d&page=%d&sort=updated&order=desc&q=%s",
		c.baseURL, per, page, url.QueryEscape(publicQuery(q)))
	resp, err := c.apiDo(ctx, token, u)
	if err != nil {
		return sr, false, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	// Record the budget and the next-page link before the body is discarded.
	c.search.note(resp.Header)
	more = hasNextPage(resp.Header)
	status := resp.StatusCode
	resp.Body.Close()
	if rerr != nil {
		return sr, false, rerr
	}
	if status != http.StatusOK {
		return sr, false, fmt.Errorf("status %d", status)
	}
	if err := json.Unmarshal(body, &sr); err != nil {
		return sr, false, err
	}
	return sr, more, nil
}

const (
	// gateConcurrency bounds the visibility checks ingest runs at once.
	gateConcurrency = 8
	// gateTimeReserve is the slice of the run's remaining time ingest's visibility
	// checks leave for persisting the fetch. It is smaller than searchTimeReserve on
	// purpose: pagination stops at that reserve, and the hits it has collected by
	// then are worth nothing unless their repositories can still be checked. What
	// follows the write-back (enrich, rank) is best-effort and budgets itself.
	gateTimeReserve = 30 * time.Second
)

// publicHits keeps the items whose repository passes the public-only gate. confirmed
// is false when any repository's check had no answer (a timeout, a rate limit, the
// run's time budget): its items are left out, and the caller must not treat the
// fetch as the whole open set. A definite answer (private, not found, refused) drops
// the items without that. extraRepos are checked alongside (the repositories of the
// draft observations, Fetch.OthersDrafts), and every verdict is returned.
func (c *Client) publicHits(ctx context.Context, token string, items []worklist.WorkItem, extraRepos []string) (kept []worklist.WorkItem, verdicts map[string]verdict, confirmed bool) {
	var repos []string
	verdicts = make(map[string]verdict)
	add := func(repo string) {
		if _, ok := verdicts[repo]; !ok {
			verdicts[repo] = verdictUnknown
			repos = append(repos, repo)
		}
	}
	for _, it := range items {
		add(it.GitHub.Repo)
	}
	for _, repo := range extraRepos {
		add(repo)
	}
	// The checks stop gateTimeReserve before the run's deadline, in flight or not:
	// a repository left unchecked stays unknown rather than spend what the write-back
	// needs.
	gctx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		gctx, cancel = context.WithDeadline(ctx, deadline.Add(-gateTimeReserve))
		defer cancel()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, gateConcurrency)
	for _, repo := range repos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if gctx.Err() != nil {
				return
			}
			r := c.checkRepo(gctx, token, repo)
			v := r.verdict
			if r.invalid {
				// A name gofer cannot put in a request was never checked: that says
				// nothing about the item, so it must not let the fetch count as complete.
				v = verdictUnknown
			}
			mu.Lock()
			verdicts[repo] = v
			mu.Unlock()
		}()
	}
	wg.Wait()
	confirmed = true
	for _, v := range verdicts {
		if v == verdictUnknown {
			confirmed = false
		}
	}
	kept = items[:0]
	for _, it := range items {
		if verdicts[it.GitHub.Repo] == verdictPublic {
			kept = append(kept, it)
		}
	}
	return kept, verdicts, confirmed
}

// hasNextPage reports whether a response's Link header advertises a further page.
// It is the API's own end-of-results signal, so pagination never guesses from a
// short page or spends a request discovering an empty one.
func hasNextPage(h http.Header) bool {
	for _, link := range h.Values("Link") {
		for _, part := range strings.Split(link, ",") {
			if strings.Contains(part, `rel="next"`) {
				return true
			}
		}
	}
	return false
}

// searchBudget mirrors the search API's own rate limit — 30 requests per minute for
// an authenticated user, a separate and far smaller budget than the 5,000/hour core
// limit — as advertised by the last search response. Paging consults it BEFORE each
// request, so a multi-page walk pauses politely instead of walking into a 429 and
// relying on retries to dig itself out. The reactive half is still there: the
// client is httpretry-wrapped, which honors Retry-After on a 429 that slips through.
//
// It does not model GitHub's secondary (abuse) rate limit, which arrives as a 403;
// staying inside the primary budget is what avoids provoking it.
type searchBudget struct {
	mu        sync.Mutex
	known     bool
	remaining int
	resetAt   time.Time
}

// note records the rate-limit state a search response advertised. Responses without
// the headers (a test stub, a proxy that strips them) leave the budget unknown, which
// simply disables the proactive pause.
func (b *searchBudget) note(h http.Header) {
	remaining, errR := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	reset, errT := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if errR != nil || errT != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.known, b.remaining, b.resetAt = true, remaining, time.Unix(reset, 0)
}

// wait pauses until the next search request is within the API's budget. It reports
// whether pagination should continue: false when the run was cancelled, or when the
// pause would not fit in the run's remaining time — in which case the caller keeps the
// pages it already has rather than sleeping into its own deadline.
func (b *searchBudget) wait(ctx context.Context, reserve time.Duration) bool {
	b.mu.Lock()
	known, remaining, resetAt := b.known, b.remaining, b.resetAt
	b.mu.Unlock()
	if !known || remaining > 0 {
		return true
	}
	d := time.Until(resetAt)
	if d <= 0 {
		return true
	}
	if d > maxSearchWait {
		d = maxSearchWait
	}
	if !fitsBudget(ctx, d+reserve) {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// resetIn is how long until the search budget resets, as last advertised.
func (b *searchBudget) resetIn() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return max(time.Until(b.resetAt), 0)
}

// fitsBudget reports whether ctx has room for d before its deadline. A context
// without a deadline always fits.
func fitsBudget(ctx context.Context, d time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) > d
}

// ItemRead is FetchItem's result: the item as GitHub reports it now.
type ItemRead struct {
	// Item is the issue or pull request mapped as a search hit is (searchItem.workItem),
	// under the repository's canonical name. Its reasons are what the payload proves:
	// author, assignee, and for a pull request a review requested of the viewer by
	// name (requested_reviewers), else the generic ReasonInvolved. A team request is
	// never attributed to the viewer: the read does not say who is on the team.
	Item worklist.WorkItem
	// OthersDraft reports another contributor's draft pull request
	// (searchItem.othersDraft), which does not belong on the worklist.
	OthersDraft bool
}

// FetchItem reads one issue or pull request directly, rather than through search, so
// a one-item refresh sees its current state whatever the search index says. The
// repository must pass the public-only gate first. For a pull request the pull
// itself is read after the issue, and that one later snapshot supplies every field
// the two share (state, merge, draft, title, labels, assignees, author, milestone,
// comment count, update time), so a pull request that changes between the reads is
// never recorded half from each, and a lagging issue answer can never stamp its older
// fields with the pull's newer time. The issue supplies only what the pull does not
// carry: its reactions. A failed read of either fails the whole read rather than
// guess.
func (c *Client) FetchItem(ctx context.Context, token, repo string, number int, viewer string) (ItemRead, error) {
	repo, err := c.gate(ctx, token, repo)
	if err != nil {
		return ItemRead{}, err
	}
	body, err := c.getIssue(ctx, token, repo, number)
	if err != nil {
		return ItemRead{}, err
	}
	var it searchItem
	if err := json.Unmarshal(body, &it); err != nil {
		return ItemRead{}, fmt.Errorf("decode issue: %w", err)
	}
	if at := c.repoFromAPIURL(it.RepositoryURL); at != "" && !strings.EqualFold(at, repo) {
		// The issue read was answered from another repository (the item was
		// transferred, and getIssue confirmed that one public), where it may have
		// another number: the item is no longer at this path. Report where it is, so
		// a caller sees the move and leaves it to a full refresh, never stores it
		// under this path.
		return movedRead(it, at, viewer), nil
	}
	if it.Number != number {
		return ItemRead{}, fmt.Errorf("github answered with item %d for %d", it.Number, number)
	}
	var issueNode struct {
		NodeID string `json:"node_id"`
	}
	_ = json.Unmarshal(body, &issueNode)
	from := readFrom(it)
	if it.PullRequest != nil {
		pbody, err := c.getPull(ctx, token, repo, number)
		if err != nil {
			return ItemRead{}, err
		}
		// The pull's fields share the search item's names; merged_at and the requested
		// reviewers are its own.
		var pr struct {
			searchItem
			MergedAt           *time.Time `json:"merged_at"`
			RequestedReviewers []struct {
				Login string `json:"login"`
			} `json:"requested_reviewers"`
		}
		if err := json.Unmarshal(pbody, &pr); err != nil {
			return ItemRead{}, fmt.Errorf("decode pull request: %w", err)
		}
		if pr.Number != number || pr.State == "" {
			return ItemRead{}, fmt.Errorf("github answered with pull request %d (state %q) for %d", pr.Number, pr.State, number)
		}
		// The two reads are combined only when both positively name one pull request:
		// a pull request's node ID is its issue's, so a path that changed hands
		// between them shows as two node IDs, and an answer naming none proves
		// nothing. Either way nothing is combined (the stored item stands).
		var pullID struct {
			NodeID string `json:"node_id"`
			Base   struct {
				Repo struct {
					FullName string `json:"full_name"`
				} `json:"repo"`
			} `json:"base"`
		}
		_ = json.Unmarshal(pbody, &pullID)
		if issueNode.NodeID == "" || pullID.NodeID != issueNode.NodeID {
			return ItemRead{}, ErrItemChanged
		}
		// The same pull request, but it must still be at this path: the repository can
		// be renamed or the pull redirected between the reads. The pull's base
		// repository is where it lives; one the pull does not name proves nothing.
		switch at := pullID.Base.Repo.FullName; {
		case at == "":
			return ItemRead{}, fmt.Errorf("github answered pull request %d without its repository", number)
		case !strings.EqualFold(at, repo):
			at, err := c.gate(ctx, token, at)
			if err != nil {
				return ItemRead{}, err
			}
			if !strings.EqualFold(at, repo) {
				pr.searchItem.IssueID = it.IssueID
				pr.searchItem.PullRequest = it.PullRequest
				return movedRead(pr.searchItem, at, viewer), nil
			}
		}
		issue := it
		it = pr.searchItem
		it.IssueID = issue.IssueID // the pull's own id is another number
		it.StateReason = ""        // an issue's close reason; a pull request has none
		it.RepositoryURL = issue.RepositoryURL
		it.Reactions = issue.Reactions
		it.PullRequest = issue.PullRequest
		it.PullRequest.MergedAt = pr.MergedAt
		for _, r := range pr.RequestedReviewers {
			if strings.EqualFold(r.Login, viewer) {
				from = worklist.ReasonReviewRequested
				break
			}
		}
	}
	it.directAt = time.Now()
	wi := it.workItem(reasonsFor(from, it, viewer), time.Now().UTC())
	// The canonical name the gate confirmed, not repository_url, which names the API
	// host it was served from.
	wi.ID = "github:" + repo + "#" + strconv.Itoa(number)
	wi.GitHub.Repo = repo
	return ItemRead{Item: wi, OthersDraft: it.othersDraft(viewer)}, nil
}

// movedRead is FetchItem's report of an item GitHub serves under another repository
// now (repo, confirmed public): its ID and repository name where it is, never the path
// that was read.
func movedRead(it searchItem, repo, viewer string) ItemRead {
	it.directAt = time.Now()
	wi := it.workItem(reasonsFor(readFrom(it), it, viewer), time.Now().UTC())
	wi.ID = "github:" + repo + "#" + strconv.Itoa(it.Number)
	wi.GitHub.Repo = repo
	return ItemRead{Item: wi}
}

// Login returns the authenticated user's GitHub login.
func (c *Client) Login(ctx context.Context, token string) (string, error) {
	body, err := c.get(ctx, token, "/user")
	if err != nil {
		return "", err
	}
	var u struct {
		Login string `json:"login"`
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return "", err
	}
	if u.Login == "" {
		return "", fmt.Errorf("github: empty login")
	}
	return u.Login, nil
}

func setHeaders(req *http.Request, token string) {
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gofer-agent")
}
