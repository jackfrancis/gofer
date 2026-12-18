# AGENTS.md — gofer project context

Canonical, tool-neutral context for humans and AI agents working in this repo.
Keep it current.

## What this is

gofer is a lean, secure Go backend for **GitHub worklist management**. It retrieves
a user's GitHub work (issues, PRs, comments, reviews), persists it, and decorates
each item with agent-derived metadata (relevance, impact, engagement, urgency →
rank). A landing page renders the user's work ordered by that metadata.

**Agent runs execute on AEI.** gofer is an opinionated application stack for its
mission with the agent-runtime layer factored out behind a single seam
(`ingest.Dispatcher`). The selected backend is the Agent Execution Interface (AEI,
`github.com/jackfrancis/agent-execution-interface`), in `internal/runtime/aei`: the web
tier dispatches each run to a pre-installed AEI control plane, which launches gofer's
runtime image (`cmd/runtime`) per run on the substrate the app's provider class names.
gofer needs AEI on the cluster and does not run standalone. A backend is still purely
additive — a package under `internal/runtime/<name>` plus one wiring line in
`cmd/server`, with no change to gofer's interfaces (see `internal/runtime` for the
contract).

The `gofer-clean` branch keeps the backend-less prototype (no-op dispatcher wired), as
a reference for the seam with nothing plugged in.

## Tech & layout

- Go 1.26.0. gofer imports its own packages, a few libraries (goldmark, bluemonday,
  prometheus, oauth2, yaml.v3, modernc.org/sqlite — pure Go, so `CGO_ENABLED=0` holds), and AEI's two stdlib-only SDK modules (the app SDK
  `sdks/go/aeiapp` to dispatch, the runtime SDK `aeiruntime` for the agent binary).
  Those are consumed through `replace` directives in `go.mod` pointing at a SIBLING
  checkout (`../agent-execution-interface`), so the build needs that checkout present
  until AEI is published. gofer imports no provider and no client-go.
- Module: `github.com/jackfrancis/gofer`.

```
cmd/server/          web tier entrypoint (HTTP, UI); selects the backend
cmd/runtime/         agent runtime entrypoint (one-line shim over internal/runtime/aei)
cmd/snapshot/        takes and prunes data-volume snapshots (the backup CronJob runs it from the web image)
hack/restore/       guarded restore script + fake-kubectl regression tests (make restore)
hack/aeicheck/      the deploy-time AEI checks (dispatch listener, class tenant, identity grant) + fake-kubectl tests (make aei-check)
hack/registrypurge/ the old-image purge: cron check, image locking (protect.sh) + fake-az/kubectl tests (make registry-purge-apply, registry-protect)
internal/runtime/    the backend contract (doc.go)
internal/runtime/aei/  the AEI backend: dispatcher (aei.go) + workload entrypoint (workload.go)
internal/config/     env configuration
internal/principal/  Principal{Kind, Subject, ActingUserID, Scopes}
internal/identity/   run-credential authority (Ed25519); web verifies, AEI mints
internal/vault/      delegated provider tokens; vended via internal/api credential broker
internal/ingest/     Dispatcher seam (THE runtime socket) + the reference NoopDispatcher
internal/agent/      agent-runtime WORKLOAD (the runtime runs it per run)
internal/worklist/   WorkItem + Metadata, Store + Ingestor seams, sort, scoring
internal/worksession/  work sessions: a conversation about the radar items a filter selects, keyed by the filters + those items (ADR 0015)
internal/auth/       OAuth provider wiring + login/callback
internal/authn/      RequireAuth / RequireScope (cookie OR bearer)
internal/session/    HMAC-signed cookie sessions; Store seam for authenticated sessions
internal/storage/    SQLite persistence: worklist, encrypted vault, sessions (web tier only)
internal/snapshot/   CSI VolumeSnapshot take/wait/prune over raw HTTP (no client-go)
internal/api/        JSON handlers: worklist, agent sink, credential broker
internal/server/     web-tier router + middleware
internal/webui/      landing page
internal/github/     GitHub client (workload-only)
internal/checkout/   unpack a repo tarball safely; search/list/read it (workload-only)
internal/prow/       read a Prow job's public logs/artifacts from GCS, allowlisted (workload-only)
internal/llm/        LLM ranking / converse (workload-only)
internal/markdown/   render + sanitize assistant Markdown
internal/comment/    bulk comment (from the radar, or one item's thread): post the user's comment with the write grant, and approve after it (Approve PR); @ suggestions; create a pending review from a confirmed draft (web tier, ADR 0009, ADR 0010, ADR 0012, ADR 0013); Add Work's read of one item (Finder)
internal/ghcomment/  the web tier's only GitHub client: public check, post a comment, list assignees, read one issue (Add Work), create a pending review, approve a pull request
internal/k8sorg/     Kubernetes org membership: parse kubernetes/org's org.yaml; the web tier's daily roster (ADR 0014)
internal/metrics/    Prometheus metrics
Dockerfile           web-tier image
Dockerfile.runtime   agent-runtime image (AEI launches it per run)
deploy/k8s/base/     app manifests: namespace, SA, config, statefulset (+ data PVC), service
deploy/k8s/overlays/dev/  base + agentapp.yaml (gofer's AEI dispatch registration)
deploy/k8s/backup/   optional snapshot CronJob + RBAC (`make backup-apply`)
deploy/k8s/model-gateway/  optional model gateway: agentgateway holds the model key + a shared budget (`make model-gateway-apply`)
internal/modelgateway/  end-to-end check of that gateway against the real binary (`make model-gateway-test`)
deploy/k8s/tls/      HTTPS: ACME Issuer, Traefik allow-list, Ingress (make deploy TLS_HOST=...)
```

## The runtime socket (what the agent runtime plugs into)

gofer builds the full *intent* of every agent action and hands it to a seam. The AEI
backend fills each one:

| Seam | gofer's side | The AEI backend |
| --- | --- | --- |
| `ingest.Dispatcher` (`Submit`/`Status`) | constructs each `RunSpec` | `aei.Dispatcher` POSTs it to the aei-controller (`AEI_DISPATCH_ENDPOINT`) as the `AgentApp` named by `AEI_APP`, on its dispatch listener (`:8081`), authenticating with a ServiceAccount token projected for the `aei-dispatch` audience (`AEI_DISPATCH_TOKEN_PATH`), from a web pod labelled `agents.x-k8s.io/dispatch-client: "true"` (AEI's NetworkPolicy admits only those to `:8081`) |
| `agent.Vendor` / `agent.Sink` | `agent.NewPlaneClient`: one HTTP client to the `/agent/*` plane | the runtime uses it with its run credential (vend a credential, read/write the worklist) |
| `agent.Run` (`internal/agent`) | the workload | `aei.RunWorkload` (`cmd/runtime`) executes it per run, out-of-process |
| `identity.Authority` | verify-only (`internal/identity`, `MINT_PUBLIC_KEY`) | AEI's control plane owns the keypair and is the sole minter |

`ingest.RunSpec` is the provider-neutral run intent (task ref, parameters, scoped
identity, deadline). gofer constructs one for `github-ingest` (backfill/refresh) and
`github-converse` (Discuss / review, and a work session turn) and submits it to the `Dispatcher`. The backend
contract is in `internal/runtime`; the selection point is in `cmd/server`.

AEI itself (the aei-controller in `aei-system`, the `agents.x-k8s.io` CRDs, the signing
authority, and an `AgentProviderClass`) is installed from the AEI repository, not by
gofer. gofer's `AgentApp` (`deploy/k8s/overlays/dev/agentapp.yaml`) names a provider
class by capability; the default is `isolated` (agent-sandbox pods under gVisor, run in
the namespace AEI derives for gofer, `gofer-gofer-runtime-<hash>`), and `k8s-job` is the
lighter alternative.

## The domain (100% gofer's own, unaffected by the runtime)

`WorkItem{GitHubRef + Metadata}`. Axes relevance/impact/engagement/urgency → rank →
priority band. Server-side sort. Scoring is a pure function of an item's Signals, so
the worklist is re-scored at read time. Job types the workload implements:
github-ingest, github-enrich, llm-rank, github-converse, github-research.

Ingest leaves out another contributor's draft pull request, whatever the user's
relationship to it (`github.searchItem.othersDraft`); the user's own drafts stay.

Every open pull request a project author opened in a project on the radar is on
the radar too. The project authors are `worklist.ProjectAuthors`: Dependabot
(`DependabotLogin`, `ReasonDependabot`) and the Kubernetes cherry-pick robot
(`CherryPickLogin`, k8s-infra-cherrypick-robot, `ReasonCherryPick`); add one there,
with its reason's weight and wording in `score.go`. A project is a repository holding open work a relationship search (involves:,
review-requested:) returned, by canonical name. The fetch chooses what to search
from those hits reconciled as it reconciles them (`github.reconcileHits`, once over
them alone; a closed copy, another contributor's draft, an unsettled path and a
project author's hit make none), and both its passes share one path-read budget
(`pathReads`, `maxPathReads`, a path read once); a path the first leaves unsettled
leaves the fetch incomplete. It searches them for each project author in turn (`github.projectQueries`: its
`Search` qualifier, such as `author:app/dependabot`, since GitHub does not OR
`author:`, the projects as `repo:` qualifiers, split so no query passes GitHub's
256 characters with `is:public`) after the gate, whose verdicts
stand: only a hit under a name it has not judged is checked again, and a repository
left unconfirmed keeps the fetch incomplete. The searches are optional: they run on
a context ending `gateTimeReserve` before the deadline and none starts inside
`searchTimeReserve` of that; one that fails, is cut short or never starts leaves
the fetch incomplete, never failing it, and keeps the pages it read
(`searchIssues` returns them with its error). The fetch drops no update: it names
the hits and drafts only a project author search returned (`Fetch.ProjectOnly`)
and the projects it searched (`Fetch.ProjectSearched`), and ingest judges them
last, after `relocate` (`agent.settleProjects`), from the final state of the
user's own work by issue ID (with `sameItem` for legacy copies at the same path).
A relationship hit qualifies if a final write for it is open and not another
contributor's draft, or, with no write, if a stored live copy qualifies. This
keeps a newer ready copy over a stale draft without letting Add Work's exception
for someone else's draft extend to other updates in that repository. Projects
are compared by canonical name (a stored row under a former name, through
`Fetch.Renamed`). When a project leaves the radar, a complete fetch retires its
open project-only updates, even stale ones omitted from the write. A partial
fetch normally leaves them as stored, dropping only the retirements `relocate`
made for the skipped move. Direct reads still count: a different occupant
displaces the previous one, and if either end of a tracked update's move changed
hands, the update moves to its observed address. The read proves where it is,
not that involvement ended. A new, untracked update displacing another item is
recorded retired. A closed or merged update is retired with its state whether
or not its project remains. The owner's add applies only to the same item.
When a project was not searched, a stored project-author PR absent from the
results stays as stored unless the batch observes it elsewhere or records an
occupant at its canonical address. An address alone never transfers owner state.
An item's reasons are the searches' membership merged across its
copies and what the winning copy's payload proves (`github.reasonsFrom`: author,
assignee, project author), so an older copy's assignment never outlives a newer
copy. A project author's reason (`worklist.IsProjectReason`; relevance 0.3, the
weakest) is read from the payload (`worklist.ProjectAuthorReason` on the author,
case ignored, pull requests only, `github.searchItem.projectReason`), so every
search and direct read carries it; it is not involvement: an involves: hit keeps
`ReasonInvolved` beside it, while the project author search and a direct read (`github.readFrom`) prove
none, and cannot disprove any either: wherever a direct read replaces a copy
(`withHitMembership`, `returning`, the one-item refresh), and after a partial
involves: pull request search (`github.Fetch.InvolvesComplete`, which the issue
search does not affect; `reconcileFetched`), the involvement the store or that copy
recorded is kept (`agent.withInvolvement`) until a whole search replaces the
reasons. `ReasonInvolved` is only the residue of what is not known more
specifically: beside `ReasonCommented` (or another specific involvement) it goes,
in `withInvolvement` and `agent.upgradeInvolved`, so one involvement never counts
twice. Enrich drops a carried review request the timeline shows ended before it
adds `ReasonCommented` to an item the user spoke on, including one carrying only
a project reason (`agent.upgradeInvolved`).

