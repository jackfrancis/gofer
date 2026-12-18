// Package webui renders the gofer landing page: the user's work, ranked by gofer
// metadata, in a server-rendered HTML page. It reads persisted data through the
// same worklist.Resolve read model the JSON API uses, so the page and the API
// never drift; it triggers no provider calls of its own. It also renders the
// per-item assistive conversation (the Discuss thread), whose assistant replies
// are sanitized Markdown.
package webui

import (
	"context"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
	"github.com/jackfrancis/gofer/internal/worksession"
)

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed static
var staticFS embed.FS

// Sessions resolves the current interactive user from a request.
type Sessions interface {
	CurrentUser(r *http.Request) *session.User
}

// Providers lists the enabled auth providers for the sign-in view.
type Providers interface {
	Providers() []string
}

// Reconnector reports whether a signed-in user must sign in again before gofer can
// reach their provider: no stored credential, or one from a client gofer no longer
// uses (ADR 0007). auth.Handler implements it; with Providers that do not, the page
// never shows the prompt.
type Reconnector interface {
	SignInRequired(ctx context.Context, userID, provider string) bool
}

// RefreshProber optionally reports the owner's GitHub refresh state
// (ingest.Ingestor): a refresh version — the highest generation of an ingest run
// known to have ended — and whether a run is in flight. The worklist renders the
// version gofer already knows (LocalRefreshState, no backend call, so a slow backend
// never delays the radar) and polls RefreshState (RefreshStatus, reload.js), so a
// refresh that ends while the page is open lands without a click: one that started
// and ended between two polls, or one that ended while the next was already running.
// A Pipeline that does not implement it leaves the page static.
type RefreshProber interface {
	LocalRefreshState(ownerID string) (done uint64, active bool)
	RefreshState(ctx context.Context, ownerID string) (done uint64, active bool, err error)
}

// RefreshHistory is a Pipeline that reports when the owner's latest successful
// refreshes started (ingest.Ingestor.LastRefresh): the whole worklist's, and each item
// refreshed alone since. The refresh buttons' tooltips say it (lastRefreshNote): the
// radar's Refresh the whole refresh's, an item's button the later of that and the
// item's own. Without it the tooltips say nothing about it.
//
// LastRefreshSettling reports whether those times may still change with no refresh
// in flight (ingest.Ingestor.LastRefreshSettling: the backend is being asked how an
// expired run went): a thread, which watches only while a refresh runs, watches that
// lookup until it settles.
type RefreshHistory interface {
	LastRefresh(ownerID string) (whole time.Time, items map[string]time.Time)
	LastRefreshSettling(ownerID string) bool
}

// FollowUpRefresher is a Pipeline that can owe the owner a refresh: RefreshFollowUp
// starts one now, or, while an ingest run is already in flight (which may have read
// the store before the change), one more once that run ends. Unhide uses it, so an
// unhidden item never waits on a refresh nobody queued; a Pipeline without it gets a
// plain Refresh.
type FollowUpRefresher interface {
	RefreshFollowUp(ctx context.Context, ownerID string) error
}

// ItemRefresher is a Pipeline that can refresh one item alone (ingest.Ingestor):
// RefreshItem dispatches a run that re-reads that item from GitHub, through the same
// gate as Refresh, so it starts nothing while any refresh of the owner's is in flight.
// LocalItemRefresh names the items an in-flight item refresh covers (nil for none,
// or for a whole refresh), from what gofer already knows: RefreshItem's one, or the
// items a refresh after a post was owed for. Without it no item offers its refresh
// button.
type ItemRefresher interface {
	RefreshItem(ctx context.Context, ownerID, itemID string) error
	LocalItemRefresh(ownerID string) []string
}

// FollowUpItemsRefresher is a Pipeline that can owe the owner a refresh for a change to a few
// items (ingest.Ingestor.RefreshFollowUpItems): the run refreshes only those items, as
// an item's own refresh does, and the call never waits on the backend, recording the
// debt before it returns so the next page counts the refresh in flight.
type FollowUpItemsRefresher interface {
	RefreshFollowUpItems(ownerID string, ids []string)
}

// refreshAfterPost asks for a GitHub refresh of ownerID's worklist once gofer has
// posted to GitHub for them on the items ids names (a comment, an Approve PR
// approval, a submitted review), or may have (an unknown outcome), so the radar and
// the thread catch up with what was posted: whose turn it is, the review button. It
// never delays the response. It owes the owner a run rather than asking for one
// (FollowUpItemsRefresher, else FollowUpRefresher, as Unhide does): an ingest run already in
// flight may have read GitHub before the post, so only a run reserved after it
// counts. The owed run refreshes only ids, the items the post changed, reading each
// from GitHub directly as its own refresh button does, so a post searches, reads and
// ranks nothing else on the worklist. A Pipeline with neither gets a plain Refresh. Creating a pending review asks for none: only its author sees it,
// and no refresh reads it.
func (h *Handler) refreshAfterPost(ctx context.Context, ownerID string, ids []string) {
	if f, ok := h.pipeline.(FollowUpItemsRefresher); ok {
		f.RefreshFollowUpItems(ownerID, ids)
		return
	}
	ctx = context.WithoutCancel(ctx)
	h.background(func() {
		var err error
		if f, ok := h.pipeline.(FollowUpRefresher); ok {
			err = f.RefreshFollowUp(ctx, ownerID)
		} else {
			err = h.pipeline.Refresh(ctx, ownerID)
		}
		if err != nil {
			slog.WarnContext(ctx, "refresh after posting to GitHub not started", "user", ownerID, "err", err)
		}
	})
}

// Pipeline triggers a user's backfill when the worklist is empty, schedules an
// assistant turn for the Discuss action, and launches a concurrent batch of review
// turns for the "Review all PRs" action. It is the same Ingestor the JSON API uses.
type Pipeline interface {
	EnsureBackfill(ctx context.Context, ownerID string) error
	Converse(ctx context.Context, ownerID string, ref worklist.TurnRef, endpoint, model string) error
	ReviewAll(ctx context.Context, ownerID string, refs []worklist.TurnRef, endpoint, model string) error
	Refresh(ctx context.Context, ownerID string) error
	SecondOpinion(ctx context.Context, ownerID string, ref worklist.TurnRef, endpoint, model string) error
	SecondOpinionAll(ctx context.Context, ownerID string, refs []worklist.TurnRef, endpoint, model string) error
}

// ModelOption is one entry in the thread's model picker: an opaque Value that
// round-trips the (connection, model) selection through the form, a display Label, and
// the resolved Endpoint + Model the selected turn routes to. The web tier builds these
// from config.ModelChoices, so the picker shows bare model ids, disambiguated by
// connection only on a collision.
type ModelOption struct {
	Value    string // opaque form value identifying the (connection, model) choice
	Label    string // display text (bare model id, or "id (connection)" on collision)
	Endpoint string // the connection endpoint this choice routes to
	Model    string // the model id this choice selects
	// Effort reports that the model accepts a max reasoning effort (its connection maps
	// one), so the composer's Max effort applies to it.
	Effort bool
}

// Handler renders the landing page and serves its static assets.
type Handler struct {
	tmpl        *template.Template
	sessions    Sessions
	store       worklist.Store
	pipeline    Pipeline
	providers   Providers
	convEnabled bool
	options     []ModelOption // model picker options, default first (options[0]); nil when AI is disabled
	reconnect   Reconnector   // nil: never prompt to sign in again
	commenter   Commenter     // nil: no bulk comment (comment.go)
	finder      WorkFinder    // nil: no Add Work (addwork.go)
	batches     batches       // bulk comment batches, by owner and form key (comment.go)
	epoch       [8]byte       // this process's part of every comment form key
	keySecret   [32]byte      // binds a comment form key to its account (comment.go)
	now         func() time.Time
	background  func(func()) // runs work off the request (refreshAfterPost); tests run it inline
	members     Memberships  // nil: no Kubernetes membership mark (membership.go)
	// workSessions keeps the owner's work sessions (worksession.go); nil: none offered.
	workSessions worksession.Store
}

// New builds the UI handler. The embedded templates are parsed once; a parse
// failure is a build error in static assets, so it panics (fails fast).
// convEnabled gates the assistive conversation UI: with no chat model configured
// the Discuss affordances are hidden. options are the model picker entries with the
// default first (options[0]); the thread offers a picker over them and, for any
// non-default option, a "2nd opinion" review.
func New(sessions Sessions, store worklist.Store, pipeline Pipeline, providers Providers, convEnabled bool, options []ModelOption) *Handler {
	h := &Handler{
		sessions:    sessions,
		store:       store,
		pipeline:    pipeline,
		providers:   providers,
		convEnabled: convEnabled,
		options:     options,
		epoch:       newEpoch(),
		keySecret:   newKeySecret(),
		now:         time.Now,
		background:  func(f func()) { go f() },
	}
	// The membership mark reads the roster this handler is given (UseMemberships).
	h.tmpl = template.Must(template.New("webui").Funcs(funcs).Funcs(template.FuncMap{"helm": h.helm}).ParseFS(templatesFS, "templates/*.html"))
	if rc, ok := providers.(Reconnector); ok {
		h.reconnect = rc
	}
	return h
}

// signInRequired reports whether the page should ask the user to sign in again.
func (h *Handler) signInRequired(r *http.Request, user *session.User) bool {
	return h.reconnect != nil && user != nil && user.Provider != "" &&
		h.reconnect.SignInRequired(r.Context(), user.ID, user.Provider)
}

// defaultOption returns the default picker option (the first configured); ok is false
// only when AI is disabled.
func (h *Handler) defaultOption() (ModelOption, bool) {
	if len(h.options) == 0 {
		return ModelOption{}, false
	}
	return h.options[0], true
}

// alternativeOptions returns the non-default options — the pool a "2nd opinion" review
// draws from. Nil for a single-option (or disabled) setup.
func (h *Handler) alternativeOptions() []ModelOption {
	if len(h.options) <= 1 {
		return nil
	}
	return h.options[1:]
}

// secondOpinionEnabled reports whether the thread offers a "2nd opinion" review — true
// when at least one alternative (non-default) option is configured.
func (h *Handler) secondOpinionEnabled() bool { return len(h.options) > 1 }

// resolveOption returns the option with the given value, or the default (first) option
// when the value is unknown or missing (so a tampered form value falls back safely).
// ok is false only when AI is disabled.
func (h *Handler) resolveOption(value string) (ModelOption, bool) {
	for _, o := range h.options {
		if o.Value == value {
			return o, true
		}
	}
	return h.defaultOption()
}

// panelChoices returns the models the review panel may use for item it: every
// configured option whose model differs from the item's first reviewer's
// (FirstReviewModel), so a panel never compares a model with itself. With no first
// review yet it is the alternative (non-default) options, as before. The thread view
// offers these, and SecondOpinion resolves the form's choice against them as the item
// is stored, inside the update that appends the panel turn.
func (h *Handler) panelChoices(it worklist.WorkItem) []ModelOption {
	first := it.FirstReviewModel()
	if first == "" {
		return h.alternativeOptions()
	}
	var out []ModelOption
	for _, o := range h.options {
		if o.Model != first {
			out = append(out, o)
		}
	}
	return out
}

// pickDifferentModel returns the first configured option whose model id differs from
// used (a PR's first-review model), so a 2nd opinion is always by a different model. A
// used of "" (unknown first model) simply yields the default option. ok is false only
// when no configured model differs — a degenerate single-model setup.
func (h *Handler) pickDifferentModel(used string) (ModelOption, bool) {
	for _, o := range h.options {
		if o.Model != used {
			return o, true
		}
	}
	return ModelOption{}, false
}

// resolveSecondOpinionChoice resolves the model the user picked from the homogeneous
// 2nd-opinion menu to a configured option, guaranteeing it differs from the single
// first-review model in firstModels. A missing or tampered value falls back to the
// first different model. ok is false only when no different model exists.
func (h *Handler) resolveSecondOpinionChoice(value string, firstModels map[string]struct{}) (ModelOption, bool) {
	var used string
	for m := range firstModels { // len <= 1 in menu mode
		used = m
	}
	for _, o := range h.options {
		if o.Value == value && o.Model != used {
			return o, true
		}
	}
	return h.pickDifferentModel(used)
}

// secondOpinionMenu decides how the bulk "Get 2nd Opinion" button behaves given the
// set of first-review models across the eligible PRs: "auto" (engage immediately,
// per-PR auto-pick) when they are heterogeneous, otherwise "menu" listing every model
// except the single first-review model. It returns "" when no different model can be
// offered (a degenerate single-model setup).
func (h *Handler) secondOpinionMenu(firstModels map[string]struct{}) (mode string, opts []ModelOption) {
	if len(firstModels) > 1 {
		return "auto", nil
	}
	var used string
	for m := range firstModels {
		used = m
	}
	for _, o := range h.options {
		if o.Model == used { // exclude the first-review model (a no-op when used == "")
			continue
		}
		opts = append(opts, o)
	}
	if len(opts) == 0 {
		return "", nil
	}
	return "menu", opts
}

// threadEnd ends every redirect back to a Discuss thread after an action on it: the
// page's bottom anchor, where the newest turn and the composer are. It is the
// fallback; static/thread.js puts the page back where the user was when it can, and
// drops the fragment.
const threadEnd = "#end"

// Static serves the embedded assets at /static/.
func (h *Handler) Static() http.Handler {
	return http.FileServer(http.FS(staticFS))
}

