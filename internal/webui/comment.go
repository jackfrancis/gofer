package webui

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackfrancis/gofer/internal/comment"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// This file is the bulk comment (ADR 0009): select items on the radar, write one
// comment, press Post, and gofer posts it to each item as the user, with the separate
// write grant, then shows the results on the radar. Posting happens here in the web
// tier; nothing is dispatched.

// Commenter posts comments and suggests mentions (comment.Service).
type Commenter interface {
	State(ctx context.Context, userID string) (enabled, connected bool)
	Post(ctx context.Context, userID string, targets []comment.Target, body string) ([]comment.Result, error)
	Mentions(ctx context.Context, userID string, repos []string) (comment.Mentions, error)
}

const (
	// maxCommentForm bounds a bulk comment form as sent: the comment percent-encoded
	// (up to three bytes per byte), up to MaxTargets selections (each its item,
	// repository and number, encoded twice: a query string inside a form field), and
	// the hidden fields. The decoded comment and target count are checked apart.
	maxCommentForm = 3*maxMessageBytes + comment.MaxTargets*maxSelectionBytes + 4<<10
	// maxSelectionBytes bounds one encoded selection: an ID and a repository of at
	// most about 150 bytes each, nine bytes apiece once encoded twice, plus the rest.
	maxSelectionBytes = 3 << 10
	// postTimeout bounds a whole batch. It runs detached from the browser request,
	// so a closed tab does not leave a batch half-reported.
	postTimeout = 5 * time.Minute
	// commentKeyTTL is how long a radar page's comment form can post: its key is
	// refused after that, and a used key is remembered at least that long, so a
	// resubmitted form never posts twice.
	commentKeyTTL = 12 * time.Hour
	// commentKeySkew is how far ahead of gofer's clock a key's issue time may be.
	commentKeySkew = time.Minute
	// resultTTL is the least time a batch's results are kept for the radar to show.
	resultTTL = time.Hour
	// maxRecords bounds the batches held. Only one that posted nothing is ever
	// dropped before its key expires; past the bound with none such, posting waits.
	// A batch retains at most a maxMessageBytes comment, MaxTargets selections
	// (maxPinIDBytes, maxPinRepoBytes) and results and skipped rows with bounded
	// display fields (receiptView), about 100 KiB at worst, all in their own
	// allocations (never the request's buffer), so the records stay near 50 MiB and
	// the drafts (maxDrafts, at most a comment and selections each) near 20 MiB.
	maxRecords = 500
	maxDrafts  = 500
	// maxPinIDBytes and maxPinRepoBytes bound a selection's item ID and repository
	// (a GitHub full name is at most 140 bytes); a longer one is unreadable.
	maxPinIDBytes   = 256
	maxPinRepoBytes = 256
	// mentionsTimeout bounds a suggestion request.
	mentionsTimeout = 15 * time.Second
	// maxMentionQuery bounds how many repositories one suggestion request may name.
	maxMentionQuery = comment.MaxTargets
)

// CommentApprover is a Commenter that also offers Approve PR (comment.Service, ADR
// 0012): post the comment, then approve each pull request it certainly posted on.
type CommentApprover interface {
	CanApprove() bool
	PostAndApprove(ctx context.Context, userID string, account int64, targets []comment.Target, body string) ([]comment.Result, error)
}

// approver returns the commenter's Approve PR side, if it has one.
func (h *Handler) approver() (CommentApprover, bool) {
	ap, ok := h.commenter.(CommentApprover)
	if !ok || !ap.CanApprove() {
		return nil, false
	}
	return ap, true
}

// commentDetailer is a Commenter that also reports the token side of commenting
// (comment.Service): whether the user may connect with a personal access token, and
// whether the connected grant is one (ADR 0011).
type commentDetailer interface {
	Details(ctx context.Context, userID string) comment.Details
}

// UseCommenter turns the bulk comment on.
func (h *Handler) UseCommenter(c Commenter) { h.commenter = c }

// commentView is a batch's outcome, shown on the radar.
type commentView struct {
	Body     string
	Selected []comment.Target // the rows the form checked (item, repo, number), re-checked when nothing was posted
	Total    int              // how many items the comment went to
	Skipped  []skippedTarget  // selected items it did not go to, and why
	Results  []comment.Result
	Posted   int    // how many were posted
	Unknown  int    // how many may or may not have been posted
	Repeat   bool   // the radar was reached by resubmitting a form already used
	Running  bool   // the batch is still posting
	Error    string // why nothing (more) was posted
	// Approve marks an Approve PR batch (ADR 0012): each comment that posted was to be
	// followed by an approval. Approved counts the pull requests approved, and
	// ApproveUnknown those that may or may not have been.
	Approve        bool
	Approved       int
	ApproveUnknown int
	// Thread is the item a thread page's comment went to ("" for the radar's): its
	// outcome shows on that thread only. Unrecorded marks a thread's comment that
	// reached GitHub (or may have) but could not be recorded in the conversation.
	// MarkerStuck marks a thread's comment that posted nothing whose pending turn
	// could not be removed: the thread still shows it as being posted.
	Thread      string
	Unrecorded  bool
	MarkerStuck bool
}

// Retry reports whether the batch is done and certainly put nothing on GitHub, with
// a comment to offer again: the radar then shows the comment box open with the same
// comment and selection, and the reason beside it.
func (v *commentView) Retry() bool {
	return v != nil && !v.Running && v.Posted == 0 && v.Unknown == 0 && v.Body != ""
}

type skippedTarget struct {
	Label  string
	Reason string
}

// commentRecord is one used comment form, held under the owner and the form's
// one-time key: a resubmit of the same form shows this batch's results and posts
// nothing more. A key gofer could not have issued in this process (from before a
// restart) or that expired is refused, never posted, so a used key never posts
// twice: it is remembered until it expires.
type commentRecord struct {
	created time.Time
	until   time.Time // when the record can be dropped: no sooner than its key expires
	batch   *batch
}

// batch is a used form's run: its results, once done is closed.
type batch struct {
	done chan struct{}
	view commentView // valid once done is closed
}

// finish records view as bt's outcome, bounded for keeping (receiptView).
func (bt *batch) finish(view commentView) {
	bt.view = receiptView(view)
	close(bt.done)
}