Every copy of an item, a search hit, a direct read, a stored row, an archive, is
weighed by one order (`agent.newerState`, mirrored by `github.newerState` for the
fetch's own copies): a merge is final (a merged copy beats an unmerged one, whatever
the times); otherwise the later `updated_at` wins; on a same-second tie (GitHub's
timestamps are to the second) a direct read this run made beats any other copy,
since it is current; between copies of one kind a closed copy beats an open one,
then a draft a ready one. Whether a snapshot is a direct read travels with its
fields (`GitHubRef.DirectAt`, set by the GitHub client on `FetchItem`, `Item` and the
contested-path read, never sent or stored), so whichever stage keeps or replaces a
snapshot keeps or replaces its source with it; `AtPath` proves only which item
holds a path. The owner's add is one such copy: Add Work records the GitHub version
it read open (`WorkItem.AddedSeen`, owner state moving with `AddedAt`), and ingest
weighs an open added row as open at that version (`agent.withAddedViews`, in the
full refresh and the single-item refresh alike), never against `AddedAt`, gofer's
save time. A version dates only the fields it supplied: an add on a row already on
the radar records the state, title and version it read together, when newer than
the stored version (`worklist.AddItem`). A hit whose payload says closed or merged
(`github.searchItem.closed`: GitHub's index can keep matching an item as `is:open`
for a while after it closed, while the payload is current) stays a hit, so every
rule below applies to it as to an open hit, and whatever the reconciliation leaves
closed or merged is retired, partial fetch or not, keeping a retired copy's
retirement time (`agent.retireClosed`, `agent.retiredSince`). A same-second tie
between a stored state and a hit of the other kind is read directly first
(`agent.resolveTies`, both directions), and every read ends in one write per item
(the hit replaced by the read, or the stored state held), so the add and owner
state ride on it; a read naming another GitHub issue ID than the hit is a path
conflict (a stored row known to be the hit's item is displaced and retired, one of
unknown identity stays and the hit is dropped), and an unconfirmed close is held as
stored. The draft exclusion applies only to items the owner did not add, matched by
immutable issue ID (`agent.addedIssues`). A read of an added item that names
another issue ID displaces the stored row without recording the other item's state
on it; where a direct read of the fetch settled that path to the same other item
(closed, `github.Fetch.Closed`, after a search returned it), it is a later copy of
that item, kept when newer (`agent.withOtherReads`: a merge confirmed after the
close replaces it, so a stale open hit cannot resurface it; a reopen joins the hits
with the relationships both copies prove, and the fetch's observations
(`Fetch.Items`), so the review search's membership (`reviewHits`) and relocation
read it like any hit; nothing of the added item
moves to it),
and one at a renamed repository's new path settles the search's observation
there, a hit or another contributor's draft, by the same order
(`agent.withMovedReads`); the read proves where the item is even when its state is
older, and relocation weighs it against the stored row. Several stages can each
produce a write for one path; before relocation and the write-back the occupant is
decided first, from the reads (the item the latest direct read of the path named,
by `GitHubRef.SeenAt`, which a write keeps whichever snapshot supplies its state,
apart from `DirectAt`, which marks a state that is a read's; every read of the
item at its path counts, recorded before deciding what it writes, so a read whose
state is older than the store's (closed, or open and held by `keepNewerState`)
still names the occupant (`readAdded`'s `seen`); a
read is bound to the item it names, by issue ID or else type and creation time; writes of any other item there, a displaced item's retirement
included, are dropped), and only then one version within that item by the same
order (`agent.oneWritePerItem`), so batch order, which only frees add slots first,
never decides which item holds a path or its state. A write's own retirement carries the owner's add as the
run read it (`reconcileFetched`, also for a contested read's close), so it passes
`StaleRetirement`, and a move whose write would be a stale retirement is dropped
whole, moving nothing, writing nothing at its destination, and not counting as a
write there (`MergeRunItems`, web tier). Copies are
grouped by GitHub item (issue ID), across searches and paths, and reasons are merged
only within one item; the review search's membership is recorded by issue ID, so it
follows its item and never lands on another. Each item is kept under its
repository's canonical name, as the public-only gate reports it (a hit under a
former name is that item at its new path, `github.Fetch.Renamed`). Every
observation passes the gate before a copy is chosen, so a copy under a former name
GitHub no longer serves never displaces a public copy of the same item. When two
GitHub items claim one path, a direct read of the path decides which is there
(`github.issueAt`, an issue read through `getIssue` like any other, so an answer
naming another repository supplies nothing; at most `maxPathReads` a fetch, stopping
`gateTimeReserve` before the deadline so the rest of the fetch is written), never
which was updated last, and the read is a copy of that item like any hit: newer, it
wins (with what its payload proves, author and assignee, the review search's
membership kept apart), and closed, no hit stands for the path and the close is
reported (`github.Fetch.Closed`) and recorded with its state and time
(`agent.confirmedClosures`, with `AtPath`, the read's proof, so it also records an
archived item's return closed), so an older open hit later cannot undo it; unsettled,
neither is kept and the fetch counts as incomplete (the review search too). Ingest
marks each observation whose issue ID a stored row under another ID records
(`agent.relocate`, `GitHubRef.Relocate`, write-only), and the merge
(`worklist.MergeRunItems`) moves the item's thread, read cursor, hidden flag, the
owner's add (`AddedAt`, so an added item stays added under its new name) and
creation time to it from the row that holds them (what a refresh carries, such as a pending review
request after a partial review search, comes from that item's live row by issue ID,
from its active row before any retired copy, whether the new ID holds a retired
copy of it, a rename and back, or no row, `agent.reconcileFetched`), chosen by issue ID inside the
store's transaction (`worklist.HoldsOwnerState` on the full rows, never the run's
threadless read; a live row before an archive, so a source archived by an earlier
write-back chunk of the same refresh is still found; an empty archive of the item at
its own path confirms its return but never stands in for the row holding its
state), whenever its own row is
absent, another item, or the same item holding no conversation (a rename and back),
and even when another item takes the old path in the same batch; never over a
conversation the destination holds, and the source is left retired empty (archived
empty when the path was reused). A move never rolls the state back: when a stored
row of the item records a newer state (a confirmed merge), the write is that row's
snapshot at the new path, with its labels, relationships and radar eligibility (a
close or another contributor's draft retires it), as a confirmed return is written
(`agent.returning`). Any other live row of an observed item (its former address)
is retired, partial fetch or not, whether or not it held a conversation to move. A
row under a former name whose canonical path now holds another GitHub item
is retired, partial fetch or not. The fetch still
counts as complete, and it names the drafts it saw with their `updated_at`
(`github.Fetch.OthersDrafts`), so a stored PR converted back to draft is retired
(thread kept) even by a partial refresh (`agent.retireDrafts`), and resurfaces once
marked ready for review. Retiring one records the confirmed state (`Draft`, and
`GitHub.UpdatedAt` advanced to the draft result's, `agent.retireDrafts`); a draft
with no stored row is stored already retired, never on the radar, to remember it.
The stored GitHub state never moves back in time: a hit older than it
(`agent.newerState`, which compares only copies of the same GitHub item,
`worklist.SameGitHubItem`, so a new item at a reused number is never held back by
the old one's state; a merged state always newer than an unmerged one, and on a tie
a closed state beating an open one and a draft a ready copy; a recorded close tied
with an open hit is settled by a direct read, `agent.resolveTies`, whose answer, not
the hit, is written: a genuine reopen resurfaces with the read's fields, another
contributor's draft stays retired with that state recorded, a closed read keeps the
close and records any newer state it confirms (a merge since), and an older, failed
or unreached read keeps the close; at most `maxTieReads` a refresh, inside the run's
time less `tieReserve`, so the rest of the refresh always lands) does not write its GitHub fields
(`agent.keepNewerState`), though it still counts as open for retirement, so an older
ready copy can neither reopen a draft nor roll back the time a later draft result is
judged against. Which searches matched is current even when a payload is not, so a
stale hit of a live item still carries its review-request membership onto the stored
item (`agent.withReviewMembership`), reconciled as any hit's is. A stale hit that
changes nothing is not written, but the run still goes on to enrich (CI can move on
the same commit, and a request kept by a partial search needs the timeline read): an
empty write-back never means nothing to enrich. A stale hit of a retired item writes
nothing. A draft result never retires a stored ready PR GitHub updated strictly later
(`agent.readyAfterDraft`): the search index lagged it. Draft observations pass the
public-only gate like hits, so one from a repository not confirmed public is
evidence of nothing.

Add Work (`internal/webui/addwork.go`, `worklist/added.go`, `agent/added.go`): a box
on the radar, between the filters and the count, takes a github.com issue or pull
request link or `owner/repo#number` (`parseWorkRef`). Its redirect back to the radar
names the outcome, the item's path and which GitHub item it is (`add`, `ref`, and
`added`, its `worklist.Identity`; `addQuery`): an item the add put on the radar (new,
or retired and back) is pinned above the ranked list for that page in place of the
notice (`addedPin`, `pinnedRow`), moved out of the ranked list or the Waiting section
so it shows once, counted by the title search when it matches but never hidden by it
(`data-search-keep`, search.js: it is the add's confirmation), and shown even where the filters leave it out (then with no
comment checkbox and no work session membership, `itemRow.Unscoped`, and outside the
count, though its references' label colors are still in the stylesheet). A
background swap reads the same URL, so it stays pinned while its refresh lands; its
refresh buttons post the add back (`refreshControl.Pin`, `pinReturn`), so the radar
they return to pins it again; and a swap that would change whether the filters select
it (`data-pin-scope`) waits while the user holds anything in it (reload.js
`pinHeld`), as a changed bulk selection waits. A plain visit shows it in its place.
An item already stored (on the radar or hidden) keeps the notice, which links its
thread for that GitHub item (`AddWorkThread`, `addedThreadURL`: the thread page's
`item` parameter, `threadItem`); the thread page shows, and marks read, nothing when
the item at the path is not the one a link names (`threadFor`), so a link a page still
shows cannot open another item's thread. The background swap never holds the notice
(`data-swap-follow`, reload.js): it takes the render's, so a link the render dropped
goes even while it has the focus, which then stays on the notice (or on the
render's copy of the link, when it kept it). Either only while the row at the path is the GitHub item
the add read (`isAddedItem`: positively, for a pin); after GitHub put another item
there, the notice stands alone. The web tier reads it once with
the user's READ credential (`comment.Finder` over `ghcomment.Client.Issue`, which
checks the repository is public first), refuses anything closed, private or missing,
and stores it with `worklist.AddItem` in one store update: a new item (ID from
`worklist.GitHubItemID`, the canonical name GitHub answered with) or a retired one
coming back is flagged `AwaitingRefresh` with no score, and a refresh is asked for as
Unhide asks (`RefreshFollowUp`); an item already on the radar only gains the mark; a
hidden one in the hidden section is left alone (Unhide brings it back), and a hidden
one gofer retired is put back in the hidden section, still hidden, now that GitHub
shows it open, with its last known CI (`AddHiddenReopened`). A path names where an
item is, not which: Add Work reads the issue ID and creation time too, and when the
row stored at the path is another GitHub item (`SameGitHubItem`), it archives that
row with its conversation and stores the item as new, never writing one item's
fields onto another, unless the item was itself archived from that path
(`OwnerArchives`): then, as the merge brings a returning item back, its archives'
owner state comes home and the archives keep none of it. Both restore every piece
of owner state from the archives that hold it (`OwnerArchives`, `OwnerStateOf`:
the conversation is every turn any archive holds, once (`mergeConversations`):
each copy is first made self-describing (`selfKeyed`: a turn stored before IDs gets
a stable ID, the same in every copy of its item and never another item's, since a
reply is routed by turn ID across rows (`legacyTurnID` within `turnNamespace`: the
item's issue ID whenever a copy or the returning item supplies it, since two items
can be created in the same second, else its type and creation time), and every position reference in its copy, a
reply's `ReplyTo`, a synthesis request's `Reviews`, the read cursor, names it, as do
the links positions implied, a legacy reply's question and a legacy synthesis
request's reviews, stated as none (`noTurn`) where the source had none to name, so
the merge never infers one from a turn it placed next to them); then each copy is spliced in its own order (`spliceThread`: a
missing turn goes after the turn before it in its copy and past unrelated turns no
later than it, so a reply follows its question whatever a retry did to a turn's
time), a turn both hold keeps a hide either copy made and the furthest state of a
draft receipt both record for one attempt, a submission never undone
(`reconcileTurn`, `mergeReceipt`), a
merged-in copy's visibility revisions move past the thread's, and a draft-review
request stops claiming to know what changed since it was saved (`ReadRevKnown`);
read only if some copy's cursor names the merged latest reply; the hidden flag from any that
carries it; the add the latest; the creation time the earliest), never one archive
whole: an item archived before GitHub's issue ID was recorded and again after it
has two archive keys, often at one GitHub version, and each may hold turns the
other lacks, or a hidden flag the owner set on its read-only page. Archiving onto a
key that already keeps the same item's owner state gathers it in (`archiveOver`;
a key another item holds gets a `~n` suffix), so no archiving overwrites a
conversation. The add records the GitHub version it read open (`WorkItem.AddedSeen`, which ingest compares states
with; its GitHub fields carry no update time, so the refresh always writes its own).
`WorkItem.AddedAt` is the owner's state:
`MergeRunItems` keeps the stored one and clears a run's claim, so no run adds or
untracks an item, and derives `ReasonAdded` from it whatever the run sent
(`SyncAddedReason`). A write that would retire an added item is dropped unless its
run read the AddedAt stored now (`StaleRetirement`), so a refresh that read the item
before the add cannot take it off the radar (and a runtime that does not know
AddedAt never retires one). An owner has at most `MaxAddedItems` open added items,
checked on every add and when a search finds a retired added item open again (past
the bound it comes back as an ordinary item, or, another contributor's draft, stays
retired and added); a retirement in the same write-back frees its slot first, each
item counts once however often a write-back names it (the last write, as the store
applies it), and ingest writes retirements before anything else, so one in a later
chunk still counts.
Ingest never retires an added item by absence (`retireMissing` and `retireDrafts`
skip it, so another contributor's draft the owner added stays): every open added item
the searches did not return is read directly (`agent.readAdded`, `github.Client.Item`,
through the public-only gate, `ReasonAdded` beside the relationships its payload
proves to `Fetch.Viewer`); an open one joins the hits, one GitHub shows closed (an explicit
`closed` state; any other is no answer) or gone (`github.ErrItemGone`: 404, 410, not
public, or transferred to another number or to a repository GitHub says is private
or answers 404/410 for, never a 403 or a redirect gofer refused to follow; or
answering under another repository) is retired, partial fetch or not, and any other
failure leaves it as stored. An added item the searches saw as another contributor's
draft is not read: that observation joins the hits as it is, keeping a review request
the search showed, which a direct read cannot, and reopening it if gofer retired it. A retired added item is no
longer read; adding it again brings it back. Search hits of an added item carry
`ReasonAdded` too. The runtime must ship with the web tier: an older runtime cannot
retire an added item (its write-backs carry no AddedAt) and does not read them.

## Security invariants (the contract a runtime must honor)

Wired on the web-tier side; they define what a runtime must respect:

- **Two disjoint auth planes.** A browser session authenticates `/api/*`; a run
  credential authenticates `/agent/*`. They never cross (audience-bound tokens).
- **Verify-only web tier.** It holds only the run-credential public key and can
  never mint. A runtime's control plane would be the sole minter — so a web-tier
  compromise cannot forge a job token.
- **A run credential must be gofer's, not just validly signed.** AEI signs for every
  app on the cluster, so the agent plane (`identity.NewEd25519Verifier`, `authn`)
  accepts a token only with exactly gofer's audience (an empty one, a lifecycle
  token, never; a verifier built with no audience accepts nothing), a non-empty
  subject, the route's scope (`RequireScope`), and, when it carries an origin
  (`Claims.Namespace`/`App`, stamped by AEI from agent-execution-interface PR #32),
  exactly gofer's (`config.Config.AgentOrigin`: `AGENT_ORIGIN_NAMESPACE`, the pod's
  namespace, and `AEI_APP`); with `AGENT_REQUIRE_ORIGIN=true` a token with no origin
  is refused too. `internal/server`'s `TestAgentPlaneRefusesForeignRunCredentials`
  holds every `/agent/*` route to it: add a new agent route to its list. On AEI's
  side, the provider class must list gofer's namespace and app in `spec.tenants`
  (namespace and app each gofer's or `"*"`; an entry with no app does not cover
  gofer), and an administrator's identity grant on it for gofer's namespace and app
  must cover what every run asks for (audience `gofer-agent`, scopes
  `signals:read`/`metadata:write`, subjects under `github:`), or AEI refuses every
  run. gofer only checks both, never writes them; `make aei-check`
  (`hack/aeicheck/grant.sh`) checks them before deploying (README, "AEI class
  tenant", "AEI identity grant"), each only where the CRD has its field: every class AEI could use (the cluster default,
  as AEI resolves it, when `AGENT_PROVIDER_CLASS` is empty), for the namespace the
  manifests deploy to (a different `KUBE_NS` is refused), judged as JSON with jq
  (whole strings, as AEI compares them; the default class from the list alone),
  failing on subjects that cover no subject gofer dispatches. gofer dispatches runs
  only for GitHub accounts: every run goes through `Ingestor.submit`, which refuses
  a subject that is not `ingest.GitHubSubject` (`github:<numeric id>`, no leading
  zero; the grant check likewise counts no zero-padded ID), and a non-GitHub
  account's empty radar says so and offers GitHub sign-in when it is enabled
  (`pageData.NotGitHubAccount`, `GitHubSignIn`), never a retry. Without a complete origin (an image-only upgrade leaves
  `AGENT_ORIGIN_NAMESPACE` unset) gofer refuses every token that names an origin.
  `principal.ScopeAll` counts only for a `KindUser` principal: a run credential
  naming `*` holds no route's scope.
- **Credentials vended on demand.** Downstream provider tokens come from
  `GET /agent/credential` (behind RequireScope) and are held by the workload for the
  run only — never a standing secret, never logged, never persisted. gofer core
  packages import no provider client; only the workload (`internal/agent`) does,
  apart from the web tier's narrow `internal/ghcomment` (ADR 0009).
  The broker vends through `auth.Handler.Credential`, which refreshes expiring
  (GitHub App) tokens; the refresh token never leaves the web tier.
- **The chat-model token is the same class.** The web tier holds only the non-secret
  coordinates (`AI_CONNECTIONS`) and brokers the token; the workload runs the model.
  In the optional model-gateway profile (`AI_GATEWAY_URL`, ADR 0008) neither holds
  it: agentgateway does, runs present their run credential (`ai_auth=gateway`), and
  the gateway asks gofer (`/agent/model-access`) before attaching the key.
- **Least privilege.** Tokens vended to runs are READ; only gofer metadata is WRITE.
  The one write-capable credential is the opt-in write grant (ADR 0009, vault
  provider `github-write`, a separate classic OAuth app with `public_repo`), and it
  never leaves the web tier: `auth.Handler.Credential` and the broker each refuse it,
  independently. It posts only what the user confirmed: their own comment, with no
  model involved, or the comments they kept from a draft review, created as a
  PENDING review that only they see until they submit it, on GitHub or with the
  receipt's own Submit button, which resends the text they confirmed (ADR 0010), or,
  when they press Approve PR after such a comment, an approving review with no body
  (ADR 0012).
  Where the deployment allows it (`GITHUB_WRITE_TOKENS`, ADR 0011), the user may
  connect with a classic personal access token instead, in the same vault slot:
  exactly `public_repo` (checked at connection and again before every write), an
  expiry within 90 days, the signed-in account, an https `BASE_URL`, stored only when
  no usable grant is connected. gofer cannot revoke a token, so disconnect and logout
  delete its copy and send the user to GitHub's token settings; a token is never sent
  to an OAuth app endpoint.

## Conventions & gotchas

- Each `.go` file has exactly one `package` clause.
- The `gofer` and `gofer-monitoring` namespaces enforce Pod Security `restricted`
  (`deploy/k8s/base/namespace.yaml`, `deploy/k8s/monitoring/namespace.yaml`), and
  `make install-ingress` labels `traefik` and `cert-manager` the same way: every pod
  there must run non-root (a numeric `runAsUser`), with `seccompProfile:
  RuntimeDefault`, `allowPrivilegeEscalation: false` and `capabilities.drop: [ALL]`,
  or the API server refuses it. Both bootstrap paths (`deploy-apply`, `dev-secrets`)
  apply the namespace from `namespace.yaml` (`APPLY_NAMESPACE`), never a bare
  `kubectl create namespace`, whose client-side apply would drop the labels; they
  first refuse a `KUBE_NS` other than the manifests' (`NAMESPACE_CHECK`), then stop
  if an installed model gateway's template does not require `runAsNonRoot`
  (`model-gateway.sh preflight` / `pod-security`: `make model-gateway-apply ...
  AI_TOKEN=` updates it, keeping its key). On namespaces gofer does not own
  (`cert-manager`, `traefik`) set only the three labels on an existing one, and put
  them in the create request of a missing one (`INGRESS_POD_SECURITY`, before Helm,
  which runs without `--create-namespace`, in `install-ingress`, and alone as
  `make ingress-pod-security`); never apply a Namespace manifest, which would drop
  an administrator's labels and annotations. The runtime's pods are AEI's
  (`gofer-gofer-runtime-<hash>` under an `{app}-runtime` class, from
  agent-execution-interface#37 on; `gofer-runtime` before, which AEI no longer
  reuses); AEI creates it labelled `restricted`, owned by gofer's app, with its
  egress AEI's (`agents.x-k8s.io/runtime-egress=aei`, which AEI's metadata-blocking
  egress policy needs, unless the class's `runtimeEgress` is `admin`). A literal
  namespace named in the class gets no AEI policy at all: its Pod Security label and
  egress are the administrator's; never add the egress label unconditionally, and
  never call an IPv4 check alone a complete metadata check (README, "Pod Security"). Their size and scratch space come from AEI's class (README, AKS
  example).
- gofer imports no client-go and no provider. The runtime socket is the
  `ingest.Dispatcher` interface; `cmd/server` wires `aei.Dispatcher`, and
  `NoopDispatcher` remains as the reference no-op (used by tests).
- Interfaces are the extension seams: `identity.Authority`, `worklist.Store` /
  `worklist.Ingestor`, `vault.Vault`, `session.Store`, `ingest.Dispatcher`, and the workload's `agent.Vendor` /
  `agent.Sink`.
- The web tier fails fast at startup without `AEI_DISPATCH_ENDPOINT` and `AEI_APP`,
  or when `AEI_DISPATCH_TOKEN_PATH` is set but holds no readable token.
  With them set but no reachable aei-controller (e.g. `make run`), sign-in works but
  dispatch fails, so the worklist stays empty.
- Web-tier state (sessions, delegated tokens in the vault, the worklist and its
  threads) is durable when `DATA_DIR` is set: one SQLite database
  (`internal/storage`, pure-Go `modernc.org/sqlite`) on the StatefulSet's
  PersistentVolume, with tokens sealed by `VAULT_ENCRYPTION_KEY` (required with
  `DATA_DIR`; startup fails without it). With `DATA_DIR` unset (`make run`, tests) the
  in-memory stores are used and a restart loses the state. The web tier is a single
  replica by construction. Pre-auth OAuth flow state and the ingest backfill tracker
  are always in memory. See `docs/adr/0004-sqlite-persistent-storage.md` and
  `docs/backup-restore.md`.
- Recovery: `make deploy` sets the data volume's reclaim policy to `Retain`;
  `make backup-apply SNAPSHOT_CLASS=<class>` schedules snapshots and `make restore`
  swaps the claim for one restored from a snapshot. The restore script validates the
  claim before downtime and pauses/checks backup activity. Replacement/startup
  failures after attempted claim deletion leave backups paused for manual recovery.
  Once the restored rollout is confirmed, finalization errors are reported separately
  and the prior backup schedule is restored without restarting or rolling back the app.
  Never strip storage finalizers to force a restore. Never write an environment's
  names (cloud resource groups, registries, hostnames, snapshot classes) into this
  repository: they are make parameters or live with the cluster.
- Change an existing work item with `worklist.Store.Update` (one atomic
  read-modify-write), never `List` then `Upsert`, which overwrites anything written
  in between. A run's write-back is merged into the stored item
  (`worklist.MergeRunItems`): runs own the GitHub fields, signals and scoring; the
  thread, read cursor, hidden flag and creation time always come from the store.
  That owner state belongs to one GitHub item, not its ID (`worklist/identity.go`).
  An item's identity (`worklist.Identity`) is GitHub's immutable issue ID
  (`GitHubRef.IssueID`, a pull request's issue's, never the pull's own id), or for a
  copy stored before that was recorded its type and creation time
  (`Signals.OpenedAt`); both survive a hide. A write-back of another GitHub item than
  the stored one (`worklist.SameGitHubItem`) is the item at that path now, whichever
  was created first, and the stored item is archived, its thread and hidden flag with
  it, retired under `worklist.ArchivedID`, the other stored new; never decide which
  item owns a path by creation order. Archives are found by a positive identity
  match (`worklist.FindArchive`, `worklist.KnownSameGitHubItem`: the same GitHub ID,
  or the same known creation time and type; what a copy does not record never
  matches), never by exact key, so one keyed before GitHub's ID was recorded still
  matches and one recording no identity matches nothing. A write about an archived
  item is dropped unless the run read it directly at its path just now
  (`GitHubRef.AtPath`, write-only, never stored): its update time decides nothing
  (a later one proves activity, not the path; a repository moved back onto a path
  updates none of its items). A full refresh settles every such observation, search
  hit or draft, by a direct read (`agent.confirmReturns`, within the tie reads'
  reserve), and so every observation recording an issue ID of another item than the
  one stored at its path, the first conflict there included (no archive yet): a
  lagging hit never displaces the item GitHub serves, and a failed or unreached read
  keeps the stored item. A read naming the observed item displaces the stored one,
  written as the read shows it (`agent.returning` with no archive). Each read is
  matched by issue ID to the history of the item it names, with the usual
  state rules (`newerState`: a merge is final, an older answer never rolls a
  recorded state back): naming the archived item, it is written back with AtPath in
  the newer of the read's and the archive's states (`agent.returning`), the
  relationship its payload proves (author, assignee) from that same snapshot, retired
  if that version is closed, merged or another contributor's draft (judged against
  the viewer's login), with its review request decided apart from current evidence
  (the search's membership; the pull's requested reviewers when the read is the
  winning snapshot; the archived request only after a partial review search, and
  then carried: enrich may drop it on a whole timeline, and only a request the
  review search returned counts as a fresh hit, the evidence that attributes a team
  request), and the archive's requester and team confirmation kept whenever a
  request stands, however supported (enrich keeps a confirmation only while each
  request it covers is outstanding); naming the current item, the observation is dropped and a newer closed
  or draft state the read shows for that item is recorded, even if it is retired
  already (its retirement time kept); a read from another repository (the path
  redirects: the item moved) restores nothing under the old name, and the item
  stored at that path is retired, hidden or not (its hidden flag kept, so it can
  never be unhidden at the address it left), proven gone whether or not the fetch
  was complete (and kept out of the "missing" retirement, so it is written once); tie reads
  (`resolveTies`) and a one-item refresh restore nothing under the old name either,
  and the latter writes nothing then. A confirmed item is that item back at its
  path, and takes its thread, read cursor and hidden flag back from the archive,
  which keeps none of them (one conversation is never in two places, nor overwritten
  by a later archiving). The "missing from a complete fetch" retirement takes the
  drafts as observed, so a confirmed draft never shares a write batch with the
  retirement of the item it displaces. A run's reconciliation carries nothing onto
  a different item; a one-item refresh that reads another item at the path writes
  nothing (only the full refresh's searches say whether it is the user's work); and
  a draft of another item is recorded retired, displacing the stored one, never
  judged as an older copy (`readyAfterDraft` compares the same item only).
  Hidden and closed items are off the radar
  (`WorkItem.OnRadar`), and no bulk action (Review all, the second-opinion batch)
  draws from them. A
  run adds a thread turn only through `POST /agent/worklist/reply`
  (`worklist.AppendReply`). A reply lands on the row holding its turn
  (`worklist.replyTarget`): the addressed row, or, when its conversation moved while
  the run was in flight (a rename), the row recording the same issue ID (that row's,
  or an item archived from it) whose thread holds the turn by its own ID, never a
  legacy position key; the chained synthesis is dispatched for that row. A run's
  first read finds the turn the same way (`worklist.ReadItem`, `movedTurnCandidates`,
  only when the addressed row lacks it), so a run queued before the move answers the
  turn where it is now, under that row's ID; only a live row counts there, never an
  archive, whose path another item took (a turn held only in an archive has no live
  read, so the run answers nothing). No read serves an archive at all, even by its
  own ID (`worklist.IsArchivedID`), and a reply that lands on one chains no
  synthesis. Its thread page is read-only, as a hidden item's is
  (`webui.threadReadOnly`: no composer, retry, turn hiding or draft controls, and
  their handlers refuse it), with a note that another item replaced it. A write-back that carries no model proposal or research
  adjustment (`Signals.Proposed` / `Signals.Research`) keeps the stored one
  (`worklist.KeepModelSignals`), and every workload pass sends only the model signal
  it derived (ingest and enrich none, rank only the proposal), never the copy it
  read, which a newer write may have replaced. A converse or research run writes its
  research adjustment only through `POST /agent/worklist/research`
  (`worklist.ApplyResearch`), never the whole item it read before the model call, so
  a refresh that landed meanwhile stands. An adjustment is dropped if a turn it read
  (`ResearchAdjustment.Turns`) is no longer in the stored thread (the conversation
  was cleared); otherwise adjustments are ordered by `AppliedAt` (required), and an
  older one is dropped, so a resend cannot undo a later result. A refresh keeps the
  last known `ReviewRequestedBy` of a review that may still be pending (search does
  not name the requester; enrich's timeline read replaces it), so a proposal the bot
  policy set aside stays set aside. Only a complete review-request search
  (`github.Fetch.ReviewRequestsComplete`) confirms a request was removed; after a
  partial one the stored request is kept, and the chained enrich drops that kept
  request only if the whole timeline shows no request that may include the user still
  outstanding (`Activity.RequestEnded`: the personal request withdrawn or fulfilled by
  the user's own review, and every team request withdrawn or made before that review,
  since team membership is unknown and the search counts team requests). A request
  the search showed is never dropped by the timeline, since a team request names the
  team, not the user. A retired item
  carries no request into its resurfacing.
  Before the merge, every write-back path applies
  `worklist.RunPolicy` (the agent plane's ingest handler, and the in-process
  `StoreSink`): workload metadata is stamped `OriginAgent`, so a run cannot claim the
  `OriginUser` override that `Resolve` leaves unrescored, and
  `Signals.ReviewRequestedByBot` is derived from `ReviewRequestedBy` against
  `BOT_REVIEWERS` (case-insensitive), replacing whatever the run sent. The agent
  plane's reads (`GET /agent/worklist`, its `select` and `item` reads, and
  `StoreSink.Item`/`Select`, all through `RunPolicy.ClassifyReads`, which classifies
  `List`, `Get` and `Briefs`) re-derive the flag too (`RunPolicy.Classify`), so a run
  ranks by the current bot list, and so do the user's
  (the JSON worklist and the radar get `RunPolicy.ClassifyReads(store)`), so the rank
  shown and the rank Discuss explains agree. The rank job picks candidates by
  `worklist.BaselineScore`, which clears the previous proposal and research (the
  top-N selection, `worklist.Select`). A proposal records the bot
  classification it was made under (`AxisProposal.ReviewRequestedByBot`); read it
  through `Signals.CurrentProposal`, which drops it once the classification changes. The requester is
  the actor of the user's pending review request on the timeline: the latest
  `review_requested` for them, until a `review_request_removed` or their own submitted
  review ends it (a comment does not). The timeline is paged by its `Link` header up
  to a cap, inside enrich's reserve-adjusted deadline; a timeline longer than the cap
  leaves both waiting timestamps unset and the stored requester unchanged
  (`Activity.TimelineComplete`). The deterministic scorer discounts a bot's request (no awaiting-me
  pressure, low floors) unless the user is also an assignee. The web and runtime images must ship together: a runtime
  from before these rules posts its reply inside the item, where it is now ignored,
  and a web tier from before them has no research route.
- An item is WAITING (`WorkItem.Waiting`, `internal/worklist/waiting.go`) when the
  ball is in someone else's court; the radar lists waiting items in their own section
  after the rest and above the hidden section, ranked the same way
  (`Resolution.Waiting`; the JSON worklist's `waiting`). It is not a score: it says
  whose turn it is, not how much the item matters. Enrich decides it from the
  timeline (`github.ItemActivityFor`): the last human word is the user's own comment
  or review (recorded as `Signals.LastWord`, text cut to `MaxLastWordBytes`, mentions
  parsed outside quotes and code, never a team or an `@name[bot]` account), or an
  approving or changes-requested review on an item the user did not author. A bot's
  comment never takes the last word (GitHub type `Bot`, a `[bot]` login, or
  `BOT_REVIEWERS`, sent to every run as run parameter `bots`), and neither does
  anyone's comment that only instructs CI (`github.ciCommand`: every non-blank line
  is `/test …`, `/retest`, `/release-note-none`, `/triage accepted` or `/label …`, in
  any case); such a comment is no engagement with a review request either, though
  the user's still proves participation (`Activity.Commented`). A command an older
  runtime stored as the last word hands its push evidence (`Head`, `Answered`) to the
  word beneath it, unless that word was edited since (`github.commandPrior`; a command
  edited into another command is matched by its comment ID, and a review keeps its own
  commit as `Head`). A review request still
  awaiting the user outranks any later word: their personal request with no comment
  or review by them since, or a team request attributed to them. A team request is
  the user's only on evidence: THIS refresh's `review-requested:@me` search returned
  the item (`ActivityOptions.ReviewRequested`, from `freshRequests`, judged by the
  search's own results, `reviewHits`, before any direct read: a read naming the user
  among the requested reviewers says nothing about a team; a request carried over
  from an earlier search is no evidence of who made a later one, and a standalone
  enrich attributes none), and no personal request of theirs explains the
  hit. The confirmation is recorded (`Signals.TeamConfirmed`: each team request it
  covered, by team and request time), and unless this refresh's review search was
  walked whole without returning the item (cut short, or none ran, as in a standalone
  enrich) it stands while every one of those requests is still outstanding
  (`ActivityOptions.Confirmed`, `TeamConfirmation.StillOutstanding`), covering only
  them: a partial search neither confirms a new request nor cancels an unchanged one,
  and another team asked since neither ends it nor joins it. While it stands it wins
  over a fresh hit too, which it already explains more specifically, so asking (and
  later withdrawing) another team never resets the requester or the date. Which team names them is unknown when several are outstanding, so the item
  awaits them only if every outstanding team request was made since their last
  comment or review (since the latest), and the requester (`ReviewRequestedBy`, so a
  bot's team request scores as a bot's) is named only if those requests share an
  actor. On a pull request the user did not author, a push or
  ready-for-review is the author's answer. A commit's date is never its push time
  (commits are pushed late, clocks drift), so pushes are judged by the head
  (`ActivityOptions.PullRequest`): a review's last word stands while the head is its
  `commit_id` (an unreadable head ends the wait); a comment's last word stands while
  the head is the one first seen with it (`LastWord.Head`, passed back as
  `ActivityOptions.Prior`). Once a push answers a last word, `LastWord.Answered`
  records it, and no later read undoes it, not even one that cannot read the head.
  Both apply only to the same version of the last word (`LastWord.Key`: the ID and a
  digest of the whole body taken before the text is cut, so an edited comment is a
  new question, anchored afresh). The last word is kept whoever's turn
  it is (a review request may outrank it for a while) and across every refresh. Force-push and
  ready-for-review events, which GitHub dates, answer a comment too. Words are
  ordered among themselves by when they were made, so an edit never jumps a reply;
  against those events, for the wait's date, and, when it is the last word, as the
  user's engagement (a review request made before the edit no longer outranks it), a
  comment counts from its last edit (`updated_at`). A review with no
  summary is read through its inline comments, up to `reviewCommentPages` pages; one
  longer than that has no text. On the user's own item a reviewer's decisive review is the
  user's turn, and a wait with no recorded last word (stored before `LastWord`
  existed) is not trusted; an undecisive last word with no text never waits. With a
  chat model, a reading pass between enrich and rank (`runReadTurns`, at most
  `turnReadLimit` calls a pass) asks the model to read a non-decisive last word
  (`Signals.NeedsTurnReading`) and writes the pass's readings alone, in one store
  transaction, through `POST /agent/worklist/turns` (`worklist.ApplyTurns`), never the
  items it read: a reading is dropped unless the stored last word is still the one it read (keyed by
  the last word's ID and text) and the item is not hidden. It is a model signal kept
  like the proposal (`KeepModelSignals`) and applied only while current
  (`CurrentTurnReading`): `my_turn` keeps the item with the user, `nothing_pending`
  and `waiting_on` keep it waiting, and a `waiting_on` login counts only if the last
  word mentions it or it is the author. New activity always wins over a reading. A
  refresh keeps the waiting timestamps only for an item whose GitHub `updated_at` is
  unchanged, and the last word always (`carryTurnSignals`); `AwaitingMeSince` dates
  the review request, so it goes whenever the reconciliation leaves no request (a
  complete search confirmed it removed; a partial one keeps both). The rank selection leaves waiting
  items out before its top-N cutoff (`Selection.Top`), and Review all PRs and Get 2nd
  Opinion skip them (`WorkItem.Actionable`); Reset Conversations still covers them.
  `RunPolicy.Apply` bounds the last word and reading on every write-back.
- A run never reads the whole worklist: its threads grow without bound and the agent
  plane caps a response at 8 MiB. `agent.Sink` has only bounded reads, served by the
  same `internal/worklist/select.go` functions in process and on the plane:
  `Item` (`GET /agent/worklist/item`, `worklist.ReadItem`: one owner-scoped item, at
  most `MaxItemBytes` encoded, whose `ThreadWindow` is the dispatched turn and the
  visible history before it, or the turn and its reply if the store shows it
  answered; a Discuss run without a turn asks for `worklist.LatestUserTurn`, which
  the read resolves against the stored thread; research, naming none, gets the newest
  turns, and so does Discuss's research pass, which reads again after its reply
  lands and skips research if the reply was dropped; position keys are written into legacy turns) and `Select` (`GET /agent/worklist/select`, `worklist.SelectFrom`, optionally naming
  up to `MaxSelectIDs` items, `Selection.IDs`, repeated query `id`, which the stores
  filter before a page's limit (`BriefQuery.IDs`), so a page of other items never
  hides a named one: no
  threads, at most `MaxSelectLimit` items and `MaxSelectBytes`, with a cursor).
  Stored data past the bounds still reads: an oversized message is cut with a note,
  and an item over `MaxBriefBytes` is projected (`worklist.Project`), which marks
  each cut field (`WorkItem.Projected`) so `MergeRunItems` restores it on write-back
  unless the run rewrote it. Never store a projection. A cut keeps what the score
  reads (the strongest labels, every distinct reason), so a projected item scores as
  the whole item does for the ranker and Discuss. Projection drops a research
  adjustment's source-turn list rather than shorten it, so the visibility check
  withholds research it cannot check whole. Ranking reads the top N by `worklist.BaselineScore`
  of the whole item, projected only after it is chosen (ties keep insertion order); ingest and enrichment page through
  every item with `readAll`, and ingest fails if it cannot read the stored items.
  Enrichment must keep reaching every open item; never cap it. The stores serve these
  reads directly (`Store.Get`, `Store.Briefs`), so a page never decodes every thread.
  Selections have their own route so a runtime facing an older web tier fails instead
  of getting the whole list. A write-back need not carry a thread (`MergeRunItems`
  keeps the stored one); research is written back alone (`Sink.Research`). A user message is capped at 16 KiB (`webui.maxMessageBytes`).
- Replies can land out of order, so a turn's position does not say what it answers.
  Every new turn gets an ID; an agent turn's `ReplyTo` names the user turn it
  answers; dispatch carries the turn a run must answer (`worklist.TurnRef`, run
  parameter `turn`). Review and pending state (`HasReview`, `ReplyPending`, …) follow
  those links. Turns stored before IDs are keyed by position (`WorkItem.TurnKey`),
  and a legacy reply answers the user turn directly before it.
- An unanswered turn is pending (`ReplyPending`) or stalled (`ReplyStalled`, Retry
  offered) by a `worklist.Window`: a turn a run is known to be answering still
  (`Window.Running`) is pending however old, and any other for `After` from its stamp
  (`webui.reviewStaleAfter`, 5m), a heuristic for a run gofer knows nothing about. A
  converse run may take `converseDeadline` (15m), longer than that. The owner's runs
  still answering a turn come from `ingest.Ingestor` (the `webui.TurnProber`
  interface, asserted in `internal/server`): runs within their deadline and not seen
  to end, each an item and turn (`worklist.TurnRef`), indexed by `worklist.LiveRuns`,
  whose `Window(item, after)` follows a turn by its own ID wherever its run was
  dispatched (a rename moves the conversation to a new item ID mid-run, as
  `replyTarget` does) and a legacy `pos:N` key only at its own item. The radar's
  counts and bulk actions (Review all PRs, Get 2nd Opinion) use `LocalRunningTurns`,
  read before the store with no backend call (`webui.liveRuns`), so a review still
  running is never asked again under a new turn, which no dispatch gate could share,
  and the count and the action agree. An item's own page and forms (the thread,
  Retry, 2nd opinion, review, draft) use `webui.replyRuns`, BEFORE their store read:
  it reads the item and asks the backend (`RunningTurns`, `Dispatcher.Status`, a
  failed read counting the run) only about runs whose answer can change the result
  (`WorkItem.RunAwaited`, over `RunUndecided`: an unanswered turn past the window or
  refused), reporting every other run from gofer's records, so a fresh turn's renders
  make no backend call, and a failed item read asks nothing and leaves those records
  to decide (never the age alone). It returns the runs, not a window: the caller
  builds the window (`LiveRuns.Window`) against the item its own store read returns,
  and judges it at the one `now` it passed in, captured before the probe, so no turn
  crosses the window between choosing what to ask and deciding. Converse records are
  in memory, so after a restart the heuristic decides alone. Never judge a thread's
  pending state by the turn's age alone.