type pageData struct {
	View                     string // signin | processing | error | worklist | thread
	User                     *session.User
	Providers                []string
	Items                    []worklist.WorkItem
	Waiting                  []worklist.WorkItem       // worklist: items waiting on someone else, after Items (same filter)
	HiddenItems              []worklist.WorkItem       // worklist: the hidden section, most recently hidden first, unscored
	ReadOnly                 bool                      // thread: no new turn, retry or turn hiding: the item is hidden (until it is unhidden) or an archive (threadReadOnly)
	ItemArchived             bool                      // thread: the item is an archive (worklist.IsArchivedID), kept to read
	Assistant                bool                      // thread: the assistant is configured (ConvEnabled is off on a hidden item's page)
	LabelCSS                 string                    // the stylesheet coloring the shown items' GitHub labels, if any
	Item                     worklist.WorkItem         // the single item, for the thread view
	RefIndex                 *refView                  // the owner's references as the page knows them, for the rows references attach (itemRow.Attachments)
	ThreadLinks              *threadLinks              // thread: the owner's items a turn's GitHub links get a link to the gofer thread of (threadlinks.go)
	ConvEnabled              bool                      // whether the assistive conversation is available
	ModelOptions             []ModelOption             // conversation picker options (default first)
	SecondOpinionEnabled     bool                      // whether a second-opinion model is configured
	SecondOpinionOptions     []ModelOption             // alternative options offered in the 2nd-opinion picker
	ReviewCount              int                       // PRs needing a first review; gates/labels "Review all PRs"
	ReviewModelOptions       []ModelOption             // models for the "Review all PRs" dropdown; nil = plain button (<=1 model)
	SecondOpinionCount       int                       // PRs reviewed once without a 2nd opinion; gates/labels "Get 2nd Opinion"
	SecondOpinionMode        string                    // "" hidden | "menu" (pick a model) | "auto" (heterogeneous first reviews, immediate)
	SecondOpinionMenuOptions []ModelOption             // menu-mode models (every model except the single first-review model)
	ResetCount               int                       // stored items carrying a conversation (hidden and closed too: Reset clears them all); gates/labels "Reset Conversations"
	RefreshSecs              int                       // when > 0, the page auto-refreshes after this many seconds
	ReadThrough              string                    // thread: the key of the newest reply the page shows (the read receipt names it)
	WatchRefresh             bool                      // worklist, or a thread awaiting its refresh: watch the refresh state (reload.js) and reload once a pass that started after this render has ended
	RefreshDone              uint64                    // worklist: the refresh version read before the items were (every run up to it had ended)
	Refreshing               bool                      // worklist: a refresh was in flight before the items were read
	PollSecs, IdlePollSecs   int                       // worklist: how often reload.js polls while a refresh runs, and while none does
	WatchStopIdle            bool                      // thread, a submitted receipt: reload.js stops polling once no refresh is in flight (the one it watched gave up)
	FallbackURL              string                    // no script: where the <noscript> refresh goes (worklist: while a refresh runs, refreshCheck; thread: the thread itself, without threadEnd, with refreshCheck while a refresh runs)
	ItemRefresh              bool                      // each item on the radar offers its own refresh (ItemRefresher)
	RefreshRefused           bool                      // the item refresh this page returned from was refused by the backend (refreshRefused)
	RefreshingItems          []string                  // the items an in-flight item refresh covers, if any (ItemRefresher.LocalItemRefresh)
	RefreshHistory           bool                      // the pipeline reports when refreshes last succeeded (RefreshHistory): the refresh buttons' tooltips say it
	LastRefresh              time.Time                 // when the latest successful whole refresh started; zero for none recorded
	ItemRefreshTimes         map[string]time.Time      // when the latest successful refresh of each item alone since started
	RefreshHistoryRev        string                    // names LastRefresh and ItemRefreshTimes (historyRev), for the status poll to compare
	ReplyPending             bool                      // a reply is plausibly in flight (thread view): shown as working, no new review panel
	HideAllOffered           bool                      // thread: "Hide all" hides every visible turn (HideAllMessages); not while read-only or a reply is pending
	ReplyStalled             bool                      // a pending reply has not arrived within its window (replyRuns) (thread view)
	StalledTurn              string                    // the stalled turn's key, which the Retry form names; "" offers no Retry (thread view)
	RetryOptions             []ModelOption             // the models Retry may use (retryChoices); a picker when more than one
	RetryRefused             bool                      // the last Retry was refused by the backend, so no run started
	StalledHidden            bool                      // the stalled turn is hidden: unhide it to retry
	StalledSynthesis         bool                      // the turn offered for Retry is a consensus synthesis (thread view)
	SynthesisTooLarge        bool                      // a stalled synthesis's reviews are too large to read together: no Retry (thread view)
	Message                  string                    // failure detail rendered on the error view
	Failure                  string                    // a failed user action, rendered on the error view in place of the discovery wording
	NotGitHubAccount         bool                      // the error view's user signed in with another provider: gofer has no GitHub work to fetch for them
	GitHubSignIn             string                    // with NotGitHubAccount: GitHub's sign-in link when that provider is enabled, else empty
	RetryURL                 string                    // where the error view's "Try again" goes; empty = the radar
	Unsent                   string                    // the error view: a message the user wrote that was not sent, to copy
	SignInRequired           bool                      // gofer holds no usable credential: prompt the user to sign in again
	Projects                 []ProjectOption           // the project filter's checklist, by name (worklist view)
	ProjectsFiltered         bool                      // some project is deselected: Items is a subset of the radar
	SelectedProjects         int                       // projects shown, for the filter's label
	TotalItems               int                       // items on the whole radar, before the project and label filters
	ProjectScope             string                    // the shown selection, posted back by each bulk form ("" = every project)
	ProjectsError            string                    // why the last project selection was not saved
	ProjectsOffered          string                    // the project checklist's options, posted back by its Apply (form "offered")
	Labels                   []LabelOption             // the label filter's checklist: every label on the radar, by name (worklist view)
	LabelsFiltered           bool                      // some label is deselected: Items is a subset of the project-filtered radar
	SelectedLabels           int                       // label options shown, for the filter's label
	LabelScope               string                    // the shown label selection, posted back by each bulk form ("" = every label)
	LabelsOffered            string                    // the label checklist's options, posted back by its Apply (form "offered")
	LabelsError              string                    // why the last label selection was not saved
	Authors                  []AuthorOption            // the author filter's checklist: every author on the radar, by login (worklist view)
	AuthorsFiltered          bool                      // some author is deselected: Items is a subset of the project- and label-filtered radar
	SelectedAuthors          int                       // author options shown, for the filter's label
	AuthorScope              string                    // the shown author selection, posted back by each bulk form ("" = every author)
	AuthorsOffered           string                    // the author checklist's options, posted back by its Apply (form "offered")
	AuthorsError             string                    // why the last author selection was not saved
	Filtered                 bool                      // the project, label or author filter narrows the radar
	CommentEnabled           bool                      // worklist: the deployment offers bulk comments (ADR 0009)
	CommentConnected         bool                      // worklist: the user connected the write grant
	CommentNotice            string                    // worklist: the outcome of the last connect/disconnect, for the user
	CommentTokensAllowed     bool                      // worklist: the user may connect commenting with a personal access token (ADR 0011)
	CommentToken             bool                      // worklist: commenting is connected with a personal access token
	CommentTokenExpires      time.Time                 // worklist: when that token expires (or expired)
	CommentTokenExpired      bool                      // worklist: a stored token has expired; offer a new one and Disconnect
	CommentTokenDisabled     bool                      // worklist: a token is stored while tokens are not allowed; offer Disconnect
	CommentOtherClient       bool                      // worklist: a grant from another commenting app is stored; offer Disconnect
	CommentCleanupPending    bool                      // worklist: a disconnect has not finished deleting gofer's copy; offer a retry
	Comment                  *commentView              // worklist: the outcome of the bulk comment the radar was sent back from
	CommentKey               string                    // worklist: the comment form's one-time key
	CommentApprove           bool                      // worklist: the comment box offers Approve PR for a comment that asks for one (ADR 0012)
	CommentChecked           map[string]comment.Target // worklist: rows to show checked again, by item, with the destination each was checked for
	CommentUnchecked         []string                  // worklist: Approve PR rows not checked again, since their revision changed
	Draft                    *draftThread              // thread: the draft review's button and newest draft (draftreview.go); nil shows neither
	DraftResult              *draftResult              // draft-review-result view
	ReceiptNote              string                    // thread: what became of the confirmation the page was reached from (threadReceipt)
	ReceiptNoteURL           string                    // thread: the pull request ReceiptNote says to check, from the turn's draft; empty (no link) once the draft is gone
	HoldRefresh              bool                      // thread: no <noscript> timed refresh (an editable draft is offered); a manual reload of FallbackURL instead
	ReceiptReloadURL         string                    // thread: the no-script reload of a submitted receipt while its refresh runs (asks the backend whether it ended)
	ThreadComment            *threadCommentData        // thread: the composer's comment mode and the last comment's outcome (threadcomment.go); nil when commenting is not configured
	SessionPanel             *sessionPanel             // worklist: the work session box for the items shown (worksession.go); nil when work sessions are off
	SessionsLink             bool                      // worklist: the toolbar links the Work Sessions page
	WorkSession              *sessionPanel             // session: the session's own page
	WorkSessions             []sessionRow              // sessions: the Work Sessions page
	// Add Work (addwork.go): offered on the worklist when AddWorkEnabled; the notice
	// reports the last add, and a failed one refills the box with what was asked.
	// An item the add put on the radar is instead pinned above the ranked list for
	// this page (AddedPin, addedPin), moved out of Items and Waiting; one already
	// stored keeps the notice, which links its thread (AddWorkThread, addedThreadURL, for
	// that GitHub item).
	AddWorkEnabled   bool
	AddWorkNotice    string
	AddWorkFailed    bool
	AddWorkRef       string
	AddWorkThread    string
	AddedPin         *worklist.WorkItem
	AddedPinQuery    url.Values // the Add Work outcome that pinned it (pinReturn), which its refresh forms post back
	AddedPinUnscoped bool       // the filters leave the pinned item out: no checkbox, no work session member
	AddedPinRanked   bool       // the pinned item is a ranked row the filters select: the count includes it
	AddedPinWaiting  bool       // the pinned item is a waiting row the filters select: the page is not empty of them
}

// RankedCount is the number of ranked items the page shows: Items, and the pinned
// added item when it is one of them (AddedPinRanked).
func (d pageData) RankedCount() int {
	if d.AddedPinRanked {
		return len(d.Items) + 1
	}
	return len(d.Items)
}

// Index handles GET /. It renders the sign-in view for anonymous visitors, the
// "Discovering" view while the first backfill populates an empty worklist, or the
// ranked worklist.
func (h *Handler) Index(w http.ResponseWriter, r *http.Request) {
	data, status := h.view(r)
	data.RefreshRefused = data.View == "worklist" && r.URL.Query().Get(refreshRefused) != ""
	if data.CommentConnected || data.CommentTokensAllowed {
		// The comment and token forms post same-origin only; this lets them send their
		// real Origin on a browser without fetch metadata (see sameOrigin).
		w.Header().Set("Referrer-Policy", "same-origin")
	}
	h.render(w, status, data)
}

