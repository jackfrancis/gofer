// Package ingest turns a user's intent — an empty worklist, a Discuss turn, a bulk
// review — into agent RUN REQUESTS and hands them to a Dispatcher.
//
// The Dispatcher is the seam an agent-runtime backend plugs into (see internal/runtime
// for the contract). gofer always constructs the full run intent (RunSpec) for each
// action; a backend implements Dispatcher to execute those RunSpecs — running the
// workload in internal/agent under the run's scoped identity and writing results back
// through the agent plane (POST /agent/worklist). The default backend is
// NoopDispatcher, which accepts and drops every run, so with it the worklist is never
// populated; selecting a backend that executes runs is what fetches and returns work.
package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// RunSpec is gofer's provider-neutral request to execute one agent run: which
// workload (TaskRef), its parameters (owner, item, non-secret model coordinates), the
// acting identity (Subject + Scopes + Audience), and a deadline. A concrete agent
// runtime consumes this; NoopDispatcher discards it.
type RunSpec struct {
	TaskRef    string            // github-ingest | github-converse | github-research
	Parameters map[string]string // owner, gofer_url, ai_endpoint, ai_model, ai_auth, bots, item (converse, research, a one-item ingest), independent, ai_effort_medium/ai_effort_max (converse)
	Subject    string            // the acting user id
	Scopes     []string          // capability scopes the run is authorized for
	Audience   string            // binds the run credential to gofer's agent plane
	Deadline   time.Duration
}

// RunStatus is the lifecycle a Dispatcher reports for a submitted run.
type RunStatus struct {
	Phase   string // Succeeded | Failed | Running
	Message string
}

// Dispatcher executes agent runs — the seam an agent-runtime backend plugs into. An
// implementation dispatches each RunSpec to run gofer's agent workload (internal/agent:
// fetch GitHub work, enrich, rank, converse) under the run's scoped identity, and
// reports the run's lifecycle back through Status. The default implementation is
// NoopDispatcher; concrete backends live in internal/runtime/<name>.
//
// Submit's error says whether the run might exist: an error wrapping ErrNotAccepted
// means the backend definitely did not accept it (it answered with a refusal, such as
// an overload, or the request never left gofer); any other error leaves acceptance
// unknown (a response lost after the request was sent), and gofer then treats an
// ingest run as possibly running until its deadline.
type Dispatcher interface {
	Submit(ctx context.Context, spec RunSpec) (runID string, err error)
	Status(ctx context.Context, runID string) (RunStatus, error)
}

// ErrNotAccepted marks a Submit error after which the backend certainly holds no run.
var ErrNotAccepted = errors.New("the backend did not accept the run")