const (
	// maxReceiptTitle, maxReceiptRepo, maxReceiptText and maxReceiptURL bound the
	// display fields a receipt keeps from the stored items and GitHub's answers,
	// which nothing else bounds (a stored title can be any size). A longer text is
	// cut; a longer link is dropped, as is one that is not http(s).
	maxReceiptTitle = 200
	maxReceiptRepo  = 160
	maxReceiptText  = 300
	maxReceiptURL   = 256
)

// receiptView is v as a receipt keeps it: every display field bounded, and no item
// IDs but the selection's (already bounded). The outcome (Total, Posted, Unknown,
// and each result's status) is kept whole.
func receiptView(v commentView) commentView {
	v.Error = receiptText(v.Error, maxReceiptText)
	if v.Results != nil {
		results := make([]comment.Result, len(v.Results))
		for i, res := range v.Results {
			results[i] = comment.Result{
				Target: comment.Target{
					Repo: receiptText(res.Repo, maxReceiptRepo), Number: res.Number,
					Title: receiptText(res.Title, maxReceiptTitle), URL: receiptURL(res.URL),
				},
				Posted: res.Posted, Unknown: res.Unknown,
				CommentURL: receiptURL(res.CommentURL), Error: receiptText(res.Error, maxReceiptText),
				Approve: res.Approve, Approved: res.Approved, ApproveUnknown: res.ApproveUnknown,
				ReviewURL: receiptURL(res.ReviewURL), ApproveError: receiptText(res.ApproveError, maxReceiptText),
			}
		}
		v.Results = results
	}
	if v.Skipped != nil {
		skipped := make([]skippedTarget, len(v.Skipped))
		for i, sk := range v.Skipped {
			skipped[i] = skippedTarget{Label: receiptText(sk.Label, maxReceiptText), Reason: receiptText(sk.Reason, maxReceiptText)}
		}
		v.Skipped = skipped
	}
	return v
}

// receiptText is s cut to at most max bytes, on a character boundary, with an
// ellipsis, in its own allocation so it does not hold the longer original alive.
func receiptText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max - len("…")
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.Clone(s[:cut]) + "…"
}

// receiptURL is u if it is a short http(s) link, else "" (shown without a link).
func receiptURL(u string) string {
	if len(u) > maxReceiptURL || !(strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) {
		return ""
	}
	return u
}

// postedNothing reports whether bt is done and posted nothing, so dropping it early
// cannot let anything post twice.
func (bt *batch) postedNothing() bool {
	select {
	case <-bt.done:
		return bt.view.Posted == 0 && bt.view.Unknown == 0
	default:
		return false
	}
}

type batches struct {
	mu     sync.Mutex
	m      map[string]*commentRecord // by owner + "\x00" + key
	drafts map[string]draft          // by owner: an unsent comment kept through reconnecting
}

func recordKey(owner, key string) string { return owner + "\x00" + key }

// claim starts the batch for the owner's form key, or returns the batch already
// started under it (mine=false). ok is false when gofer is holding too many batches
// to take another without forgetting a used key.
func (b *batches) claim(owner, key string, until, now time.Time) (bt *batch, mine, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.m == nil {
		b.m = map[string]*commentRecord{}
	}
	k := recordKey(owner, key)
	for rk, rec := range b.m {
		if now.After(rec.until) {
			delete(b.m, rk)
		}
	}
	if rec := b.m[k]; rec != nil {
		return rec.batch, false, true
	}
	for len(b.m) >= maxRecords {
		if !b.dropOldestLocked(func(r *commentRecord) bool { return r.batch.postedNothing() }) {
			return nil, false, false
		}
	}
	bt = &batch{done: make(chan struct{})}
	b.m[k] = &commentRecord{created: now, until: until, batch: bt}
	return bt, true, true
}

func (b *batches) dropOldestLocked(match func(*commentRecord) bool) bool {
	var oldest string
	for k, rec := range b.m {
		if match(rec) && (oldest == "" || rec.created.Before(b.m[oldest].created)) {
			oldest = k
		}
	}
	if oldest == "" {
		return false
	}
	delete(b.m, oldest)
	return true
}

// lookup returns the owner's batch under key, running or done, or nil. Reading a
// batch needs no write grant, only the session that owns it.
func (b *batches) lookup(owner, key string, now time.Time) *batch {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec := b.m[recordKey(owner, key)]
	if rec == nil || now.After(rec.until) {
		return nil
	}
	return rec.batch
}

// A comment key is the process's epoch (8 bytes, random at startup), the time it
// was issued (8 bytes, Unix seconds), 16 random bytes, and a MAC (16 bytes) binding
// those to the account the radar was rendered for, in hex. The epoch makes a form
// from before a restart, whose earlier use gofer has forgotten, unusable; the issue
// time bounds how long a used key must be remembered; the MAC keeps a form loaded as
// one account from posting as another (the browser signed in again in another tab).
const commentKeyLen = 96

// keyCheck is what commentKeyIssued found.
type keyCheck int

const (
	keyOK           keyCheck = iota
	keyUnverified            // malformed, missing, or from another process: whose it was is unknown
	keyOtherAccount          // issued to another account than the session's
	keyExpired               // issued to this account, but no longer usable to post
)

func randomBytes(n int) []byte {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic("webui: failed to read random bytes: " + err.Error())
	}
	return buf
}

func newEpoch() (e [8]byte) {
	copy(e[:], randomBytes(len(e)))
	return e
}

func newKeySecret() (k [32]byte) {
	copy(k[:], randomBytes(len(k)))
	return k
}

// commentKeyMAC binds a key's first 32 bytes to owner.
func (h *Handler) commentKeyMAC(head []byte, owner string) []byte {
	m := hmac.New(sha256.New, h.keySecret[:])
	m.Write(head)
	m.Write([]byte(owner))
	return m.Sum(nil)[:16]
}

// newCommentKey mints a radar comment form's one-time key for owner.
func (h *Handler) newCommentKey(owner string, now time.Time) string {
	buf := make([]byte, 32, commentKeyLen/2)
	copy(buf, h.epoch[:])
	binary.BigEndian.PutUint64(buf[8:16], uint64(now.Unix()))
	copy(buf[16:], randomBytes(16))
	buf = append(buf, h.commentKeyMAC(buf, owner)...)
	return hex.EncodeToString(buf)
}