- The read cursor (`WorkItem.ThreadReadThrough`) is the key of the newest agent
  turn the owner has seen, never a time: reply times are stamped by the run and
  replies land out of order. Delivering the thread page is the read receipt (a page
  without script sends none): after a GET renders and flushes to the client without
  error, `webui.Thread` acknowledges the newest reply in the snapshot it rendered
  (`worklist.MarkThreadRead`), so a reply landing mid-request stays unread, and a
  HEAD or failed write marks nothing. The page's own background read (the swap,
  `X-Gofer-Swap`, `webui.swapRead`) marks nothing, since the page may keep that
  render off screen or drop it: the render names its newest reply
  (`data-read-through`, `pageData.ReadThrough`), and once a swap has put that turn
  on the page, reload.js acknowledges it (`POST /items/thread/read`,
  `webui.ThreadRead`: same-origin, URL-encoded, `MarkRead`'s rules; a failed write
  answers 503, and the page sends it again with backoff, a bounded number of times,
  on its own timer, since the render that delivered the last reply stopped the reply
  poll and no later swap would). A middleware that wraps the
  `http.ResponseWriter` must implement `Unwrap` (as `statusRecorder` does), or the
  flush fails and no thread is ever marked read. The
  cursor only moves forward; a re-render of an already-read thread skips the store.