// GitHubSubject reports whether subject is a GitHub account as gofer names one at
// sign-in: "github:" followed by the account's numeric ID in decimal, with no leading
// zero (internal/auth formats it with strconv). gofer's
// runs work a GitHub worklist with that account's delegated GitHub credential, so a
// run acts only for such a subject: another provider's session (google:, microsoft:)
// has no GitHub credential for a run to vend, and AEI's identity grant for gofer
// covers only GitHub subjects (README, "AEI identity grant").
func GitHubSubject(subject string) bool {
	id, ok := strings.CutPrefix(subject, "github:")
	if !ok || id == "" || id[0] == '0' {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// submit is the one way a run reaches the backend: it refuses, as a definite
// refusal, a run that does not act for a GitHub account (GitHubSubject), and submits
// everything else.
func (i *Ingestor) submit(ctx context.Context, spec RunSpec) (string, error) {
	if !GitHubSubject(spec.Subject) {
		return "", fmt.Errorf("ingest: %s run not dispatched: runs act only for a GitHub account: %w", spec.TaskRef, ErrNotAccepted)
	}
	return i.d.Submit(ctx, spec)
}

// ErrRunShared marks a converse dispatch that submitted no run because one for the
// same turn is already in flight (the in-flight gate): the request shares that run.
// It is not a failure; it tells a retry that no run of its own started, so the turn
// keeps the earlier run's attempt (worklist.WorkItem.RevertAttempt). Errors that
// match it are *RunSharedError.
var ErrRunShared = errors.New("ingest: a run for this turn is already in flight")

// RunSharedError reports that the dispatch for Ref shared a run already in flight
// (ErrRunShared).
type RunSharedError struct{ Ref worklist.TurnRef }

func (e *RunSharedError) Error() string {
	return fmt.Sprintf("%v: item %s, turn %s", ErrRunShared, e.Ref.Item, e.Ref.Turn)
}

// Is matches ErrRunShared.
func (e *RunSharedError) Is(target error) bool { return target == ErrRunShared }

// RunRefusedError reports that the backend certainly refused the dispatch for Ref
// (it wraps an error matching ErrNotAccepted), so no run exists for that attempt.
type RunRefusedError struct {
	Ref worklist.TurnRef
	Err error
}

func (e *RunRefusedError) Error() string {
	return fmt.Sprintf("item %s, turn %s: %v", e.Ref.Item, e.Ref.Turn, e.Err)
}

func (e *RunRefusedError) Unwrap() error { return e.Err }

// RefusedRuns returns the turns err reports as certainly refused (RunRefusedError):
// err may be one dispatch's error or a batch's joined errors.
func RefusedRuns(err error) []worklist.TurnRef {
	var out []worklist.TurnRef
	var walk func(error)
	walk = func(err error) {
		switch e := err.(type) {
		case nil:
		case *RunRefusedError:
			out = append(out, e.Ref)
		case interface{ Unwrap() []error }:
			for _, inner := range e.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(e.Unwrap())
		}
	}
	walk(err)
	return out
}

// SharedRuns returns the turns err reports as sharing a run already in flight: err
// may be one dispatch's error or a batch's joined errors.
func SharedRuns(err error) []worklist.TurnRef {
	var out []worklist.TurnRef
	var walk func(error)
	walk = func(err error) {
		switch e := err.(type) {
		case nil:
		case *RunSharedError:
			out = append(out, e.Ref)
		case interface{ Unwrap() []error }:
			for _, inner := range e.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(e.Unwrap())
		}
	}
	walk(err)
	return out
}

// NoopDispatcher is the default backend: it accepts every run and does nothing (no-op,
// always success). With it selected nothing executes, so no work is fetched and no
// reply is written back — selecting a concrete backend is what brings the worklist to
// life.
type NoopDispatcher struct{}

var _ Dispatcher = NoopDispatcher{}

// Submit accepts and drops the run, reporting success with an empty run id.
func (NoopDispatcher) Submit(context.Context, RunSpec) (string, error) { return "", nil }

// Status reports success for any run id (no run ever actually failed because none ran).
func (NoopDispatcher) Status(context.Context, string) (RunStatus, error) {
	return RunStatus{Phase: "Succeeded"}, nil
}

const (
	// ingestDeadline bounds a github-ingest run (a paginated GitHub walk, then enrich
	// and rank). converseDeadline bounds a slower model turn. researchDeadline bounds
	// a github-research run: one item read, one model call, one write.
	ingestDeadline   = 10 * time.Minute
	converseDeadline = 15 * time.Minute
	researchDeadline = 5 * time.Minute
	// reviewConcurrency bounds how many review turns a bulk action dispatches at once.
	reviewConcurrency = 8
	// retryAfter bounds how long a tracked backfill run is treated as in-flight before
	// EnsureBackfill dispatches a fresh one. It matches the ingest run deadline, so a
	// healthy run is never piled on while a lost or stuck run eventually retries.
	retryAfter = ingestDeadline
)

// itemRefreshDeadline bounds a one-item github-ingest run (RefreshItem, or a
// follow-up owed for one item): two reads of the item, its timeline and CI, and at
// most one model call each for the turn reading and the ranking. The gate still holds
// it for the ingest ttl at most, since the backend's status frees it as soon as it
// ends. A run of several items (ItemsParam) gets ingestDeadline: it reads each, and a
// runtime that does not know the parameter refreshes the whole worklist instead.
const itemRefreshDeadline = 5 * time.Minute

// Ingestor turns web-tier actions into agent run requests and submits them through a
// Dispatcher. It implements worklist.Ingestor and worklist.BackfillProber.
type Ingestor struct {
	d          Dispatcher
	audience   string
	sinkURL    string
	aiEndpoint string
	aiModel    string
	aiGateway  bool // the model is reached through gofer's model gateway (run parameter ai_auth)
	// efforts names, per connection endpoint and model, the reasoning effort each of
	// gofer's levels maps to (UseEfforts); a converse run carries its model's as the
	// run parameters ai_effort_medium and ai_effort_max.
	efforts map[effortModel]map[string]string
	bots    string // BOT_REVIEWERS, comma-separated (run parameter bots)
	log     *slog.Logger

	mu   sync.Mutex
	runs map[runKey]*run // the most recent run per key: the in-flight gate (gate.go)
	// gens counts, per owner, the ingest runs the backend has accepted; each accepted
	// run takes the next generation (run.gen). dones is the highest generation known
	// to have ended (failed, succeeded, or past its deadline): the refresh version a
	// worklist page compares to notice results it does not show (RefreshState).
	gens, dones map[string]uint64
	// refreshed and itemsRefreshed are when each owner's latest successful whole
	// refresh, and latest successful refresh of each item alone since, started
	// (LastRefresh, lastrefresh.go).
	refreshed      map[string]time.Time
	itemsRefreshed map[string]map[string]time.Time
	// followUps holds, per owner, an ingest run still owed to a change the next run
	// must see (RefreshFollowUp), with the worker that drives it. In memory only.
	followUps map[string]*followUp
	// followUpPoll, followUpMaxWait and followUpGiveUp pace a follow-up's worker:
	// how often it retries (doubling after a refusal, up to followUpMaxWait), and how
	// long it tries before giving up. Fields, not constants, so tests run it fast.
	followUpPoll, followUpMaxWait, followUpGiveUp time.Duration
	// finalProbeWait bounds reserve's last status read of an expired run
	// (finalProbe); a field, not a constant, so tests run it fast.
	finalProbeWait time.Duration
	ledger         RunLedger  // nil: all of this is lost on restart (ledger.go)
	persistMu      sync.Mutex // serializes ledger writes (persist)
}

var (
	_ worklist.Ingestor          = (*Ingestor)(nil)
	_ worklist.BackfillProber    = (*Ingestor)(nil)
	_ worklist.BackfillCompleter = (*Ingestor)(nil)
)

// New builds an Ingestor that submits runs through d. audience binds a run's
// credential to gofer's agent plane; sinkURL is the in-cluster URL a runtime would
// call back on (carried to each run as gofer_url); aiEndpoint/aiModel are the
// non-secret default chat-model coordinates carried to each run.
func New(d Dispatcher, audience, sinkURL string, log *slog.Logger, aiEndpoint, aiModel string) *Ingestor {
	if log == nil {
		log = slog.Default()
	}
	return &Ingestor{d: d, audience: audience, sinkURL: sinkURL, aiEndpoint: aiEndpoint, aiModel: aiModel, log: log, runs: map[runKey]*run{}, gens: map[string]uint64{}, dones: map[string]uint64{},
		refreshed: map[string]time.Time{}, itemsRefreshed: map[string]map[string]time.Time{},
		followUps: map[string]*followUp{}, followUpPoll: followUpPoll, followUpMaxWait: followUpMaxWait, followUpGiveUp: followUpGiveUp,
		finalProbeWait: finalProbeTimeout}
}

// UseModelGateway marks every run this Ingestor dispatches as reaching the chat model
// through gofer's model gateway (the AI_GATEWAY_URL profile): the run parameter
// ai_auth=gateway tells the runtime to present its run credential to the gateway
// instead of vending a model token, which the web tier does not hold in that profile.
// Call it once, before the first dispatch.
func (i *Ingestor) UseModelGateway() { i.aiGateway = true }

// effortModel names one model of one connection.
type effortModel struct{ endpoint, model string }

// Effort run parameters: on a github-converse run, the reasoning effort its model
// accepts for each of gofer's levels (worklist.EffortMedium, worklist.EffortMax). The
// runtime answers the turn at the turn's level (worklist.Message.EffortLevel) and
// sends the matching value; a level with no parameter sends none, and so does a
// runtime that does not know them.
const (
	EffortMediumParam = "ai_effort_medium"
	EffortMaxParam    = "ai_effort_max"
)

// UseEfforts records the reasoning-effort mapping of model on the connection at
// endpoint (config.AIConnection's Effort, by gofer level). Call it before the first
// dispatch, once per model that has one.
func (i *Ingestor) UseEfforts(endpoint, model string, levels map[string]string) {
	if len(levels) == 0 {
		return
	}
	if i.efforts == nil {
		i.efforts = map[effortModel]map[string]string{}
	}
	i.efforts[effortModel{endpoint, model}] = levels
}

// UseBots names the logins whose comments are automated (BOT_REVIEWERS) to every run
// this Ingestor dispatches (run parameter bots): enrich never takes one's comment for
// the last human word on an item. Call it once, before the first dispatch.
func (i *Ingestor) UseBots(bots []string) {
	var keep []string
	for _, b := range bots {
		if b = strings.TrimSpace(b); b != "" && !strings.Contains(b, ",") {
			keep = append(keep, b)
		}
	}
	i.bots = strings.Join(keep, ",")
}

// runParams builds the parameters shared by every dispatched run: the owner, the sink
// URL a runtime calls back on (gofer_url), and — when configured — the non-secret
// chat-model coordinates. The model token is never a parameter; a runtime would vend
// it from the broker (GET /agent/credential) per run.
func (i *Ingestor) runParams(ownerID string) map[string]string {
	p := map[string]string{"owner": ownerID}
	if i.sinkURL != "" {
		p["gofer_url"] = i.sinkURL
	}
	if i.aiEndpoint != "" && i.aiModel != "" {
		p["ai_endpoint"] = i.aiEndpoint
		p["ai_model"] = i.aiModel
	}
	if i.aiGateway {
		p["ai_auth"] = AIAuthGateway
	}
	if i.bots != "" {
		p["bots"] = i.bots
	}
	return p
}

// FocusItemsParam is the run parameter of a github-ingest run whose chat-model work
// (the turn reading and the ranking) covers only the items it names (comma-separated
// IDs), instead of the whole worklist. gofer sends it beside ItemsParam, naming the
// same items, so a runtime that does not know ItemsParam, and so refreshes the whole
// worklist, still spends model calls only on them. A runtime that knows neither reads
// and ranks as any refresh does.
const FocusItemsParam = "focus_items"

// ItemsParam is the run parameter of a github-ingest run that refreshes only the
// items it names (comma-separated IDs, at least two; one item travels as run
// parameter item, as RefreshItem sends it): the runtime reads each directly from
// GitHub, then enriches, reads the turns of and ranks those items alone, as a
// one-item refresh does (RefreshFollowUpItems).
const ItemsParam = "items"

// AIAuthGateway is the value of run parameter ai_auth for a run whose chat model is
// behind gofer's model gateway. A run without ai_auth vends the model token.
const AIAuthGateway = "gateway"

// EnsureBackfill requests a github-ingest run for ownerID so an empty worklist gets
// populated. It dispatches at most one run at a time per owner: while a recent,
// non-failed run is still tracked this is a no-op, so the empty-worklist poll that
// drives the "Discovering…" view cannot pile up runs against a backend that really
// executes them. A failed or stale run (older than retryAfter) is re-dispatched, so a
// reload retries after a failure or a lost run.
//
// An account that is not GitHub's has no GitHub worklist to backfill: nothing is
// dispatched, and BackfillFailure says why, so the radar shows that instead of an
// error.
func (i *Ingestor) EnsureBackfill(ctx context.Context, ownerID string) error {
	if !GitHubSubject(ownerID) {
		return nil
	}
	_, err := i.dispatchIngest(ctx, ownerID, ingestGate, true)
	return err
}

// NotGitHubAccount is the message the radar shows an account of another provider,
// whose work gofer cannot fetch (GitHubSubject).
const NotGitHubAccount = "gofer works on GitHub work items: sign in with a GitHub account to see yours."

// Refresh requests a github-ingest run for ownerID so a user who just created or
// updated work can pull it onto the radar on demand. Like a scheduled tick, it starts
// nothing while an ingest run for the owner is still running: two runs at once could
// leave the older one's GitHub fields stored. The radar reloads until the running
// pass lands (Active), and a click after it has ended dispatches at once.
func (i *Ingestor) Refresh(ctx context.Context, ownerID string) error {
	_, err := i.dispatchIngest(ctx, ownerID, refreshGate, true)
	return err
}

// RefreshItem requests a github-ingest run that refreshes one item, itemID, alone:
// the runtime reads that issue or pull request directly from GitHub, then its
// timeline and CI, and rescores it (agent.runIngestItem). It goes through the same
// gate as Refresh, on the owner's ingest key, so it starts nothing while any ingest
// run for the owner is in flight (that run may already cover the item), a refresh or
// tick starts nothing while it runs, and two runs never write one owner's worklist at
// once. It takes the owner's next generation like any ingest run, so the radar
// reloads once it ends (RefreshState). It pays a follow-up debt only one owed for
// that item alone (RefreshFollowUpItems, payFollowUpLocked): a run that reads one
// item does not refresh the others.
func (i *Ingestor) RefreshItem(ctx context.Context, ownerID, itemID string) error {
	if itemID == "" {
		return errors.New("ingest: an item refresh requires an item")
	}
	_, err := i.dispatchIngestScoped(ctx, ownerID, refreshGate, true, nil, []string{itemID})
	return err
}

// LocalItemRefresh names the items an in-flight item refresh of ownerID's covers
// (RefreshItem's one, or the items a follow-up was owed for), as far as gofer knows
// without asking the backend (like LocalRefreshState), or nil when the ingest run in
// flight, if any, is a whole refresh. A run restored from the ledger after a restart
// keeps its items, unless its record kept none (written before they were), when it
// counts as a whole refresh.
func (i *Ingestor) LocalItemRefresh(ownerID string) []string {
	now := time.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	cur := i.runs[ingestKey(ownerID)]
	if cur == nil || len(cur.items) == 0 || cur.expired(now) {
		return nil
	}
	if cur.liveLocally() {
		return slices.Clone(cur.items)
	}
	return nil
}

// RefreshFollowUp is Refresh for a change the next ingest run must see, such as an
// item the owner just unhid, which waits empty until a run fills it in. It owes the
// owner one ingest run reserved after this call, and keeps owing it until the
// backend accepts such a run: a run already in flight may have read the store
// before the change, and a refused submission runs nothing. It tries at once, like
// Refresh, and while the debt stands a worker retries through the same gate
// (followUpPoll, backing off after a refusal), asking the backend whether the run in
// flight has ended, so nothing depends on a page polling. Any accepted ingest run
// reserved after the call pays the debt (settle): a click, a tick, a backfill. A
// further call while the debt stands joins it (one run pays both) and gives it a
// full followUpGiveUp from now. The worker gives up after that, and a restart
// forgets the debt; in both cases the item waits for the next refresh.
func (i *Ingestor) RefreshFollowUp(ctx context.Context, ownerID string) error {
	f, start := i.owe(ownerID, nil)
	// Like the worker's, this attempt reserves only while the debt still stands: a
	// run reserved after this call and accepted while it waited on a status probe
	// has paid it.
	_, err := i.dispatchIngestIf(ctx, ownerID, refreshGate, true, i.owedRun(ownerID, f))
	if start {
		go i.driveFollowUp(ownerID, f)
	}
	return err
}

// RefreshFollowUpItems is RefreshFollowUp for a change that touched only the items
// ids names, such as a comment gofer posted to them: the run it owes refreshes those
// items alone, as RefreshItem refreshes one (run parameter item, or ItemsParam for
// several, with FocusItemsParam beside it): each is read directly from GitHub, then
// enriched, its turn read and ranked, and nothing else on the radar is searched,
// read or ranked. It joins a standing debt like RefreshFollowUp: the items are added
// to it, and a debt owed for the whole worklist (an unhide) stays whole, as does one
// past maxRefreshItems. Any accepted ingest run reserved after the call that covers
// every item owed pays it: a whole one (a click, a tick), or an item refresh naming
// them all (RefreshItem's, for a debt of that one item). An empty ids owes a whole
// refresh.
//
// Unlike RefreshFollowUp it never waits on the backend: the debt is recorded before
// it returns, so the page rendered next already counts the refresh in flight
// (LocalRefreshState), and the first try runs in the background, as later ones do.
func (i *Ingestor) RefreshFollowUpItems(ownerID string, ids []string) {
	keep := make([]string, 0, len(ids))
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !strings.Contains(id, ",") {
			keep = append(keep, id)
		}
	}
	if len(keep) == 0 {
		keep = nil
	}
	f, start := i.owe(ownerID, keep)
	go func() {
		if _, err := i.dispatchIngestIf(context.Background(), ownerID, refreshGate, true, i.owedRun(ownerID, f)); err != nil && !errors.Is(err, ErrNotAccepted) {
			i.log.Warn("follow-up refresh dispatch failed; retrying", "owner", ownerID, "err", err)
		}
	}()
	if start {
		go i.driveFollowUp(ownerID, f)
	}
}

// liveLocally reports whether r looks in flight from what gofer knows, without asking
// the backend: being submitted, of unknown acceptance, or accepted and not seen to
// end. The caller holds Ingestor.mu and has checked the deadline (expired).
func (r *run) liveLocally() bool {
	return r.pending || r.uncertain || (r.id != "" && !r.failed && !r.succeeded)
}

// owe records that ownerID is owed a run reserved from now on, for items (nil: the
// whole worklist), joining a standing debt, and reports the debt and whether it is
// new (its worker is the caller's to start).
func (i *Ingestor) owe(ownerID string, items []string) (f *followUp, start bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	f = i.followUps[ownerID]
	start = f == nil
	if start {
		f = &followUp{}
		i.followUps[ownerID] = f
	}
	f.owe(items, start)
	// Only a run reserved from now on reads the store after the change, and this
	// change gets its own full retry window.
	f.after = i.gens[ownerID]
	f.until = time.Now().Add(i.followUpGiveUp)
	return f, start
}

// owedRun is the want of a dispatch that pays f (dispatchIngestIf): it reserves
// only while f is still ownerID's debt, and then refreshes what f is owed for (nil:
// the whole worklist), read under the same lock as the reservation, so a run that
// pays f covers every item added to it before the run was reserved (one added after
// moves f.after past the run, which then does not pay it).
func (i *Ingestor) owedRun(ownerID string, f *followUp) func() (bool, []string) {
	return func() (bool, []string) {
		if i.followUps[ownerID] != f {
			return false, nil
		}
		return true, f.scope()
	}
}

// followUp is an ingest run owed to an owner (RefreshFollowUp): one whose
// generation is above after, accepted by the backend. Its worker gives up after
// until. Both are guarded by Ingestor.mu.
type followUp struct {
	after uint64
	until time.Time
	// items names the only items the owed run refreshes (RefreshFollowUpItems); whole
	// means it refreshes the worklist as any refresh does. Guarded by Ingestor.mu.
	items map[string]bool
	whole bool
}

// covers reports whether a run refreshing items (nil: the whole worklist) refreshes
// everything f is owed for. The caller holds Ingestor.mu.
func (f *followUp) covers(items []string) bool {
	if len(items) == 0 {
		return true
	}
	if f.whole {
		return false
	}
	for id := range f.items {
		if !slices.Contains(items, id) {
			return false
		}
	}
	return true
}

// maxRefreshItems bounds how many items an owed run refreshes alone (run parameters
// item and ItemsParam): past it the run refreshes the worklist as any refresh does,
// whose search reads every item at once and whose model calls are bounded (the turn
// reading's and the ranking's limits).
const maxRefreshItems = 50

// owe adds items to what f is owed for: nil owes a whole refresh, which stays whole
// until paid. first marks a new debt. The caller holds Ingestor.mu.
func (f *followUp) owe(items []string, first bool) {
	if items == nil {
		f.whole, f.items = true, nil
		return
	}
	if !first && f.whole {
		return
	}
	if f.items == nil {
		f.items = map[string]bool{}
	}
	for _, id := range items {
		f.items[id] = true
	}
	if len(f.items) > maxRefreshItems {
		f.whole, f.items = true, nil
	}
}

// scope is what the run that pays f refreshes: the items it is owed for, sorted, or
// nil for the whole worklist. The caller holds Ingestor.mu.
func (f *followUp) scope() []string {
	if f.whole || len(f.items) == 0 {
		return nil
	}
	ids := make([]string, 0, len(f.items))
	for id := range f.items {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// Pacing of a follow-up's worker (Ingestor.followUpPoll and friends). The give-up
// bound outlasts the longest hold the gate can place on the owner's ingest key
// (holdPending), so the worker outlives any run that blocks it.
const (
	followUpPoll    = 15 * time.Second
	followUpMaxWait = 2 * time.Minute
	followUpGiveUp  = holdPending + 10*time.Minute
)

// payFollowUpLocked settles ownerID's debt (RefreshFollowUp) when the backend has
// accepted r, an ingest run reserved after it was owed that refreshes everything it
// is owed for (followUp.covers): a whole refresh, or an item refresh (run.items)
// naming every item owed. The caller holds i.mu.
func (i *Ingestor) payFollowUpLocked(key runKey, r *run) {
	if f := i.followUps[key.owner]; key.task == taskIngest && f != nil && r.gen > f.after && f.covers(r.items) {
		delete(i.followUps, key.owner)
	}
}

// driveFollowUp retries ownerID's owed run f until a run pays it, f is replaced, or
// the worker gives up (f.until). Each try goes through the refresh gate, which asks
// the backend whether the run in flight has ended, so the owed run starts soon after
// it does; a refused submission (ErrNotAccepted) keeps the debt and backs off. A try
// reserves only while the debt still stands, checked under the lock that reserves
// (after any status probe), so a run that paid it meanwhile is not followed by
// another.
func (i *Ingestor) driveFollowUp(ownerID string, f *followUp) {
	wait := i.followUpPoll
	stillOwed := func() bool { return i.followUps[ownerID] == f } // under i.mu
	pays := i.owedRun(ownerID, f)
	for {
		t := time.NewTimer(wait)
		<-t.C
		i.mu.Lock()
		owed := stillOwed()
		expired := owed && time.Now().After(f.until)
		if expired {
			delete(i.followUps, ownerID)
		}
		i.mu.Unlock()
		if !owed {
			return
		}
		if expired {
			i.log.Warn("follow-up refresh not run before giving up; the next refresh fills the item in", "owner", ownerID)
			return
		}
		_, err := i.dispatchIngestIf(context.Background(), ownerID, refreshGate, true, pays)
		switch {
		case errors.Is(err, ErrNotAccepted):
			wait = min(2*wait, i.followUpMaxWait)
		case err != nil:
			i.log.Warn("follow-up refresh dispatch failed; retrying", "owner", ownerID, "err", err)
			wait = i.followUpPoll
		default:
			wait = i.followUpPoll
		}
	}
}

// ScheduledRefresh requests a github-ingest run for ownerID on behalf of the
// periodic refresh (Refresher), and reports whether it submitted one. It submits
// nothing while any ingest run for the owner is in flight, asking the backend about a
// run that still looks live, so overlapping ticks (and a tick during a backfill or a
// Refresh) share one run per owner. Its dispatch honours ctx (the Refresher's, which
// Stop cancels), so shutting down never waits out a stalled dispatch.
func (i *Ingestor) ScheduledRefresh(ctx context.Context, ownerID string) (bool, error) {
	return i.dispatchIngest(ctx, ownerID, refreshGate, false)
}

// RefreshState reports ownerID's refresh version — the highest generation of an
// ingest run known to have ended — and whether an ingest run is in flight, asking the
// backend about one that still looks live (Active). The worklist polls it
// (webui.RefreshStatus) and reloads when the version passes the one it rendered: a
// run that ended since, even one that started and ended between two polls, or one
// that ended while the next run was already going. err is a failed status read;
// active is then still true until the run's deadline. A run still owed
// (RefreshFollowUp) counts as in flight, though the backend has not accepted it: the
// change it is owed for is not on the page until it ends, so a page (the no-script
// radar's refresh, above all) keeps watching through the gap between the run that
// held it up and the owed run.
//
// The run, the debt and the version are read together, under one lock, after the
// probe: while a status read waits on run A, A may end, the debt's worker start run B
// and B pay the debt, and A's answer alone would say nothing is in flight.
//
// An accepted run past its deadline whose outcome gofer never learned (no page
// watched it end, a restart) counts as ended, but the poll also asks the backend how
// it went (finalProbe, sharing a lookup the render started), within ctx, so a success
// still counts (LastRefresh) by the time the page next reads it. It never counts the
// run as in flight.
func (i *Ingestor) RefreshState(ctx context.Context, ownerID string) (done uint64, active bool, err error) {
	active, err = i.Active(ctx, ownerID)
	key := ingestKey(ownerID)
	i.finalProbe(ctx, key)
	now := time.Now()
	i.mu.Lock()
	cur := i.runs[key]
	done = i.dones[ownerID]
	active = active || (cur != nil && !cur.expired(now) && cur.liveLocally()) || i.followUps[ownerID] != nil
	i.mu.Unlock()
	return done, active, err
}

// LocalRefreshState is RefreshState from what gofer already knows, without asking the
// backend, so rendering the worklist never waits on it. A run gofer has not seen end
// counts as in flight (the page's first poll asks the backend), until its deadline,
// when it counts as ended. A run still owed (RefreshFollowUp) counts as in flight, as
// RefreshState counts it. Every run up to done ended before this returned, so items
// read after it hold everything those runs wrote. For an expired run whose outcome is
// unknown it starts the backend lookup RefreshState waits on, without waiting itself.
func (i *Ingestor) LocalRefreshState(ownerID string) (done uint64, active bool) {
	defer i.startFinalProbe(ingestKey(ownerID))
	key := ingestKey(ownerID)
	now := time.Now()
	i.mu.Lock()
	cur := i.runs[key]
	expired := cur != nil && cur.expired(now)
	changed := expired && i.markDoneLocked(key, cur)
	active = cur != nil && !expired && cur.liveLocally() ||
		i.followUps[ownerID] != nil // owed, as RefreshState counts it
	done = i.dones[ownerID]
	i.mu.Unlock()
	if changed {
		_ = i.persist(ownerID)
	}
	return done, active
}

// Active reports whether a github-ingest run for ownerID is in flight: being
// submitted, submitted and not yet seen to end, or of unknown acceptance (uncertain).
// It asks the backend about a run that still looks live (once per call, until the run
// is seen to end). A run past its deadline counts as ended, and raises the refresh
// version, so a page that slept through a run learns it ended. One the backend gave
// no id to probe (NoopDispatcher) is not in flight. A failed status read reports
// true, with the error: the run may still be going, and the page should keep
// watching until it ends or its deadline passes.
func (i *Ingestor) Active(ctx context.Context, ownerID string) (bool, error) {
	key := ingestKey(ownerID)
	now := time.Now()
	i.mu.Lock()
	cur := i.runs[key]
	var pending, uncertain, stale, noID, changed bool
	if cur != nil {
		pending, uncertain = cur.pending, cur.uncertain
		stale = cur.expired(now)
		noID = cur.id == ""
		if stale {
			changed = i.markDoneLocked(key, cur)
		}
	}
	i.mu.Unlock()
	if changed {
		_ = i.persist(ownerID)
	}
	switch {
	case cur == nil || stale:
		return false, nil
	case pending || uncertain:
		return true, nil
	case noID:
		return false, nil // NoopDispatcher: nothing to wait for
	}
	failed, succeeded, _, err := i.probeRun(ctx, key)
	if err != nil {
		return true, err // unknown: keep watching, bounded by the deadline above
	}
	return !failed && !succeeded, nil
}

// dispatchIngest submits a github-ingest run for ownerID under gate g and tracks it,
// so BackfillFailure can report its outcome and EnsureBackfill can gate on it, and
// reports whether it submitted one. It submits nothing while the owner's ingest run
// is in flight. With a ledger, the reservation is recorded before the backend sees
// the run, so a restart while the backend's answer is outstanding (or lost) still
// holds the owner; if it cannot be recorded, nothing is submitted. The dispatch is
// bounded by submitTimeout; with detach it also outlives ctx (a browser request that
// goes away must not leave acceptance unknown), while without it ctx cancels it (the
// Refresher's shutdown).
func (i *Ingestor) dispatchIngest(ctx context.Context, ownerID string, g gate, detach bool) (bool, error) {
	return i.dispatchIngestIf(ctx, ownerID, g, detach, nil)
}

// dispatchIngestIf is dispatchIngest that reserves only while want (when not nil),
// called with i.mu held, still reports true (see reserve). The items want returns
// with it are what the run refreshes alone (dispatchIngestScoped); nil refreshes the
// worklist as any refresh does.
func (i *Ingestor) dispatchIngestIf(ctx context.Context, ownerID string, g gate, detach bool, want func() (bool, []string)) (bool, error) {
	return i.dispatchIngestScoped(ctx, ownerID, g, detach, want, nil)
}

// dispatchIngestScoped is dispatchIngestIf for a run that refreshes items alone, or
// the whole worklist when items is empty; items from want, when it is given, replace
// items. Either way it holds the owner's ingest key. One item travels as run
// parameter item (RefreshItem's, which every runtime with item refreshes knows);
// several as ItemsParam, with FocusItemsParam naming them too.
func (i *Ingestor) dispatchIngestScoped(ctx context.Context, ownerID string, g gate, detach bool, want func() (bool, []string), items []string) (bool, error) {
	key := ingestKey(ownerID)
	var reserveIf func() bool
	if want != nil {
		reserveIf = func() bool {
			var ok bool
			ok, items = want()
			return ok
		}
	}
	mine, ok := i.reserve(ctx, key, g, reserveIf)
	if !ok {
		return false, nil
	}
	params, deadline := i.runParams(ownerID), ingestDeadline
	switch len(items) {
	case 0:
	case 1:
		params["item"] = items[0]
		deadline = itemRefreshDeadline
	default:
		params[ItemsParam] = strings.Join(items, ",")
		params[FocusItemsParam] = params[ItemsParam]
	}
	if len(items) > 0 {
		// Set before the run can be accepted: payFollowUpLocked reads it then.
		i.mu.Lock()
		mine.items = slices.Clone(items)
		i.mu.Unlock()
	}
	if err := i.persist(ownerID); err != nil {
		i.settle(key, mine, "", ErrNotAccepted)
		return false, fmt.Errorf("ingest: record the reservation before dispatch: %w", err)
	}
	parent := ctx
	if detach {
		parent = context.WithoutCancel(ctx)
	}
	sctx, cancel := context.WithTimeout(parent, submitTimeout)
	defer cancel()
	id, err := i.submit(sctx, RunSpec{
		TaskRef:    taskIngest,
		Parameters: params,
		Subject:    ownerID,
		Scopes:     []string{"signals:read", "metadata:write"},
		Audience:   i.audience,
		Deadline:   deadline,
	})
	i.settle(key, mine, id, err)
	_ = i.persist(ownerID) // accepted, rolled back, or uncertain: record what the gate now holds
	return err == nil, err
}

// probeRun reports the lifecycle of the run tracked for key, reading it from the
// backend (Dispatcher.Status) only while the run is still in flight: once a run is
// observed terminal the outcome is cached on the run, so the empty-worklist poll costs
// one status read per RUN rather than one per page render. A transient read error is
// returned so the caller keeps waiting rather than declaring an outcome.
func (i *Ingestor) probeRun(ctx context.Context, key runKey) (failed, succeeded bool, message string, err error) {
	i.mu.Lock()
	cur := i.runs[key]
	i.mu.Unlock()
	return i.probeOf(ctx, key, cur)
}

// probeOf is probeRun of cur, the run tracked for key when the caller read it, which
// may since have been replaced: its outcome is recorded on it all the same.
func (i *Ingestor) probeOf(ctx context.Context, key runKey, cur *run) (failed, succeeded bool, message string, err error) {
	i.mu.Lock()
	var (
		id                      string
		curFailed, curSucceeded bool
		curMessage              string
	)
	if cur != nil {
		id, curFailed, curSucceeded, curMessage = cur.id, cur.failed, cur.succeeded, cur.message
	}
	i.mu.Unlock()
	switch {
	case cur == nil:
		return false, false, "", nil // nothing dispatched yet
	case curFailed:
		return true, false, curMessage, nil
	case curSucceeded:
		return false, true, "", nil
	case id == "":
		return false, false, "", nil // not submitted yet, or the backend reported no run to probe
	}
	res, err := i.d.Status(ctx, id)
	if err != nil {
		return false, false, "", err // transient; keep waiting
	}
	switch res.Phase {
	case "Failed":
		i.mu.Lock()
		// Record on the run we probed; a concurrent dispatch may have moved on.
		changed := i.markDoneLocked(key, cur)
		if i.runs[key] == cur {
			cur.failed = true
			cur.message = res.Message
			if !cur.logged {
				i.log.Warn("run failed", "task", key.task, "owner", key.owner, "item", key.item, "turn", key.turn, "run_id", id, "error", res.Message)
				cur.logged = true
			}
		}
		i.mu.Unlock()
		if changed {
			_ = i.persist(key.owner)
		}
		return true, false, res.Message, nil
	case "Succeeded":
		i.mu.Lock()
		changed := i.markDoneLocked(key, cur)
		if key.task == taskIngest && i.noteSucceededLocked(key.owner, cur) {
			changed = true
		}
		if i.runs[key] == cur {
			cur.succeeded = true
		}
		i.mu.Unlock()
		if changed {
			_ = i.persist(key.owner)
		}
		return false, true, "", nil
	}
	return false, false, "", nil // still running
}

// BackfillFailure reports whether ownerID's most recent backfill run has failed, with
// the run's failure message, by reading its lifecycle from the backend. The failure is
// logged once. A run still in flight, one that succeeded, or a transient status-read
// error reports failed=false so the caller keeps waiting. With a backend that runs
// nothing (NoopDispatcher) no run can fail, so this always reports "not failed".
func (i *Ingestor) BackfillFailure(ctx context.Context, ownerID string) (bool, string, error) {
	if !GitHubSubject(ownerID) {
		return true, NotGitHubAccount, nil // EnsureBackfill dispatched nothing
	}
	failed, _, message, err := i.probeRun(ctx, ingestKey(ownerID))
	if err != nil {
		return false, "", err
	}
	return failed, message, nil
}

// BackfillSucceeded reports whether ownerID's most recent backfill run completed
// successfully. The read model uses it to tell "finished and found nothing" apart from
// "still discovering", so a user with no open work sees an empty radar rather than a
// permanent spinner. A backend that runs nothing (NoopDispatcher) reports no run id, so
// this stays false and the worklist keeps its "Discovering…" state.
func (i *Ingestor) BackfillSucceeded(ctx context.Context, ownerID string) (bool, error) {
	_, succeeded, _, err := i.probeRun(ctx, ingestKey(ownerID))
	if err != nil {
		return false, err
	}
	return succeeded, nil
}

// Converse requests a github-converse run: an assistant answers the user turn ref
// names with the chosen model (empty = the default). Accepted and dropped by
// NoopDispatcher.
func (i *Ingestor) Converse(ctx context.Context, ownerID string, ref worklist.TurnRef, endpoint, model string) error {
	return i.dispatchConverse(ctx, ownerID, ref, endpoint, model, false)
}

// SecondOpinion requests an INDEPENDENT (blind) review of one item by an alternative
// model — the review-panel action. A backend answers without the prior thread. When
// its answer lands, the agent plane chains the consensus synthesis turn onto the
// thread (worklist.ApplyReplyAndChain) and dispatches it (Synthesize).
func (i *Ingestor) SecondOpinion(ctx context.Context, ownerID string, ref worklist.TurnRef, endpoint, model string) error {
	if model == "" {
		return errors.New("ingest: second opinion requires a model")
	}
	return i.dispatchConverse(ctx, ownerID, ref, endpoint, model, true)
}

// SecondOpinionAll runs the review panel on each turn in refs as a bounded parallel
// batch of independent reviews.
func (i *Ingestor) SecondOpinionAll(ctx context.Context, ownerID string, refs []worklist.TurnRef, endpoint, model string) error {
	if model == "" {
		return errors.New("ingest: second opinion requires a model")
	}
	return i.dispatchEach(ctx, ownerID, refs, endpoint, model, true)
}

// ReviewAll concurrently dispatches a github-converse review run for each turn in
// refs as a bounded parallel batch.
func (i *Ingestor) ReviewAll(ctx context.Context, ownerID string, refs []worklist.TurnRef, endpoint, model string) error {
	return i.dispatchEach(ctx, ownerID, refs, endpoint, model, false)
}

// dispatchEach submits a github-converse run for every turn, bounded by
// reviewConcurrency, and joins any errors.
func (i *Ingestor) dispatchEach(ctx context.Context, ownerID string, refs []worklist.TurnRef, endpoint, model string, independent bool) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
		sem  = make(chan struct{}, reviewConcurrency)
	)
	for _, ref := range refs {
		wg.Add(1)
		sem <- struct{}{}
		go func(ref worklist.TurnRef) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := i.dispatchConverse(ctx, ownerID, ref, endpoint, model, independent); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(ref)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// dispatchConverse submits one github-converse run answering ref, unless a run for
// the same owner, item and turn is already in flight (see runKey): a double submit,
// or a retry while the first run is still working, then shares that run, and the
// error is a *RunSharedError (ErrRunShared). ref.Attempt rides to the run as its
// "attempt" parameter. A non-empty
// endpoint/model overrides the default connection for this turn; independent carries a
// blind-review flag so a runtime answers without the prior thread.
func (i *Ingestor) dispatchConverse(ctx context.Context, ownerID string, ref worklist.TurnRef, endpoint, model string, independent bool) error {
	params := i.runParams(ownerID)
	params["item"] = ref.Item
	params["turn"] = ref.Turn
	if endpoint != "" {
		params["ai_endpoint"] = endpoint
	}
	if model != "" {
		params["ai_model"] = model
	}
	if independent {
		params["independent"] = "true"
	}
	if ref.Attempt != "" {
		params["attempt"] = ref.Attempt // the run's notices name it
	}
	// The run's model (this turn's choice, or the default the run parameters name)
	// decides which effort values the run may send.
	levels := i.efforts[effortModel{params["ai_endpoint"], params["ai_model"]}]
	if v := levels[worklist.EffortMedium]; v != "" {
		params[EffortMediumParam] = v
	}
	if v := levels[worklist.EffortMax]; v != "" {
		params[EffortMaxParam] = v
	}
	key := runKey{owner: ownerID, task: taskConverse, item: ref.Item, turn: ref.Turn}
	mine, ok := i.reserve(ctx, key, converseGate, nil)
	if !ok {
		// A run for this turn is already in flight: share it, and say so, so a retry
		// keeps that run's attempt.
		return &RunSharedError{Ref: ref}
	}
	id, err := i.submit(ctx, RunSpec{
		TaskRef:    taskConverse,
		Parameters: params,
		Subject:    ownerID,
		Scopes:     []string{"signals:read", "metadata:write"},
		Audience:   i.audience,
		Deadline:   converseDeadline,
	})
	i.settle(key, mine, id, err)
	if errors.Is(err, ErrNotAccepted) {
		return &RunRefusedError{Ref: ref, Err: err} // still matches ErrNotAccepted
	}
	return err
}

// CanResearch reports whether a github-research run can do anything: the runtime
// re-weights an item only with a chat model, and gofer carries the default model's
// coordinates to every run it dispatches. Without them the scheduled research pass
// stays off.
func (i *Ingestor) CanResearch() bool { return i.aiEndpoint != "" && i.aiModel != "" }

// ScheduledResearch requests a github-research run re-weighting itemID's ranking from
// its discussion, on behalf of the scheduled research pass (Refresher), and reports
// whether it submitted one. The run reads the item, asks the model for the research
// multipliers, and writes back only the adjustment (POST /agent/worklist/research):
// it never adds a turn, so retrying a failed post-reply adjustment cannot post a
// second reply.
//
// It submits nothing while a research run for the same owner and item is in flight,
// so overlapping ticks share one run per item, nor while a Discuss run for the item
// is: that run researches the thread itself once its reply lands. The dispatch honours
// ctx (the Refresher's, which Stop cancels) and is bounded by submitTimeout.
func (i *Ingestor) ScheduledResearch(ctx context.Context, ownerID, itemID string) (bool, error) {
	if itemID == "" {
		return false, errors.New("ingest: research requires an item")
	}
	if i.converseInFlight(ownerID, itemID) {
		return false, nil
	}
	key := runKey{owner: ownerID, task: taskResearch, item: itemID}
	mine, ok := i.reserve(ctx, key, researchGate, nil)
	if !ok {
		return false, nil // a research run for this item is already in flight
	}
	params := i.runParams(ownerID)
	params["item"] = itemID
	sctx, cancel := context.WithTimeout(ctx, submitTimeout)
	defer cancel()
	id, err := i.submit(sctx, RunSpec{
		TaskRef:    taskResearch,
		Parameters: params,
		Subject:    ownerID,
		Scopes:     []string{"signals:read", "metadata:write"},
		Audience:   i.audience,
		Deadline:   researchDeadline,
	})
	i.settle(key, mine, id, err)
	return err == nil, err
}

// LocalRunningTurns returns ownerID's github-converse runs still answering a turn,
// from what gofer already knows, without asking the backend: each run's item and
// turn (worklist.TurnRef, no attempt). A run counts while it is within its deadline
// (converseDeadline from acceptance) and not seen to end: being submitted, or
// accepted and not yet observed terminal. A run the backend gave no id to probe
// (NoopDispatcher) does not count, nor does one gofer has no record of (a restart
// loses converse records). The radar's counts and bulk actions judge every item by
// it (worklist.LiveRuns), so a review still running past the thread's heuristic
// window is not dispatched again under a new turn.
func (i *Ingestor) LocalRunningTurns(ownerID string) []worklist.TurnRef {
	var out []worklist.TurnRef
	for _, c := range i.converseCandidates(ownerID) {
		out = append(out, c.ref)
	}
	return out
}

// RunningTurns is LocalRunningTurns, asking the backend (Dispatcher.Status, once per
// call) about each run probe accepts, so a thread asks only about the runs that can
// change what it shows; every other run is reported from what gofer already knows,
// as LocalRunningTurns reports it. A probed run seen ended is left out; a failed
// status read counts it, as a refresh's does: the run may still answer, and its
// deadline bounds the wait.
func (i *Ingestor) RunningTurns(ctx context.Context, ownerID string, probe func(worklist.TurnRef) bool) []worklist.TurnRef {
	var out []worklist.TurnRef
	for _, c := range i.converseCandidates(ownerID) {
		if probe(c.ref) && !c.pending {
			if failed, succeeded, _, err := i.probeRun(ctx, c.key); err == nil && (failed || succeeded) {
				continue
			}
		}
		out = append(out, c.ref)
	}
	return out
}

// converseCandidate is a github-converse run that still counts as running locally.
type converseCandidate struct {
	key     runKey
	ref     worklist.TurnRef
	pending bool // Submit has not returned: nothing to probe yet
}

// converseCandidates lists ownerID's github-converse runs within their deadline and
// not seen to end (see LocalRunningTurns).
func (i *Ingestor) converseCandidates(ownerID string) []converseCandidate {
	now := time.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	var out []converseCandidate
	for k, r := range i.runs {
		if k.task == taskConverse && k.owner == ownerID && !r.expired(now) && r.liveLocally() {
			out = append(out, converseCandidate{key: k, ref: worklist.TurnRef{Item: k.item, Turn: k.turn}, pending: r.pending})
		}
	}
	return out
}

// converseInFlight reports whether a github-converse run for ownerID's item itemID
// still counts as in flight, as far as gofer knows without asking the backend.
func (i *Ingestor) converseInFlight(ownerID, itemID string) bool {
	now := time.Now()
	i.mu.Lock()
	defer i.mu.Unlock()
	for k, r := range i.runs {
		if k.task == taskConverse && k.owner == ownerID && k.item == itemID && r.live(now, false) {
			return true
		}
	}
	return false
}

// Synthesize dispatches the review panel's consensus synthesis: a github-converse run
// answering ref, the synthesis turn the agent plane chained onto the thread when a
// review landed and a panel review had another to compare
// (worklist.ApplyReplyAndChain). It uses the DEFAULT model (no per-turn override) and
// is not independent, so it reads the reviews the turn names (Message.Reviews). The
// agent plane calls it off the reply's request, so the dispatch is bounded by
// submitTimeout and its failure is logged, not returned: the turn then stays pending,
// and once reviewStaleAfter passes the thread offers to retry it, even after later
// turns (worklist.RetryableSynthesis).
func (i *Ingestor) Synthesize(ctx context.Context, ownerID string, ref worklist.TurnRef) {
	sctx, cancel := context.WithTimeout(ctx, submitTimeout)
	defer cancel()
	if err := i.dispatchConverse(sctx, ownerID, ref, "", "", false); err != nil && !errors.Is(err, ErrRunShared) {
		i.log.Warn("second-opinion synthesis dispatch failed; the thread offers a retry", "owner", ownerID, "item", ref.Item, "turn", ref.Turn, "err", err)
	}
}

// NoteWriteback records that a run wrote its result back to gofer's agent plane. The
// default NoopDispatcher never writes back, so this is a no-op; a backend's write-backs
// would drive bulk-action timing (the click-to-last-review wall-clock).
func (i *Ingestor) NoteWriteback(runID string) {}