// Thread handles GET /items/thread?id=<item id>. It renders the per-item
// assistive conversation for the signed-in owner. While a user turn awaits its reply,
// the page auto-refreshes so the assistant's answer appears when the converse run
// lands. A GET whose page is delivered marks the newest reply shown as read
// (worklist.MarkThreadRead), unless it is the page's own background read (swapRead):
// that page says what it put on screen itself (ThreadRead).
func (h *Handler) Thread(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.URL.Query().Get("id")
	// Before the item, as the radar does: a run writes before it ends, so a refresh
	// seen ending after this read wrote nothing this page misses, and one still
	// running here (or an item awaiting its refresh) gets the watch that reloads the
	// page once it ends.
	rr := h.readRefresh(r, user)
	// Also before the item: a run seen answering a turn here that ends before the
	// read has its answer in the item read, so the page never calls an answered turn
	// stalled. One clock decides both which runs to ask about and what the item read
	// shows, so no turn crosses reviewStaleAfter between them.
	now := h.now().UTC()
	runs := h.replyRuns(r.Context(), user.ID, id, now)
	items, err := h.store.List(r.Context(), user.ID)
	if err != nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	for _, it := range items {
		if it.ID == id {
			if !threadFor(it, r.URL.Query()) {
				// The link was made for another GitHub item than the one now at this path:
				// its thread is not that item's, so the page shows (and marks read) nothing.
				break
			}
			data := pageData{View: "thread", User: user, Item: it, ConvEnabled: h.convEnabled, Assistant: h.convEnabled, ModelOptions: h.options, SecondOpinionOptions: h.panelChoices(it)}
			// The header is the item's radar row, scored as the radar scores it at read
			// time (worklist.Resolve), with its labels in their colors.
			data.Item.Meta = worklist.Rescore(it, h.now())
			data.ThreadLinks = newThreadLinks(&it, items)
			if !it.IsHidden() { // a hidden item's labels are drawn without color
				// Its references are attached below the header row, as on the radar:
				// those on the radar scored as the radar scores them.
				data.RefIndex = threadRefs(it, items, h.now())
				data.LabelCSS = labelStylesheet(slices.Concat([]worklist.WorkItem{it},
					data.RefIndex.Items(), refContext(data.RefIndex, []worklist.WorkItem{data.Item})))
			}
			// A review gofer just submitted asked for a refresh (refreshAfterPost),
			// recorded before the redirect here, so it watches while one is in flight
			// and stops once none is: a receipt left open later is not reloaded by
			// unrelated refreshes.
			receiptRefresh := rr.watch && it.OnRadar() && rr.active && submittedReceipt(it, r.URL.Query())
			if receiptRefresh {
				// Without script, a reload link by the receipt, whose render asks the
				// backend whether the refresh ended, so the link goes once it has. It
				// names no fragment: once the page is at that URL (a reload while the
				// refresh still ran), a link to it with the fragment would only scroll.
				q := r.URL.Query()
				q.Set(refreshCheck, "1")
				data.ReceiptReloadURL = "/items/thread?" + q.Encode()
				// With script, the watcher stops if that refresh gives up rather than
				// reload on a later, unrelated one.
				data.WatchStopIdle = !it.Meta.AwaitingRefresh
			}
			if rr.watch && it.OnRadar() && (it.Meta.AwaitingRefresh || receiptRefresh) {
				// Unhide asked for a refresh and came back here, or so did a submitted
				// review: reload.js reloads once a run ends, so the header gets its score,
				// waiting badge and Reviewed button without a click. Without script, an
				// item awaiting its refresh offers a reload link in the header instead,
				// and a submitted receipt one beside it (ReceiptReloadURL).
				data.WatchRefresh, data.RefreshDone, data.Refreshing = true, rr.done, rr.active
				data.PollSecs, data.IdlePollSecs = pollSecs, idlePollSecs
			}
			data.RefreshRefused = r.URL.Query().Get(refreshRefused) != ""
			data.SecondOpinionEnabled = h.secondOpinionEnabled() && len(data.SecondOpinionOptions) > 0
			data.SignInRequired = h.signInRequired(r, user)
			win := runs.Window(it, reviewStaleAfter) // the item as read, at the probe's clock
			if threadReadOnly(it) {
				// A hidden item is read-only until the owner unhides it, and an archive
				// always: no new turn, retry, review panel or turn hiding (appendTurn,
				// ThreadRetry and HideMessage refuse them too).
				data.ConvEnabled, data.SecondOpinionEnabled = false, false
				data.ReadOnly = true
				data.ItemArchived = worklist.IsArchivedID(it.ID)
			} else if it.ReplyPending(now, win) {
				data.RefreshSecs = 3 // a reply is plausibly in flight — poll for it
				// The <noscript> refresh names this page without the redirect's
				// threadEnd: a refresh to the URL shown, #end included, is an in-page
				// navigation and fetches nothing. Re-encoded, so the query keeps its
				// parameters (retry=refused, …) and carries no quote into the attribute.
				data.FallbackURL = "/items/thread?" + r.URL.Query().Encode()
				data.ReplyPending = true
			} else if it.ReplyStalled(now, win) {
				// No reply within the window: stop spinning and offer to retry the turn,
				// with the models a retry of it may use. A turn the user hid is not
				// offered (RetryableTurn), nor one no model can retry.
				data.ReplyStalled = true
				if i, ok := it.RetryableTurn(now, win); ok {
					if choices, _, ok := h.retryChoices(it, i); ok {
						data.StalledTurn = it.TurnKey(i)
						data.RetryOptions = choices
						data.RetryRefused = r.URL.Query().Get("retry") == "refused"
					}
				} else if i, _ := it.LastUserTurn(); it.Thread[i].Hidden {
					data.StalledHidden = true
				}
			}
			if !data.ReadOnly && !data.ReplyPending && data.StalledTurn == "" {
				// A consensus synthesis that failed (or declined for a missing review)
				// stays retryable even after the owner has written since: it is not
				// necessarily the last turn (RetryableSynthesis).
				if i, ok := it.RetryableSynthesis(now, win); ok {
					if choices, _, ok := h.retryChoices(it, i); ok {
						data.ReplyStalled = true
						data.StalledHidden = false
						data.StalledTurn = it.TurnKey(i)
						data.RetryOptions = choices
						data.RetryRefused = r.URL.Query().Get("retry") == "refused"
					}
				}
			}
			// The handler refuses the same cases, judged against the item as stored then.
			data.HideAllOffered = !data.ReadOnly && !data.ReplyPending && it.CanHideAll(now, commentFlightWindow)
			if i, ok := it.TurnIndex(data.StalledTurn); ok && data.StalledTurn != "" && isSynthesisRequest(it.Thread[i]) {
				data.StalledSynthesis = true
			}
			if !data.ReadOnly && !data.ReplyPending && data.StalledTurn == "" {
				// A stalled synthesis no retry can answer: its reviews are all there but
				// too large to read together. Say so, rather than offer a Retry that would
				// only decline again.
				if i, ok := it.StalledSynthesis(now, win); ok {
					key := it.TurnKey(i)
					data.SynthesisTooLarge = it.SynthesisReady(key) && !it.SynthesisFits(key)
				}
			}
			// After the reply poll's fallback is set: while a refresh runs, the
			// no-script refresh also asks the backend whether it ended (refreshCheck).
			threadRefreshState(r, rr, &data)
			if !threadReadOnly(it) {
				data.Draft = h.draftThreadView(r.Context(), user, it, now, win)
				if data.Draft != nil {
					// The flag describes the attempt the redirect came from: once a later one
					// is running (a retry in another tab, say), it is not shown.
					data.Draft.ReviewRefused = r.URL.Query().Get("review_refused") == "1" && !it.ReplyPending(now, win)
					// The selection and the last save's outcome concern only a draft the thread
					// offers and nobody confirmed yet: a receipt shows what was sent instead.
					if v := data.Draft; v.Index >= 0 && v.Receipt == nil {
						q := r.URL.Query()
						if q.Get("msg") == it.TurnKey(v.Index) && q.Get("digest") == v.Digest {
							// They name this very draft revision: a selection names its parts.
							v.Sel = readDraftSelection(q)
							v.EditNote = draftEditNote(q.Get("draft_edit"))
						}
						// The offered draft's text is editable in place: no timed reload over
						// unsaved text, even while a reply is pending. Without script, the page
						// offers a manual one (the fallback's own URL) instead. With script,
						// thread.js and reload.js already wait while a box holds an edit.
						data.HoldRefresh = true
					}
				}
				if data.Draft != nil && data.Draft.Index >= 0 {
					// The draft's Create button posts same-origin only; this lets it send
					// its real Origin on a browser without fetch metadata (see sameOrigin).
					w.Header().Set("Referrer-Policy", "same-origin")
				}
			}
			// The composer's comment mode (threadcomment.go), and the outcome of a comment
			// posted from this thread.
			data.ThreadComment = h.threadCommentView(r.Context(), r, user, it, data.ConvEnabled, now)
			if tc := data.ThreadComment; tc != nil && tc.Offered {
				// The comment posts same-origin only; this lets it send its real Origin on a
				// browser without fetch metadata (see sameOrigin).
				w.Header().Set("Referrer-Policy", "same-origin")
			}
			// After a confirmation, show the receipt it recorded: on this thread when the
			// thread still offers that draft, else on the result page (an item hidden
			// since included), never whatever draft the thread offers now.
			if h.threadReceipt(w, r, user, &data, now) {
				return
			}
			// Delivering the thread is the read receipt (a page without script sends
			// none). The key is the newest reply on this page, taken from the snapshot
			// it was built from, so a reply that lands meanwhile stays unread.
			seen := it.LatestReplyKey()
			data.ReadThrough = seen
			if err := h.render(w, http.StatusOK, data); err != nil || r.Method != http.MethodGet {
				return // a HEAD, or a page that never reached the browser, shows nothing
			}
			if swapRead(r) {
				// The page's own background read: it may keep this render off screen for a
				// while (the user holds what it would replace) or drop it, so delivering it
				// shows nothing. The page acknowledges the reply once it shows it
				// (ThreadRead).
				return
			}
			// Write only when the receipt can move the cursor: the page's auto-refresh
			// re-renders an already-read thread every few seconds. The cursor only moves
			// forward, so one already at seen on the snapshot is at or past it in the
			// store; MarkThreadRead re-checks inside its update. A failed write only
			// leaves the item unread.
			if snapshot := it; !snapshot.MarkRead(seen) {
				return
			}
			// net/http may still hold a short page in its buffer, to be sent when the
			// handler returns. Push it to the client first: a page that cannot be
			// flushed (the connection is gone, or the writer cannot flush) is not
			// known to be delivered, so it marks nothing.
			if err := http.NewResponseController(w).Flush(); err != nil {
				return
			}
			_ = worklist.MarkThreadRead(r.Context(), h.store, user.ID, it.ID, seen)
			return
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// refreshRead is the owner's refresh state as a page reads it, BEFORE its items: the
// refresh version and whether a refresh is in flight (RefreshProber; watch says the
// pipeline reports them), and whether the pipeline refreshes one item
// (ItemRefresher), with the items an in-flight item refresh covers.
type refreshRead struct {
	watch       bool
	done        uint64
	active      bool
	itemRefresh bool
	items       []string
	// history says the pipeline reports when refreshes last succeeded
	// (RefreshHistory): whole for the whole worklist, itemTimes for items refreshed
	// alone since.
	history   bool
	whole     time.Time
	itemTimes map[string]time.Time
	// settling says the times may still change with no refresh in flight
	// (LastRefreshSettling), read before them: when false, they are final.
	settling bool
}

// setHistory puts rr's last refresh times on the page, for the refresh buttons'
// tooltips.
func (rr refreshRead) setHistory(data *pageData) {
	data.RefreshHistory, data.LastRefresh, data.ItemRefreshTimes = rr.history, rr.whole, rr.itemTimes
	if rr.history {
		data.RefreshHistoryRev = historyRev(rr.whole, rr.itemTimes)
	}
}

// readRefresh reads the refresh state from what gofer already knows (no backend
// call), except for the no-script fallback's reload (refreshCheck): there is no
// status poll to find out the run ended, so it asks the backend, bounded like the
// poll.
func (h *Handler) readRefresh(r *http.Request, user *session.User) refreshRead {
	var rr refreshRead
	if p, ok := h.pipeline.(RefreshProber); ok {
		rr.watch = true
		if r.URL.Query().Get(refreshCheck) != "" {
			ctx, cancel := context.WithTimeout(r.Context(), statusTimeout)
			rr.done, rr.active, _ = p.RefreshState(ctx, user.ID)
			cancel()
		} else {
			rr.done, rr.active = p.LocalRefreshState(user.ID)
		}
	}
	if ir, ok := h.pipeline.(ItemRefresher); ok {
		rr.itemRefresh = true
		if rr.active {
			rr.items = ir.LocalItemRefresh(user.ID)
		}
	}
	if rh, ok := h.pipeline.(RefreshHistory); ok {
		rr.history = true
		// After the refresh state, whose read starts the lookup of an expired run, and
		// before the times: a lookup that ends between the two reads leaves the
		// watch on, never the times stale with it off.
		rr.settling = rh.LastRefreshSettling(user.ID)
		rr.whole, rr.itemTimes = rh.LastRefresh(user.ID)
	}
	return rr
}

// threadRefreshState sets the thread page's refresh button from rr, read before the
// item, and, while a refresh of the owner's is in flight, the watch that reloads the
// page once it ends (reload.js), so a click on the item's refresh lands without
// another. Unlike the radar, the thread watches only while a refresh runs: a reload
// would discard a message being written, and reload.js waits while one is. The
// no-script fallback's reload (refreshCheck) asks the backend, as the radar's does;
// it replaces the reply poll's fallback, which it covers (the same thread,
// re-rendered).
func threadRefreshState(r *http.Request, rr refreshRead, data *pageData) {
	if !rr.itemRefresh || !refreshable(data.Item) {
		return
	}
	data.ItemRefresh = true
	rr.setHistory(data)
	if !rr.watch {
		return
	}
	if !rr.active {
		if rr.settling && !data.WatchRefresh {
			// No refresh runs, but the backend is being asked how an expired one went
			// (its lookup started by this render): watch, at the busy pace, until the
			// lookup settles (the poll's settling), so the refresh button's time
			// arrives as a fresh render shows it, then stop (WatchStopIdle). The run
			// is not in flight: nothing is disabled, and without script nothing
			// reloads.
			data.WatchRefresh, data.RefreshDone, data.WatchStopIdle = true, rr.done, true
			data.PollSecs, data.IdlePollSecs = pollSecs, pollSecs
		}
		return
	}
	data.Refreshing, data.RefreshingItems = true, rr.items
	data.WatchRefresh, data.RefreshDone = true, rr.done
	data.PollSecs, data.IdlePollSecs = pollSecs, idlePollSecs
	// The thread itself, without threadEnd (see the reply poll's fallback), keeping
	// the query's other parameters.
	q := r.URL.Query()
	q.Set(refreshCheck, "1")
	data.FallbackURL = "/items/thread?" + q.Encode()
}

// maxMessageBytes bounds one user message in a thread, as ZZ did. Every turn is
// stored in the item and read back by each Discuss run, so an unbounded message
// would grow what a run must read without limit.
const maxMessageBytes = 16 << 10

// messageTooLong is the answer to an oversized message.
var messageTooLong = fmt.Sprintf("message too long: the limit is %d KiB", maxMessageBytes>>10)

// maxThreadForm bounds the whole POST /items/thread body: the message (URL-encoded,
// so up to three bytes per byte) plus the item ID and model choice, or, in comment
// mode, the item's selection and the form's key.
const maxThreadForm = 3*maxMessageBytes + maxSelectionBytes + 4<<10

// parseThreadForm parses a URL-encoded or multipart (FormData) thread post, under
// the body limit the caller set. ParseForm alone would leave a multipart body
// unread, and FormValue would then not parse it either.
func parseThreadForm(r *http.Request) error {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt == "multipart/form-data" {
		return r.ParseMultipartForm(maxThreadForm)
	}
	return r.ParseForm()
}

// ThreadPost handles POST /items/thread. It appends the user's message to the
// item's thread and schedules an assistant turn, then redirects back to the thread
// (Post/Redirect/Get). SameSite=Lax cookies give baseline CSRF protection. A message
// over maxMessageBytes is refused with 413 and nothing is stored.
//
// In comment mode (form mode=comment, the composer's mode picker), the message is
// instead posted on GitHub as the owner's comment on the item (threadComment), and
// no run is dispatched.
func (h *Handler) ThreadPost(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxThreadForm)
	if err := parseThreadForm(r); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, messageTooLong, http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	// Approve PR always posts a comment: without script it is offered whatever the
	// picker says.
	if r.PostFormValue("mode") == composeComment || r.PostFormValue("action") == "approve" {
		h.threadComment(w, r, user)
		return
	}
	if !h.convEnabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	content := strings.TrimSpace(r.FormValue("content"))
	if len(content) > maxMessageBytes {
		http.Error(w, messageTooLong, http.StatusRequestEntityTooLarge)
		return
	}
	if id == "" || content == "" {
		http.Redirect(w, r, "/items/thread?id="+url.QueryEscape(id)+threadEnd, http.StatusSeeOther)
		return
	}
	// The thread's model picker selects which configured connection+model answers this
	// turn; an unknown or missing value falls back to the default.
	opt, _ := h.resolveOption(strings.TrimSpace(r.FormValue("choice")))
	// Append the user's turn first, so the spawned converse runtime reads it from the
	// stored thread; the message never rides the run's environment. The append is
	// atomic, so a run's reply landing at the same moment is not lost.
	msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Content: content, At: h.now().UTC(), Effort: turnEffort(opt, r.FormValue("effort"))}
	// The composer names the GitHub item it was written about (item_key): once another
	// item holds this ID (a path GitHub reused, say), the question is about an item no
	// longer here, so it is refused, never added to the other item's conversation. A
	// page from before the field sends none.
	want, other := r.FormValue("item_key"), false
	sameItem := func(it worklist.WorkItem) bool {
		other = want != "" && worklist.Identity(it) != want
		return !other
	}
	if h.appendTurnIf(r.Context(), user.ID, id, msg, sameItem) {
		_ = h.pipeline.Converse(r.Context(), user.ID, worklist.TurnRef{Item: id, Turn: msg.ID}, opt.Endpoint, opt.Model)
	} else if other {
		h.render(w, http.StatusConflict, pageData{View: "error", User: user, Unsent: content,
			Failure:  "This address now holds another GitHub item than the one your message was about, so gofer did not send it. Open the thread again to see what is here now.",
			RetryURL: "/items/thread?id=" + url.QueryEscape(id) + threadEnd})
		return
	}
	http.Redirect(w, r, "/items/thread?id="+url.QueryEscape(id)+threadEnd, http.StatusSeeOther)
}

// turnEffort is the effort a Discuss turn records (worklist.Message.Effort): max when
// the composer asked for it and the chosen model accepts one (ModelOption.Effort), so
// the turn never claims an effort its model was not sent; otherwise none, which a run
// answers at medium (worklist.Message.EffortLevel).
func turnEffort(opt ModelOption, asked string) string {
	if asked == worklist.EffortMax && opt.Effort {
		return worklist.EffortMax
	}
	return ""
}

// effortOffered reports whether any model the composer offers accepts an effort
// level, which is when it shows the Effort picker.
func effortOffered(opts []ModelOption) bool {
	for _, o := range opts {
		if o.Effort {
			return true
		}
	}
	return false
}

// ThreadRetry handles POST /items/thread/retry, the thread view's Retry. It
// re-dispatches the item's stalled turn under its existing key, as Review all does,
// instead of starting a new turn and leaving the old one unanswered; then it
// redirects back to the thread (Post/Redirect/Get). Form "turn" names the turn the
// page offered to retry: if it is no longer the item's stalled turn (it was
// answered, retried already, or the user has written since), nothing is
// dispatched. Re-stamping and checking happen in one Store.Update, so a double
// submit dispatches once; the in-flight gate and the store's one-answer rule cover a
// run that is slow rather than lost.
//
// A review-panel request is retried as a blind review by a model other than the
// item's first reviewer; a consensus synthesis by the default model, wherever it sits
// in the thread, once every review it weighs is visible again (RetryableSynthesis);
// any other turn as a Discuss turn by the chosen model.
func (h *Handler) ThreadRetry(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || !h.convEnabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	want := r.FormValue("turn")
	back := "/items/thread?id=" + url.QueryEscape(id)
	if id == "" || want == "" {
		http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
		return
	}
	// A turn a run is still answering is not offered for retry, however old (the
	// page waits for it); read before the store, as the page reads it, at the clock
	// the turn is judged by.
	at := h.now().UTC()
	runs := h.replyRuns(r.Context(), user.ID, id, at)
	choice := strings.TrimSpace(r.FormValue("choice"))
	var (
		turn        string
		stamp       worklist.RetryStamp // this attempt, which a refused dispatch undoes
		independent bool
		opt         ModelOption
	)
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		turn = ""
		for _, it := range current {
			if it.ID != id {
				continue
			}
			win := runs.Window(it, reviewStaleAfter)
			i, ok := it.RetryableTurn(at, win)
			if !ok || it.TurnKey(i) != want {
				// Not the last turn: it may be a consensus synthesis a later Discuss turn
				// followed (RetryableSynthesis).
				i, ok = it.RetryableSynthesis(at, win)
			}
			if !ok || it.TurnKey(i) != want || threadReadOnly(it) {
				// Answered, still plausibly in flight, hidden by the user (the turn, or
				// the whole item), or the page is out of date: that is not a turn
				// awaiting a retry.
				return nil, nil
			}
			// Choose the model before re-stamping: never stamp a turn no run will answer.
			var choices []ModelOption
			choices, independent, ok = h.retryChoices(it, i)
			if !ok {
				return nil, nil // no model other than the first reviewer's
			}
			opt = pickOption(choices, choice)
			// Start a new attempt: the turn is pending again, a second retry within
			// the window finds nothing to do, and only this attempt's own notice
			// can end it (worklist.Restamp).
			stamp = it.Restamp(i, at)
			turn = want
			return []worklist.WorkItem{it}, nil
		}
		return nil, nil
	})
	if err != nil || turn == "" {
		http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
		return
	}
	ref := worklist.TurnRef{Item: id, Turn: turn, Attempt: stamp.Attempt}
	if independent {
		err = h.pipeline.SecondOpinion(r.Context(), user.ID, ref, opt.Endpoint, opt.Model)
	} else {
		err = h.pipeline.Converse(r.Context(), user.ID, ref, opt.Endpoint, opt.Model)
	}
	// A run for the turn was still in flight, and the retry shares it: the turn keeps
	// that run's attempt, so its notice still ends the wait.
	h.revertShared(r.Context(), user.ID, err, []worklist.RetryStamp{stamp})
	if errors.Is(err, ingest.ErrNotAccepted) {
		// The backend certainly holds no run for this attempt, so the turn is not in
		// flight: put its time back, so the page offers Retry again at once, and say
		// the attempt was refused. Any other error leaves it pending, since a run may
		// exist. A later attempt or an answer that landed meanwhile is left alone.
		//
		// The refusal can be the request's own cancellation (the browser went away
		// before the dispatch was sent), so the rollback must not use the request's
		// context: it runs detached from it, under its own bound.
		if h.undoRefusedRetry(r.Context(), user.ID, stamp) {
			back += "&retry=refused"
		}
	}
	http.Redirect(w, r, back+threadEnd, http.StatusSeeOther)
}

