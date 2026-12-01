package worklist

import (
	"strings"
	"time"
)

// ReviewMark records the user's latest submitted review of a pull request (the head
// commit GitHub says it was made on, and when) beside the pull request's head commit
// as enrich's CI read observed it, so the radar can say whether that review still
// covers the pull request as it is (WorkItem.ReviewState), judged against the same
// head as the CI summary. It is display-only: nothing scores on it.
//
// Only enrich reads it, so it is kept like the CI summary: a write-back that
// carries none keeps the stored one (KeepReviewMark), and every pass but enrich's
// sends none. A submitted review cannot be withdrawn on GitHub, so a mark is never
// cleared by a run, only replaced by a newer reading; unhiding an item clears it
// (UnhideItem), since enrich skipped the item while it was hidden.
type ReviewMark struct {
	Commit string    `json:"commit"`       // the commit the user's latest review was made on
	At     time.Time `json:"at,omitempty"` // when that review was submitted
	Head   string    `json:"head"`         // the pull request's head commit when read
	// Unconfirmed says Head was observed after Commit was last confirmed as the
	// user's latest review, and has moved since: the review list could not be read
	// with it. The user may have reviewed the new head meanwhile, so the button shows
	// nothing (neither current nor stale) until a read confirms the latest review;
	// Commit and At are kept as the last known review.
	Unconfirmed bool `json:"unconfirmed,omitempty"`
}

// ReviewState is how the user's own review stands against a pull request's head.
type ReviewState string

const (
	// ReviewNone: the user has submitted no review of the pull request, or gofer
	// does not know (an issue, an item enrich has not read, one off the radar).
	ReviewNone ReviewState = ""
	// ReviewCurrent: the user's latest review was made on the current head commit.
	ReviewCurrent ReviewState = "reviewed"
	// ReviewStale: the user's latest review was made on another commit; the author
	// has pushed since.
	ReviewStale ReviewState = "stale"
)

// NewReviewMark returns the mark for a review made on commit at at, read with the
// pull request's head at head, or nil when either is not a commit SHA. SHAs are
// stored in lowercase.
func NewReviewMark(commit string, at time.Time, head string) *ReviewMark {
	m := &ReviewMark{Commit: strings.ToLower(commit), At: at.UTC(), Head: strings.ToLower(head)}
	if !m.Valid() {
		return nil
	}
	return m
}

// Observe returns the mark to store when a read saw the pull request at head but
// could not confirm the user's latest review, or nil when m needs no change: a head
// that contradicts m's leaves the last known review in place, Unconfirmed, so it is
// never shown as current against a head it was not judged with. A head m already
// names changes nothing.
func (m *ReviewMark) Observe(head string) *ReviewMark {
	if !m.Valid() || !validSHA(head) || strings.EqualFold(m.Head, head) {
		return nil
	}
	return &ReviewMark{Commit: m.Commit, At: m.At, Head: strings.ToLower(head), Unconfirmed: true}
}

// Valid reports whether m names two commit SHAs. A mark that does not is
// treated as none.
func (m *ReviewMark) Valid() bool {
	return m != nil && validSHA(m.Commit) && validSHA(m.Head)
}

// Equal reports whether m and o record the same review and head (nil only equals
// nil).
func (m *ReviewMark) Equal(o *ReviewMark) bool {
	if m == nil || o == nil {
		return m == o
	}
	return strings.EqualFold(m.Commit, o.Commit) && strings.EqualFold(m.Head, o.Head) && m.At.Equal(o.At) &&
		m.Unconfirmed == o.Unconfirmed
}

// ReviewState says whether the user's latest review covers the pull request's
// current head. Only a pull request on the radar has one: a hidden item is not
// enriched, and a retired one's head is no longer read. An unconfirmed mark has
// none either: which review is the latest is unknown.
func (w WorkItem) ReviewState() ReviewState {
	m := w.GitHub.MyReview
	if w.Type != TypePullRequest || !w.OnRadar() || !m.Valid() || m.Unconfirmed {
		return ReviewNone
	}
	if strings.EqualFold(m.Commit, m.Head) {
		return ReviewCurrent
	}
	return ReviewStale
}

// KeepReviewMark settles a pull request's review mark in a write-back's merge,
// inside the store's update. A write-back that carries none keeps the stored one, as
// KeepCI does for the CI summary, and a confirmed mark the write-back carries wins.
// An unconfirmed one is only an observation of the head (ReviewMark.Observe): it is
// applied to the mark stored now, never taken as sent, since the run built it from
// the copy it read and another writer may have confirmed a review since. A stored
// mark that already names the observed head stands; none stored stays none.
func KeepReviewMark(incoming *WorkItem, stored WorkItem) {
	if incoming.Type != TypePullRequest {
		return
	}
	m := incoming.GitHub.MyReview
	switch {
	case m == nil:
	case m.Unconfirmed:
		if o := stored.GitHub.MyReview.Observe(m.Head); o != nil {
			incoming.GitHub.MyReview = o
			return
		}
	default:
		return
	}
	incoming.GitHub.MyReview = nil
	if s := stored.GitHub.MyReview; s != nil {
		c := *s
		incoming.GitHub.MyReview = &c
	}
}

// boundReviewMark returns m normalized, or nil when it is not a valid mark: the
// store keeps only marks ReviewState can read.
func boundReviewMark(m *ReviewMark) *ReviewMark {
	if m == nil {
		return nil
	}
	b := NewReviewMark(m.Commit, m.At, m.Head)
	if b != nil {
		b.Unconfirmed = m.Unconfirmed
	}
	return b
}