// commentKeyIssued returns when key was issued, if this process issued it to owner
// and it has not expired at now. Only keyOK and keyExpired verified the owner.
func (h *Handler) commentKeyIssued(key, owner string, now time.Time) (time.Time, keyCheck) {
	if len(key) != commentKeyLen {
		return time.Time{}, keyUnverified
	}
	buf, err := hex.DecodeString(key)
	// Only the canonical (lowercase) spelling: batches are held by the key's text,
	// so two spellings of one key must never both pass.
	if err != nil || hex.EncodeToString(buf) != key || !bytes.Equal(buf[:8], h.epoch[:]) {
		// Another process's secret signed it, if anyone's: its owner cannot be checked.
		return time.Time{}, keyUnverified
	}
	if !hmac.Equal(buf[32:], h.commentKeyMAC(buf[:32], owner)) {
		return time.Time{}, keyOtherAccount
	}
	issued := time.Unix(int64(binary.BigEndian.Uint64(buf[8:16])), 0)
	if issued.After(now.Add(commentKeySkew)) || now.Sub(issued) > commentKeyTTL {
		return issued, keyExpired
	}
	return issued, keyOK
}

// commentState is the radar's commenting state for user.
func (h *Handler) commentState(ctx context.Context, user *session.User) (enabled, connected bool) {
	if h.commenter == nil || user == nil || user.Provider != "github" {
		return false, false
	}
	return h.commenter.State(ctx, user.ID)
}

// staleCommentForm answers a form whose key gofer refuses. gofer knows only that it
// posted nothing for this request, not what an earlier use of the same form did.
const staleCommentForm = "Nothing was posted: this page was loaded too long ago, or gofer restarted since. gofer cannot tell whether an earlier submission of this form posted, so check the items on GitHub before you post again."

// unverifiedCommentForm answers a form gofer cannot tie to an account (from before a
// restart, or unreadable): its text and selection are not shown, since they may be
// another account's.
const unverifiedCommentForm = "Nothing was posted: gofer restarted since this page was loaded, or could not read it, so it cannot tell which account wrote this comment or whether an earlier submission of the form posted. Your comment is not shown here; if it is yours, go back to copy it, check the items on GitHub, and post again from this page."

// otherAccountForm answers a form rendered for another account than the session's.
const otherAccountForm = "Nothing was posted: this page was loaded while you were signed in to gofer as another GitHub account. Check which account you are signed in as, the comment, and the items, then post again."

// draftRestored introduces a comment kept while commenting was reconnected.
const draftRestored = "Your comment is back from before you connected commenting. Nothing was posted: check it and the items, then press Post."

// badSelection answers a form whose selections gofer cannot read.
const badSelection = "Nothing was posted: gofer could not read the selected items. Reload the radar and select them again."

// Comment handles POST /items/comment, the radar's Post and Approve PR buttons
// (same-origin only). It posts the comment to each selected item still on the radar,
// in order (with Approve PR, form action=approve, approving each pull request after
// its comment posted: runBatch), then
// redirects to the radar, which shows the results (/?comment=<key>). The form's
// one-time key (minted with the radar page) makes it post at most once: a resubmit
// of a used form shows that batch's results and posts nothing, and a key gofer does
// not hold (expired, from before a restart, or rendered for another account) is
// refused. Each checked row names the destination it showed, and a row whose item
// now names another is skipped.
func (h *Handler) Comment(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if enabled, _ := h.commentState(r.Context(), user); !enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCommentForm)
	if !parseURLEncoded(r) {
		h.commentFailure(w, user, http.StatusBadRequest, "gofer could not read that form. Go back and try again.")
		return
	}
	h.postComment(w, r, user, "")
}

// postComment is the bulk comment's post, from the radar (thread "") or from one
// item's thread page (thread names the item: threadComment), with r's URL-encoded
// form already parsed. A thread's comment goes to that item alone, and its outcome
// shows on the thread, which records a comment that reached GitHub as a turn
// (runBatch). Nothing is kept for after reconnecting from a thread: the thread
// offers comment mode only while commenting is connected, so it says why nothing
// was posted and gives the comment back in its composer.
func (h *Handler) postComment(w http.ResponseWriter, r *http.Request, user *session.User, thread string) {
	enabled, connected := h.commentState(r.Context(), user)
	if !enabled {
		http.Redirect(w, r, commentHome(thread), http.StatusSeeOther)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-site request refused", http.StatusForbidden)
		return
	}
	now := h.now()
	key := r.PostForm.Get("key")
	issued, check := h.commentKeyIssued(key, user.ID, now)
	valid := check == keyOK
	if valid || check == keyExpired {
		// A used form's results are the owner's to see again without a live grant;
		// only starting a batch needs one. Results outlive the key's expiry, so an
		// expired key looks for them before it is refused.
		if bt := h.batches.lookup(user.ID, key, now); bt != nil {
			h.awaitBatch(w, r, bt, key, true, thread)
			return
		}
	}
	// Copied: a parsed form value may share the whole request's buffer, which a
	// kept receipt or draft would otherwise hold alive.
	body := strings.Clone(strings.ReplaceAll(r.PostForm.Get("content"), "\r\n", "\n"))
	pins, readable := parseSelections(r.PostForm["item"])
	if thread != "" && (len(pins) != 1 || pins[0].ID != thread) {
		// A thread's comment goes to its own item, and to nothing else.
		readable = false
	}
	tooLong := len(body) > maxMessageBytes
	// The action the form was submitted with goes with every copy of its selection
	// kept to offer again (a draft, a refusal), so an Approve PR's refill holds its
	// rows to their revision (refillRows) whichever way it came back.
	approve := r.PostForm.Get("action") == "approve"
	if valid && !connected && !tooLong && thread == "" {
		// Keep the comment and selection through the connect flow, with the form's
		// key: the radar offers them again once commenting is connected, under that
		// same key, so this form and the restored one post at most once between them.
		// Only a form verified as this account's, and unused, is kept.
		h.batches.saveDraft(user.ID, draft{body: body, pins: capPins(pins), key: strings.Clone(key), approve: approve}, now)
		http.Redirect(w, r, "/?commenting=connect", http.StatusSeeOther)
		return
	}
	// A refusal is shown whether or not commenting is connected, and needs no grant.
	var refusal *commentView
	switch {
	case check == keyOtherAccount:
		// Another account's form: none of its text or selection is shown to this one.
		refusal = &commentView{Error: otherAccountForm}
	case check == keyUnverified:
		refusal = &commentView{Error: unverifiedCommentForm}
	case !valid && tooLong:
		refusal = &commentView{Error: staleCommentForm}
	case !valid:
		// Expired, but this account's own form: its comment is offered again.
		refusal = &commentView{Body: body, Selected: capPins(pins), Error: staleCommentForm, Approve: approve}
	case tooLong:
		// Refused without keeping a copy: nothing over the limit is ever retained.
		refusal = &commentView{Error: messageTooLong}
	case !readable:
		refusal = &commentView{Body: body, Selected: capPins(pins), Error: badSelection, Approve: approve}
	case !connected && thread != "":
		refusal = &commentView{Body: body, Selected: capPins(pins), Error: threadNotConnected, Approve: approve}
	case !connected:
		http.Redirect(w, r, "/?commenting=connect", http.StatusSeeOther)
		return
	}
	if refusal != nil {
		refusal.Thread = thread
	}
	until := issued.Add(commentKeyTTL)
	if !valid {
		// Posts nothing, but keeps the comment and selection for the radar to offer
		// again, under a key of gofer's own.
		key = h.newCommentKey(user.ID, now)
		until = now
	}
	if min := now.Add(resultTTL); until.Before(min) {
		until = min
	}
	bt, mine, ok := h.batches.claim(user.ID, key, until, now)
	if !ok {
		h.commentFailure(w, user, http.StatusServiceUnavailable, "gofer is holding too many recent comments to post another right now. Try again later.")
		return
	}
	if mine {
		if refusal != nil {
			bt.finish(*refusal)
		} else {
			// A comment being posted from the radar supersedes any kept for after
			// reconnecting; one posted from a thread is about another matter.
			if thread == "" {
				h.batches.dropDraft(user.ID)
			}
			go h.runBatch(context.WithoutCancel(r.Context()), bt, user, body, pins, approve, thread)
		}
	}
	h.awaitBatch(w, r, bt, key, !mine, thread)
}