// markRefused records on each turn in refs that the backend certainly refused the
// dispatch of that attempt (worklist.WorkItem.MarkRefused), so a request whose only
// attempt never ran is known to be unable to answer and blocks nothing. It runs
// detached from the request, under undoRetryTimeout; a failure only logs, and the
// turn's outcome then stays unknown.
func (h *Handler) markRefused(ctx context.Context, ownerID string, refs []worklist.TurnRef) {
	if len(refs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoRetryTimeout)
	defer cancel()
	err := h.store.Update(ctx, ownerID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		var changed []worklist.WorkItem
		for _, it := range current {
			marked := false
			for _, ref := range refs {
				if ref.Item == it.ID && it.MarkRefused(ref.Turn, ref.Attempt) {
					marked = true
				}
			}
			if marked {
				changed = append(changed, it)
			}
		}
		return changed, nil
	})
	if err != nil {
		slog.WarnContext(ctx, "dispatch refused, and recording it failed", "user", ownerID, "err", err)
	}
}

// undoRefusedRetry puts back the turn a retry re-stamped (stamp) after the backend
// refused its dispatch (ingest.ErrNotAccepted), so the page offers it again at once,
// reporting whether it did. It runs detached from the request, under
// undoRetryTimeout; a failure only logs, and the turn then waits out
// reviewStaleAfter. A later attempt or an answer that landed meanwhile is left alone.
func (h *Handler) undoRefusedRetry(ctx context.Context, ownerID string, stamp worklist.RetryStamp) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoRetryTimeout)
	defer cancel()
	undone := false
	err := h.store.Update(ctx, ownerID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		undone = false
		for _, it := range current {
			if it.ID == stamp.Item && it.UndoRetry(stamp) {
				undone = true
				return []worklist.WorkItem{it}, nil
			}
		}
		return nil, nil
	})
	if err != nil {
		slog.WarnContext(ctx, "retry refused, and restoring the turn failed", "user", ownerID, "item", stamp.Item, "turn", stamp.Key, "err", err)
		return false
	}
	return undone
}

// retryChoices returns the models a retry of item turn i may use, which the
// thread view offers and ThreadRetry resolves the form's choice against. A
// review-panel request is retried as a blind review (independent), by any
// configured model the panel may use (panelChoices); ok is false when no such
// model exists, and Retry is then not offered. A consensus synthesis is retried by the
// default model only, and only while every review it weighs is visible and they fit
// the read its run would get (SynthesisFits). Any other turn may use every configured model; with none
// configured the run uses its default.
func (h *Handler) retryChoices(it worklist.WorkItem, i int) (choices []ModelOption, independent, ok bool) {
	switch {
	case isSecondOpinionRequest(it.Thread[i]):
		choices = h.panelChoices(it)
		return choices, true, len(choices) > 0
	case isSynthesisRequest(it.Thread[i]):
		if !it.SynthesisFits(it.TurnKey(i)) {
			return nil, false, false // a review is missing, or they cannot be read together
		}
		return nil, false, true // the run's default model, as the chained synthesis uses
	}
	return h.options, false, true
}

// pickOption returns the option in choices with the given value, else the first
// (a missing or tampered value), else the zero option (the run's default).
func pickOption(choices []ModelOption, value string) ModelOption {
	for _, o := range choices {
		if o.Value == value {
			return o
		}
	}
	if len(choices) > 0 {
		return choices[0]
	}
	return ModelOption{}
}

// Refresh handles POST /items/refresh. It forces a re-ingest of the signed-in
// owner's worklist to pull in newly created or updated work, then redirects back to
// the radar (Post/Redirect/Get). The re-ingest reconciles, so nothing on the radar
// is lost. SameSite=Lax cookies give baseline CSRF protection.
func (h *Handler) Refresh(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	_ = h.pipeline.Refresh(r.Context(), user.ID)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// RefreshItem handles POST /items/refresh-item. It asks for a refresh of one item
// (form "id") alone (ItemRefresher.RefreshItem), then redirects back to the radar, at
// that item's row, or to the item's thread when the form says so ("back=thread"). An
// item that is not on the radar (hidden, retired, gone) is not refreshed: the run
// would refresh nothing (agent.runIngestItem). While any refresh of the owner's is in
// flight nothing new starts, and the page, which shows that refresh, reloads once it
// ends. SameSite=Lax cookies give baseline CSRF protection.
func (h *Handler) RefreshItem(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	// The row clicked: the item's own, or a copy of it attached to another item's
	// references (form "via"), which may be the only row of it the page shows (a
	// filter can leave out its own). Only the return anchor depends on it.
	anchor := itemAnchor(id)
	if via := r.FormValue("via"); via != "" && len(via) <= maxPinIDBytes {
		anchor = copyAnchor(id, via)
	}
	// A row of the item Add Work just pinned (or one attached to it) names that add
	// (pinReturn): the radar it returns to pins the item again, so the row is there
	// even when the filters leave the item out.
	radar := url.Values{}
	if pin := pinReturn(r.Form); pin != nil {
		radar = pin
	}
	back := "/"
	if id != "" {
		back = radarURL(radar) + "#" + anchor
		if r.FormValue("back") == "thread" {
			back = "/items/thread?id=" + url.QueryEscape(id) + threadEnd
		}
	}
	if ir, ok := h.pipeline.(ItemRefresher); ok && id != "" {
		if it, found, err := h.store.Get(r.Context(), user.ID, id); err == nil && found && refreshable(it) {
			if err := ir.RefreshItem(r.Context(), user.ID, id); errors.Is(err, ingest.ErrNotAccepted) {
				// The backend certainly refused it: nothing runs and no version will
				// move, so the page says so and offers the button again. Another
				// refresh already running, or an unknown acceptance, starts nothing to
				// report: the page's own refresh state shows those.
				radar.Set(refreshRefused, "1")
				back = radarURL(radar) + "#" + anchor
				if r.FormValue("back") == "thread" {
					back = "/items/thread?id=" + url.QueryEscape(id) + "&" + refreshRefused + "=1" + threadEnd
				}
			}
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// radarURL is the radar's address with query q.
func radarURL(q url.Values) string {
	if len(q) == 0 {
		return "/"
	}
	return "/?" + q.Encode()
}

// refreshable reports whether a one-item refresh can do anything for it: a GitHub
// item on the radar (agent.runIngestItem refreshes nothing else).
func refreshable(it worklist.WorkItem) bool {
	return it.OnRadar() && it.Source == "github" && it.GitHub.Repo != "" && it.GitHub.Number > 0
}

// itemAnchor is the HTML id of the item's row on the radar, which RefreshItem's
// redirect names so the page comes back at the row that was clicked: the item ID in
// hex, since an ID holds characters a fragment would have to escape.
func itemAnchor(id string) string {
	return "item-" + hex.EncodeToString([]byte(id))
}

// copyAnchor is the HTML id of the copy of the item's row attached to the references
// of item via: an item is attached at most once to each parent, so it is unique. A
// reference shown read-only (not on the radar) carries the same id as its tracked
// copy once it joins the radar, so a background swap (reload.js) takes one for the
// other; the read-only one names the item as the reference wrote it, so the id
// ignores case, as GitHub repository names do (worklist.RefIndexKey).
func copyAnchor(id, via string) string {
	return itemAnchor(worklist.RefIndexKey(id)) + "-in-" + hex.EncodeToString([]byte(via))
}

// refreshControl is an item's refresh button (the "refreshItem" template): the item,
// where its form returns, and whether a refresh is in flight, of this item or any.
type refreshControl struct {
	ID      string
	Back    string     // "thread" returns to the item's thread; "" to the radar
	Via     string     // the parent of the attached copy clicked, "" for the item's own row
	Pin     url.Values // the Add Work outcome that pinned the row (pinReturn), posted back so the radar pins it again
	Busy    bool       // a refresh of the owner's is in flight: the button is disabled
	Running bool       // that refresh is this item's own (it spins)
	// History says when the item was last refreshed is known (RefreshHistory): Last,
	// when its latest successful refresh started, whole or its own; zero for none.
	History bool
	Last    time.Time
}

// Title is the button's tooltip: what a click does now, then when the item was last
// refreshed (reload.js keeps both current: the first on every poll, the second in
// the viewer's time zone whenever the pointer or focus reaches it).
func (c refreshControl) Title() string {
	base := "Refresh this item from GitHub"
	switch {
	case c.Running:
		base = "Refreshing this item from GitHub…"
	case c.Busy:
		base = "A refresh from GitHub is already running"
	}
	return withLastRefresh(base, c.History, c.Last)
}

// newRefreshControl is the refresh button of the item id on page, returning to back.
func (d pageData) newRefreshControl(id, back string) *refreshControl {
	c := &refreshControl{ID: id, Back: back, Busy: d.Refreshing, Running: d.Refreshing && slices.Contains(d.RefreshingItems, id), History: d.RefreshHistory}
	if c.History {
		c.Last = d.LastRefresh
		if at := d.ItemRefreshTimes[id]; at.After(c.Last) {
			c.Last = at
		}
	}
	return c
}

// RefreshAllTitle is the radar's Refresh button's tooltip.
func (d pageData) RefreshAllTitle() string {
	return withLastRefresh("Pull in newly created or updated work from GitHub", d.RefreshHistory, d.LastRefresh)
}

// withLastRefresh is a refresh button's tooltip: base, then, when known says the
// pipeline reports it, a line saying when the last refresh started (lastRefreshNote).
func withLastRefresh(base string, known bool, at time.Time) string {
	if !known {
		return base
	}
	return base + "\n" + lastRefreshNote(at, time.Now())
}

// lastRefreshNote says when the last refresh started, as of now: how long ago, and
// when in UTC (the server does not know the viewer's time zone; reload.js rewrites it
// in theirs, from the button's data-last-refresh).
func lastRefreshNote(at, now time.Time) string {
	if at.IsZero() {
		return "Last refresh: none finished yet"
	}
	return "Last refresh: " + agoText(now.Sub(at)) + " (" + at.UTC().Format("Jan 2, 15:04 UTC") + ")"
}

// agoText words a duration in the past, as reload.js's ago does.
func agoText(d time.Duration) string {
	plural := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit + " ago"
		}
		return strconv.Itoa(n) + " " + unit + "s ago"
	}
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return plural(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return plural(int(d/time.Hour), "hour")
	}
	return plural(int(d/(24*time.Hour)), "day")
}

// refreshStamp is a last refresh time for a button's data-last-refresh: Unix
// milliseconds, or "" for none.
func refreshStamp(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return strconv.FormatInt(at.UnixMilli(), 10)
}

// historyRev names a set of last refresh times (RefreshHistory) in a few characters:
// the page renders it (reload.js's data-history) and its status poll sends it back
// (RefreshStatus's history), and a poll that finds other times asks for a reload, so
// a success learned late (a run nobody watched end, whose version had already been
// counted when it expired) reaches an open page as it reaches a fresh render.
func historyRev(whole time.Time, items map[string]time.Time) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d", stampNanos(whole))
	ids := make([]string, 0, len(items))
	for id := range items {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		fmt.Fprintf(h, "\x00%s\x00%d", id, stampNanos(items[id]))
	}
	return strconv.FormatUint(h.Sum64(), 36)
}

// stampNanos is at in Unix nanoseconds, 0 for none.
func stampNanos(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixNano()
}

// ResetConversations handles POST /items/reset-conversations. It clears the Discuss
// thread and its read cursor on the signed-in owner's items (which ones: below), leaving the
// work itself — the GitHub fields, the signals, and the gofer metadata — untouched,
// then redirects back to the radar (Post/Redirect/Get).
//
// This is a demo and development affordance: with the threads gone every PR is
// unreviewed again, so "Review all PRs" and the review panel can be exercised end to
// end without rebuilding the environment. It clears every item in the projects, labels and authors
// the submitting page was filtered to (forms "scope", "labels" and "authors"; every one without them), including
// items hidden or completed on the radar — the page's count and tooltip say so. The
// conversations are not recoverable.
// SameSite=Lax cookies give baseline CSRF protection.
func (h *Handler) ResetConversations(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// One atomic update, so a run's write-back cannot restore a thread mid-clear. Only
	// items that actually carry conversation state are written back.
	scope, ok := formScope(r)
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	_ = h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		var cleared []worklist.WorkItem
		for _, it := range current {
			if !scope.includes(it) || !hasConversation(it) {
				continue // outside the submitting page's projects, labels and authors, or nothing to clear
			}
			it.Thread = nil
			it.ThreadReadAt = time.Time{}
			it.ThreadReadThrough = ""
			cleared = append(cleared, it)
		}
		return cleared, nil
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// HideMessage handles POST /items/thread/hide. It sets or clears the hidden flag on
// one message of an item's thread (identified by its key, WorkItem.TurnKey), so the user can pare a
// long review thread down to the definitive turns. A hidden turn is also withheld from
// the model as future context (see agent.turnToAnswer). It redirects back to the thread
// (Post/Redirect/Get). SameSite=Lax cookies give baseline CSRF protection.
func (h *Handler) HideMessage(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	key := r.FormValue("msg")
	hidden := r.FormValue("hidden") == "true"
	if id == "" || key == "" {
		http.Redirect(w, r, "/items/thread?id="+url.QueryEscape(id)+threadEnd, http.StatusSeeOther)
		return
	}
	// The turn is named by its key, not its index, so a page rendered before newer
	// turns landed still hides the turn it showed. A turn that is gone (the thread was
	// cleared) is a no-op, and so is any turn of a hidden item: its thread is
	// read-only until the owner unhides it, even from a stale tab.
	_ = h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for i := range current {
			if current[i].ID != id {
				continue
			}
			if threadReadOnly(current[i]) {
				return nil, nil
			}
			j, ok := current[i].TurnIndex(key)
			// A comment whose post may still be running is not hidden yet: its post
			// removes it if GitHub took nothing, which a toggled turn forbids.
			if !ok || current[i].CommentInFlight(j, h.now(), commentFlightWindow) || !current[i].SetHidden(j, hidden) {
				return nil, nil
			}
			return current[i : i+1], nil
		}
		return nil, nil
	})
	http.Redirect(w, r, "/items/thread?id="+url.QueryEscape(id)+threadEnd, http.StatusSeeOther)
}