- The Discuss page opens with the item's radar row: the same `item` template
  (`threadRow`), or `hiddenItem` for a hidden item, so labels, priority, waiting
  badge, review button, CI, rank bar, axes and rationale match the radar. The
  handler scores it as `worklist.Resolve` scores the radar (`worklist.Rescore`) and
  links its label colors. The radar's own controls (comment checkbox, revision,
  Discuss) are left out, and Hide/Unhide return to the thread (`back=thread`). Add a
  row detail to that template, never to the thread page alone. A retired item's
  thread shows no priority, waiting badge or score (`itemRow.Ranked`: the radar
  leaves it out, though `Rescore` would score it). The waiting look is on the row
  (`zz-item--waiting`, `itemRow.Waiting`), never on the radar's section. Every thread
  loads `reload.js`, which holds its background swap (below, with the radar's), and
  watches a refresh only while the item awaits one (after Unhide) or one runs, its
  version read before the item (`data-watch="0"` otherwise; a swap updates the
  script's attributes, so the watch starts and stops with the render). Without script
  the header links a reload. Where no swap can be done, the full reload fires
  `gofer:reload` first (thread.js saves the scroll), and neither reload.js nor
  thread.js's poll reloads while any form control differs from what the page rendered (`changed`:
  unsent text, a draft review's unchecked Approval box), outside a form marked
  `data-reload-free` (the title search, whose query search.js restores); both stop
  once the page starts leaving, but not on a submit a form's script cancelled
  (`defaultPrevented`).
- A conversation's turns link to gofer (`internal/webui/threadlinks.go`): wherever a
  turn of an item's thread or a work session links to a GitHub issue or pull request
  the owner has a work item for (any item but an archive, hidden and retired
  included; never a thread's own item), a small "gofer thread" link to that item's
  thread follows it. A work session's box and page build theirs from the
  `Resolution` the handler already read (`sessionLinks`: `Items`, `Waiting` and
  `OffRadar` are every stored item); the box's read by session ID, which it polls
  while a reply is pending, reads `Store.Briefs` (no conversations), and a failed
  read only leaves the turns unlinked. Agent replies get it through
  `markdown.ToSafeHTMLWith` and a `markdown.Companion` (after each Markdown link and
  URL autolink, never inside a link, image or code; `markdown.CompanionClass` is the
  only class the sanitizer keeps, and raw HTML is escaped, so no text can forge
  one); the owner's plain-text messages and posted comments through `turnText`
  (escaped text, URLs found by `worklist.ItemURLs`, which reads every URL whole,
  once, in one linear pass, and only then asks `ItemLinkRef` whether it is an item's
  link, so a link inside another URL, such as a search for it, names nothing: a URL
  runs from its `scheme://` to any Unicode space or non-ASCII punctuation
  (`proseStop`, a fragment's non-ASCII letters kept) or to the next URL a separator
  sets apart (`setsURLApart`, never a scheme inside its own query), less what
  trails it as prose (`trimURLEnd`: punctuation, brackets it does not balance
  itself, an emphasis marker closing one just before it); spans never overlap, held by `FuzzItemURLs`; the host's
  case is matched in ASCII only). Destinations (a Markdown
  link's as goldmark renders its href, escapes resolved) are read by
  `worklist.ItemLinkRef`, the host as Add Work reads it (any case, `www.` allowed),
  and matched to items by repository and number
  (`itemLinkKey`, case ignored; an item on the radar wins a tie). The title
  names no item: bluemonday keeps a title only in plain words (no `#`).
- The Discuss thread keeps its scroll position across its own reloads
  (`static/thread.js`): before a form on the page submits, and before a full reload,
  it saves the offset per item in `sessionStorage` (briefly) and restores it once on
  the next load. With script it is the poll for a pending reply (its meta refresh is
  only in `<noscript>`): each tick asks reload.js for a background swap
  (`window.goferSwap`), which keeps the composer (a `data-swap-keep` island), focus
  and anything held, and the poll runs while the script's `data-refresh-secs` (which
  each swap updates) says a reply is pending. Without a swap it reloads instead, and
  waits while the composer holds unsent text or a control has focus. The poll stops
  for good once the page starts leaving
  (`beforeunload`, `submit`): a reload would cancel a post or link still waiting on
  the server. Every redirect back to a thread ends in `threadEnd` (`#end`, the page's
  bottom anchor), the fallback without script or a saved offset; the `<noscript>`
  refresh names the thread without it (`FallbackURL`), since a refresh to the
  address shown, fragment included, is an in-page navigation that fetches nothing.
  A redirect naming any other anchor (`draftReceiptURL`'s `#pending-review`) lands
  on it: the saved offset gives way to every fragment but `#end`.
- Hide all (`POST /items/thread/hide-all`, `webui.HideAllMessages`) hides every
  visible turn of one item's thread in one store update (`WorkItem.HideAll`, all at
  the thread's next visibility revision), so the next conversation starts with a
  clean context; each turn can still be unhidden on its own, request markers and
  notices included (the `unhideTurn` template). Every turn hidden when it runs (by
  it, or already hidden, its revision kept) is marked `Message.HiddenByAll`, and
  a mark alone is a change it saves. A run's read naming such a turn as its target
  (or as the latest user turn) holds no thread (`worklist.ReadItem`,
  `clearedTarget`), so a worker of any runtime, dispatched before the clear
  included, answers nothing and calls no model (`agent.turnToAnswer` checks too);
  `AppendReply` stores a reply already underway hidden at the turn's revision, so
  a run the page judged ended (after a restart, the 5m heuristic alone) never
  reenters the cleared conversation. A hide or unhide of the turn alone
  (`SetHidden`) clears the mark; an archive merge keeps it if either hidden copy
  has it (`reconcileTurn`). The form names
  the item shown (`worklist.Identity`, form `key`) and nothing changes unless the
  stored item at that ID is still it. It skips a comment still being posted
  (`CommentInFlight`), is neither offered nor applied on a read-only thread or
  while a reply is pending, and a failed write renders an error, not a redirect.
- Hiding an item (`internal/worklist/hide.go`) is permanent until the owner unhides
  it: no run clears `Meta.HiddenAt`, whatever changes on GitHub. A hidden item
  carries no gofer judgment: `worklist.HideItem` deletes its signals (all but the
  labels and the creation time, a GitHub fact that is part of its identity) and its
  scoring metadata (`worklist.StripScoring`), `MergeRunItems` strips
  every write-back while it stays hidden (inside the store's update, so the run sends
  its fresh signals: the owner may unhide the item before they land), `SetResearch`
  drops research for it, `Rescore` leaves it unscored, and the selection a run reads
  (`Selection.Open`, which means on the radar) leaves it out of enrichment and
  ranking. The radar lists open hidden items in a greyscale section below the ranked
  list (`Resolution.Hidden`, most recently hidden first) with an Unhide button and no
  Discuss: a hidden item takes no new turn, retry, 2nd opinion or turn hide/unhide
  (`appendTurn`, `ThreadRetry`, `HideMessage`), and its thread page is read-only.
  Hide and Unhide redirect to the radar, and `static/keepplace.js` keeps the page's
  place across that load: before the post it notes the item's row and the row that
  will take its place (the next top-level row by `data-key`, else the previous) and
  where they are on screen, and on the next load puts back the item's row if it is
  still there (the post failed), else its replacement, else the item's row in its
  new section; a keyboard press also moves focus (`preventScroll`): to the pressed
  button while its row survives (the item's own, or an attached copy's by id),
  else, for a hidden reference, the title of the reference beside it, else the
  replacement's button only when it is in the same section (else its title), else
  a title link, never a button that would undo the action or act on another item
  the opposite way. It is
  tied to its submission: the script puts a one-time `place` token on the form, the
  redirect and the error page's "Try again" name it (`webui.radarReturn`), and only
  a load naming it restores, so a stopped post restores nothing later. It is kept
  in sessionStorage, its expiry counted from `pagehide`, never the submit, since
  Unhide waits on a refresh dispatch (`swap_browser_test.go` holds it). Unhide (`worklist.UnhideItem`) brings it back empty. Its pre-hide CI summary is
  kept but marked `CISummary.Stale` (labeled as last known) until enrich reads the
  head; `Equal` compares the mark, so that read is written. An open item is flagged
  `Meta.AwaitingRefresh`: unscored by `Rescore` and by Discuss's ranking context,
  left out of the ranker's top-N selection, shown as waiting for the next refresh. A
  retired one is not flagged, and a retirement's merge clears the flag, since no
  refresh revisits a retired item. Unhide then calls `Ingestor.RefreshFollowUp`,
  which owes the owner one ingest run reserved after the call until the backend
  accepts one (`settle` pays it, whoever reserved the run). It tries at once; while
  the debt stands a server-side worker retries through the refresh gate (which asks
  the backend whether the run in flight ended), backing off after a refusal, so
  nothing waits on a page polling. Never consume the debt on a run's end: only an
  accepted run reserved after it pays, and every attempt (the unhide's own and the
  worker's) reserves only while the debt still stands, checked under the reserving
  lock after any probe. Each unhide joins a standing debt and gives it a full
  `followUpGiveUp`; in memory only. The refresh's write-back clears the flag, since runs own
  `Metadata`. A hidden item that closes leaves the section, still hidden.
- The radar's project (repository) filter (`internal/webui/projects.go`) is a view
  preference kept in the `gofer_projects` cookie, bound to the account that saved it
  (none = all projects). It only drops items from the already-ranked list and the
  hidden section (its checklist names both lists' repositories), never re-sorts. The cookie never decides what a bulk action touches: each bulk form posts
  the selection its page was rendered with (`scope`), narrowed to the projects the
  checklist names, so neither a filter changed in another tab nor a saved repository
  that left the radar can widen it; an unreadable form changes nothing, and only a
  URL-encoded body is read (`ParseForm` leaves multipart unread, which would drop the
  scope). Only an absent `scope` means every project; a present one that is not exactly
  one strict encoding (`parseSelection`), empty included, acts on nothing. Apply clears
  the filter only for "Select all" or when every project of the checklist the user saw
  is checked (form `offered`), never by comparing with the store at POST time, where an
  unchecked project that retired meanwhile would turn the selection into "all" and
  admit the next new project. Review all
  PRs and Get 2nd Opinion act only on items the radar shows (`WorkItem.OnRadar`, the
  rule `worklist.Resolve` applies); Reset Conversations also clears hidden and
  completed items in scope, and its count includes them (`Resolution.OffRadar`, from
  the same read).
- The radar's label filter (`internal/webui/labelfilter.go`) applies after the project
  filter, under the same rules: a view preference in its own account-bound cookie
  (`gofer_labels`), dropping items without re-sorting, the Waiting on others and hidden
  sections included. Its checklist offers every label on the radar (ranked, waiting or
  hidden) in every project,
  whatever the project filter selects, merged by name with Unicode case folding
  (`labelKey`, as `strings.EqualFold` compares), plus "No label"; counts follow the
  project filter. An item shows when it carries any selected label. Apply judges
  "Select all" from the rendered checklist (form `offered`), as the project filter does.
  Each bulk form posts the page's label selection (`labels`, narrowed to the labels the
  checklist names) beside `scope`, and the actions cover only items both select
  (`viewScope`, read by `formScope`). Only an absent `labels` means every label; a
  present one that is not exactly one strict encoding (`parseLabels`), empty included,
  acts on nothing.
- The radar's author filter (`internal/webui/authorfilter.go`) applies after the label
  filter, under the same rules: its own account-bound cookie (`gofer_authors`), every
  section narrowed, Apply's "Select all" judged from the rendered checklist. Its
  checklist offers every author (`GitHubRef.Author`) on the radar in every project and
  label, merged by login ignoring case (`authorKey`), plus "Unknown author" for items
  with none; counts follow the project and label filters. Each author is shown with
  their avatar, as a `data-avatar` URL that `avatar.js` turns into an image after load
  (`.zz-filter-author`), built only through `authorAvatarURL`, never an `<img>` in the
  markup. Each bulk form posts the page's author selection (`authors`) beside `scope`
  and `labels`, and the actions cover only items all three select (`viewScope`). Only
  an absent `authors` means every author; a present one that is not exactly one strict
  encoding (`parseAuthors`), empty included, acts on nothing.
- The radar's title search (`static/search.js`) is client-side only: a case-insensitive
  substring match on each row's `data-search-title` (ranked, waiting and hidden rows),
  applied per keystroke, with the query kept in `sessionStorage` for the tab and bound
  to the signed-in account (the form's `data-account`), as the filter cookies are. It
  is a view, never a scope: no bulk form posts it, so Review all PRs, Get 2nd Opinion
  and Reset Conversations still cover what the project, label and author filters select, and a
  note beside them says so (naming what Reset clears) while a search is active. A row
  checked for a bulk comment stays visible whatever the search says, until unchecked.
  While searching, the match count (every section) replaces the ranked count. Without
  script the box stays hidden.
- A user turn keeps one answer: `worklist.AppendReply` drops any reply to a turn that
  already has a substantive one (a notice such as `NoticeReconnect` is not an answer),
  so the first answer stored wins. That store rule is what makes retrying a turn safe,
  across a restart or a first run that finishes late. The ingest package's in-flight
  gate (`internal/ingest/gate.go`) holds one run per (owner, task, item, turn) and
  only saves the cost of a duplicate run: it is in memory and guarantees nothing. A
  converse dispatch it turns away returns a `*ingest.RunSharedError`
  (`ErrRunShared`), not nil, so a retry knows no run of its own started.
  A second opinion posts its own user turn, so it is never a duplicate.
- Get 2nd Opinion (`POST /items/second-opinion` on a thread, and in bulk; "the review
  panel" in the code, though no reviewers confer: a blind review, then an agreement
  check) posts
  `worklist.IndependentReviewPrompt` as a review request (a panel review is
  `KindReviewRequest` with that text, `Message.IsPanelReview`; the same text typed into
  Discuss is not one) for a blind review by a model other than the item's first
  VISIBLE reviewer (`FirstReviewModel` skips a hidden review or answer;
  `webui.panelChoices`, resolved against the item as stored, inside the update that
  appends the turn). When any review's answer lands on the agent plane, the same store
  update may chain the consensus synthesis turn (`worklist.ApplyReplyAndChain` →
  `ChainSynthesis`): only when a visible answered panel review is not yet covered by a
  synthesis and at least two visible answered reviews, not all by one known model, are
  there to compare. Either review can land last. The synthesis records the reviews it
  weighs (`Message.Reviews`; a legacy request's are rebuilt from the visible reviews
  asked and answered before it, and `ThreadWindow` writes them onto its copy before trimming, so
  a review that does not fit makes the run decline); the plane hands it to `Ingestor.Synthesize` (default model), off
  the reply's request. Its run's read (`ThreadWindow`) keeps those reviews first, the
  model is sent ONLY those request/answer pairs (`WorkItem.SynthesisInputs`, each
  request followed by its own answer, since overlapping reviews answer out of
  position), never the rest of the thread, and the run declines with a `NoticePanelInputs` notice,
  never a verdict, if any is hidden, gone or did not fit, or fewer than two remain.
  The radar's verdict is the newest answered synthesis request's, through its reply
  link (`ReviewVerdict`), never the last reply to arrive. Nothing tracks run IDs in
  memory: a failed or declined synthesis stays retryable wherever it sits in the
  thread (`RetryableSynthesis`, by the default model), so a Discuss turn since never
  strands it, but only while its reviews fit the read its run would get
  (`SynthesisFits`); otherwise the page says a smaller comparison is needed. A retry
  starts a new attempt on the turn (`WorkItem.Restamp`, `Message.Attempt`), carried to
  the run as its `attempt` parameter (`TurnRef.Attempt`), and a notice names the
  attempt its run was dispatched as (never the stored turn's, which a later retry may
  have changed), so only that attempt's notice ends it (`noticed`). A retry whose
  dispatch shares a run already in flight (`ingest.ErrRunShared`) puts the earlier
  attempt back (`RevertAttempt`, `webui.revertShared`), since that run's notice is
  the one that will come. The thread page shows a working
  cue while a reply is pending and offers no panel then; the handler refuses one too.
- The scheduled refresh (`ingest.Refresher`, `REFRESH_INTERVAL`, off when unset or
  0, at least 1m otherwise) dispatches a github-ingest run per GitHub owner with
  stored work (`worklist.OwnerLister`), and only for owners
  `auth.Handler.ScheduledRunAllowed` confirms: GitHub configured, no logout pending,
  a vendable credential stored and readable, and the login recorded on it
  (`vault.Credential.Login`, set at sign-in and kept across refreshes) still in
  `ALLOWED_GITHUB_LOGINS`. A read error skips the owner. With an allow-list set, a
  credential stored before gofer recorded the login gets no scheduled runs until
  that user signs in again. (`SignInRequired` is for the page and answers false on
  a read error, so never use it to gate a run.) A tick and a Refresh click both go
  through the gate under `refreshGate`, which asks the backend about a run that
  still looks live: neither starts anything while any ingest run for the owner (a
  backfill, a Refresh, an earlier tick) is running, so overlapping ticks give one
  run per owner and two ingest runs never write one owner's worklist at once.
  Neither waits out a finished run's deadline; the empty-worklist poll
  (`ingestGate`) still does. Nothing forces a run past the gate, so a reservation is
  never replaced before its Submit returns. Turn the schedule on only against an AEI
  that contains provider failures (archive-plan item 11, AEI PR #21): scheduled
  runs dispatch with nobody watching.
- Each pass of the scheduled refresh goes least recently served first, so an owner
  whose submission failed (AEI's queue full) goes first on the next pass and owners
  share a capacity limit evenly.
- With a default chat model configured, each scheduled tick also runs the research
  pass (`Refresher.ResearchOnce`, on the same `REFRESH_INTERVAL`, for the same
  confirmed owners): a github-research run (`Ingestor.ScheduledResearch`) for every
  item `worklist.ResearchStale` reports: on the radar, no human override, at least
  one visible turn, and research missing or no longer matching what it read. Judge
  research by what it READ, never by when it was applied (a refresh or a new turn
  can land while the model works): the GitHub version it read
  (`ResearchAdjustment.GitHubUpdatedAt`, stamped by `agent.stampResearch`) against
  the stored one, and its `Turns` against the thread (a read turn gone or hidden, or
  a turn in the window a research run would read now, `ThreadWindow` with no turn as
  `ReadItem` serves it, left unread: posted or unhidden since; a window holding fewer
  turns than were read does not count). The refresh and research passes alternate
  going first each tick (`Refresher.Tick`); within the research pass owners take
  turns starting after the last owner actually served (`lastResearched`), and
  eligibility is re-checked right before every research
  dispatch, since research vends no GitHub credential that a logout would revoke. A
  research run writes back only the adjustment and never adds a turn, so it is how a
  failed post-reply adjustment is retried. The gate holds one research run per
  (owner, item), holds it through a dispatch of unknown acceptance
  (`uncertainHold`), and skips an item while a Discuss run for it is in flight.
  Research, like Discuss,
  never sends a hidden turn to the model: the research read window
  (`worklist.ThreadWindow` with no turn) and the prompt (`internal/llm/research.go`)
  both leave hidden turns out, and the adjustment's `Turns` list only what it read.
- The radar watches a refresh version: the highest generation of an ingest run
  known to have ended (each accepted ingest run takes the owner's next generation).
  `signedInView` reads it BEFORE the items and from local state only
  (`Ingestor.LocalRefreshState`: no backend call, so a slow AEI never delays the
  radar; a run gofer has not seen end counts as in flight, and so does one still
  owed, `RefreshFollowUp`). Since a run writes
  before it ends, the items hold everything up to that version. `static/reload.js`
  polls `GET /items/refresh-status?done=` (every 3s while a run is in flight, 30s
  otherwise), which asks AEI within 5s (`Ingestor.RefreshState`), and updates the
  page once the version moves: a run that ended since the render, even one that
  started and ended between polls, or one that ended while the next was already
  running. A failed status read counts as still in flight until the run's deadline.
  On the radar (`<body data-view="worklist">`) the update is a background swap, never
  a reload: the script fetches the page and morphs it into the one on screen, rows
  matched by `data-key`, else `id` (give any new repeated block on the radar a stable
  key; an element whose id is an anchor whatever it holds takes, such as the offered
  draft's `#draft-review`, names what it is with a `data-key`, its turn and digest, so
  a held form of one draft never takes another's place; read an element's key with
  `getAttribute("id")`, never `.id`, which on a form names its field called `id`),
  keeping scroll (anchored to the first item row in the
  viewport, never a section; with none on screen the scroll is left alone), focus
  and caret, search and unsent text. A press holds the swap: each pointer from its
  pointerdown until its own pointerup or pointercancel, however long (never a
  timeout), and a moment after; a window blur or hidden tab ends every press. It is
  checked before the fetch and again right before the page changes, so a tap or long
  press never lands on a row that moved under it. A read-only reference row carries
  the id its tracked copy would (`copyAnchor`, which ignores the case of the item's
  ID), so a reference that joins the radar is matched with its tracked copy, never
  shown twice. An unkeyed form
  matches only one posting to the same action, so a form never takes another
  action's place. What the user holds is kept whole, its surroundings updated around
  it, in units (`heldUnit`): the item row of a focused, changed or checked control
  (its checkbox carries the revision the row shows, which Approve PR approves; a
  row's comment checkbox holds it only while checked), else its enclosing form (a
  submitter's label, action and fields; a filter's options with their labels), and
  every open `<details>`. A held row the new render places in another section moves
  there, never leaving a copy behind; a section the render left out keeps only its
  held rows and their wrappers (`prune`, which tracks each row it keeps). Once
  anything held is released, a later poll swaps again, and tracks only what is still
  held. The body carries the selection every bulk form posts (`data-scope`, from
  `projectScope`'s values), and everything that posts or shows it is marked
  `data-scoped`: each bulk form, each filter menu and each list of selected
  projects, labels or authors. When a render's selection
  differs while the user holds one of them, the whole swap waits until they let go
  (`mustWait`, checked again right before the swap, after the label stylesheet
  loads; a swap that waits drops that stylesheet), so a kept bulk form never posts,
  and a kept filter menu never shows, another selection than the rest of the page.
  Body attributes follow each swap. `internal/webui/swap_browser_test.go` holds the
  swap to all of this in headless Chrome (no Go dependency: `--virtual-time-budget`
  and `--dump-dom`): each scenario renders the radar before and after a refresh with
  the real handler, an injected script acts as the user and records expectations,
  and Go reads them back. Chrome runs through `internal/webui/chrome_test.go`
  (`runChrome`): in its own process group, which a supervisor (the test binary
  re-run, `TestMain`, in a group of its own too, so a signal to the test's group
  spares it) kills when Chrome exits and when the test binary dies (`-timeout`,
  ^C, SIGTERM), since Chrome can leave a copy of itself holding stdout; at most
  `GOFER_CHROME_PARALLEL` at once (a third of the CPUs, at least 2), each scenario
  taking its slot (`takeChromeSlot`) before it renders. A wait must age nothing:
  the handler's clock is the time the test built its items at (`fixedAt`), and the
  refresh times the browser rewords against its own clock are stamped after the
  slot is taken. A result in the
  dump is judged whatever Chrome's exit (its teardown watchdog can exit 2 after
  dumping); only a Chrome that crashed or hung before the scenario recorded one is
  run again, up to `chromeAttempts`, so an unmet expectation always fails. Add a
  scenario there for any change to the swap or to what
  the radar renders that the swap must keep consistent; reverting a fix should fail
  one. `data-swap-keep` islands (the title search, the bulk
  comment box, whose scripts hold references to them) are never replaced; a
  `data-swap-sync` field in one (the comment's one-time key, not on a comment
  offered back) takes the new render's value, and a `data-swap-slot` element in one
  is replaced by the render's, while the island holds nothing typed or changed.
  The new label stylesheet replaces the old only once it loaded; one that failed is
  dropped. The read sends `X-Gofer-Swap` (`webui.swapRead`): it is not a visit, so
  the render consumes nothing only a visit should take (`restoreDraft`) and checks
  no row from a comment receipt (`refillRows`): the page's own checked rows are the
  only recipients. A swap fires
  `gofer:swapped`, which search.js, projects.js and avatar.js handle: a script that
  binds to radar rows must too. The body names the account (`data-account`): another
  account's render reloads the page at once, and one of another view or with other
  head scripts falls back to a full reload. The Discuss thread is swapped the same
  way (`data-view="thread"`; reload.js on every thread): each turn is keyed
  (`data-key="turn-<key>"`, the pending cue `pending`), the view anchors to turns too,
  the composer is an island (its comment key and its `item` field, the revision
  Approve PR approves, `data-swap-sync`, and Approve PR and its hint
  `data-swap-slot`, so an untouched composer approves the revision the page shows,
  or offers no approval once gofer vouches for none, even while its empty box has
  the focus (`keepFor`); none of it on a comment offered back, and once the user
  typed the composer keeps the revision they saw; comment.js looks the button up
  when it uses it). A render whose item is another GitHub item, or names another
  destination (body `data-thread-item`: `worklist.Identity` and repository#number),
  is never morphed in: it reloads once nothing is held, and a question the old page
  sends meanwhile is refused (the composer's `item_key`, checked by `ThreadPost`
  inside the append, before the read-only check, so a hidden replacement refuses it
  the same way: 409 with the text offered back to copy), never added to the other
  item's conversation. Another signed-in account's render is checked before any of
  this and reloads at once, whatever is held; a render naming no account (signed
  out) is only another view. A held element the render no longer has that is marked
  `data-swap-retire` (the offered draft's forms: the draft was edited or replaced
  since) is kept to read, but loses its id and its buttons are disabled under the
  attribute's note, so only the current draft's form is `#draft-review` and can be
  sent; once the render offers that same form again (the same key: a confirmation in
  another tab released its claim), it is put back in service with what the user
  chose (`unretire`). A swap's read marks no reply read (the read cursor, above), and
  copy.js wires a swap's new Copy buttons; a thread whose item went renders the
  radar, another view, so it reloads. With no refresh watched, a thread checks
  locally each second whether what a swap kept was let go (`catchUp`). The
  refresh-status poll keeps its own timer (`statusTimer`): a swap, which the reply
  poll asks for every few seconds, never puts off a status check already due, and a
  status answer asked for under a render a swap has since replaced is dropped
  (`renders`), so a late answer cannot disable buttons the newer render freed. A thread
  scenario in `swap_browser_test.go` (`swapScenario.thread`) renders it with the
  real handler. Elsewhere (no DOMParser) the update is a full reload, held while a
  `<details>` menu is open, a form control has focus, items are checked or a control
  was changed.
- With persistent storage, each owner's ingest gate state (generation counter,
  refresh version, and the current run's generation, id, time and whether its
  acceptance is known) is kept in `ingest_runs` (`ingest.RunLedger`, implemented by
  `storage.WorklistStore`, loaded by `Ingestor.UseLedger`; `server.New` fails, and
  the pod exits, if it cannot be read). A reservation is recorded BEFORE Submit, and
  not dispatched if it cannot be. Runs outlive a web-pod restart, so the new process
  restores a run within its deadline into the gate and keeps counting the version an
  open tab compares. A run past its deadline counts as ended when anything observes
  it (a poll, a render, a reservation), which raises the version.
- `Dispatcher.Submit` errors say whether a run might exist: one wrapping
  `ingest.ErrNotAccepted` is a definite refusal, and releases the reservation. The
  AEI backend judges the final attempt (after redirects) by watching its own
  transport, since the app SDK types only 429: refused if it was never sent (ctx
  already done, or no connection) or answered with a 3xx or 4xx. A 5xx (a gateway
  can answer 502/503/504 after AEI accepted the POST), an answer lost after the
  request went out, or an unreadable 202 leaves acceptance unknown, and the ingest
  reservation is held, unprobeable, until the backend's own deadline could have
  passed: AEI starts that clock at acceptance, so the hold runs from when Submit
  returned plus a grace (`holdUncertain`), or, for a record written before Submit
  returned, from that write (after any wait for earlier writes) through the whole
  bounded dispatch window (`holdPending`). Each hold is recorded (`RunUntil`). In
  process, a reservation whose Submit has not returned never expires. An ingest
  Submit is bounded at 30s; a browser's is detached from its request, while a
  scheduled one honours the Refresher's context, so `Stop` cancels it. A converse
  turn is rolled back either way.
- Without script, the radar's `<noscript>` refresh goes to `/?refresh=1`, whose
  render asks AEI (within 5s) instead of reading local state, so it stops once the
  run has ended.
- Each item on the radar (ranked and waiting rows) and its thread page offer a
  refresh of that item alone: GitHub's sync Octicon, posting `POST /items/refresh-item`
  (`webui.RefreshItem`, only for an item on the radar). `Ingestor.RefreshItem`
  dispatches a github-ingest run with run parameter `item` (deadline
  `itemRefreshDeadline`) through the refresh gate on the owner's ingest key, so it
  starts nothing while any ingest run for the owner is in flight, nothing starts
  while it runs, and it takes a generation like any ingest run (the radar reloads
  when it ends). It pays a follow-up debt only one owed for that item alone
  (`followUp.covers` over `run.items`; a refresh after a post, below). The workload
  (`agent.runIngestItems`, which also takes several items, run parameter `items`,
  `ingest.ItemsParam`, `Params.Items`; it reads the stored items, and every later
  pass its items, in one selection naming them (`agent.readScoped`,
  `worklist.Selection.IDs`), never an item's thread window, filtering them itself,
  so a web tier that ignores `id` still serves a correct read (a ranking read whose
  answer names another item is ranked in the runtime instead, `agent.rankHere`); its
  GitHub reads stop `itemFetchReserve` before the deadline, so what they found is
  still written; it writes that in as few write-backs as `writeBackChunk` allows,
  retirements first (`agent.writeRefreshed`: each write-back is a store update that
  reads the owner's whole worklist), sending one again an item at a time only when
  the plane certainly refused it (`writeRefused`, a 4xx), never after an unknown
  outcome, which may have landed (a resend would put back fields older than a write
  since); each item stands alone: one whose GitHub read or write fails is left as
  stored and not enriched, the others go on, and the run reports the failure)
  refreshes only a GitHub item on the radar: it reads the
  issue and, for a pull request, the pull directly (`github.Client.FetchItem`, behind
  the public-only gate; no search), keeping the stored ID. Every field the pull and
  the issue share (state, merge, draft, title, labels, assignees, author, comments,
  update time) comes from the pull, read after the issue, but only when both name
  one pull request (both name a node ID, and the same one; otherwise
  `github.ErrItemChanged`, and nothing is written) still at that path (the pull's
  base repository; one it does not name fails the read), and an issue or pull read
  answered from another repository (a transfer, possibly to another number, or a
  rename between the reads) is reported there, so nothing is written under the old
  path; one that changes
  between the reads is never recorded half from each and a lagging issue answer
  never stamps its older fields with the pull's newer time (the issue supplies only
  reactions); a review
  the pull requests of the user by name (`requested_reviewers`) adds
  `ReasonReviewRequested`, and a team request is never attributed. In order: an
  answer older than the stored state (`newerState`) closes nothing; a closed or
  merged item is retired with that state (a closed draft included, so its closure is
  recorded); another contributor's open draft is retired as a full refresh retires
  one (`retireDrafts`), unless the owner added it (Add Work), when it is reconciled
  as an open item, with its fresh fields, as a full refresh keeps it. An open item is
  reconciled as a hit of a refresh whose review
  search was partial (none ran): a stored request the pull no longer names is
  carried and the chained enrich drops it only if the timeline shows it ended. One
  read cannot show the item stopped involving the user, so it never retires for
  that; a retired item is never resurfaced by it. Enrich, the turn reading and rank
  then read the items still open alone (`agent.readTargets`, scoped by
  `Params.refreshScope`, the ranking the store's own top-N ranking of them, by
  baseline score, highest first, ties in first-insertion order, as a full refresh
  ranks, since it stops starting model calls near its deadline, and at most its top
  N). While any refresh runs the buttons are disabled and those of the items an item
  refresh covers spin (`Ingestor.LocalItemRefresh`; a run restored after a
  restart keeps its items from the ledger, and counts as a whole refresh only when its
  record kept none); `reload.js` makes every poll decide
  them: disabled while a run is in flight, spinning for the items the poll names
  (`refresh-status`'s `items`: the run owed after a post may be reserved only after
  the page rendered; a swap's render shows its own until the next poll), all back
  to idle once none is (a pending run that was refused ends
  nothing, so nothing reloads). A refresh the backend certainly refused
  (`ingest.ErrNotAccepted`) returns to the page with `refresh_refused`, which says
  nothing started and to try again (`pageData.RefreshRefused`); another refresh
  already running, or an unknown acceptance, has nothing of its own to report. The radar's redirect names the clicked row (`#item-<hex id>`,
  `webui.itemAnchor`); the thread's ends in `threadEnd`, like every redirect back to
  a thread. On the thread the button sits in the item's row atop the page
  (`webui.threadRow`, `pageData.ThreadRefresh`), with a note while a refresh runs.
  The thread page reads the refresh state BEFORE its item, as the radar does
  (`webui.readRefresh`), watches with `reload.js` while a refresh runs (or its item
  awaits one), and without script falls back to the thread with `refreshCheck`: one
  `<noscript>` refresh, the reply poll's when a reply is pending (which it covers).
  Neither poller reloads over a control the user changed without submitting it, and
  `reload.js` shows each poll's status at once (it frees and stops the buttons) even
  while its reload waits.
- The refresh buttons' tooltips say when the last refresh started: the radar's
  Refresh the latest whole refresh, an item's button (radar, attached copy, thread)
  the later of that and the latest refresh of that item alone
  (`ingest.Ingestor.LastRefresh`, read through `webui.RefreshHistory` with the rest
  of the refresh state, before the items). Only a run the backend reported
  `Succeeded` counts (`noteSucceededLocked`, in `probeRun`), timed from its
  reservation just before dispatch (`run.started`, never the acceptance's arrival,
  which a slow answer delays past the workload's first GitHub read); a failed run, or
  one that ended without gofer learning how, counts for nothing. A success need not
  be watched: an accepted ingest run past its deadline whose outcome gofer never read
  (`run.outcomeUnknown`, as between two scheduled ticks with no page polling) is asked
  about (`finalProbe`) before the gate replaces it, by the status poll (bounded by its
  own timeout, never counting the run in flight), and, without waiting, by the render
  (`LocalRefreshState` starts the lookup the page's first poll waits on), so a radar
  opened after the run expired learns of the success with no new refresh. One run has
  at most one lookup outstanding, shared by every caller (`run.final`, detached from
  them and bounded by `finalProbeWait`, so a backend that ignores its context, or
  replacements it refuses, which restore the run, never stack status reads), and
  after `maxFinalReads` lookups that learned nothing it is no longer asked. A run that
  expired across a restart is restored, holding nothing, for that read. A success
  learned this way can change the times without the refresh version (which the
  run's expiry already raised), so the page names the times it rendered
  (`webui.historyRev`, reload.js's `data-history`), each status poll sends that name
  back, and `RefreshStatus` asks for a reload when the times differ (a page that sends
  none is not reloaded for them). A thread, which watches no refresh while none runs,
  watches such a lookup while the times may still change
  (`Ingestor.LastRefreshSettling`, read after the refresh state and before the
  times): at the busy pace, stopping once idle (`WatchStopIdle`), while each poll's
  `settling` keeps it going until the lookup has settled; nothing is disabled and
  nothing reloads without script. A lookup still outstanding after `settleCutoff`
  lookup bounds (a backend ignoring its context) no longer counts as settling, though
  it stays the one lookup callers share. A stop ends only the watch it was for
  (reload.js's `watchKey`: version, in flight, stop-idle, refresh times): a later
  render watching another refresh polls again, while the reply poll's re-render of
  the same watch stays stopped. A swap copies the render's times onto the refresh
  buttons it keeps (a focused toolbar form, a held row, one moved into another
  section), read from the render before the swap takes a kept row's place in it
  (`stampsOf`, `putStamps`), so a kept button never says an older time than the rest
  of the page. A whole refresh drops the item
  times it covers, so they hold only items refreshed alone since, at most
  `maxItemRefreshTimes`. All of it is kept in the run ledger (migration 4:
  `ingest_runs.refreshed_at`, `items_refreshed`, and the current run's `run_started`
  and `run_items`), so a restart keeps it; a restored run keeps its items, so its
  success records only them, and one from a record that kept no scope (`run_items`
  NULL) records nothing, never a whole refresh. The server words the time in UTC
  (`webui.lastRefreshNote`, a second line of the `title`); each button carries it as
  `data-last-refresh` (Unix ms, empty for none), and `reload.js` rewords it in the
  viewer's time zone, relative to now, whenever the pointer or focus reaches the
  button and on every poll (the radar's Refresh included, which takes no other state
  from a poll), so a page left open never says "just now" an hour later. Keep
  `agoText` and reload.js's `ago` in step.
- The page's CSP admits one third-party origin, GitHub's avatar host, for images
  only, for the header's avatar and each item's author's (`webui.AvatarOrigin`).
  Rendered Markdown never emits an `<img>` (`internal/markdown` renders images as
  links), so no reply can reach that host or make the browser fetch anything. The
  avatars are added by `static/avatar.js` after the load event, never as an `<img>`
  in the markup, which would delay a meta refresh until it loaded. An author's
  avatar is stored as a path on that host (`GitHubRef.AuthorAvatar`, set at ingest
  from the search hit's `avatar_url`: `u/<id>` for a user, `in/<id>` for an app's
  bot); read it only through `GitHubRef.AuthorAvatarPath`, which admits nothing
  else, since it reaches the page. `RunPolicy.Apply` drops any other value a run
  writes back (projection does not bound the field). The worklist and Discuss pages
  load `avatar.js` whatever the viewer's provider; other views only for a header
  avatar.
- Kubernetes org membership (ADR 0014, `internal/k8sorg`): with `K8S_MEMBERSHIP` on
  (the default; `false` turns it off, and a `Config` built in a test has it off) the
  web tier keeps a roster of the `kubernetes` and `kubernetes-sigs` members
  (`k8sorg.Roster`), read anonymously from `raw.githubusercontent.com/kubernetes/org`
  (`config/<org>/org.yaml`, peribolos's config, which lists hidden members too) at
  startup and every 24h, conditionally, no redirects, in memory only. `k8sorg.Parse`
  decodes it with yaml.v3 (one document, never line by line, so each item is the
  whole scalar YAML reads) and takes only the top-level `admins`/`members` lists,
  refusing a repeated or merge key, either list missing or not a sequence of string
  logins (a bare key is null), and an empty members list; a failed read or parse
  keeps the list held (never publish a partial roster: everyone left out would read
  as a nonmember), and nothing is marked before a first read. Never judge membership
  from `author_association` or the org members API: both hide a private membership
  from a reader outside the org. The roster says who is LISTED (peribolos lists a
  person before they accept GitHub's invitation): the helm's tooltip says the short
  "Kubernetes org member" / "kubernetes-sigs org member" (or admin), while every
  tool answer says "listed", never that GitHub shows them a member. A listed login
  (an item's author, the header, the author filter) starts with a `zz-helm` span (the `helm` template
  over `Handler.helm`, a per-handler template function; `funcs` holds a nil stand-in
  for templates parsed without a handler), kubernetes over kubernetes-sigs (lighter,
  shown only once the kubernetes list is read, `Membership.Complete`); `avatar.js`
  puts the avatar inside it, and without an avatar it shows alone. The mark is
  computed at render, never stored. Discuss gets the opener in the item context
  (`opened by:`) and the discussion (with GitHub's `author_association` for the
  opener and the author of every comment, review summary and inline review comment,
  only values GitHub defines, `github.association`), and the `k8s_org_membership`
  tool (`internal/agent/k8stools.go`), which reads the same files through the
  public-only client once per run (`github.Client.FileBytes`), calls an unreadable
  org unknown, never "not listed", and names a GitHub App bot login (`name[bot]`,
  the suffix in any case) as one, never listed.
- GitHub labels render in their own colors on the radar. The CSP allows no inline
  style, so a label carries a `ghl-<hex>` class and the page links `/labels.css?c=…`
  (`internal/webui/labels.go`), a stylesheet generated from the query alone. Colors
  live in `GitHubRef.LabelColors`, set at ingest; read one only through
  `GitHubRef.LabelColor` (six hex digits or nothing), since it reaches CSS.
- A pull request's CI shows under its labels on the radar and at the top of its
  Discuss page (one `ci` template): jobs succeeded, jobs in progress, and each failed
  job's name, linked where GitHub's pull request links it (a status's target URL,
  e.g. the Prow job page, or a check run's details URL) (`GitHubRef.CI`, a
  `worklist.CISummary`). The links are `FailedURLs`, index-aligned with `Failed`, so
  `failed` keeps its stored shape (a list of names) for an older web tier; read the
  pairs only through `CISummary.FailedJobs`, which admits only http(s) links
  (`worklist.CIJobURL`), since they reach an href. Counts follow the
  outcome GitHub reported (`github.ciOutcome`: skipped, neutral and stale are in no
  count), not the sorting class, and Prow's `tide` status is never counted in progress
  (`github.isTide`: a merge gate, it can stay pending after CI has finished; its
  failure still shows). Enrich sets it from `github.CIStatusForPR`
  (`CIStatus.Summary`, bounded by `CISummary.AddFailed`) in a second pass, after
  every timeline read, so CI never costs an item its ranking signals. Statuses and
  check runs are read independently (one unreadable = `Partial`; both = error, and
  the stored summary stands). A write-back that carries no CI keeps the stored one
  (`worklist.KeepCI`, in the merge), so every pass but enrich's CI pass (refresh,
  retire, rank, and an enrich write that changed only the timeline) sends none: never write back CI from a run's read, which may be a projection or
  older than an enrich that landed meanwhile. Every enrich CI write carries the
  commit, base branch and contest revision of the summary its run read
  (`GitHubRef.CIRead`, `CIReadBase`, `CIReadRev`, write-only, never stored), and a
  write that would replace CI another run stored since for another head, or the same
  head against another base branch (`CISummary.Base`, bounded by `RunPolicy.Apply`
  and projection), is refused: the stored summary is kept, marked
  `Contested` under a new `ContestRev`, since which run read the later head is
  unknown (`worklist.SettleCI`), and the page labels it as last known, with its
  commit. Only a write whose run read that revision clears it: a contest keeps the
  SHA, so the SHA alone cannot tell a read made before the contest from one made
  after. The revision only rises, and `Contested`/`ContestRev` are set by `SettleCI`
  alone, never taken from a run. CI pages after the first are pinned to
  the commit the first resolved, since a named ref can advance between pages. After
  a projected read, enrich writes the fresh summary through `WorkItem.SetCI`, which
  drops the projection marker, since a cut summary compares equal to fresh data it
  does not match. A retired or hidden item's CI (enrich reads neither) is labeled as
  the last known result; hiding keeps it, since it is a GitHub field, and unhiding
  marks it `Stale` (labeled as from before the hide) until enrich reads the head. It is display-only: nothing scores on it.
- A pull request the user reviewed shows a button right of its title, on the radar
  (ranked and waiting rows; not the hidden section) and on its Discuss page: green
  with a check, "Reviewed", while the user's latest submitted review was made on the
  current head; yellow with an empty box, "Stale review", once the author pushed
  since; nothing otherwise (`WorkItem.ReviewState`, `webui.reviewBadge`). Its link is
  built from `https://github.com/`, the item's repository (`ghcomment.ValidRepo`) and
  number, and the mark's SHAs, never from the stored `GitHubRef.URL`: the pull
  request's files, or for a stale review the repository's two-dot comparison
  (`/compare/<reviewed>..<head>`), which still works after an amend or rebase.
  Enrich records it (`GitHubRef.MyReview`, a `worklist.ReviewMark`: the review's
  `commit_id`, its submission time, and the head). The timeline pass makes no
  request for it: it keeps what the timeline showed (`github.ReviewEvidence`, with
  the head it read anyway for the last word, `ReviewEvidence.Head`), and the
  display pass beside CI (`agent.readDisplay`) reads the review list when the
  timeline was cut short (`github.LatestReview`, newest pages first within the
  timeline's page budget, at most `reviewLookupMax` and half the time left, so a
  stalled list never costs CI its time) and the head its CI read returned
  (`CIStatus.Head`). After both passes every item's mark is resolved from what they
  read (`agent.resolveReviewMark`), even an item the display pass never reached:
  against the display pass's head when it read one, so the button and the CI
  describe one head, else the timeline pass's. A review is judged only against a
  head read after it (the review list before the display head; the whole timeline
  before either head), so a race can only say stale, never current. When a head was
  read but the latest review could not be confirmed, a stored mark whose head
  differs is kept as the last known review, `Unconfirmed`, against the new head
  (`ReviewMark.Observe`), and the button shows nothing until a read confirms it.
  When no head was read but a review of another commit was confirmed, the stored
  review is no longer the latest: the new one is kept `Unconfirmed` against the old
  head (`ReviewMark.Supersede`) and shows nothing until a head judges it. Every mark
  enrich writes back is made over the mark the run read (`ReviewMark.OverRead`:
  `Over`, a zero mark for none, never stored): the merge applies it, confirmed or
  not, only while the stored mark is still exactly that one (`KeepReviewMark`, a new
  item included), since arrival order is not observation order. `RunPolicy.Apply`
  drops a write whose `Over` no stored mark could match rather than the condition.
  A run sends only what changed (the mark alone, or the CI alone), so the stored
  mark and CI can come apart in a race between overlapping runs. The button is
  therefore judged against the stored CI on every read (`WorkItem.ReviewState`): it
  shows nothing while the CI names another head than the mark's, or is `Contested`
  (two runs read different heads, so the stored one may be the older, whatever mark
  lands later), until a refresh stores both from one read. Never pair them in the
  merge, which sees only one write's fields, and never record a CI conflict on the
  mark, which may not exist yet. An item that is not a pull request keeps no mark.
  A pending review (gofer creates them) is not submitted, and the user's own pull
  request carries none (replying inline makes a review). An unreadable head leaves
  the stored mark standing. It is kept like CI: a write-back that
  carries none keeps the stored one (`worklist.KeepReviewMark`), and every pass but
  enrich's sends none, never the copy it read. `RunPolicy.Apply` keeps a mark only
  when it names two commit SHAs. Unhiding clears it until enrich reads it again.
  Display-only: nothing scores on it.
- An item's references (`internal/worklist/references.go`): the issues and pull
  requests it refers to, shown attached below its row (the `group` template, no gap
  between them) on the radar and atop its thread. They are context only: the item's
  rank and place are its own, and a reference never joins the worklist. The refresh
  parses the search hit's body (`GitHubRef.BodyRefs`, `worklist.ParseReferences`:
  links, `owner/name#N`, `#N`, read as Markdown by goldmark, so quotes, code, HTML and
  images are skipped, inline HTML code elements (`<code>`, `<kbd>`, …) with their
  contents, and a link, Markdown or `<a href>` (read by an HTML tokenizer,
  `x/net/html`, never a pattern that a quoted attribute could fool), is read once, by
  its destination, never its text; at
  most `MaxRefs` distinct; the item itself left out); the body is not stored. Enrich parses the comments and review summaries of the timeline
  it reads anyway, a bot's left out (`CommentRefs`, `github.Activity.References`; a
  timeline cut short is `Partial`, joined with the stored list), then reads the
  referenced items not on the radar (`github.Client.RefSummary`, public-only gate) into
  `RefInfo`. Each lookup is stamped when it returns (`refRead.at`), never the batch's
  time. Every attempt records `RefSummary.TriedAt`, whatever came of it; only a
  conclusive check records `CheckedAt`: details, or `Gone` (not public, 404, or 410
  deleted: `ErrRefGone`), which drops the details. An `Unread` attempt (a transient
  error, or a lookup the run's deadline cut) keeps the stored details and their
  `CheckedAt`, so a failure can never make older details outrank a later deletion. A
  pass tries at most `maxRefLookups`, those tried longest ago first
  (`RefSummary.LastTried`), so passes rotate through every reference, past slow ones;
  only a lookup never started records nothing. A summary
  of an item GitHub moved records where it answered from (`Resolved`), which is how
  the radar finds it; an issue found gone (404 or 410) anywhere but the address asked
  (`github.RefGoneError`: a redirect's destination through the gate, or its number in
  the canonical repository the gate resolved a rename to) is Gone with that issue as
  `Resolved`, so the deletion counts against the item actually gone; a failure at the
  address asked names none. Only answers GitHub settled are Gone (`github.refErr`: a
  repository confirmed private, a 404 or 410); a 403, at the address asked or at a
  redirect's destination, is an attempt that read nothing (Unread). All three
  are kept like CI (`worklist.KeepReferences`): only the refresh sends `BodyRefs` (a retirement from a fresh read too,
  `agent.retireRead`, an empty list included, and an existing pull request found a
  draft, `retireDrafts`; one inferred from absence sends none, and nothing of an
  answer not positively the same GitHub issue, `KnownSameGitHubItem`, is copied
  onto a stored added item; Add Work records the issue ID and creation time, so an
  added row has an identity from the start, and adding at a path another GitHub
  item's row holds archives that row with its conversation, `worklist.AddItem`, the
  new item starting clean, or coming back from its own archive; a retired row hands
  its conversation over only on a positive match, so one stored with no identity is
  archived; archiving never overwrites another conversation, `worklist.archiveOver`:
  a key held by a row not positively the same item gets the first `~n` suffix that
  is free or holds that item, since rows stored before identities were recorded
  share a type-only key, and the same item's earlier archive is gathered into),
  only
  enrich the other two, and `RefInfo` carries only what that enrich checked, folded into
  the stored summaries per reference by `CheckedAt` (an older check is dropped, the
  later `TriedAt` always kept) and
  pruned to what the lists name; every other
  pass sends none (`agent.clearRefs`). `RunPolicy.Apply` bounds them
  (`BoundReferences`). Enrich then supersedes outdated details
  (`agent.settleRefInfo`, `RefSummary.Supersede`): a reference's details are dropped
  (`Superseded`) when a later check of what it names now, by any item on the radar,
  found it gone or found other details, or the issue moved on from where its check
  found it, even when it now has its own radar row. Never copy one item's check into
  another: a superseded summary keeps its own redirect (`Resolved`), `CheckedAt` and
  `TriedAt`, so redirects keep their own observation times and rotation each
  address's own attempts, and nothing shows it until that item checks it again, so
  removing the link that held a deletion revives nothing. It records when the
  contradicting observation was made (`SupersededAt`): checks are ordered by
  `ObservedAt` (the merge's `settleChecks`), so a delayed read made before that
  evidence restores nothing, and the supersession stands as that evidence against
  other items' older details; newer evidence (a deletion, a later supersession or
  move) advances it on details already superseded, their own check and attempt times
  untouched. A one-item enrich (a per-item refresh) still judges references against
  the whole radar (`withRadar`): it looks up only the item's own references, never
  one on the radar, and settles every other item's copies. If the radar cannot be
  read (within the write-back reserve), the pass leaves references to a later one
  rather than record a result on the item alone. Every enrich writes the referenced
  items' details apart from the item write-back, after it (`Sink.Refs`,
  `POST /agent/worklist/refs`, `worklist.ApplyRefInfo`, one store update per write):
  each to the current stored row of the same GitHub item (`SameGitHubItem`) and
  nothing else of it, so an override, a hide or unhide, or signals written since
  stand. A contradiction is only ever between copies of one issue, so the unit kept
  whole is the issue (`agent.refBatches`): every item's summaries of addresses naming
  one final item go in one write, and a partial write can never leave one item
  holding a result while another still shows the details it contradicts. Issues are
  packed into writes up to `refBatchBudget`, `worklist.MaxRefInfoBatch` items and
  `worklist.MaxRefEntries` summaries counted per item;
  never split one issue across writes. A write sends each shared observation once
  (`worklist.RefUpdates`), so its size grows with distinct observations, not with
  every parent repeating them; an issue too large alone (`agent.ErrRefsTooLarge`) is
  left to a later pass. The web tier reads it with every collection held to its bound
  as it arrives (`worklist.DecodeRefUpdates`: summaries, items and indexes counted and
  refused the moment one is over, each summary cut to the stored bounds as it is
  read, unknown fields refused), never decoding the whole request first, and keeps it
  compact (`worklist.ApplyRefUpdates`): each distinct summary an item names (no
  other) is bounded once and shared, read-only, by every row the write
  changes (no per-row copy), and an item's list is built only as its row changes. The
  SQLite store's `Update` encodes each changed row as it writes it, never all first. Enrich judges the comment references a partial timeline leaves
  exactly as the store merges them (`worklist.MergeCommentRefs`), so it never sends
  more details than an item may hold.
  Enrich reads no hidden or retired item, so an item
  coming back onto the radar (`UnhideItem`, a reopen in `MergeRunItems`) has its
  details superseded with no evidence (`SupersedeRefInfo`): it only asks for a new
  check and counts against no other item's details (`RefSummary.Evidence`). A reference on the radar (by its key or `Resolved`) is
  shown as its own full row (`itemRow.Attachments`), every control included; one the
  owner hid is not shown at all; any other is shown read-only from a `Displayable`
  summary (`refItem`, link built by `RefSummary.URL`), only under an item on the radar
  (enrich keeps no other parent's details current), and not at all without one.
  Attachments read the page's `refView` (`refIndex`, `threadRefs`), built from every
  item the page read over `worklist.RefResolver` (which enrich's settling shares), so
  one parent never contradicts another: each address is followed through the alias
  any item's latest check of it recorded, forward in time only (from an alias seen at
  t, only a later alias of the next address; so a repository renamed and renamed back
  settles on the latest rename whichever address the walk began at; an alias is
  retired once any check found GitHub answering from that address itself later), to an item on
  the radar or hidden (stop there) or the end of the chain (`RefResolver.Final`), and
  a read-only row shows the latest check of any address of that item by any item on
  the radar, superseded ones only with evidence (`refView.summary`; a Gone or
  superseded one shows nothing, and on a tie a deletion beats details, which beat a
  supersession; a hidden or
  retired item's redirects count, its details never), linked where it is
  now. Addresses naming one item are
  settled first, so their order never changes the result: it is attached once, at
  the first of them. The same item may then be listed twice: each copy's checkbox is independent
  (`selectionOn` names the copy, `comment.Target.Via`, display only), the same item
  checked twice is one target (`parseSelections` keeps the first), a comment offered
  back re-checks only the copy that was checked, and `comment.js` counts items, not
  boxes. On the radar an attached copy gets the item's refresh button too, but never its anchor (`itemAnchor`, only on the item's own row): it has its own (`copyAnchor`), and its refresh form names the parent (`via`) so the redirect returns to that copy, which a filter may leave as the item's only row. Atop a thread the attached copies have Discuss but no checkbox, Hide or refresh button. The
  title search matches the group by the item's own title. The runtime must ship with
  the web tier for `CommentRefs` and `RefInfo` to appear.
- The bulk comment (ADR 0009) is on only with `GITHUB_WRITE_CLIENT_ID`/`_SECRET`,
  which config requires to name a different OAuth app from sign-in (a classic grant
  accumulates scopes per user and app, which would put `public_repo` on the token runs
  hold). The grant is connected under its own cookie (`session.StartGrant`, path
  `/auth/github-write`), so the session survives, and only by the GitHub account the
  session belongs to. Logout records the write grant's pending revocation in the same
  commit as the session's end (`beginSessionLogout`), whether or not commenting is
  still configured. The flow is bound to the session that began it
  (`OAuthFlow.SessionKey`), and the callback re-checks that session under the write
  grant's marker lock before storing, so an in-flight connection cannot outlive a
  logout. Storing a write grant is strict, and every failed connection revokes the
  token it was issued, that token only (`discardToken`), never the authorization. The web tier posts with it
  (`internal/comment` over `internal/ghcomment`, which checks `"private": false`
  first and follows no redirect). Post posts in one step, no preview
  (`webui.Comment`): same-origin only, then a redirect to the radar, which shows the
  results (`/?comment=<key>`) or, when nothing was posted, reopens the box with the
  same comment and selection and each target's reason. Each radar render mints a
  one-time form key (the process's epoch, its issue time, random bytes, and a MAC
  binding them to the rendering account; `newCommentKey`); the first submission
  claims it for its owner, a resubmit shows that batch and posts nothing, and a key
  gofer cannot vouch for (another epoch, i.e. before a restart; older than
  `commentKeyTTL`; another account's) posts nothing, so nothing posts twice from one
  form, across a restart included, and never as another account. An expired key of
  this account still finds its results first; only it gets its comment offered
  again, never a key whose account cannot be verified (`keyUnverified`) or another
  account's. Each checkbox
  carries its row's item identity (`worklist.Identity`), repository and number
  (`selectionValue`), and a row whose item is now another GitHub item (a reused ID)
  or names another destination is skipped, never redirected (`pinnedTargets`). The
  write is bound to it too: `ghcomment.Client.Comment` reads the issue at the
  repository and number first and writes nothing (`ErrItemChanged`) unless it is
  the item the row was checked for (`ghcomment.Expect`, from
  `worklist.ParseIdentity`), so a path GitHub reused before gofer refreshed is never
  written to; a row naming only the item's type identifies nothing and is refused
  (`ErrItemUnknown`: refresh and select it again). The comment is then posted to
  the item that passed the check by its node ID (GraphQL `addComment`, ADR 0009),
  never by repository and number again. GraphQL answers with a 200 whatever
  happened, so `ghcomment.graphQLOutcome` reads the body: posted only when it names
  the created comment; a rate limit (type `RATE_LIMITED`, or a message naming one,
  as secondary limits arrive as `FORBIDDEN`) is a `RateLimitError` with the headers'
  wait, which stops the batch; not posted only on a definite refusal (`FORBIDDEN`,
  `NOT_FOUND`, `UNPROCESSABLE`, or any error in an answer with no `data` entry,
  which GraphQL omits only when it refused the request before execution began; an
  error's missing path proves nothing); anything else (`INTERNAL`, an unknown type,
  an untyped error with `data` present, even null, partial data without the
  comment, a lost or unreadable body) is an unknown outcome, never offered as a
  retry that could post twice. A rate limit that arrives with an `addComment`
  payload but no comment is both (`errors.Join`): that target is unknown, and the
  batch still stops and waits. A refill re-checks a row only while it is that item and names the
  destination it was checked for (`pinMatches`). An unsent comment is kept per owner (`saveDraft`) only from a
  verified, unused form of that account posted without a grant (kept with its key,
  so the original tab and the restored form share one batch, `restoreDraft`) or a
  batch that posted nothing and left the grant gone (never a partial or unknown
  one); it comes back on the next plain radar once connected, never posted without
  Post. Keys are accepted only in their canonical spelling. What is kept is bounded by
  the decoded limits, not the larger request cap: a comment over `maxMessageBytes` is
  refused without a copy, selections are bounded (`maxPinIDBytes`,
  `maxPinRepoBytes`), a receipt's display fields are bounded (`receiptView`),
  retained strings are copied out of the request (`strings.Clone`), and
  `maxRecords`/`maxDrafts` cap the count. A used key is held until it expires; only a batch that posted
  nothing is dropped early, and past `maxRecords` gofer refuses to post rather than
  forget one. A batch's results are its owner's to read without a live grant; only
  starting one needs it.
  Same-origin trusts `Sec-Fetch-Site: same-origin`, since `Referrer-Policy:
  no-referrer` makes a form's `Origin` "null". Posts are serial, a second apart; a
  rate limit stops the batch, the grant is re-read before each post (a disconnect,
  or a grant of another version, stops it), and a POST whose answer was lost is "unknown", never "not posted". Targets are items on the radar only (`WorkItem.OnRadar`), waiting items included (a nudge to whoever has the turn), and the Waiting section's rows carry the same checkbox (the shared `item` template). @
  suggestions are each repository's assignees, read with the user's read credential
  and cached in memory, counted against every selected repository (unchecked ones are
  unknown). `reload.js` does not reload while items are checked.
- Draft review comments (ADR 0010): at the bottom of a pull request's thread with an
  answered exchange (`WorkItem.HasDiscussion`: a review, or a Discuss question
  answered; no review request needed, except to draft an approval, which is pinned to
  the revision the answer recommending it read: the drafter names that assistant turn
  (`approve_basis`, `DraftProposal.ApproveBasis`, stored as `Message.ApprovalBasis`),
  and the run and `AppendReply` each check it is a visible review no older than the
  latest one, or a visible Discuss answer that read the whole revision as a review does
  (a Discuss run on a pull request takes the same settled snapshot and records
  `Head`/`Base`/`Diff`), and that its revision is the draft's, never whichever answer
  landed last (a later turn about CI may have read a diff the recommendation did not);
  the drafter is shown each turn's id, marked "current" where it may back this
  draft's approval (`WorkItem.ApprovalBases`, `DraftInput.Current`); a drafter that
  names none gets no approval (the run never picks one; only `AppendReply`, for a
  runtime that never named one, falls back to the latest review,
  `WorkItem.ApprovalBasis`); the drafter names the recommendation whether or not it
  approves (a decline over an outdated one names it too), and a named answer is kept
  on the reply even when it read another revision, and `ReviewOutdated` judges the
  draft by it, resolved as `ApprovalBasis` resolves it now (one the owner hid since
  counts for nothing, and the latest assessment decides), so the thread offers the
  review of the current revision the reply asks for; the citable answers are found
  in one pass (`eligibleBases`), never a scan per answer: with no visible review the
  thread offers "Review this pull request" even while a redraft is redundant, and a
  draft run's `ThreadWindow` stays the newest-first window, its request naming the
  latest such answer before it with its revision (`WorkItem.approvalBasisBefore`,
  `WorkItem.DraftBasis`: whether any exists, and the stale revision reported first); an approval needs a read holding that
  review and every visible turn before the request (an owner's hold placed before the
  review was asked for is not lifted by asking for one), which the run and the store both
  check, the store on the read it serves, and only while no earlier turn was hidden or
  unhidden since the request was saved, since the store keeps no copy of the read the
  run got; a draft read gives the thread a share fixed beside the largest item
  (`MaxBriefBytes`), never what the item's other fields leave, so a CI or label change
  cannot change the turns it holds; a read from an older web tier names no review,
  `DraftBasis.Named`, and a run that would approve on it drafts nothing and says to
  draft again (no draft keeps the button on any tier); a store-withheld approval
  rewrites the reply's text to match, `withholdApproval`, over the shared
  `worklist.ApprovalLead`/`ApprovalAlso`/`ApprovalBlock`; the drafter is not shown an
  answer whose question a cut read left out, `WorkItem.Unpaired` (in an older web
  tier's read, which marks no omission, any answer whose question it lacks), and is
  told the conversation is partial, `DraftInput.Partial`, whenever the read left
  anything out or is an older web tier's, whose completeness is unknown),
  "Draft Review Comments" (offered only with commenting configured; a connect
  link without the grant) posts a `KindDraftReviewRequest` turn and dispatches a
  converse run by the default model. The button is not shown, and the handler refuses
  the request, while a redraft would only repeat the offered draft
  (`WorkItem.RedraftRedundant`: unconfirmed, no visible turn after its request but the
  draft itself, and no earlier turn hidden or unhidden since the request was saved).
  That order is by stored revision, never time: a toggle's `Message.HiddenRev` (only
  `WorkItem.SetHidden` writes it, inside the saving update) against the request's
  `Message.ReadRev` (read inside its update, marked `ReadRevKnown`; a retry keeps
  it). A request with no such mark (saved before revisions) never counts as redundant.
  `AppendReply` clears all three on a reply. The draft's head is not compared with the item's (no ordered
  observation); a confirmation refused as out of date (`comment.ReviewResult.Stale`)
  offers drafting again on the result page, bound to that draft's turn and digest
  (`redraft=1`), admitted only while that draft is still offered and otherwise
  refused, never judged by the button's check. The run (`internal/agent/draft.go`) reads the
  head commit and patches (`github.Client.PullDiff`), annotates the lines a comment
  may anchor to, asks `worklist.ReviewDrafter` (`llm.ReviewDrafter`) for only the
  points the visible conversation agrees on (the user's own messages decide; an
  unsettled disagreement is left out and listed), keeps inline only comments on a line
  the diff showed (others move into the summary), and replies with a
  `worklist.DraftReview` on `Message.Draft` (marked `Approve` when the conversation
  agrees the pull request is ready to approve: the review body then ends with
  `worklist.ApprovalCommands`, `/lgtm` and `/approve` on lines of their own, a flag
  apart from the summary so its bound never cuts them, offered as its own checkbox
  and joined by `worklist.ReviewBody`; an approval stands only on a draft pinned to
  the revision its named basis read, head, base and whole-diff digest,
  `WorkItem.Reviewed` over the `Message.Head`/`Base`/`Diff` a review or Discuss
  answer records from one settled snapshot that is also what its model is shown (`github.PullDiff`,
  settled on head, base branch, base commit and file count, re-read while the base
  moves; a reconnect at the final read discards the answer; no
  digest if the pull request moved while the model worked (head or base branch; a
  moved base commit re-reads the diff, which must keep its digest), or for a diff
  `PullDiff.Unverifiable` names: cut, unsettled, or a binary change with no patch;
  `github.DiffDigest`, matched by `ghcomment.DiffDigest`, which `PendingReview`
  checks against every file, read 100 a page to `changed_files` as the workload
  reads them, with every commented path and the base commit unmoved since (re-read
  if it moved; past the cap is out of date), before creating an approval,
  `ghcomment.Review.Diff`),
  checked by `AppendReply` whatever the run sent; the run flags a stale review
  whatever the model answered, and while the latest review is older than the draft
  the thread offers "Review the current revision", `WorkItem.ReviewOutdated`,
  `POST /items/review-again`, which with no review at all offers "Review this pull
  request" (form `review=first`; the re-review form says `again`, and each action is
  checked against its own condition in the store update); while a review request has
  no answer it offers "Retry the earlier review" instead (`review=retry` naming the
  turn: same turn, new attempt, so the gate shares a run in flight and the store keeps
  one answer), for the newest one it can retry (`retryCandidate`: visible, a 2nd
  opinion only blind), and a request that may still answer but cannot be retried
  (hidden, or a 2nd opinion no model may run) blocks a new one until its attempt can
  no longer answer (`reviewBlocker`, `WorkItem.Ended`: a notice ended it, or the
  backend certainly refused it, recorded by `WorkItem.MarkRefused` from every review
  dispatch site, batches through `ingest.RefusedRuns`, but never for a retry that is
  rolled back, which restores the earlier attempt's record; a refused attempt is
  neither pending nor waiting to stall); "Review the current revision" likewise
  retries an unanswered review request asked since the latest review landed
  (`WorkItem.LatestReviewAt`: earlier ones are superseded, and a redraft moves no
  review), instead of asking again; Review all PRs leaves a 2nd opinion awaiting a
  retry to the thread's blind Retry; a definite dispatch
  refusal shows on the thread (`review_refused`, describing that attempt, hidden
  while a later one runs) and leaves the turn retryable at once (a disabled draft
  button says why in text: Safari
  shows no tooltip on a disabled button, and `.btn:disabled` must look disabled); model-written draft text is LF-normalized and has
  every bot-command line made inert, `worklist.NeutralizeCommands` in `BoundDraft`,
  a suggestion block holding one (found by goldmark, lists included) turned into
  plain code rather than altered, so the checkbox is the only source of a command; a stored draft `BoundDraft` would change
  today is neither offered nor confirmable, `DraftReview.Current`; GitHub's submit
  dialog can replace the body, so the body is saved on the receipt in the claim,
  before GitHub is contacted, `DraftReceipt.Body`, and shown to copy), pinned to the repository, number, head
  commit and base branch it was anchored to, with each commented file's patch digest
  (`DraftReview.Patches`, `worklist.PatchDigest` = `ghcomment.PatchDigest`). Context lines anchor RIGHT only, as
  GitHub defines them, and the annotated diff stays within its byte budget, notices
  included. `AppendReply` bounds the draft (`BoundDraft`) and drops it from a reply to
  any other turn or when pinned to another pull request; no agent read sends a draft
  or receipt back to a run (`ThreadWindow`, and `RedactDrafts` on the whole-list
  read). The thread offers only the newest draft request's reply
  (`WorkItem.LatestDraft`; an empty redraft retires the previous draft), only while
  its pin matches the item, and shows the exact stored text beside each checkbox,
  in a box the owner may edit in place until it is confirmed (one form: no separate
  edit mode). Its "Save edits" (`webui.EditDraftReview`, same-origin only, a
  `formaction` of the same form) saves the text as the draft
  (`worklist.EditDraft`: comment bodies and the summary only, never an anchor, the pin
  or the approval; an emptied comment goes; bounded by `BoundDraft`, so a typed
  command line is made inert, and trimmed only of the blank lines it starts with
  (`trimDraftText`: blank as Markdown counts it, spaces and tabs alone, so a
  nonbreaking space is kept; the first line's indentation, a code block, and everything at
  its end, where a fence left open makes blank lines and spaces data, are kept); `DraftReview.Edited` counts edits and is in the digest,
  so an older page confirms nothing; `AppendReply` clears it from a run; an edited
  draft is never `RedraftRedundant`, since drafting again is how a removed comment
  comes back; a confirmed draft is not editable; of two copies of a turn the draft of
  the confirmation `mergeReceipt` keeps wins, `mergeDraft`) and sends nothing, and
  the thread says when gofer stored other text than typed (`draft_edit=adjusted`).
  Create saves the form's text the same way first (`webui.draftEditForm`; a form
  whose text is as stored, `webui.draftUnchanged`, costs no store write), and when
  it can send it as saved, claims it in the same store update
  (`worklist.EditAndClaimDraft`), so no request sees the edited draft unclaimed;
  it then creates from the stored draft, so confirmation still reads only the
  store, and records on its claim the digest the page named (`DraftReceipt.Form`), so a retry
  of the same request, after a lost answer or overlapping it, or another tab's form
  of that revision losing the claim to it, is shown its receipt
  (`webui.confirmedAs`; an empty `Form` matches no request), never refused; when
  gofer stored other text than typed (`EditResult.Adjusted`), or cannot map
  positions (`EditResult.Kept` nil, which is never nil otherwise), it creates
  nothing and lands on the saved text to check (`draft_edit=held`), so what is sent
  is always exactly the text the owner last saw. The owner's selection follows each
  comment across an edit (`webui.draftSelection`, re-mapped by `EditResult.Kept`;
  the summary's checkbox is always shown and kept as set), so an edit never checks
  the approval again, and every way back from Create (its error pages' Try again,
  built before its first read, and the result page's way back, `draftResult.Back`,
  included) carries it; on a landing it and the save's notice apply only while the
  query names the offered draft (`msg`, `digest`). While a draft is offered, even
  with a reply pending, the `<noscript>` timed refreshes are held (`HoldRefresh`)
  and a manual reload is offered. The agent reply's text keeps what was drafted.
  `webui.CreateDraftReview` (same-origin only) reads the draft from the store, never
  the form (which names the turn, the draft's `Digest`, covering the pin, and the
  positions to keep), claims a durable `DraftReceipt` on the turn
  (`worklist.ClaimDraft`) before calling GitHub, and settles or releases it
  (`SettleDraft`, under its own deadline, never the request's): a draft creates at
  most one review, and a replayed confirmation shows the receipt and sends nothing.
  A recorded outcome and a replay redirect to the thread's receipt of one attempt
  (`draftReceiptURL`: `receipt=<turn key>`, `at=<claim time>`, `replay=1` for a
  replay, which the receipt then says sent nothing, `#pending-review`), which links
  to the review; the GET shows that attempt's receipt, or the result page for it
  (naming the draft's pinned pull request, `draftResult.pin`) when the thread no
  longer offers that draft (`threadReceipt`), never whichever draft or attempt is
  current, and when the turn no longer carries that attempt's receipt says its
  outcome is unavailable and to check GitHub (`ReceiptNote`, which then holds the
  anchor, and links the pull request only while the turn's draft names it), never
  that it created nothing: no refusal is recorded. Every fallback link
  is built from the draft's repository and number (`draftPRURL`), never the item's
  stored URL. The POST redirects only when `SettleDraft` reports it wrote; a
  claim gone meanwhile (a reset) gets the result page, writing nothing back. The
  result page is otherwise only for a refusal or an outcome gofer could not record.
  `comment.Service.PendingReview` creates it with the write grant only while the user
  has no pending review there, every commented file's patch still has its digest (a
  related merge into the base can move the merge base without moving head or base
  branch), and, checked last, the pull request is open with the draft's head and base
  branch; the POST has no `event`, so GitHub keeps it pending. Any 5xx on a ghcomment
  POST is an unknown outcome, never "not posted". Apart from Approve PR's approval
  (below), gofer submits a review only on the owner's click on its receipt ("Submit review", "Submit and approve" when the kept
  body carries the approval commands; `webui.SubmitDraftReview`), since GitHub's
  "Finish your review" dialog can open empty and replace the body: it sends the
  receipt's `Body` again (`POST …/reviews/{id}/events`, the ID read from the receipt's
  link, `DraftReceipt.ReviewID`), offered only for the receipt the thread shows, with
  a summary (`DraftReceipt.Submittable`), of a current draft (an outdated draft's
  receipt stays read-only), and everything sent comes from the store.
  `ghcomment.Client.SubmitReview` reads the review still PENDING with exactly that
  body (else `ErrReviewGone` / `ErrReviewEdited`: never overwrite an edit made on
  GitHub; a 404 is `ErrReviewUnseen`, which records nothing, since it may be only the
  access failing; only a known submitted state is gone, a missing or unknown one is
  an error). The event is `APPROVE` when the draft approves, the commands were kept,
  and the PR is not the owner's own (`webui.submitsApproval`; `webui.ownPR` falls back
  to `ReasonAuthor` when no author is stored), else `COMMENT`; the form names the
  event its button showed and the handler refuses a mismatch. Whenever the body keeps
  the approval commands, whatever the event (Prow reads `/approve` in a COMMENT too),
  it runs creation's revision check (`checkRevision`) and then reads the review again,
  last; the moment between that read and the POST is unguarded (GitHub has no
  precondition). A body without the commands skips the revision check. A submission, or a review found
  already submitted, is recorded (`DraftReceipt.Submitted`,
  `worklist.MarkDraftSubmitted`; a confirmed submission replaces "elsewhere", which a
  racing tab can record first) and the receipt stops offering it, on the thread and
  the fallback result page alike (`submittedReceipt`), keeping the saved body
  copyable after a submission elsewhere; a lost answer records nothing, and the next
  click reads the review again. A review the owner submitted on GitHub itself is
  recorded the same way (`SubmittedElsewhere`), only by its own ID: enrich records
  the GitHub ID of the owner's newest review it saw submitted
  (`GitHubRef.SubmittedReview`, from the timeline or the review list; a state GitHub
  gives a submitted review, as the Submit button recognizes them, and a submission
  time, `github.submitted`; anything less names none; every page the review list
  read counts, even when its budget ran out before the latest review was found),
  apart from the review button's mark, so it needs no head, and sends it only when
  larger than the stored one. Review IDs grow, so the merge keeps the larger (`KeepSubmittedReview`), and
  marks the receipt whose review the sent or the stored ID names
  (`worklist.SettleSubmittedReceipts`: each is evidence, whatever order runs land
  in); a receipt still being created records every ID refreshes see meanwhile
  (`DraftReceipt.Seen`, at most `MaxSeenSubmitted`; an archive merge keeps every
  copy's on a receipt still being created, and marks a created one whose review is
  among them, `mergeReceipt`), and
  `SettleDraft` matches the created review against those and the stored ID, since a
  refresh can see the review submitted, and a later one, before gofer records
  creating it. Never infer it from times: a review
  submitted after the claim may be another (submitted while gofer created this one,
  or after the owner discarded it), and a review ID names one review on all of
  GitHub, so no other pull request's evidence matches. The receipt keeps it
  whatever the item's evidence says later. The thread then keeps only the record
  (no Submit, pending link, paste prompt or redraft hint). A receipt whose review
  is never seen submitted (discarded, or another review submitted before a refresh
  read this one) stays as it is until a Submit click reads it. Enrich reads no
  review on the owner's own pull requests, so those receipts learn it only from
  that click. An older runtime sends no ID, so it settles nothing.
- Every post gofer makes to GitHub for the user starts a GitHub refresh in the
  background (`webui.Handler.refreshAfterPost`): a comment or Approve PR batch,
  from the radar or an item's thread (ADR 0013, both through `runBatch`), that
  posted anything or has an unknown outcome (an approval only follows a posted
  comment), and a receipt's Submit review that submitted or may have. It owes the
  owner a run (`Ingestor.RefreshFollowUpItems`; Unhide's `RefreshFollowUp` owes a
  whole one), since an ingest run already in flight may have read GitHub before the
  post. The debt is recorded before the call returns and the first try runs in the
  background, so the response never waits and the page rendered next counts the
  refresh in flight. The owed run refreshes the items posted to alone, as an item's
  own refresh button does (the item refresh above): each read
  directly from GitHub, then enriched, its turn read and ranked, with no search and
  no other item read or ranked (`followUp.scope`, `dispatchIngestScoped`: one item
  as run parameter `item`, with `itemRefreshDeadline`; several as `items`,
  `ingest.ItemsParam`, with `ingestDeadline`). Beside `items` it sends
  `focus_items` (`ingest.FocusItemsParam`, `agent.Params.FocusItems`) naming the
  same items, so a runtime that does not know `items`, and refreshes the whole
  worklist, still spends chat-model calls only on them: the turn reading filters to
  them BEFORE its `turnReadLimit`, and the ranking from its usual top-N selection.
  Joined debts union their items, a whole debt (an unhide) stays whole, more than
  `maxRefreshItems` owes the whole worklist, and any accepted ingest run reserved
  after the last join that covers every item owed pays it (`followUp.covers`): a
  whole one (a click, a tick) or an item refresh naming them all (the owed run, or
  the item's own refresh button for a debt of that item). A run
  still owed counts as a refresh in flight (`RefreshState`, `LocalRefreshState`), so
  a page keeps watching through the gap before the owed run starts (the no-script
  radar keeps its refresh); `RefreshState` reads the current run, the debt and the
  version under one lock AFTER its status probe, since the run it probed may have
  ended and another started meanwhile. The thread a submitted review lands on
  (`submittedReceipt`) watches the refresh only while one is in flight, and its
  watcher stops on an idle answer (`data-stop-idle`, `WatchStopIdle`: the refresh
  gave up), so a receipt left open is never reloaded by an unrelated refresh; the
  radar and a post-unhide thread keep polling while idle. Without script it offers a
  Reload link (`ReceiptReloadURL`) whose render asks the backend (`refresh=1`, as
  the radar's no-script refresh does); the link names no fragment, since a link to
  the current URL with one only scrolls. Creating a pending review
  asks for none: only its author sees it, and no refresh reads it. A new web-tier
  write to GitHub calls it too.
- Approve PR (ADR 0012, `internal/comment/approve.go`, `ghcomment.Approvable`/
  `Approve`): the bulk comment box shows it beside Post while the comment asks for an
  approval (`comment.ApprovalWords`: "lgtm", "approve" or "/hold cancel" in any
  case, and no line
  cancelling one as Prow's approve plugin reads it: `/lgtm` or `/approve` with
  "cancel" anywhere in its arguments, or `/remove-lgtm`, `/remove-approve`;
  `static/comment.js` mirrors it, and the server checks it again for form
  `action=approve`). It approves only the revision the radar row showed: each
  checkbox carries the head commit and base branch (`selectionValue`, `head`/`base`,
  from `webui.approvalRevision`: the CI summary's commit and the base enrich read
  with it, `CISummary.Base`, unless contested, stale, or not the review mark's head),
  the row shows them (`revision`), and a row without them cannot be approved
  (`Target.Head`/`Base`). A refill of the box re-checks a Post's rows by destination
  (`pinMatches`) but an Approve PR's only at the revision they were checked at,
  naming the rows it left unchecked (`refillRows`; a kept draft records which it
  was). Every target must be a pull request, checked as stored
  (`webui.approveRefusal`; the stored author's login is not judged, since a rename
  or reused handle can change whom it names) and then on GitHub (`Approvable`): no
  pending review of the user's, the item at that number still the one the row was
  checked for (`Target.Key`, the issue read every comment makes,
  `ghcomment.Expect`), and then, read last so a push, retarget or replacement during
  those reads is seen, the same pull request (its node ID is the issue's), open,
  still at that head and base, and not opened by the user's numeric account id (from
  `github:<id>`), before anything is written, for every target; if one fails,
  nothing posts and the box reopens. The node that first check verified is kept for
  the batch (`Target.node`, never stored), and every later check, the comment and
  the approval are held to it (`Expect.NodeID`): a row identified only by type and
  creation time could otherwise match a replacement created in the same second. Then, per target, `Approvable` runs again
  right before the comment (a Prow command carries no commit, so a change found then
  skips that target), the grant is re-read after it, the comment posts as Post posts
  it, and only after a certain 201, the pause, and `Approvable` once more (the
  approval's commit pins the head, not the base; a change then skips only the
  approval, and the comment's receipt stands), an APPROVE review with no body, pinned
  to that head and addressed to the pull request node that last check verified
  (GraphQL `addPullRequestReview`, never by repository and number: two pull requests
  can share a head and base, and the number can be reused between the reads).
  Approvals are writes like posts: spaced, the grant re-read right before each,
  stopped by a 401, rate limit or widened scopes, and a lost answer, or an answer that
  does not say `APPROVED` (read as the comment's is, `graphQLOutcome`), is
  `ApproveUnknown`, never "approved" or "not approved"; an unknown answer that also
  carries a rate limit stops the rest of the batch, as an unknown comment's does. The commenter offers it only through
  `webui.CommentApprover` (`CanApprove`; `comment` asserts `ghcomment.Client` is an
  `Approver` at compile time). Enrich must ship with the web tier: CI stored by an
  older runtime has no base, so Approve PR refuses those rows until a refresh.
- The thread composer's comment mode (ADR 0013, `internal/webui/threadcomment.go`): a
  picker below the box ("Send to Discussion Thread", the default, or "Send to PR as
  Comment" / "Send to Issue as Comment"; shown only while commenting
  is connected and the item is on the radar) makes Send post the box as the owner's
  comment on the thread's item, and Approve PR shows beside it while the comment asks
  for an approval, on a pull request whose revision gofer vouches for (shown beside
  it). The server reads the mode (`ThreadPost`, form `mode=comment`), so it works
  without script; `static/comment.js` drives both the radar's box and this one. It is
  the bulk comment for one item (`postComment`, `runBatch` with a thread): same key,
  same-origin and URL-encoded checks, pinned selection, and a form naming any other
  item, or more than one, posts nothing. Its outcome shows on that thread only
  (`commentView.Thread`), hidden item included; a comment that posted nothing comes
  back in the composer only while the item still names its destination
  (`pinMatches`; otherwise it is shown to copy), and nothing is kept for after
  reconnecting. Without script a `<noscript>` block explains Comment and offers Approve
  PR (`action=approve` always posts a comment). The comment is recorded as a
  `worklist.RoleComment` turn BEFORE it is posted, `Pending` (`worklist.AppendComment`,
  only while the item is on the radar and names the destination; otherwise, or if
  the write fails, nothing is posted), then replaced by a new turn at the end with a
  new ID (`SettleComment`) or, when GitHub certainly took nothing, removed
  (`DropPendingComment`, retried by `retryRecord`; a removal that still fails is
  reported). The outcome is recorded only while the item still names the
  repository and number (a mismatch removes the pending turn); the turn records them
  (`PostedComment.Repo`, `Number`, and an approval's `Commit` and `Base`) and is
  shown and read against them (`PostedCommentText` takes the item's current
  destination; the page says "Posted on" only for a confirmed post). Discuss joins
  adjacent same-role turns (`llm.joinTurn`): a comment is a user turn, and some
  endpoints refuse roles that do not alternate. A pending turn is
  withheld from every model read like a hidden one (`Message.WithheldFromModel`:
  use it, not `Hidden`, wherever a model's view of the thread is built or judged). Removal is the one single-turn removal from a thread, only
  of a turn never toggled (it would move `VisibilityRev` back), so a comment in flight
  cannot be hidden (`CommentInFlight`, `commentFlightWindow`); one still pending after
  it reads as interrupted. Web tier only: `AppendReply` clears `Message.Comment` on any
  reply. Hiding a comment turn withholds gofer's copy only: Discuss still reads the
  item's GitHub comments as live context. That role is neither question nor answer: rules about pending,
  stalled, retried or answered turns read only `RoleUser`/`RoleAgent`, so never treat
  "not a user turn" as "an agent turn" (`Unpaired` skips it explicitly). Models read
  it as the user's words said on GitHub (`worklist.PostedCommentText`, in converse,
  research and the drafter); the runtime must ship with the web tier.
- Commenting with a personal access token (ADR 0011, `internal/auth/token.go`) is
  opt-in (`GITHUB_WRITE_TOKENS=true`, which config refuses without the write
  client or without an https `BASE_URL`, loopback excepted; a bad value is never
  echoed). The token is stored as the write grant (provider `github-write`,
  `ClientID` = `auth.PersonalTokenClient`), so the lock, versioning, logout ledger and
  the broker's refusal all apply unchanged. `ConnectWriteToken` checks it with
  `GET /user` (classic: `X-OAuth-Scopes` present; scopes exactly `public_repo`; an
  expiry header within `maxTokenLifetime`; the session's account; the allow-list) and
  stores it only when nothing usable is connected or pending (`storeWriteToken`; an
  expired token is replaced, a pending disconnect nobody here is running is finished
  first through `claimLogout`/`runLogout`, and the OAuth callback refuses to replace
  a live token, revoking its new OAuth token). Read
  through `fromConfiguredClient` (a token counts only while tokens are allowed) and
  `tokenExpired` (an expired token is not connected and not handed out). Every
  stranded state keeps a way out on the radar (`CommentingState`): an expired or
  disabled token (stored while tokens were allowed) or a grant from a previous
  commenting app (`OtherClient`) gets Disconnect, and a pending cleanup gets Retry
  disconnect. The OAuth callback enforces it too (the thread page has its own
  connect link): it refuses to replace a live token or another app's grant. A token
  connection that ran a pending disconnect first reports what that left
  (`tokenConnectedNotice`, `priorWarning` on failure): an OAuth grant GitHub did not
  confirm revoked sends the user to revoke it, since gofer no longer holds it; a
  credential of unknown kind names both settings pages; the copy is called deleted
  only once the vault confirmed it; and the token just connected is never one to
  delete. A rejection
  is confirmed with `GET /user` (`tokenAlive`), never check-token, and logout's
  `revokeLocked` skips revocation for a token (`tokensSettings`). Report a deletion
  only from `logoutResult.tokenDeleted`/`cleanupPending`, never from which settings
  page is listed, and report `cleanupPending` even when revocation was `confirmed`
  (for a non-GitHub provider "confirmed" only means nothing to revoke: claim no
  revocation), and nothing about cleanup from a logout that did not own it
  (`cleanupUnknown`). A revocation GitHub confirmed is remembered for that
  credential version (`credLocks.revoked`, in memory), so a retry only deletes.
  Every ghcomment write checks the token's `X-OAuth-Scopes` on the
  request before it (`writeRepo`): more than `public_repo` writes nothing
  (`ErrTokenScopes`), and the service drops a widened token (`WriteScopesChanged`,
  which reports whether the vault confirmed the deletion; only then do the words say
  so); a missing header writes nothing either (`ErrScopesUnknown`) and keeps the
  credential. `ghcomment` reads an
  organization's OAuth App access restriction as `AppRestrictedError`, which the
  comment service words for the user.
- Work sessions (ADR 0015, `internal/worksession`, `internal/webui/worksession.go`):
  a box atop the radar, under "Comment on selected items", for a conversation about
  the radar's ranked and Waiting rows the project, label and author filters and the
  title search select (not the hidden section, not attached references), 1 to
  `worksession.MaxItems`. A session is keyed by those filter inputs and the items
  (`worksession.Key`: ID and `worklist.Identity` each, in no order), so another
  filter, search or item set is another session, and a session never follows its
  filter to new items. The server renders the box for no search; `static/session.js`
  reads it again (`GET /sessions/panel`) when what the page shows changes (the search,
  a swap: the box is a `data-swap-keep` island, so the filters come from the radar's
  `[data-session-scope]` outside it) and while a reply is pending, never over typed
  text, and never loses it (text no composer can take is shown unsent; a new render
  takes the text and the Model and Effort choices as they are when it lands, holding
  the choices with unsent text, and only the latest read's answer is used; a read
  that lands reads again if the page moved on meanwhile). Each item's own radar row (never its group,
  which a swap updates around a held row) carries `data-member` (`worksession.Token`)
  and `data-member-title`, and every read and send names the
  rows shown (`shown`) and the account the page was rendered for (`account`): rows
  that are not the items gofer selects now (`TokensAgree`) get no composer ("behind")
  and a refused send (text offered back); another account's form or read does
  nothing and echoes nothing. A search over `MaxSearchBytes` starts no session
  (refused, never cut). A send also posts the filters, `q` and the key, refused unless
  the items make that key. A turn is a `github-converse` run with run parameter
  `session` (`ingest.SessionParam`) and `turn`, reading `GET /agent/session` (the
  window and one summary per member, `worksession.ReadBriefs`, at most
  `MaxBriefBytes` each, written by the web tier with research left out, since no
  thread is there to check its turns visible; a member gone or replaced at its path
  is unavailable, never looked up; the whole read bounded as encoded by
  `worksession.NewRead`, within `MaxReadBytes`) and answering `POST /agent/session/reply` (once per
  turn, `Session.ApplyReply`); the model (`llm.Converser.SessionReply`) gets those
  summaries and the read-only GitHub tools. Sessions write no item, score or
  research, and Reset Conversations leaves them. At most `MaxSessions` per owner: a
  first send's session is provisional until a dispatch of a turn it holds is known not
  refused (any send's, from the radar or the session's page), then confirmed (only
  while it still holds that send's turn: a deleted session started again reuses its
  key), and the least recently active confirmed sessions go
  (`Store.Evict`, `Evictable`, which never counts or drops a provisional one); a
  session with no turn is removed (a refused first send leaves nothing). What a send
  does after its dispatch runs detached from the request, bounded. A turn past the
  window whose run ended is shown stalled only after the session is read again, and
  only when that read succeeds and holds the same turn (a session found gone is never
  retried). A page's first render asks the backend nothing (`SessionRunning` with probe
  false); the box's poll, the no-script `check=1` refresh and Retry ask, bounded by
  `sessionProbeTimeout`. A 404 ends the box's polling (a deleted session, with a link
  back; on the radar, work sessions turned off: no Send left), keeping typed text; a
  failed store read is never a missing session (503, or the radar's box `unread`,
  polling), and a failed box read is tried again, pending or not, with backoff (the
  reply poll paused meanwhile; a Send's read retried as itself, the draft carried,
  cancelled only by a newer read that starts, never by a read waiting on typing; a
  focused composer keeps its focus and selection through any replacement). In `work_sessions` (migration 5) or in memory without `DATA_DIR`. The Work
  Sessions page (`/sessions`, beside Reset Conversations) lists them;
  `/sessions/view` continues one, says when the radar shows other items for its
  filters, and offers Retry, to the model the turn was sent to (`Session.Choices`).
  The runtime must ship with the web tier.
- Schema changes are a new numbered file in `internal/storage/migrations/`; never
  edit an applied one.
- To ship a workload-only change (`internal/agent`, `internal/llm`,
  `internal/github`) to the kind cluster without restarting the web pod, use
  `make kind-load-runtime`.
- Reasoning effort (`internal/worklist/effort.go`): a turn is answered at a level,
  `worklist.EffortMax` or `EffortMedium`, read only through `Message.EffortLevel`:
  the level the user asked for (`Message.Effort`, set by the composer's Effort picker
  only when the chosen model accepts one, `webui.turnEffort`; a run's reply never
  carries it, `AppendReply`), else the kind's: a review request (a 2nd opinion
  included) and a draft-review request at max, a Discuss turn and a synthesis at
  medium. A connection maps each level to its models' own word
  (`AIConnection.Effort`, `"effort": {model: {"medium": v, "max": v}}`, checked by
  `config.checkEffort` and mirrored in the gateway script's jq validator, which
  `TestValidatorMatchesLoadConnections` holds together; the gateway rewrite carries
  it), and a model it does not name is sent no effort, since some refuse the
  parameter. Dispatch carries the answering model's mapping on converse runs only
  (`ingest.EffortMediumParam`/`EffortMaxParam`); the run puts the turn's level on
  the context (`worklist.WithEffort`) of the converser and drafter calls alone, which
  send it as `reasoning_effort` (chat completions) or `reasoning.effort`
  (Responses), with no temperature (`chatRequest.MarshalJSON`: reasoning models
  refuse a non-default one); ranking, research and the turn reading never send one.
  An older runtime ignores all of it and answers at the model's default. Before
  mapping a model, run `AI_TOKEN=... go run ./hack/effortprobe`: it sends what gofer
  sends at each candidate value and reports which the provider accepts and whether
  the reasoning grows; `internal/modelgateway`'s test checks the gateway passes the
  field through. A repeated `effort` field (any case) is read as the gateway
  script's `field()` reads it, the last one in jq's object order
  (`config.lastField`), never merged, and inside it a repeated key keeps its last
  value (decoded untyped first), so direct and gateway mode agree. Behind an
  installed gateway, `make deploy` routes the saved `AI_CONNECTIONS_BEFORE_GATEWAY`:
  mappings added to the base after the install need the provider `AI_CONNECTIONS`
  passed to `make deploy` once. On the Responses API a reply's output items
  (reasoning included) are replayed verbatim on the next tool round
  (`chatMessage.items`), since a function call sent back without its reasoning item
  is refused.
- The conversation's tool loop also answers early (`timeRunsShort`, `timeShortNote`)
  when the run's deadline would not cover another round (as slow as its slowest call)
  and, after it, the whole answer (at least `answerReserveMin` or twice its slowest
  call, plus `replyReserve`): a turn the deadline cuts off posts nothing, and a retry
  starts over. Never reserve the answer alone: the round would spend its margin. A round's tool calls run
  under a deadline that leaves the same reserve (`toolContext`); once it passes the
  rest are skipped (`toolSkippedResult`, each call still answered) and the next round
  answers. That context is marked `worklist.WithAnswerReserved`, so a tool with a
  reserve of its own (a checkout, `checkoutBudget`; a CI log fetch, through
  `prow.WithoutReserve`) spends up to it rather than reserving the answer's time
  twice. Each model call's duration and effort are logged ("converse model turn").
  Every model call (`llm.chat`) is bounded by its context (`llm.callContext`): in a
  run it may run until `replyReserve` before the run's own deadline
  (`worklist.WithRunDeadline`, recorded by `agent.Run`), or the caller's deadline if
  earlier, so a stage that already keeps time back (the turn reading) is never
  reserved for twice; outside a run a caller's deadline stands, and with none it is
  `defaultModelTimeout`. The default model client has no client timeout, which
  would cap a call however much of the run is left (a draft of a large diff at max
  effort can take over five minutes before its first byte). Every Responses API call
  streams (`stream: true`, `internal/llm/responses_stream.go`): GitHub Copilot's
  front end ends a request that has sent nothing back for about ten minutes (a 504),
  and a call that is not streamed sends nothing until the model is done, while a
  stream sends a progress event every few seconds. gofer still reads only the final
  `response.completed` event's response, which must be a JSON object (output items
  reported done stand in for an empty output); a failed, incomplete or cut-off stream
  is an error. The body decides which it is, never its Content-Type (`sniffBody`, past any blank space, which counts against the limit of the format it opens: `maxBody` for JSON, `maxStreamBytes` for a stream):
  a provider that ignores the stream request answers with the response object, and
  agentgateway relays that labelled `text/event-stream`. A streamed reply is held to
  `maxStreamBytes`, its final response, rebuilt or not, to `maxBody`, and every error
  text, streamed or HTTP, is cut to an excerpt (`errorExcerpt`; an HTML page by its
  title, matched ignoring ASCII case only so offsets stay in the original). Chat
  completions do not stream.
- The conversation's tool loop is capped at `maxToolIterations` rounds
  (`internal/llm/converse.go`); the model's GitHub tools are in `internal/agent/tools.go`,
  and the whole-repository tools (`repo_checkout`/`repo_search`/`repo_list`/`repo_read`)
  in `internal/agent/repotools.go`. A checkout is the ref's tarball unpacked into the
  sandbox's temp directory for that run only, under gofer-side size caps (AEI's pod
  has no scratch volume or storage limit) — see `docs/adr/0003-repository-checkout-tools.md`.
- The runtime reports a run's model time and model/tool call counts on completion
  (`internal/runtime/aei/workload.go`): `measured` collects them and hands them to
  `rt.SetModelTiming`, which the AEI SDK merges into the one terminal report it sends
  from `aeiruntime.Main`. gofer never calls `rt.Complete`: the SDK owns delivery, its
  retry budget, and freeing a durable actor's slot once the report is acknowledged.
  The counts come from an `llm.Collector` on the run's context: model time is elapsed
  time with any call in flight (concurrent ranking calls count once), recorded in
  `llm.chat`, so any new model transport must go through `chat`; tool calls are
  recorded in the converse loop.
- The CI tools (`github_get_ci_status`, `ci_job_summary`/`ci_list`/`ci_search`/`ci_read`)
  are in `internal/agent/citools.go`. The `ci_*` tools open only Prow job URLs in
  allowlisted GCS buckets (`internal/prow/url.go`) and talk only to
  `storage.googleapis.com`, anonymously, through a client that strips credentials and
  refuses other hosts: the runtime's egress is open, so never widen this into a
  general URL fetch. See `docs/adr/0005-prow-ci-log-tools.md`.
- The GitHub Actions log tools (`gha_job_summary`/`gha_search`/`gha_read`) are in
  `internal/agent/ghatools.go`, over `internal/github/actions.go`. They store each job
  log in the same `prow.Session` (`FetchWith`), so the CI byte/file/time budgets, search,
  read and marker scan are shared. The log endpoint redirects to a pre-signed blob URL:
  the API client reads the redirect instead of following it, and a separate client
  fetches the blob, stripping credential headers and `Referer` (net/http sets it to the
  previous, pre-signed URL on a redirect), so the token never leaves the API host.
  Never put the blob URL in an error, not even net/http's inner one. A generic
  `/runs/<id>` check link is an Actions job only when the check's app is
  `github-actions`. See `docs/adr/0006-github-actions-log-tools.md`.
- The workload's GitHub client is public-only, always (ADR 0007 phase 1,
  `internal/github/visibility.go`): every search carries `is:public`, every
  per-repository call first checks `GET /repos/{owner}/{name}` for `"private": false`
  (cached per `Client`, i.e. per run) and uses the canonical name it returns, and an
  API-host redirect is followed only to a repository that passes the same check. A new
  per-repository call must go through `Client.get` or call `c.gate` itself, and no
  GitHub API request uses `http.Client.Do`, which quotes a malformed redirect `Location`
  in its error: use `apiDo`/`roundTrip`. Test stubs
  must answer that lookup: wrap the handler in `githubtest.PublicRepos` (which also
  applies `githubtest.OnePull`: issue and pull fixtures naming no node ID are given
  one, the same at one path, since `FetchItem` combines only reads naming one). Ingest drops
  hits not confirmed public, and an unknown answer makes the fetch incomplete.
- GitHub sign-in is an OAuth app or a read-only GitHub App (`GITHUB_CLIENT_KIND`,
  ADR 0007). Every write of a stored credential — the callback's `Put`, logout, the
  broker's refresh and legacy tagging — goes through `internal/auth/credential.go`
  under one per-(user, provider) lock, and every write mints a new credential version
  (sealed with the token; no migration). Logout sets a tombstone (`credLocks`) that
  makes it the only writer left: other holders refuse to vend and delete nothing,
  and logout revokes, then deletes, under the lock (or in the background once the
  lock frees). The pending logout is also recorded durably (`vault.LogoutLedger`: a
  marker row under a reserved provider name in `credentials`, no migration), so the
  refusal survives a restart; the next lock holder, or startup, finishes it. Pairs
  that must agree after a crash commit in one SQLite transaction: the logout marker
  with the session delete (`MarkLogoutEndingSession`, which records nothing unless
  it removed the session), and a sign-in's credential with clearing the marker
  (`PutClearingLogout`). Marker transitions and in-memory ownership (a
  `localLogout` record per logout, in `internal/auth/logout.go`) change together
  under `credLocks.markerLock`.
  Never write the vault from anywhere else. A
  credential from another client is never vended. The broker answers "sign-in
  required" with 410 and code `sign_in_required`; the workload (`internal/agent`,
  which does not import the web tier) repeats both, and a test in `internal/api`
  holds them together. The workload's GitHub calls go through a `tokenHolder`, which
  re-vends once on 401 with `rejected=<version>`; a Discuss turn that finds sign-in
  required saves a reconnect notice (`worklist.NoticeReconnect`), never an answer.
- The model gateway (ADR 0008) is optional; per-run vending is the default. With
  `AI_GATEWAY_URL` set the web tier refuses `AI_TOKEN` and any `AI_CONNECTIONS`
  endpoint off the gateway's origin, because a run sends its run credential to a
  gateway connection. The gateway routes by model (no `params.model`; both
  `completions` and `responses`), and its config is the plain file
  `deploy/k8s/model-gateway/config.yaml`, which `internal/modelgateway`'s test runs
  unchanged: edit that file, not a copy, and re-run `make model-gateway-test` when you
  change it or bump the pinned release. The cluster steps live in
  `hack/model-gateway/model-gateway.sh` (fake-kubectl tests beside it): check and read
  back every write, remove gofer's `AI_TOKEN` only after the gateway holds the key and
  gofer's config points at it, restore the saved `AI_CONNECTIONS_BEFORE_GATEWAY`
  verbatim on rollback (and keep it until the rollback finishes, so a partial down can
  be re-run), and never write a key from `make deploy`. `make deploy` sets
  gofer-config's `AI_CONNECTIONS` in the rendered base (`model-gateway.sh render`)
  rather than patching after the apply; behind the gateway that value comes from the
  saved provider connections, in the script's own temp directory (`apply-base`).
  `BASE_URL` and `COOKIE_SECURE` (`DEPLOY_BASE_URL`, `DEPLOY_COOKIE_SECURE`: from
  `BASE_URL` and `TLS_HOST`) are set in that rendered base too, never patched after
  it: a new image starts a rollout at the apply, and its pod would otherwise run
  with the base's localhost URL and insecure cookie. `apply-base` applies gofer-config
  alone, reads back every key of the rendered ConfigMap, the base's defaults included
  (`kubectl create --dry-run=client -o json` reads it; an apply that exits 0 is not
  proof of a write), then patches `ALLOWED_GITHUB_LOGINS` into it (a patch, so it persists across
  deploys that omit it), and only then the rest of the base: a multi-object apply is
  not transactional, so a StatefulSet applied beside a refused ConfigMap would start
  the new image on the old configuration; a failed config write applies nothing after
  it. With `TLS_HOST`, the HTTPS route's prerequisites (`TLS_PREFLIGHT`, a valid DNS
  name included) are checked before anything is applied. `deploy-tls` sets `BASE_URL`
  and `COOKIE_SECURE` through `model-gateway.sh tls-config`, a patch read back, before
  it restarts gofer. A
  failed read is never "absent" (dev-secrets included), the key never appears in a
  process's arguments, gofer-secrets' key is removed by a test-and-remove JSON Patch
  (from the data and from the `last-applied-configuration` annotation),
  and no AI_CONNECTIONS is written that gofer's `LoadConnections` would refuse with
  the model on (the script's jq validator mirrors it; `TestValidatorMatchesLoadConnections`
  holds them together, so extend its corpus when either changes) or whose endpoint is
  not exactly the upstream plus `/chat/completions` or `/responses`. Read a
  connection's endpoint only through `jq_lib`'s `endpoint` (gofer's effective field),
  never `.endpoint`. `/agent/*` gets no CORS handling: a 204 from
  `/agent/model-access` authorizes a model call.
- `go test` binds httptest sockets; run it outside a restrictive sandbox.

## Build / test / run

```
make build   # go build ./...
make test    # go test ./... (the radar and thread swap's browser tests skip without Chrome)
make browser-test  # those browser tests (radar and thread), required: fails without Chrome or Chromium (GOFER_CHROME)
make run     # run the web tier alone (local UI/OAuth; dispatch needs an aei-controller)
make genkey  # an Ed25519 keypair for local runs (in-cluster, AEI's public key is used)
make dev-up  # deploy web + runtime images and the AgentApp to kind (AEI must be installed first)
make kind-load-runtime  # rebuild + load only the runtime image
make push IMAGE=... RUNTIME_IMAGE=... PLATFORM=linux/amd64  # build both images for a platform and push them
make deploy KUBECONFIG=<file> IMAGE=... RUNTIME_IMAGE=...  # apply to any cluster (no kind, no secret creation); dev-up shares its apply step
make backup-apply KUBECONFIG=<file> SNAPSHOT_CLASS=<class>  # scheduled data-volume snapshots (snapshot, snapshots, restore, backup-down)
make registry-purge-apply ACR_NAME=<registry>  # weekly deletion of every gofer image a cluster does not run (make deploy locks what it deploys; README, "Old images"); registry-purge-dry-run first
make registry-protect KUBECONFIG=<file>  # lock what the cluster runs, release its own locks on what it no longer runs: after any deploy that is not make deploy
make model-gateway-apply KUBECONFIG=<file>  # optional: agentgateway holds the model key + a shared budget (model-gateway-check, model-gateway-down)
make model-gateway-test  # the gateway's end-to-end check on this machine (fetches the pinned agentgateway release)
make install-ingress KUBECONFIG=<file>  # once per cluster: Traefik + cert-manager (pinned charts) for HTTPS
make deploy ... TLS_HOST=<dns name> ALLOWED_GITHUB_LOGINS=<logins> [ALLOWED_SOURCE_RANGES=...]  # HTTPS with a Let's Encrypt certificate, sign-in limited to those GitHub logins; make tls-status to watch it
```

See README.md for the kind walkthrough, including the AEI-side install.