// threadNotConnected answers a thread's comment posted while commenting is not
// connected (the thread offers comment mode only while it is).
const threadNotConnected = "Commenting is not connected, so nothing was posted. Connect commenting on the radar, then post again."

// commentHome is where a comment form goes back to: the radar, or the thread it was
// posted from.
func commentHome(thread string) string {
	if thread == "" {
		return "/"
	}
	return "/items/thread?id=" + url.QueryEscape(thread) + threadEnd
}

// awaitBatch waits for bt, then sends the browser to see its results: on the radar,
// or on the thread the comment was posted from. A browser that gives up first leaves
// the batch running; its results show when the page is next reached under the same
// key.
func (h *Handler) awaitBatch(w http.ResponseWriter, r *http.Request, bt *batch, key string, repeat bool, thread string) {
	select {
	case <-bt.done:
	case <-r.Context().Done():
		return
	}
	q := "comment=" + url.QueryEscape(key)
	if repeat {
		q += "&again=1"
	}
	loc := "/?" + q
	if thread != "" {
		loc = "/items/thread?id=" + url.QueryEscape(thread) + "&" + q + threadEnd
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// commentOutcome is the view of the owner's batch under the comment query parameter,
// or nil: on the radar (thread "") a batch posted from the radar, on a thread a
// batch posted from that thread. A batch still running is shown wherever it is
// asked for: what it was posted from is known only once it is done.
func (h *Handler) commentOutcome(r *http.Request, user *session.User, thread string) *commentView {
	q := r.URL.Query()
	key := q.Get("comment")
	if key == "" || user == nil {
		return nil
	}
	bt := h.batches.lookup(user.ID, key, h.now())
	if bt == nil {
		return &commentView{Error: "gofer no longer holds the results of that comment. Check the items on GitHub to see what was posted."}
	}
	select {
	case <-bt.done:
	default:
		return &commentView{Running: true}
	}
	view := bt.view
	if view.Thread != thread {
		return nil
	}
	view.Repeat = q.Get("again") == "1"
	return &view
}

// commentReturnURL is the radar URL that shows the bulk comment outcome r names, or
// "" (the plain radar).
func commentReturnURL(r *http.Request) string {
	q := r.URL.Query()
	key := q.Get("comment")
	if key == "" {
		return ""
	}
	out := url.Values{"comment": {key}}
	if q.Get("again") == "1" {
		out.Set("again", "1")
	}
	return "/?" + out.Encode()
}

// runBatch checks the form, resolves its items against the owner's radar now, posts
// (and, for Approve PR, approves: approveRefusal, then comment.PostAndApprove), and
// records the outcome on bt.
func (h *Handler) runBatch(ctx context.Context, bt *batch, user *session.User, body string, pins []comment.Target, approve bool, thread string) {
	ctx, cancel := context.WithTimeout(ctx, postTimeout)
	defer cancel()
	userID := user.ID
	view := commentView{Body: body, Selected: capPins(pins), Approve: approve, Thread: thread}
	ap, canApprove := h.approver()
	account, accountOK := githubAccount(user)
	defer func() { bt.finish(view) }()
	switch {
	case len(body) > maxMessageBytes:
		// Comment refuses this first; never retain a body over the limit.
		view = commentView{Error: messageTooLong}
		return
	case strings.TrimSpace(body) == "":
		view.Error = "Write a comment first."
		return
	case len(pins) == 0:
		view.Error = "Select at least one item to comment on."
		return
	case len(pins) > comment.MaxTargets:
		view.Error = "Select at most 50 items for one comment."
		return
	case approve && !canApprove:
		view.Error = "This gofer cannot approve pull requests; nothing was posted. Press Post to post the comment alone."
		return
	case approve && !comment.ApprovalWords(body):
		view.Error = approveNeedsWords
		return
	case approve && !accountOK:
		view.Error = "gofer does not know your GitHub account, so it cannot tell your own pull requests from others'; nothing was posted. Sign out and in again, then try again."
		return
	}
	targets, skipped, err := h.pinnedTargets(ctx, userID, pins)
	view.Total, view.Skipped = len(targets), skipped
	switch {
	case err != nil:
		view.Error = "gofer could not read your worklist right now; nothing was posted. Try again in a moment."
		return
	case len(targets) == 0:
		view.Error = "None of the selected items can take a comment now; nothing was posted."
		return
	}
	var results []comment.Result
	if approve {
		if refused := approveRefusal(targets); refused != nil {
			view.Results = refused
			view.Error = "Approve PR needs every checked item to be a pull request whose latest commit gofer has read; nothing was posted."
			return
		}
	}
	// A thread's comment is recorded before it goes to GitHub (markThreadComment), so
	// a pod that exits mid-post leaves a record that it may have posted. If that write
	// fails, nothing is posted.
	var marker string
	if thread != "" {
		var ok bool
		var err error
		if marker, ok, err = h.markThreadComment(ctx, userID, thread, targets[0], body, approve); !ok {
			view.Error = "gofer could not note this comment in the conversation before posting it, so nothing was posted. Try again in a moment."
			if err == nil {
				view.Error = "This item is no longer on your radar, or now points at another GitHub item, so nothing was posted."
			}
			return
		}
	}
	if approve {
		results, err = ap.PostAndApprove(ctx, userID, account, targets, body)
	} else {
		results, err = h.commenter.Post(ctx, userID, targets, body)
	}
	switch {
	case errors.Is(err, comment.ErrNoApproval):
		view.Error = approveNeedsWords
	case errors.Is(err, comment.ErrNotConnected):
		view.Error = "gofer has no GitHub access to post with. Connect commenting, then try again; nothing was posted."
	case err != nil:
		slog.WarnContext(ctx, "bulk comment failed", "user", userID, "err", err)
		view.Error = "gofer could not post right now; nothing was posted. Try again in a moment."
	}
	view.Results = results
	for _, res := range results {
		switch {
		case res.Posted:
			view.Posted++
		case res.Unknown:
			view.Unknown++
		}
		switch {
		case res.Approved:
			view.Approved++
		case res.ApproveUnknown:
			view.ApproveUnknown++
		}
	}
	if thread != "" {
		// A thread's comment is its item's alone (postComment): one that reached
		// GitHub, or may have, is recorded in the conversation.
		view.Unrecorded, view.MarkerStuck = h.settleThreadComment(ctx, userID, thread, marker, targets[0], results)
	} else if view.Posted == 0 && view.Unknown == 0 && (errors.Is(err, comment.ErrNotConnected) || !h.connectedNow(ctx, userID)) {
		// Nothing reached GitHub and the grant is gone (missing, or a 401 GitHub
		// confirmed, which deletes it): the radar shows the connect prompt, not the
		// comment box, so keep the comment for after reconnecting. Its form's key is
		// used, so the restored form gets a fresh one. A partial or unknown batch is
		// never kept: posting it again could post twice.
		h.batches.saveDraft(userID, draft{body: body, pins: capPins(pins), approve: approve}, h.now())
	}
	if view.Posted > 0 || view.Unknown > 0 {
		// Something reached GitHub, on these items (an approval only follows a posted
		// comment).
		var ids []string
		for _, res := range results {
			if res.Posted || res.Unknown {
				ids = append(ids, res.Target.ID)
			}
		}
		h.refreshAfterPost(ctx, userID, ids)
	}
	slog.InfoContext(ctx, "bulk comment", "user", userID, "targets", len(targets), "posted", view.Posted, "unknown", view.Unknown,
		"approve", approve, "approved", view.Approved, "approve_unknown", view.ApproveUnknown, "thread", thread != "")
}

// recordWriteTimeout bounds each write of a thread's comment record, which may run
// after the batch's own deadline has passed.
const recordWriteTimeout = 10 * time.Second

// commentFlightWindow is how long a thread's comment may stay pending while its post
// still runs (the batch's deadline, then its settling write, and a margin): until
// then the owner cannot hide the turn, and after it a turn still pending was
// interrupted, which the thread says.
const commentFlightWindow = postTimeout + recordWriteTimeout + time.Minute

// markThreadComment records a thread's comment, about to go to target, as a pending
// RoleComment turn (worklist.AppendComment, which checks the item still names
// target and that it is on the radar), and returns the turn's key, or ok=false when
// it was not recorded: err says the store failed, nil that the item is gone, off
// the radar, or names another item now.
func (h *Handler) markThreadComment(ctx context.Context, userID, thread string, target comment.Target, body string, approve bool) (key string, ok bool, err error) {
	pc := &worklist.PostedComment{Pending: true, Approve: approve}
	if approve {
		pc.Commit, pc.Base = target.Head, target.Base
	}
	msg := worklist.Message{ID: worklist.NewMessageID(), Role: worklist.RoleComment, Content: body, Comment: pc, At: h.now().UTC()}
	wctx, cancel := context.WithTimeout(ctx, recordWriteTimeout)
	defer cancel()
	stored, err := worklist.AppendComment(wctx, h.store, userID, thread, commentDestination(target), msg)
	if !stored {
		slog.WarnContext(ctx, "thread comment: could not record it before posting; not posted", "user", userID, "err", err)
	}
	return msg.ID, stored, err
}

// commentDestination is the GitHub item target names.
func commentDestination(t comment.Target) worklist.CommentDestination {
	return worklist.CommentDestination{Repo: t.Repo, Number: t.Number}
}

// settleThreadComment settles the pending turn key once the post returned. A comment
// that reached GitHub, or may have (Posted or Unknown), is recorded with what became
// of its approval, each display field bounded as a receipt's is, but only while the
// item still names the pull request it went to (worklist.SettleComment):
// unrecorded reports one that is not. One GitHub certainly did not take is removed
// (worklist.DropPendingComment): stuck reports a removal that could not be written,
// so the page can say the pending turn it still shows posted nothing. A failed write
// is retried (retryRecord); a turn left pending says, once its post's window has
// passed, that it was interrupted.
func (h *Handler) settleThreadComment(ctx context.Context, userID, thread, key string, target comment.Target, results []comment.Result) (unrecorded, stuck bool) {
	ctx = context.WithoutCancel(ctx)
	if len(results) != 1 || !(results[0].Posted || results[0].Unknown) {
		gone, err := retryRecord(ctx, func(wctx context.Context) (bool, error) {
			return worklist.DropPendingComment(wctx, h.store, userID, thread, key)
		})
		if !gone {
			slog.WarnContext(ctx, "thread comment: not posted, but its pending record stays", "user", userID, "err", err)
		}
		return false, !gone
	}
	res := results[0]
	pc := worklist.PostedComment{URL: receiptURL(res.CommentURL), Unknown: !res.Posted}
	if res.Approve {
		pc.Approve, pc.Approved, pc.ApproveUnknown = true, res.Approved, res.ApproveUnknown
		pc.ReviewURL = receiptURL(res.ReviewURL)
		pc.Commit, pc.Base = target.Head, target.Base
		if !res.Approved && !res.ApproveUnknown {
			pc.ApproveNote = receiptText(res.ApproveError, maxReceiptText)
		}
	}
	stored, err := retryRecord(ctx, func(wctx context.Context) (bool, error) {
		return worklist.SettleComment(wctx, h.store, userID, thread, key, pc, h.now().UTC())
	})
	if !stored {
		slog.WarnContext(ctx, "thread comment posted, but not recorded in the thread", "user", userID, "err", err)
	}
	return !stored, false
}

// recordRetries are the pauses before each retry of a failed record write.
var recordRetries = []time.Duration{200 * time.Millisecond, time.Second}

// retryRecord runs write, each attempt bounded by recordWriteTimeout, again after
// each pause in recordRetries while it fails with an error (a store failure); an
// answer without an error (written, or nothing to write) is final.
func retryRecord(ctx context.Context, write func(context.Context) (bool, error)) (bool, error) {
	var err error
	for attempt := 0; ; attempt++ {
		wctx, cancel := context.WithTimeout(ctx, recordWriteTimeout)
		var ok bool
		ok, err = write(wctx)
		cancel()
		if err == nil || attempt == len(recordRetries) {
			return ok, err
		}
		select {
		case <-time.After(recordRetries[attempt]):
		case <-ctx.Done():
			return false, err
		}
	}
}

// approveNeedsWords refuses Approve PR for a comment that does not ask for an
// approval (comment.ApprovalWords).
const approveNeedsWords = "Approve PR is offered only for a comment that says lgtm or approve and cancels neither; nothing was posted."

// approveRefusal checks Approve PR's targets as stored: each must be a pull request
// whose row named the head commit and base branch it showed (Target.Head and Base,
// what the approval is of). If any fails, it returns every target's result, saying
// why for those and that nothing was posted for the rest; otherwise nil. Whether the
// user opened it is not judged here: the stored author is a login, which a rename or
// a reused handle can make name someone else, so GitHub's check before anything posts
// (comment.PostAndApprove), by numeric account id, decides.
func approveRefusal(targets []comment.Target) []comment.Result {
	out := make([]comment.Result, len(targets))
	refused := false
	for i, t := range targets {
		out[i] = comment.Result{Target: t, Approve: true, ApproveError: "Not approved: nothing was posted."}
		switch {
		case !t.PullRequest:
			out[i].Error = "Not posted: an issue, not a pull request, so it cannot be approved."
			refused = true
		case t.Head == "" || t.Base == "":
			out[i].Error = "Not posted: gofer has not read this pull request's latest commit yet, so it cannot tell which commit you would approve. Refresh the radar and try again."
			refused = true
		}
	}
	if !refused {
		return nil
	}
	for i := range out {
		if out[i].Error == "" {
			out[i].Error = "Not posted: another checked item cannot be approved, so gofer posted nothing."
		}
	}
	return out
}

// connectedNow reports whether the user's write grant is usable now.
func (h *Handler) connectedNow(ctx context.Context, userID string) bool {
	_, connected := h.commenter.State(ctx, userID)
	return connected
}

// selectionValue is a radar checkbox's value: the item, its GitHub identity
// (worklist.Identity) and the destination the row showed, so a write-back that
// changes the item's repository or number under the same ID, or another GitHub item
// stored at a reused ID (worklist.MergeRunItems), is caught, never followed
// (pinnedTargets), and, for a pull request whose revision gofer knows
// (approvalRevision), that revision: the head commit and base branch Approve PR may
// approve, which the row shows beside it (revision).
func selectionValue(it worklist.WorkItem) string { return selectionOn(it, "") }

// selectionOn is selectionValue for the copy of the item's row shown with the
// references of item via ("" for the item's own row), which the selection names so a
// comment offered back checks the same copy again (comment.Target.Via).
func selectionOn(it worklist.WorkItem, via string) string {
	v := url.Values{"id": {it.ID}, "key": {worklist.Identity(it)}, "repo": {it.GitHub.Repo}, "n": {strconv.Itoa(it.GitHub.Number)}}
	if head, base := approvalRevision(it); head != "" {
		v.Set("head", head)
		v.Set("base", base)
	}
	if via != "" {
		v.Set("via", via)
	}
	return v.Encode()
}

// approvalRevision is the pull request's head commit and base branch as the radar
// shows them, or "", "" when gofer cannot vouch for them: the commit its CI summary
// was read on and the base read with it, unless that summary is contested or from
// before a hide, or the review mark read another head (WorkItem.ReviewState shows
// nothing then either).
func approvalRevision(it worklist.WorkItem) (head, base string) {
	ci := it.GitHub.CI
	if it.Type != worklist.TypePullRequest || ci == nil || ci.Contested || ci.Stale || !commitSHA(ci.SHA) {
		return "", ""
	}
	base = worklist.BoundCIBase(ci.Base)
	if base == "" {
		return "", ""
	}
	if m := it.GitHub.MyReview; m != nil && m.Head != "" && !strings.EqualFold(m.Head, ci.SHA) {
		return "", ""
	}
	return strings.ToLower(ci.SHA), base
}

// shownRevision is what a row shows of its revision (approvalRevision): the head's
// short SHA and the base branch.
type shownRevision struct {
	Short, Head, Base string
}

// revision is the row's revision to show, or nil when gofer cannot vouch for one.
func revision(it worklist.WorkItem) *shownRevision {
	head, base := approvalRevision(it)
	if head == "" {
		return nil
	}
	return &shownRevision{Short: head[:7], Head: head, Base: base}
}

// commitSHA reports whether s is a full commit SHA (SHA-1 or SHA-256).
func commitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

// githubAccount is the signed-in user's numeric GitHub account id (the stable part
// of session.User.ID, which a rename does not change).
func githubAccount(u *session.User) (int64, bool) {
	if u == nil || u.Provider != "github" {
		return 0, false
	}
	id, ok := strings.CutPrefix(u.ID, "github:")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return 0, false
	}
	return n, true
}

// parseSelections reads the checked rows, first per item. ok is false if any could
// not be read (a page from before rows carried their destination); the readable ones
// are still returned, to check again on the radar. At most MaxTargets+1 are kept:
// one more is enough to refuse the form.
func parseSelections(values []string) (pins []comment.Target, ok bool) {
	ok = true
	seen := map[string]bool{}
	for _, v := range values {
		q, err := url.ParseQuery(v)
		n, nerr := strconv.Atoi(q.Get("n"))
		id, key, repo, head, base, via := q.Get("id"), q.Get("key"), q.Get("repo"), q.Get("head"), q.Get("base"), q.Get("via")
		badRev := head == "" && base != "" || head != "" && (!commitSHA(head) || worklist.BoundCIBase(base) == "")
		if err != nil || nerr != nil || id == "" || len(id) > maxPinIDBytes || len(key) > maxPinIDBytes || len(repo) > maxPinRepoBytes || badRev {
			ok = false
			continue
		}
		if seen[id] {
			continue // the same item checked on another copy of its row: one target
		}
		if len(via) > maxPinIDBytes {
			via = "" // a copy gofer cannot name: refilled on the item's own row
		}
		seen[id] = true
		if len(pins) > comment.MaxTargets {
			break
		}
		// Copied, like the comment: these are kept in receipts and drafts.
		pins = append(pins, comment.Target{ID: strings.Clone(id), Key: strings.Clone(key), Repo: strings.Clone(repo), Number: n,
			Head: strings.Clone(strings.ToLower(head)), Base: strings.Clone(base), Via: strings.Clone(via)})
	}
	return pins, ok
}

// pinIDs is the item ids of pins.
func pinIDs(pins []comment.Target) []string {
	ids := make([]string, len(pins))
	for i, p := range pins {
		ids[i] = p.ID
	}
	return ids
}

// capPins bounds the rows kept to re-check on the radar.
func capPins(pins []comment.Target) []comment.Target {
	if len(pins) > comment.MaxTargets {
		return pins[:comment.MaxTargets]
	}
	return pins
}

// pinMatches reports whether it still names the destination pin was checked for.
// That is all a comment goes by; refillRows also holds an Approve PR's rows to the
// revision they showed.
func pinMatches(pin comment.Target, it worklist.WorkItem) bool {
	return pin.ID == it.ID && pin.Key == worklist.Identity(it) && strings.EqualFold(pin.Repo, it.GitHub.Repo) && pin.Number == it.GitHub.Number
}

// refillRows is the rows a refilled comment box shows checked again (by item id),
// from the selection it was refused or kept with. A Post's rows come back by
// destination (pinMatches): a new commit changes nothing a comment goes to, and the
// row shows its current revision. An Approve PR's rows come back only at the revision
// they were checked at: a row whose head or base changed since is left unchecked,
// and named in unchecked, since checking it would carry a revision the user never
// confirmed into the form Approve PR reads.
func refillRows(view *commentView, lists ...[]worklist.WorkItem) (checked map[string]comment.Target, unchecked []string) {
	checked = make(map[string]comment.Target, len(view.Selected))
	for _, p := range view.Selected {
		checked[p.ID] = p
	}
	if !view.Approve {
		return checked, nil
	}
	for _, items := range lists {
		for _, it := range items {
			p, ok := checked[it.ID]
			if !ok || !pinMatches(p, it) {
				continue
			}
			if head, base := approvalRevision(it); p.Head != head || p.Base != base {
				delete(checked, it.ID)
				unchecked = append(unchecked, it.GitHub.Repo+" #"+itoa(it.GitHub.Number))
			}
		}
	}
	return checked, unchecked
}

// pinnedTargets resolves the checked rows against the owner's stored items now. A
// row is kept only if its item is still on the radar AND is still the GitHub item the
// row showed (its identity) AND still names the repository and number the row showed:
// a write-back may have changed an item's GitHub fields under the same ID, or stored
// another GitHub item there (a reused path and number), and the user checked the item
// and its destination, not the ID.
func (h *Handler) pinnedTargets(ctx context.Context, ownerID string, pins []comment.Target) ([]comment.Target, []skippedTarget, error) {
	current, skipped, err := h.commentTargets(ctx, ownerID, pinIDs(pins))
	if err != nil {
		return nil, nil, err
	}
	now := make(map[string]comment.Target, len(current))
	for _, t := range current {
		now[t.ID] = t
	}
	var targets []comment.Target
	for _, p := range pins {
		t, ok := now[p.ID]
		switch {
		case !ok:
			// skipped by commentTargets already (gone, hidden, closed)
		case t.Key != p.Key:
			skipped = append(skipped, skippedTarget{
				Label:  p.Repo + " #" + itoa(p.Number),
				Reason: "now a different item on GitHub; not the item you checked",
			})
		case !strings.EqualFold(t.Repo, p.Repo) || t.Number != p.Number:
			skipped = append(skipped, skippedTarget{
				Label:  p.Repo + " #" + itoa(p.Number),
				Reason: "now points at " + t.Repo + " #" + itoa(t.Number) + "; not the item you checked",
			})
		default:
			t.Head, t.Base = p.Head, p.Base // the revision the row showed, which the user confirmed
			targets = append(targets, t)
		}
	}
	return targets, skipped, nil
}

// draft is an unsent comment kept through reconnecting commenting.
type draft struct {
	body    string
	pins    []comment.Target // the rows it was for (item, repo, number, revision)
	key     string           // its form's key, still unused when kept; "" for a used one
	approve bool             // it was an Approve PR (refillRows re-checks by revision)
	saved   time.Time
}

// draftTTL is how long an unsent comment is kept for the owner to reconnect.
const draftTTL = 2 * time.Hour

// saveDraft keeps the owner's unsent comment (the newest only), if it has any text
// or selection.
func (b *batches) saveDraft(owner string, d draft, now time.Time) {
	if strings.TrimSpace(d.body) == "" && len(d.pins) == 0 {
		return
	}
	d.saved = now
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.drafts == nil {
		b.drafts = map[string]draft{}
	}
	for k, old := range b.drafts {
		if now.Sub(old.saved) > draftTTL {
			delete(b.drafts, k)
		}
	}
	for len(b.drafts) >= maxDrafts {
		var oldest string
		for k, old := range b.drafts {
			if oldest == "" || old.saved.Before(b.drafts[oldest].saved) {
				oldest = k
			}
		}
		delete(b.drafts, oldest)
	}
	b.drafts[owner] = d
}

// takeDraft removes and returns the owner's unsent comment, if one is kept.
func (b *batches) takeDraft(owner string, now time.Time) (draft, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.drafts[owner]
	delete(b.drafts, owner)
	return d, ok && now.Sub(d.saved) <= draftTTL
}

// dropDraft forgets the owner's unsent comment.
func (b *batches) dropDraft(owner string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.drafts, owner)
}