// HideAllMessages handles POST /items/thread/hide-all ("Hide all" on the Discuss
// page). It hides every visible turn of one item's thread (worklist.HideAll) in one
// store update, so a conversation started after it begins with a clean context: no
// model read sends a hidden turn, and a reply still on its way to a turn it hid lands
// hidden (Message.HiddenByAll). Each turn can still be unhidden on its own.
//
// The form names the GitHub item the page showed (worklist.Identity, form "key"), and
// nothing changes unless the item stored at that ID is still that one: an ID is a
// path, which another GitHub item can take (the earlier one archived), and its
// conversation is not the one the owner saw. Nothing changes either on a read-only
// thread (a hidden item or an archive) or while a reply is plausibly in flight (the
// thread offers no Hide all then). It redirects back to the thread
// (Post/Redirect/Get); a failed write renders an error that says nothing was hidden,
// as HideItem does. SameSite=Lax cookies give baseline CSRF protection, as for
// HideMessage.
func (h *Handler) HideAllMessages(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	if id == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	back := "/items/thread?id=" + url.QueryEscape(id) + threadEnd
	key := r.FormValue("key")
	at := h.now().UTC()
	runs := h.replyRuns(r.Context(), user.ID, id, at)
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		for i := range current {
			if current[i].ID != id {
				continue
			}
			if key == "" || worklist.Identity(current[i]) != key {
				return nil, nil // another GitHub item at this path now, or a form naming none
			}
			if threadReadOnly(current[i]) || current[i].ReplyPending(at, runs.Window(current[i], reviewStaleAfter)) {
				return nil, nil
			}
			if !current[i].HideAll(at, commentFlightWindow) {
				return nil, nil // nothing to hide or mark
			}
			return current[i : i+1], nil
		}
		return nil, nil
	})
	if err != nil {
		// "Try again" returns to the thread, which still offers Hide all.
		h.render(w, http.StatusInternalServerError, pageData{View: "error", User: user, RetryURL: back,
			Failure: "gofer couldn't hide this conversation. Nothing was hidden; try again."})
		return
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// HideItem handles POST /items/hide. It hides one whole item ("hidden", default
// true) or brings it back ("hidden=false"). Hiding is permanent until the owner
// unhides: the item drops off the ranked radar into its hidden section, keeps its
// GitHub fields and thread, loses its signals and score (worklist.HideItem), and is
// skipped by every bulk action, by enrichment, ranking and research, and by Discuss.
// Unhiding brings it back as an empty item (worklist.UnhideItem) and asks for a
// refresh, which fills it in (FollowUpRefresher: while a run is already in flight,
// one more follows it). Hiding a hidden item, or unhiding a visible one, changes
// nothing. It redirects to the radar, or back to the item's thread when the form
// says so ("back=thread"); on the radar it names the form's place token
// (radarReturn), and static/keepplace.js puts the page back where the user was. A failed write renders an error rather than redirecting
// as if it had worked. SameSite=Lax cookies give baseline CSRF protection.
func (h *Handler) HideItem(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	hidden := r.FormValue("hidden") != "false"
	back := radarReturn(r.FormValue("place"))
	if r.FormValue("back") == "thread" && id != "" {
		back = "/items/thread?id=" + url.QueryEscape(id) + threadEnd
	}
	if id == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	at := h.now().UTC()
	unhidden := false
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		unhidden = false
		for i := range current {
			if current[i].ID != id {
				continue
			}
			// Already in the asked-for state changes nothing: a repeated Hide (a stale
			// tab, a double submit) keeps the original hide time.
			if hidden {
				if !worklist.HideItem(&current[i], at) {
					return nil, nil
				}
			} else if unhidden = worklist.UnhideItem(&current[i]); !unhidden {
				return nil, nil
			}
			return current[i : i+1], nil
		}
		return nil, nil // item gone
	})
	if err != nil {
		verb := "hide"
		if !hidden {
			verb = "unhide"
		}
		// "Try again" returns to the page the action came from, which still offers it.
		h.render(w, http.StatusInternalServerError, pageData{View: "error", User: user, RetryURL: back,
			Failure: "gofer couldn't " + verb + " that item. Nothing was changed; try again."})
		return
	}
	if unhidden {
		// The item is back with no signals or score; a refresh fills it in, the next
		// one if a run is already in flight.
		if f, ok := h.pipeline.(FollowUpRefresher); ok {
			_ = f.RefreshFollowUp(r.Context(), user.ID)
		} else {
			_ = h.pipeline.Refresh(r.Context(), user.ID)
		}
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// radarReturn is where Hide and Unhide on the radar redirect, and the error page's
// "Try again" link after a failed write: the radar, naming the place token the
// page's keepplace.js put on the form ("place"), so the script restores the page's
// place only on the load this submission leads to, never on a later visit after the
// post was stopped. A token that is not 1 to 32 letters and digits is dropped.
func radarReturn(place string) string {
	if place == "" || len(place) > 32 {
		return "/"
	}
	for _, c := range place {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return "/"
		}
	}
	return "/?place=" + place
}

// reviewPrompt is the review request (KindReviewRequest) that "Review all PRs" and
// the thread's "Review this pull request" post. Nothing matches on this text, so it
// may change; "Retry the earlier review" posts nothing new, so a retried request
// keeps the text it was saved with. The converse runtime supplies the PR's
// description, changed file paths, head commit and GitHub discussion as source
// context; the model reads the code with its tools. Its criteria are shared with
// "Review the current revision" and the 2nd opinion (worklist.ReviewCriteria).
const reviewPrompt = "Can you review this PR? " + worklist.ReviewCriteria

// independentReviewPrompt is the message posted by the "Get 2nd Opinion" action to the
// alternative model (worklist.IndependentReviewPrompt).
const independentReviewPrompt = worklist.IndependentReviewPrompt

// reviewStaleAfter is how long a pending user turn (a review awaiting its reply) is
// treated as plausibly in-flight. Past it, the converse run has almost certainly
// finished or failed (a rate-limited converse dies fast), so the thread stops
// spinning and offers Retry (ThreadRetry), and "Review all PRs" re-dispatches the
// item — making the button self-healing. Both retry the turn under its existing key.
// It is a heuristic for a run gofer knows nothing about: a turn a run is still
// answering waits whatever its age, up to the run's deadline, since a slow model can
// take longer than this. An item's own pages (the thread and its forms) ask the
// backend about the runs that can change what they show (replyRuns); the radar's
// counts and bulk actions judge every item by what gofer already knows of the
// owner's runs (liveRuns), so a review still running is never dispatched again
// under a new turn. A run gofer has no record of (after a restart) is left to this
// window, and a retry then shares the run in flight (ingest.ErrRunShared) or the
// store keeps the first answer and drops any other (worklist.AppendReply).
const reviewStaleAfter = 5 * time.Minute

// TurnProber optionally reports the owner's github-converse runs still answering a
// turn (ingest.Ingestor): LocalRunningTurns from what gofer already knows, and
// RunningTurns asking the backend about each run probe accepts (the others as
// LocalRunningTurns reports them). A Pipeline without it leaves every pending turn
// to reviewStaleAfter.
type TurnProber interface {
	LocalRunningTurns(ownerID string) []worklist.TurnRef
	RunningTurns(ctx context.Context, ownerID string, probe func(worklist.TurnRef) bool) []worklist.TurnRef
}

// liveRuns is the owner's runs still answering a turn as gofer already knows them,
// with no backend call: the radar renders its counts and the bulk actions choose
// their items from it, so the two agree. Read it before the store.
func (h *Handler) liveRuns(ownerID string) worklist.LiveRuns {
	if p, ok := h.pipeline.(TurnProber); ok {
		return worklist.NewLiveRuns(p.LocalRunningTurns(ownerID))
	}
	return worklist.LiveRuns{}
}

