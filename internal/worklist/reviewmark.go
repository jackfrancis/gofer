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
	return strings.EqualFold(m.Commit, o.Commit) && strings.EqualFold(m.Head, o.Head) && m.At.Equal(o.At)
}

// ReviewState says whether the user's latest review covers the pull request's
// current head. Only a pull request on the radar has one: a hidden item is not
// enriched, and a retired one's head is no longer read.
func (w WorkItem) ReviewState() ReviewState {
	m := w.GitHub.MyReview
	if w.Type != TypePullRequest || !w.OnRadar() || !m.Valid() {
		return ReviewNone
	}
	if strings.EqualFold(m.Commit, m.Head) {
		return ReviewCurrent
	}
	return ReviewStale
}

// KeepReviewMark fills in a pull request's review mark from the stored item when
// the write-back carries none, as KeepCI does for the CI summary. A mark the
// write-back carries wins.
func KeepReviewMark(incoming *WorkItem, stored WorkItem) {
	if incoming.GitHub.MyReview == nil && incoming.Type == TypePullRequest && stored.GitHub.MyReview != nil {
		m := *stored.GitHub.MyReview
		incoming.GitHub.MyReview = &m
	}
}

// boundReviewMark returns m normalized, or nil when it is not a valid mark: the
// store keeps only marks ReviewState can read.
func boundReviewMark(m *ReviewMark) *ReviewMark {
	if m == nil {
		return nil
	}
	return NewReviewMark(m.Commit, m.At, m.Head)
}