// restoreDraft is the owner's kept comment for the radar to offer again, and the
// key its form must carry, or ok=false. A draft kept with its form's key comes back
// under that key, so the form it was kept from and the restored one share one batch;
// if that form has posted meanwhile, the draft is spent and dropped. A key that has
// expired can post from neither, so the restored form gets a fresh one.
func (h *Handler) restoreDraft(owner string, now time.Time) (view *commentView, key string, ok bool) {
	d, ok := h.batches.takeDraft(owner, now)
	if !ok {
		return nil, "", false
	}
	if d.key != "" {
		if _, check := h.commentKeyIssued(d.key, owner, now); check == keyOK {
			if h.batches.lookup(owner, d.key, now) != nil {
				return nil, "", false
			}
			key = d.key
		}
	}
	if key == "" {
		key = h.newCommentKey(owner, now)
	}
	return &commentView{Body: d.body, Selected: d.pins, Error: draftRestored, Approve: d.approve}, key, true
}

// commentTargets resolves the selected ids against the owner's stored items. Only
// items on the radar take a comment (no bulk action reaches hidden or closed items);
// the rest are reported as skipped.
func (h *Handler) commentTargets(ctx context.Context, ownerID string, ids []string) ([]comment.Target, []skippedTarget, error) {
	items, err := h.store.Briefs(ctx, ownerID, worklist.BriefQuery{})
	if err != nil {
		return nil, nil, err
	}
	byID := make(map[string]worklist.WorkItem, len(items))
	for _, it := range items {
		byID[it.ID] = it
	}
	var targets []comment.Target
	var skipped []skippedTarget
	for _, id := range ids {
		it, ok := byID[id]
		switch {
		case !ok:
			skipped = append(skipped, skippedTarget{Label: "An item no longer in your worklist", Reason: "gone"})
		case !it.OnRadar() && !it.Meta.CompletedAt.IsZero():
			skipped = append(skipped, skippedTarget{Label: itemLabel(it), Reason: "closed"})
		case !it.OnRadar():
			skipped = append(skipped, skippedTarget{Label: itemLabel(it), Reason: "hidden"})
		case it.GitHub.Number <= 0 || it.GitHub.Repo == "":
			skipped = append(skipped, skippedTarget{Label: itemLabel(it), Reason: "not a GitHub issue or pull request"})
		default:
			targets = append(targets, comment.Target{
				ID: it.ID, Key: worklist.Identity(it), Repo: it.GitHub.Repo, Number: it.GitHub.Number,
				Title: it.GitHub.Title, URL: it.GitHub.URL,
				PullRequest: it.Type == worklist.TypePullRequest, Author: it.GitHub.Author,
			})
		}
	}
	return targets, skipped, nil
}