// replyRuns is the owner's runs still answering a turn, as an item's own page or
// form reads them: from what gofer already knows (liveRuns), except that it reads
// the item first and asks the backend (within statusTimeout) about the runs whose
// answer can change that item's pending state at now (WorkItem.RunAwaited: a run
// answering a turn age alone does not decide). A younger turn is pending whatever
// its run does, so most renders make no backend call; if the item cannot be read,
// nothing is asked and gofer's own records stand, which count any run not seen to
// end. The caller judges the item it reads from the store AFTER this, at the same
// now (LiveRuns.Window): a run seen running here that ends before that read has its
// answer in it, and no turn crosses reviewStaleAfter between the two.
func (h *Handler) replyRuns(ctx context.Context, ownerID, itemID string, now time.Time) worklist.LiveRuns {
	p, ok := h.pipeline.(TurnProber)
	if !ok {
		return worklist.LiveRuns{}
	}
	probe := func(worklist.TurnRef) bool { return false }
	if it, found, err := h.store.Get(ctx, ownerID, itemID); err == nil && found {
		probe = it.RunAwaited(now, reviewStaleAfter)
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	return worklist.NewLiveRuns(p.RunningTurns(ctx, ownerID, probe))
}

// undoRetryTimeout bounds putting back a refused retry's turn (ThreadRetry), which
// runs detached from the request so a browser that went away cannot stop it.
const undoRetryTimeout = 10 * time.Second

// pollSecs and idlePollSecs are how often the worklist asks whether a GitHub refresh
// has ended (RefreshStatus): often while one runs, so its result lands quickly, and
// rarely while none does, so an open tab still notices a scheduled pass.
const (
	pollSecs     = 3
	idlePollSecs = 30
)

// ReviewAllPRs handles POST /items/review-all. For every pull request the submitting
// page showed (on the radar, in its projects, labels and authors: forms "scope", "labels" and "authors"), it appends the review prompt to the item's thread and, in one
// concurrent batch, schedules an assistant review turn for each — then redirects
// back to the radar (Post/Redirect/Get). A PR already awaiting a reply is skipped,
// so a double submit does not stack duplicate reviews.
func (h *Handler) ReviewAllPRs(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || !h.convEnabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	at := h.now().UTC()
	var (
		refs    []worklist.TurnRef
		retries []worklist.RetryStamp // turns retried, not added: a shared run reverts them
	)
	scope, ok := formScope(r)
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	// Before the store: a review still running past reviewStaleAfter is neither
	// retried nor asked again under a new turn (liveRuns), as the radar counted it.
	runs := h.liveRuns(user.ID)
	// Choose and stamp the PRs in one atomic update, against the threads as stored.
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		var changed []worklist.WorkItem
		refs, retries = refs[:0], retries[:0]
		for _, it := range current {
			win := runs.Window(it, reviewStaleAfter)
			if !scope.includes(it) || !it.NeedsReview(at, win) {
				// Outside the page's projects, labels and authors, or not a first review this batch
				// may dispatch (WorkItem.NeedsReview, the same check the radar's count
				// uses): off the radar or waiting on someone else, already reviewed, a
				// reply plausibly in flight, or a 2nd opinion the thread retries blind.
				continue
			}
			// If the last request's run has finished or failed, retry it — reusing the
			// prompt (refresh its timestamp) rather than stacking a second one. This is
			// what makes the button self-healing after a rate-limited batch.
			ref := worklist.TurnRef{Item: it.ID}
			if stamp, retry := it.RetryStalled(at, win); retry {
				ref.Turn, ref.Attempt = stamp.Key, stamp.Attempt
				retries = append(retries, stamp)
			} else {
				msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Content: reviewPrompt, Kind: worklist.KindReviewRequest, At: at}
				it.Thread = append(it.Thread, msg)
				ref.Turn = msg.ID
			}
			changed = append(changed, it)
			refs = append(refs, ref)
		}
		return changed, nil
	})
	if err == nil && len(refs) > 0 {
		// Every prompt is persisted first, so each spawned converse runtime reads its
		// request from the stored thread; then launch the runs concurrently with the
		// model picked from the button's dropdown (an empty choice uses the default).
		opt, _ := h.resolveOption(strings.TrimSpace(r.FormValue("choice")))
		err := h.pipeline.ReviewAll(r.Context(), user.ID, refs, opt.Endpoint, opt.Model)
		h.revertShared(r.Context(), user.ID, err, retries)
		h.markRefused(r.Context(), user.ID, ingest.RefusedRuns(err))
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// revertShared puts back the earlier attempt on each retried turn (stamps) whose
// dispatch shared a run already in flight instead of starting one (ingest.SharedRuns
// of err): that run was dispatched as the earlier attempt, so only its notice can end
// the wait (worklist.RevertAttempt). It runs detached from the request, under
// undoRetryTimeout; a failure only logs, and the turn then waits out reviewStaleAfter.
func (h *Handler) revertShared(ctx context.Context, ownerID string, err error, stamps []worklist.RetryStamp) {
	shared := map[worklist.TurnRef]bool{}
	for _, ref := range ingest.SharedRuns(err) {
		shared[worklist.TurnRef{Item: ref.Item, Turn: ref.Turn}] = true
	}
	if len(shared) == 0 || len(stamps) == 0 {
		return
	}
	byItem := map[string]worklist.RetryStamp{}
	for _, s := range stamps {
		byItem[s.Item] = s
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoRetryTimeout)
	defer cancel()
	uerr := h.store.Update(ctx, ownerID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		var changed []worklist.WorkItem
		for _, it := range current {
			s, ok := byItem[it.ID]
			if ok && shared[worklist.TurnRef{Item: it.ID, Turn: s.Key}] && it.RevertAttempt(s) {
				changed = append(changed, it)
			}
		}
		return changed, nil
	})
	if uerr != nil {
		slog.WarnContext(ctx, "retry shared a run in flight, and restoring its attempt failed", "user", ownerID, "err", uerr)
	}
}

// SecondOpinion handles POST /items/second-opinion — the "Get 2nd Opinion" action. It
// appends an independent-review prompt to the item's thread and dispatches a blind
// review by the selected model, which must differ from the item's first reviewer
// (panelChoices); once reviews to compare have landed, in either order, the agent
// plane chains a consensus synthesis by the default model onto the same thread
// (worklist.ChainSynthesis). It then
// redirects to the item's thread (Post/Redirect/Get) where the replies appear
// attributed to their models. While a reply on the item is still pending it adds
// nothing (a double submit, or a page that predates the pending turn), as the thread
// view offers no panel then. SameSite=Lax cookies give baseline CSRF protection.
func (h *Handler) SecondOpinion(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || !h.secondOpinionEnabled() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	id := r.FormValue("id")
	if id == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	choice := strings.TrimSpace(r.FormValue("choice"))
	// Append the independent-review prompt first (atomically), so the spawned converse
	// runtime reads it from the stored thread; then dispatch the blind review by the
	// chosen model. The model is resolved against the item as stored, in the same
	// update, so it always differs from the first reviewer even if a review landed
	// since the page rendered (panelChoices). The consensus synthesis is chained by the
	// agent plane once there are reviews to compare.
	at := h.now().UTC()
	runs := h.replyRuns(r.Context(), user.ID, id, at)
	msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Content: independentReviewPrompt, Kind: worklist.KindReviewRequest, At: at}
	var opt ModelOption
	ready := func(it worklist.WorkItem) bool {
		if it.ReplyPending(at, runs.Window(it, reviewStaleAfter)) {
			return false
		}
		choices := h.panelChoices(it)
		if len(choices) == 0 {
			return false // no model other than the first reviewer's
		}
		opt = pickOption(choices, choice)
		return true
	}
	if h.appendTurnIf(r.Context(), user.ID, id, msg, ready) {
		ref := worklist.TurnRef{Item: id, Turn: msg.ID}
		if err := h.pipeline.SecondOpinion(r.Context(), user.ID, ref, opt.Endpoint, opt.Model); errors.Is(err, ingest.ErrNotAccepted) {
			h.markRefused(r.Context(), user.ID, []worklist.TurnRef{ref})
		}
	}
	http.Redirect(w, r, "/items/thread?id="+url.QueryEscape(id)+threadEnd, http.StatusSeeOther)
}