func itemLabel(it worklist.WorkItem) string {
	if it.GitHub.Repo == "" {
		return it.GitHub.Title
	}
	return it.GitHub.Repo + " #" + itoa(it.GitHub.Number) + " " + it.GitHub.Title
}

// commentFailure renders the error view for a bulk comment that changed nothing.
func (h *Handler) commentFailure(w http.ResponseWriter, user *session.User, status int, msg string) {
	h.render(w, status, pageData{View: "error", User: user, Failure: msg})
}

// Mentions handles GET /items/mentions?repo=owner/name (repeated): the logins that
// can be assigned in those repositories, ranked by how many of them can assign each,
// for the comment box's @ suggestions (static/comment.js).
func (h *Handler) Mentions(w http.ResponseWriter, r *http.Request) {
	user := h.sessions.CurrentUser(r)
	if enabled, _ := h.commentState(r.Context(), user); !enabled {
		writeJSONStatus(w, http.StatusNotFound, map[string]string{"error": "commenting is not available"})
		return
	}
	var repos []string
	for _, repo := range r.URL.Query()["repo"] {
		if repoName.MatchString(repo) {
			repos = append(repos, repo)
		}
	}
	if len(repos) > maxMentionQuery {
		repos = repos[:maxMentionQuery] // the comment service checks fewer, and says so
	}
	ctx, cancel := context.WithTimeout(r.Context(), mentionsTimeout)
	defer cancel()
	m, err := h.commenter.Mentions(ctx, user.ID, repos)
	if err != nil {
		writeJSONStatus(w, http.StatusBadGateway, map[string]string{"error": "suggestions are unavailable"})
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=300")
	writeJSONStatus(w, http.StatusOK, m)
}

// parseURLEncoded parses a URL-encoded form body, the only kind the page posts.
func parseURLEncoded(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/x-www-form-urlencoded" {
		return false
	}
	return r.ParseForm() == nil
}

// sameOrigin reports whether a state-changing request came from gofer's own page.
// A browser that sends fetch metadata decides: only Sec-Fetch-Site: same-origin
// passes (its Origin may be "null", since the page's referrer policy is no-referrer).
// Without it, an Origin, when sent, must name this host; "null" is refused, since
// any opaque origin (a sandboxed frame, a data: URL) sends it. SameSite=Lax cookies
// already keep a cross-site POST unauthenticated; this is the second check a write to
// GitHub deserves.
func sameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin":
		return true
	case "":
	default:
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	u, err := url.Parse(o)
	return o != "null" && err == nil && u.Host != "" && u.Host == r.Host
}

func itoa(n int) string { return strconv.Itoa(n) }

func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