// SecondOpinionAllPRs handles POST /items/second-opinion-all. For every pull request
// the submitting page showed (on the radar, in its projects, labels and authors: forms "scope", "labels" and "authors") reviewed once but without a consensus synthesis yet, it appends an independent-review
// prompt and runs the review panel (blind review + chained synthesis) by a model that
// differs from that PR's first review, then redirects back to the radar (Post/Redirect/
// Get). When the eligible PRs' first reviews are homogeneous the user picks the model
// (form "choice"); when they are heterogeneous a different model is auto-picked per PR.
// It requires an alternative model to be configured.
func (h *Handler) SecondOpinionAllPRs(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || !h.secondOpinionEnabled() {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	scope, ok := formScope(r)
	if !ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	now := h.now().UTC()
	choice := strings.TrimSpace(r.FormValue("choice"))
	type dispatch struct {
		ref worklist.TurnRef
		opt ModelOption
	}
	var (
		plan  []dispatch
		batch bool // every PR gets the same model: dispatch them as one batch
	)
	// Before the store: a 2nd opinion still running past reviewStaleAfter is not asked
	// again under a new turn (liveRuns), which no gate could share with it.
	runs := h.liveRuns(user.ID)
	// Decide which PRs are eligible AND which model reviews each one against the same
	// snapshot, in one atomic update, so a PR whose first review lands meanwhile
	// cannot be swept into a batch whose model was chosen without it.
	err := h.store.Update(r.Context(), user.ID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		plan = plan[:0]
		var eligible []worklist.WorkItem
		firstModels := map[string]struct{}{}
		for _, it := range current {
			if scope.includes(it) && it.NeedsSecondOpinion(now, runs.Window(it, reviewStaleAfter)) {
				eligible = append(eligible, it)
				firstModels[it.FirstReviewModel()] = struct{}{}
			}
		}
		if len(eligible) == 0 {
			return nil, nil
		}
		// Homogeneous first reviews -> the user's pick from the menu (resolved to a model
		// that differs from the shared first-review model); heterogeneous -> a different
		// model auto-picked per PR.
		heterogeneous := len(firstModels) > 1
		var menuOpt ModelOption
		if !heterogeneous {
			var ok bool
			if menuOpt, ok = h.resolveSecondOpinionChoice(choice, firstModels); !ok {
				return nil, nil // no different model exists: a degenerate setup
			}
		}
		batch = !heterogeneous
		var stamped []worklist.WorkItem
		for _, it := range eligible {
			opt := menuOpt
			if heterogeneous {
				var ok bool
				if opt, ok = h.pickDifferentModel(it.FirstReviewModel()); !ok {
					continue // never stamp a prompt no run will answer
				}
			}
			msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleUser, Content: independentReviewPrompt, Kind: worklist.KindReviewRequest, At: now}
			it.Thread = append(it.Thread, msg)
			stamped = append(stamped, it)
			plan = append(plan, dispatch{ref: worklist.TurnRef{Item: it.ID, Turn: msg.ID}, opt: opt})
		}
		return stamped, nil
	})
	if err != nil || len(plan) == 0 {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}

	// Dispatch outside the update, each prompt already persisted for its run to read.
	if batch {
		refs := make([]worklist.TurnRef, len(plan))
		for i, d := range plan {
			refs[i] = d.ref
		}
		err := h.pipeline.SecondOpinionAll(r.Context(), user.ID, refs, plan[0].opt.Endpoint, plan[0].opt.Model)
		h.markRefused(r.Context(), user.ID, ingest.RefusedRuns(err))
	} else {
		for _, d := range plan {
			if err := h.pipeline.SecondOpinion(r.Context(), user.ID, d.ref, d.opt.Endpoint, d.opt.Model); errors.Is(err, ingest.ErrNotAccepted) {
				h.markRefused(r.Context(), user.ID, []worklist.TurnRef{d.ref})
			}
		}
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// appendTurn appends a new user turn to ownerID's item id in one atomic update,
// reporting whether it did. A hidden item takes no new turn: the owner unhides it to
// discuss it.
func (h *Handler) appendTurn(ctx context.Context, ownerID, id string, msg worklist.Message) bool {
	return h.appendTurnIf(ctx, ownerID, id, msg, nil)
}

// threadReadOnly reports whether it's thread takes no new turn, retry or turn hiding:
// a hidden item's, until the owner unhides it, and an archive's
// (worklist.IsArchivedID), always: an archive's path is another item's now, so no
// run reads it (worklist.ReadItem) and nothing sent there could be answered.
func threadReadOnly(it worklist.WorkItem) bool {
	return it.IsHidden() || worklist.IsArchivedID(it.ID)
}

// appendTurnIf is appendTurn, appending only if ok (when set) accepts the item as
// stored, inside the same update. ok sees the stored item before the read-only check,
// so it learns what is at the ID even when nothing may be added (ThreadPost tells a
// replacement item, hidden or not, from the one its message was written about).
func (h *Handler) appendTurnIf(ctx context.Context, ownerID, id string, msg worklist.Message, ok func(worklist.WorkItem) bool) bool {
	found := false
	err := h.store.Update(ctx, ownerID, func(current []worklist.WorkItem) ([]worklist.WorkItem, error) {
		found = false
		for i := range current {
			if current[i].ID == id {
				if (ok != nil && !ok(current[i])) || threadReadOnly(current[i]) {
					return nil, nil
				}
				current[i].Thread = append(current[i].Thread, msg)
				found = true
				return current[i : i+1], nil
			}
		}
		return nil, nil
	})
	return err == nil && found
}

func (h *Handler) view(r *http.Request) (pageData, int) {
	user := h.sessions.CurrentUser(r)
	if user == nil {
		return pageData{View: "signin", Providers: h.providers.Providers()}, http.StatusOK
	}
	data, status := h.signedInView(r, user)
	data.SignInRequired = h.signInRequired(r, user)
	return data, status
}

// swapHeader marks a request as a page's background read (static/reload.js: the radar
// and the Discuss thread), which morphs the new render into the page on screen: not a
// visit. A render must not consume, for such a read, anything only a visit should take
// (a comment kept through reconnecting), nor take it as shown (a thread's read
// receipt).
const swapHeader = "X-Gofer-Swap"

// swapRead reports whether r is a page's background read.
func swapRead(r *http.Request) bool { return r.Header.Get(swapHeader) != "" }

// ThreadRead handles POST /items/thread/read (form id, seen): the Discuss thread's
// read receipt for a reply its background swap put on screen (static/reload.js), whose
// read marked nothing (swapRead). seen is the key of the newest reply the page shows;
// MarkRead moves the cursor only forward and only to an agent turn the thread holds,
// so a stale or forged key changes nothing (204, as for a receipt that moved it).
// Same-origin only, URL-encoded only (the script sends nothing else). A store write
// that failed answers 503, so the page sends the receipt again: nothing else would,
// since the render that delivered the last reply also stopped the reply poll.
func (h *Handler) ThreadRead(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if user == nil || !sameOrigin(r) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); ct != "application/x-www-form-urlencoded" {
		w.WriteHeader(http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if id, seen := r.PostForm.Get("id"), r.PostForm.Get("seen"); id != "" && seen != "" {
		if err := worklist.MarkThreadRead(r.Context(), h.store, user.ID, id, seen); err != nil {
			slog.WarnContext(r.Context(), "thread read receipt not recorded", "user", user.ID, "item", id, "err", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// signedInView renders the views for a signed-in user.
func (h *Handler) signedInView(r *http.Request, user *session.User) (pageData, int) {
	// The refresh state is read BEFORE the items, from what gofer already knows (no
	// backend call): a run writes its results before it ends, so the read below holds
	// everything every run up to done wrote, and the page reloads when a later one
	// ends (RefreshStatus).
	rr := h.readRefresh(r, user)
	done, refreshing, watch := rr.done, rr.active, rr.watch
	// So are the owner's running reviews, likewise from local state: the bulk
	// actions' counts leave out an item a run is still reviewing, as the actions do.
	runs := h.liveRuns(user.ID)
	res, err := worklist.Resolve(r.Context(), h.store, h.pipeline, h.now(), user.ID, worklist.DefaultSort, true)
	if err != nil {
		// Try again keeps a bulk comment's results, and its comment and selection to
		// offer again, which the radar shows once the worklist reads.
		return pageData{View: "error", User: user, RetryURL: commentReturnURL(r)}, http.StatusBadGateway
	}
	switch res.Status {
	case worklist.StatusProcessing:
		return pageData{View: "processing", User: user, RefreshSecs: 3}, http.StatusOK
	case worklist.StatusFailed:
		// A session of another provider has no GitHub work, so no run is dispatched for
		// it (ingest.GitHubSubject) and retrying changes nothing: offer GitHub sign-in,
		// which replaces this session, or say an operator must enable it.
		if user.Provider != "github" {
			return pageData{View: "error", User: user, NotGitHubAccount: true, GitHubSignIn: h.githubSignIn()}, http.StatusOK
		}
		// A failed backfill is a stable, explained state: show the reason and do not
		// auto-refresh — the user retries (or an operator fixes the substrate) and reloads.
		return pageData{View: "error", User: user, Message: res.Message}, http.StatusOK
	default:
		now := h.now()
		// The project filter, then the label filter, then the author filter narrow what
		// is shown. The bulk actions' counts below, and the scope each bulk form posts
		// back (ProjectScope, LabelScope, AuthorScope), cover only the selected
		// projects, labels and authors the checklists name, so an action acts on what
		// this page shows. The label and author checklists offer every label and author
		// on the radar, in any project; their counts follow the filters before them.
		selected := savedSelection(r, user.ID)
		labelSel := savedLabels(r, user.ID)
		authorSel := savedAuthors(r, user.ID)
		listedAll := listedItems(res)
		inProjects := filterProjects(listedAll, selected)
		projects := projectOptions(listedAll, selected)
		labels := labelOptions(listedAll, inProjects, labelSel)
		authors := authorOptions(listedAll, filterLabels(inProjects, labelSel), authorSel)
		narrow := func(items []worklist.WorkItem) []worklist.WorkItem {
			return filterAuthors(filterLabels(filterProjects(items, selected), labelSel), authorSel)
		}
		shown := narrow(res.Items)
		shownWaiting := narrow(res.Waiting)
		shownHidden := narrow(res.Hidden)
		scope := viewScope{
			projects: shownSelection(selected, projects),
			labels:   shownLabelSelection(labelSel, labels),
			authors:  shownAuthorSelection(authorSel, authors),
		}
		selectedLabels := 0
		for _, l := range labels {
			if l.Selected {
				selectedLabels++
			}
		}
		selectedAuthors := 0
		for _, a := range authors {
			if a.Selected {
				selectedAuthors++
			}
		}
		selectedCount := 0
		for _, p := range projects {
			if p.Selected {
				selectedCount++
			}
		}
		var reviewCount, secondCount, resetCount int
		firstModels := map[string]struct{}{}
		for _, it := range shown {
			win := runs.Window(it, reviewStaleAfter)
			if it.NeedsReview(now, win) {
				reviewCount++
			}
			if it.NeedsSecondOpinion(now, win) {
				secondCount++
				firstModels[it.FirstReviewModel()] = struct{}{}
			}
			if hasConversation(it) {
				resetCount++
			}
		}
		// Waiting items are no review action's to take (Actionable), but Reset clears
		// their threads too.
		for _, it := range shownWaiting {
			if hasConversation(it) {
				resetCount++
			}
		}
		// The radar ranks only items on it, but Reset clears every stored thread in the
		// selected projects, labels and authors the checklists name, hidden and closed items'
		// included, from Resolve's same read (res.OffRadar).
		for _, it := range res.OffRadar {
			if scope.includes(it) && hasConversation(it) {
				resetCount++
			}
		}
		data := pageData{
			View: "worklist", User: user, Items: shown, Waiting: shownWaiting, HiddenItems: shownHidden, ConvEnabled: h.convEnabled,
			ReviewCount: reviewCount, SecondOpinionEnabled: h.secondOpinionEnabled(), SecondOpinionCount: secondCount,
			ResetCount: resetCount,
			Projects:   projects, ProjectsOffered: offeredProjects(projects), ProjectsFiltered: selected != nil, SelectedProjects: selectedCount, TotalItems: len(res.Items),
			Labels: labels, LabelsFiltered: labelSel != nil, SelectedLabels: selectedLabels, LabelsOffered: offeredLabels(labels),
			Authors: authors, AuthorsFiltered: authorSel != nil, SelectedAuthors: selectedAuthors, AuthorsOffered: offeredAuthors(authors),
			Filtered: selected != nil || labelSel != nil || authorSel != nil,
		}
		if data.AddWorkEnabled = h.addWorkEnabled(user.Provider); data.AddWorkEnabled {
			data.AddWorkNotice, data.AddWorkFailed, data.AddWorkRef = addWorkNotice(r.URL.Query())
			addedPin(&data, r.URL.Query(), res, func(it worklist.WorkItem) bool { return len(narrow([]worklist.WorkItem{it})) == 1 })
		}
		// The checklist draws every label on the radar in its color, so the stylesheet
		// covers every listed item, not only the shown ones.
		data.RefIndex = refIndex(res.Items, res.Waiting, res.Hidden, res.OffRadar)
		parents := slices.Concat(shown, shownWaiting)
		if data.AddedPinUnscoped {
			// Pinned whatever the filters select, so its read-only references are shown too.
			parents = append(parents, *data.AddedPin)
		}
		data.LabelCSS = labelStylesheet(slices.Concat(listedAll, refContext(data.RefIndex, parents)))
		data.CommentEnabled, data.CommentConnected = h.commentState(r.Context(), user)
		if data.CommentEnabled {
			data.CommentNotice = commentNotices[r.URL.Query().Get("commenting")]
			if data.CommentConnected {
				data.CommentKey = h.newCommentKey(user.ID, h.now())
				_, data.CommentApprove = h.approver()
			}
			data.Comment = h.commentOutcome(r, user, "")
			if data.CommentConnected && data.Comment == nil && !swapRead(r) {
				// An unsent comment kept through reconnecting comes back once, to post
				// with an explicit Post. A page showing an outcome leaves it kept, and so
				// does the radar's own background read (swapRead), whose page keeps the
				// composer it has: only a visit takes it.
				if view, key, ok := h.restoreDraft(user.ID, h.now()); ok {
					data.Comment, data.CommentKey = view, key
				}
			}
			if data.Comment.Retry() && !swapRead(r) {
				// Nothing went to GitHub: offer the same comment and selection again. A
				// row is checked again only while it names the destination it was
				// checked for, and, for Approve PR, the revision it showed. Only on a
				// visit: on the radar's background read the page's own checked rows are
				// the only recipients, so a swap never checks a row the user did not.
				data.CommentChecked, data.CommentUnchecked = refillRows(data.Comment, res.Items, res.Waiting)
			}
			if d, ok := h.commenter.(commentDetailer); ok {
				det := d.Details(r.Context(), user.ID)
				data.CommentTokensAllowed, data.CommentToken, data.CommentTokenExpires = det.TokensAllowed, det.Token, det.Expires
				data.CommentTokenExpired, data.CommentTokenDisabled = det.TokenExpired, det.TokenDisabled
				data.CommentCleanupPending, data.CommentOtherClient = det.CleanupPending, det.OtherClient
			}
		}
		if scope.projects != nil {
			data.ProjectScope = encodeSelection(scope.projects)
		}
		if scope.labels != nil {
			data.LabelScope = encodeLabels(scope.labels)
		}
		if scope.authors != nil {
			data.AuthorScope = encodeAuthors(scope.authors)
		}
		if r.URL.Query().Get("projects") == projectsTooMany {
			data.ProjectsError = "Too many projects selected to save. Choose fewer, or Select all; your previous filter is unchanged."
		}
		if r.URL.Query().Get("labels") == projectsTooMany {
			data.LabelsError = "Too many labels selected to save. Choose fewer, or Select all; your previous filter is unchanged."
		}
		if r.URL.Query().Get("authors") == projectsTooMany {
			data.AuthorsError = "Too many authors selected to save. Choose fewer, or Select all; your previous filter is unchanged."
		}
		// "Review all PRs" offers every model when more than one is configured; a
		// single-model setup keeps the plain button.
		if h.convEnabled && len(h.options) > 1 {
			data.ReviewModelOptions = h.options
		}
		if data.SecondOpinionEnabled && secondCount > 0 {
			data.SecondOpinionMode, data.SecondOpinionMenuOptions = h.secondOpinionMenu(firstModels)
		}
		data.ItemRefresh, data.RefreshingItems = rr.itemRefresh, rr.items
		rr.setHistory(&data)
		// The work session box covers the rows shown with no title search; session.js
		// reads it again for the search the page applies (SessionPanel).
		if data.SessionPanel = h.newSessionPanel(r.Context(), user, scope, "", sessionItems(res, scope, ""), nil, false); data.SessionPanel != nil {
			data.SessionPanel.Links = sessionLinks(res)
			data.SessionsLink = true
		}
		if watch {
			data.WatchRefresh, data.RefreshDone, data.Refreshing = true, done, refreshing
			data.PollSecs, data.IdlePollSecs = pollSecs, idlePollSecs
			q := r.URL.Query()
			q.Set(refreshCheck, "1")
			data.FallbackURL = "/?" + q.Encode()
		}
		return data, http.StatusOK
	}
}

// commentNotices are the radar's words for the commenting query parameter, set by
// the redirects that end a connect, disconnect or refused bulk comment.
var commentNotices = map[string]string{
	"connect":            "Connect GitHub for commenting first; gofer posts only with that separate grant.",
	"token":              "Commenting is connected with your personal access token. gofer uses it only for the comments and reviews you confirm, and it stops working when the token expires.",
	"token-unrevoked":    "Commenting is connected with your personal access token. gofer finished deleting your earlier commenting grant first, but GitHub did not confirm it was revoked, and gofer no longer holds it to revoke later: revoke gofer's commenting app in GitHub's settings (Settings, Applications, Authorized OAuth Apps).",
	"token-replaced":     "Commenting is connected with your new personal access token, and gofer deleted its copy of the previous one. gofer cannot revoke a token: if the previous one is not the token you just connected, delete it in GitHub's settings.",
	"token-unknown":      "Commenting is connected with your personal access token. gofer finished deleting what it held for commenting before, but could not tell whether that was an OAuth grant or a token, and GitHub did not confirm it was revoked: check both Authorized OAuth Apps and your personal access tokens in GitHub's settings, keeping the token you just connected.",
	"token-deleted":      "Commenting is disconnected, and gofer deleted its copy of your token. gofer cannot revoke a personal access token: delete it in GitHub's settings (Settings, Developer settings, Personal access tokens) if you no longer use it.",
	"revoked-pending":    "Commenting is disconnected, and GitHub confirmed gofer's access is revoked, but gofer could not finish deleting its stored copy yet. It no longer uses it, and it will retry.",
	"disconnect-pending": "Commenting is disconnected and gofer no longer uses it, but gofer could not finish deleting its stored copy yet; it will retry. To be sure, revoke gofer in GitHub's settings (Authorized OAuth Apps), and delete your personal access token there if you connected with one.",
	"unconfirmed-any":    "Commenting is disconnected in gofer, but gofer could not tell what GitHub still holds. Check both Authorized OAuth Apps and your personal access tokens in GitHub's settings.",
	"unconfirmed":        "Commenting is disconnected in gofer, but GitHub did not confirm the grant was revoked. Revoke it in GitHub's settings (Settings, Applications, Authorized OAuth Apps) to be sure.",
	"error":              "gofer could not disconnect commenting right now. Try again in a moment.",
}

// refreshCheck is the query parameter of the no-script fallback's reload: that render
// asks the backend whether the refresh ended (within statusTimeout) instead of using
// only local state, so the fallback stops once the run has ended.
const refreshCheck = "refresh"

// refreshRefused is the query parameter of the page an item refresh returns to when
// the backend refused it (ingest.ErrNotAccepted): the page says nothing started.
const refreshRefused = "refresh_refused"

// statusTimeout bounds RefreshStatus's read of the run's status from the backend. A
// read that does not finish in time counts as still in flight, so the page polls
// again rather than waiting on it.
const statusTimeout = 5 * time.Second

// RefreshStatus handles GET /items/refresh-status, which the worklist polls
// (reload.js). The query carries the refresh version the page was rendered with
// (done). It answers {"active", "reload"}: active says whether a refresh is in flight
// now (the page polls often while it is, and says so), and reload is true once a
// refresh has ended since the render — the version moved — even while the next one
// runs, so the page reloads exactly when a fresh read holds results it does not show.
// A version that went backwards (an in-memory web tier restarted) also reloads.
// Without a session it answers 401 with reload true, so the page reloads to sign in.
func (h *Handler) RefreshStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	user := h.sessions.CurrentUser(r)
	if user == nil {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"active":false,"reload":true}`)
		return
	}
	var resp struct {
		Active bool `json:"active"`
		Reload bool `json:"reload"`
		// Items names the items an in-flight item refresh covers, whose buttons spin
		// (ItemRefresher.LocalItemRefresh): the run owed after a post may be reserved
		// only after the page rendered, so each poll says, not the render alone.
		Items []string `json:"items"`
		// Settling says the last refresh times may still change with no refresh in
		// flight (RefreshHistory.LastRefreshSettling): a watcher that stops when idle
		// (data-stop-idle) keeps polling until it is false.
		Settling bool `json:"settling,omitempty"`
	}
	resp.Items = []string{}
	if p, ok := h.pipeline.(RefreshProber); ok {
		ctx, cancel := context.WithTimeout(r.Context(), statusTimeout)
		done, active, _ := p.RefreshState(ctx, user.ID)
		cancel()
		pageDone, perr := strconv.ParseUint(r.URL.Query().Get("done"), 10, 64)
		resp.Active = active
		resp.Reload = perr != nil || done != pageDone
		// The last refresh times can change while the version does not: a success
		// learned only after the run's deadline had counted it ended (RefreshState's
		// final lookup). A page that rendered them sends their name (historyRev); one
		// that sends none (rendered before it was named) is not reloaded for it.
		if rh, ok := h.pipeline.(RefreshHistory); ok {
			resp.Settling = rh.LastRefreshSettling(user.ID) // before the times, as a render reads them
			if r.URL.Query().Has("history") && historyRev(rh.LastRefresh(user.ID)) != r.URL.Query().Get("history") {
				resp.Reload = true
			}
		}
		if ir, ok := h.pipeline.(ItemRefresher); ok && active {
			if items := ir.LocalItemRefresh(user.ID); items != nil {
				resp.Items = items
			}
		}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// render writes the page, returning the template's error, which includes a failed
// write to the client.
func (h *Handler) render(w http.ResponseWriter, status int, data pageData) error {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	return h.tmpl.ExecuteTemplate(w, "page.html", data)
}

var funcs = template.FuncMap{
	"title":                  titleProvider,
	"priorityClass":          priorityClass,
	"stateIcon":              stateIcon,
	"ghLabels":               ghLabels,
	"ciSummary":              ciSummary,
	"reviewBadge":            reviewBadge,
	"pctBucket":              pctBucket,
	"axis2":                  axis2,
	"turnMarkdown":           turnMarkdown,
	"turnText":               turnText,
	"sessionAgo":             sessionAgo,
	"memberToken":            worksession.Token,
	"worksessionSearchMax":   func() int { return worksession.MaxSearchBytes },
	"discussBadge":           discussBadge,
	"discussTitle":           discussTitle,
	"row":                    newItemRow,
	"pinnedRow":              pinnedRow,
	"itemAnchor":             itemAnchor,
	"copyAnchor":             copyAnchor,
	"syncIcon":               syncIcon,
	"refreshStamp":           refreshStamp,
	"threadRow":              threadRow,
	"hiddenRow":              hiddenRow,
	"selection":              selectionValue,
	"selectionOn":            selectionOn,
	"revision":               revision,
	"approvalWords":          comment.ApprovalWords,
	"waitingBadge":           waitingBadge,
	"waitingTitle":           waitingTitle,
	"isSecondOpinionRequest": isSecondOpinionRequest,
	"isSynthesisRequest":     isSynthesisRequest,
	"isDraftReviewRequest":   isDraftReviewRequest,
	"effortOffered":          effortOffered,
	"unhideTurn":             newUnhideTurn,
	"itemIdentity":           worklist.Identity,
	"commentPosting":         commentPosting,
	"postedTurn":             postedTurn,
	"commentInterrupted":     commentInterrupted,
	"approvalCommands":       func() string { return worklist.ApprovalCommands },
	"draftCommentMax":        func() int { return worklist.MaxDraftCommentBytes },
	"draftBodyMax":           func() int { return worklist.MaxDraftBodyBytes },
	"approvalIn":             func(body string) bool { return strings.HasSuffix(body, worklist.ApprovalCommands) },
	"submittedView": func(submitted, link, body, prURL string) submittedView {
		return submittedView{submitted, link, body, prURL}
	},
	"add1": func(i int) int { return i + 1 },
	"shortSHA": func(s string) string {
		if len(s) > 7 {
			return s[:7]
		}
		return s
	},
	"userHandle":   userHandle,
	"avatarURL":    avatarURL,
	"authorAvatar": authorAvatarURL,
	// helm is per handler (Handler.helm, over its roster); this stands in where the
	// templates are parsed without one.
	"helm": func(string) *helmView { return nil },
}

// AvatarOrigin serves GitHub avatars. It is the one third-party origin the page
// loads anything from, and the CSP's img-src names it (internal/server).
const AvatarOrigin = "https://avatars.githubusercontent.com"

// avatarURL is the signed-in user's GitHub avatar, as GitHub's own header shows it,
// or "" for another provider. It is derived from the numeric account id (the stable
// part of session.User.ID), not a profile-supplied URL, so a session stored before
// avatars were shown gets one too and only AvatarOrigin ever reaches the page.
func avatarURL(u *session.User) string {
	if u == nil || u.Provider != "github" {
		return ""
	}
	id, ok := strings.CutPrefix(u.ID, "github:")
	if !ok || id == "" {
		return ""
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return ""
		}
	}
	return AvatarOrigin + "/u/" + id + "?s=48&v=4"
}

// authorAvatarURL is the GitHub avatar of the item's author, or "" when none is
// recorded. It is built from the stored path only through AuthorAvatarPath, which
// admits nothing but an account or app id, so only AvatarOrigin reaches the page.
func authorAvatarURL(it worklist.WorkItem) string {
	p := it.GitHub.AuthorAvatarPath()
	if p == "" {
		return ""
	}
	return AvatarOrigin + "/" + p + "?s=40&v=4"
}

// hasConversation reports whether the item carries conversation state that Reset
// Conversations clears: a thread, or a read cursor.
func hasConversation(it worklist.WorkItem) bool {
	return len(it.Thread) > 0 || !it.ThreadReadAt.IsZero() || it.ThreadReadThrough != ""
}

// isSecondOpinionRequest reports whether a thread turn is the programmatic
// independent-review request the "2nd opinion" action posts. The UI renders it as a
// small system notice rather than a chat bubble, since the user never typed it.
func isSecondOpinionRequest(m worklist.Message) bool {
	return m.IsPanelReview()
}

// unhideTurn is what a hidden turn's Unhide control posts (the "unhideTurn"
// template): the item, the turn's key, and whether the thread is read-only, which
// offers no control.
type unhideTurn struct {
	ID, Key  string
	ReadOnly bool
}

func newUnhideTurn(it worklist.WorkItem, i int, readOnly bool) unhideTurn {
	return unhideTurn{ID: it.ID, Key: it.TurnKey(i), ReadOnly: readOnly}
}

// isSynthesisRequest reports whether a thread turn is the programmatic consensus
// prompt the review panel chains after the independent review. The UI hides it
// entirely — only its verdict reply is worth showing.
func isSynthesisRequest(m worklist.Message) bool {
	return m.Role == worklist.RoleUser && m.Kind == worklist.KindSynthesisRequest
}

// userHandle renders a person's @-handle for a system notice, preferring the provider
// login (e.g. GitHub) and falling back to the display name.
func userHandle(u *session.User) string {
	switch {
	case u == nil:
		return "Someone"
	case u.Login != "":
		return "@" + u.Login
	case u.Name != "":
		return u.Name
	default:
		return "Someone"
	}
}

// discussBadge returns the emoji cue shown before a "Discuss" link: 🤝 or 🎭 once a
// consensus synthesis has ruled the reviews in agreement or disagreement, ✨ when the
// item merely has an active thread, or "" when it has none.
func discussBadge(w worklist.WorkItem) string {
	if w.HasSecondOpinion() {
		switch w.ReviewVerdict() {
		case worklist.VerdictAgree:
			return "🤝"
		case worklist.VerdictDisagree:
			return "🎭"
		}
		return "✨"
	}
	if len(w.Thread) > 0 {
		return "✨"
	}
	return ""
}

// discussTitle is the hover text for a "Discuss" link: an unread cue takes precedence,
// then a consensus verdict; otherwise none.
func discussTitle(w worklist.WorkItem) string {
	if w.HasUnreadReply() {
		return "New assistant reply to read"
	}
	if w.HasSecondOpinion() {
		switch w.ReviewVerdict() {
		case worklist.VerdictAgree:
			return "The reviews agree"
		case worklist.VerdictDisagree:
			return "The reviews disagree"
		}
	}
	return ""
}

// pctBucket rounds an axis value (0..1) to the nearest 10% so the rank bar can use
// a static width class instead of an inline style (keeps CSP tight).
func pctBucket(f float64) int {
	b := int(math.Round(f*10)) * 10
	switch {
	case b < 0:
		return 0
	case b > 100:
		return 100
	default:
		return b
	}
}

func axis2(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) }

func priorityClass(p worklist.Priority) string {
	switch p {
	case worklist.PriorityHigh:
		return "Label--danger"
	case worklist.PriorityMedium:
		return "Label--attention"
	default:
		return "Label--secondary"
	}
}

func titleProvider(s string) string {
	switch s {
	case "github":
		return "GitHub"
	case "google":
		return "Google"
	case "microsoft":
		return "Microsoft"
	default:
		if s == "" {
			return s
		}
		return strings.ToUpper(s[:1]) + s[1:]
	}
}

// itemRow is what the radar's item templates render: one item, whether the
// Discuss action is offered, whether it can be selected for a bulk comment, and its
// refresh button, if offered. Thread marks the same row atop the item's Discuss
// page, which offers neither Discuss nor the checkbox, and whose Hide, Unhide and
// refresh return to the thread.
type itemRow struct {
	Item             worklist.WorkItem
	ConvEnabled      bool
	CommentConnected bool
	Checked          bool            // selected for a bulk comment (one that posted nothing, offered again)
	Refresh          *refreshControl // nil: no refresh button
	Thread           bool
	// Attached is the ID of the item whose references this row is shown with, ""
	// for an item's own row. ReadOnly marks an attached reference that is not on the
	// radar, shown from what enrich last read of it (refItem), with no controls.
	// NoHide leaves out Hide, on an attached row atop another item's thread.
	Attached string
	ReadOnly bool
	NoHide   bool
	// Pinned marks the row of the item Add Work just put on the radar (pinnedRow),
	// which the title search counts when it matches but never hides. Unscoped marks it when the page's filters
	// leave it out: it names no work session member (data-member).
	Pinned   bool
	Unscoped bool
	// refs is what the page knows of the owner's references (refView): the radar's
	// items, scored as the radar shows them, and the latest check of every address;
	// checked is the selection offered back.
	refs    *refView
	checked map[string]comment.Target
	refConv bool // Discuss is offered on the attachments of a thread's header row, which has none itself
	// refresh is the refresh button the radar gives a row of an item, for its
	// attached copies; nil atop a thread or with per-item refresh off.
	refresh func(worklist.WorkItem) *refreshControl
}

// Ranked reports whether the row shows gofer's judgment (priority, waiting badge,
// score): only an item on the radar has one. A retired item's thread stays
// reachable, and Rescore would still compute a score the radar never shows.
func (r itemRow) Ranked() bool { return r.Item.OnRadar() }

// Waiting reports whether the row belongs to the radar's Waiting on others section
// (as worklist.Resolve sorts it), which draws it muted, on the radar and its thread.
func (r itemRow) Waiting() bool {
	_, ok := r.Item.Waiting()
	return ok && r.Item.OnRadar()
}

// threadRow is the item's row as its Discuss page shows it, with the page's refresh
// button for it (ThreadRefresh). Its attachments are offered Discuss but no
// checkbox, which the thread's own comment form would not read, no Hide, and no
// refresh button.
func threadRow(page pageData) itemRow {
	return itemRow{Item: page.Item, Thread: true, Refresh: page.ThreadRefresh(), refs: page.RefIndex, refConv: page.ConvEnabled}
}

// pinnedRow is the row of the item Add Work just put on the radar, pinned above the
// ranked list (AddedPin). When the page's filters leave it out it is shown anyway,
// but no bulk action takes it: no comment checkbox, and no work session counts it.
//
// Its refresh buttons, its own and its attached copies', post back the add that
// pinned it (refreshControl.Pin), so the radar they return to pins it again. The
// title search never hides it (Pinned): it is the add's confirmation.
func pinnedRow(page pageData) itemRow {
	row := newItemRow(*page.AddedPin, page)
	row.Pinned = true
	if page.AddedPinUnscoped {
		row.CommentConnected, row.Checked, row.Unscoped = false, false, true
	}
	if refresh := row.refresh; refresh != nil {
		row.refresh = func(o worklist.WorkItem) *refreshControl {
			c := refresh(o)
			if c != nil {
				c.Pin = page.AddedPinQuery
			}
			return c
		}
		row.Refresh = row.refresh(row.Item)
	}
	return row
}

// hiddenRow is a row of the radar's hidden section.
func hiddenRow(it worklist.WorkItem) itemRow { return itemRow{Item: it} }

// newItemRow builds the row of it on the worklist page; its attached copies of items
// on the radar get the same controls (refresh).
func newItemRow(it worklist.WorkItem, page pageData) itemRow {
	pin, ok := page.CommentChecked[it.ID]
	row := itemRow{Item: it, ConvEnabled: page.ConvEnabled, CommentConnected: page.CommentConnected,
		Checked: ok && pin.Via == "" && pinMatches(pin, it), refs: page.RefIndex, checked: page.CommentChecked}
	if page.ItemRefresh {
		row.refresh = func(o worklist.WorkItem) *refreshControl {
			if !refreshable(o) {
				return nil
			}
			return page.newRefreshControl(o.ID, "")
		}
		row.Refresh = row.refresh(it)
	}
	return row
}

// ThreadRefresh is the thread page's refresh button for its item, or nil when it is
// not offered.
func (d pageData) ThreadRefresh() *refreshControl {
	if !d.ItemRefresh || !refreshable(d.Item) {
		return nil
	}
	return d.newRefreshControl(d.Item.ID, "thread")
}

// waitingBadge labels an item waiting on someone else: who, and for how long ("" for
// an item that is not waiting).
func waitingBadge(it worklist.WorkItem) string {
	w, ok := it.Waiting()
	if !ok {
		return ""
	}
	var who string
	switch {
	case w.NothingPending:
		who = "Nothing pending"
	case w.On != "":
		who = "Waiting on @" + w.On
	default:
		who = "Waiting on others"
	}
	return who + " · " + waitedFor(w.Since, time.Now())
}

// waitingTitle explains why an item is waiting, for the badge's tooltip.
func waitingTitle(it worklist.WorkItem) string {
	w, ok := it.Waiting()
	if !ok {
		return ""
	}
	since := w.Since.Format("Jan 2")
	lw := it.Signals.LastWord
	switch {
	case w.NothingPending:
		return "Your last word, on " + since + ", asks nothing of anyone"
	case lw != nil && lw.Decisive:
		return "You reviewed it on " + since + "; nobody has answered since"
	case lw != nil:
		return "You had the last word on " + since + "; nobody has answered since"
	default:
		return "A review on " + since + " left the next step to the author"
	}
}

// waitedFor is a short age: "today", "1d", "12d".
func waitedFor(since, now time.Time) string {
	d := int(now.Sub(since).Hours() / 24)
	if d < 1 {
		return "today"
	}
	return strconv.Itoa(d) + "d"
}

// githubSignIn is GitHub's sign-in link when GitHub sign-in is enabled, else empty.
func (h *Handler) githubSignIn() string {
	if h.providers == nil {
		return ""
	}
	for _, p := range h.providers.Providers() {
		if p == "github" {
			return "/auth/github/login"
		}
	}
	return ""
}
