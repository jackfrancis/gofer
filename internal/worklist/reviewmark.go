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
	// Over is set only on an unconfirmed mark in a run's write-back, never stored: the
	// mark the run read, which the observation was made over (Observe). The merge
	// applies the observation only while the stored mark is still exactly that one
	// (KeepReviewMark), since arrival order is not observation order.
	Over *ReviewMark `json:"over,omitempty"`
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
// names changes nothing. The result names m as the mark it was made over (Over).
func (m *ReviewMark) Observe(head string) *ReviewMark {
	if !m.Valid() || !validSHA(head) || strings.EqualFold(m.Head, head) {
		return nil
	}
	over := m.version()
	return &ReviewMark{Commit: m.Commit, At: m.At, Head: strings.ToLower(head), Unconfirmed: true, Over: &over}
}

// version is m without Over: the mark as stored.
func (m *ReviewMark) version() ReviewMark {
	v := *m
	v.Over = nil
	return v
}

// Valid reports whether m names two commit SHAs. A mark that does not is
// treated as none.
func (m *ReviewMark) Valid() bool {
	return m != nil && validSHA(m.Commit) && validSHA(m.Head)
}

// Equal reports whether m and o record the same review and head, confirmed or not
// (nil only equals nil). Over, which only travels in a write-back, is not compared.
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
// An unconfirmed one is only an observation of the head (ReviewMark.Observe), made
// over the mark the run read (Over): it applies only while the stored mark is still
// exactly that one. Another writer may have stored a newer reading since (a review
// confirmed on the same head or a newer one, or an observation of its own), and an
// older observation that arrives later must not undo it. Nothing stored keeps Over.
func KeepReviewMark(incoming *WorkItem, stored WorkItem) {
	if incoming.Type != TypePullRequest {
		return
	}
	m := incoming.GitHub.MyReview
	switch {
	case m == nil:
	case m.Unconfirmed:
		if m.Over != nil && stored.GitHub.MyReview.Equal(m.Over) {
			v := m.version()
			incoming.GitHub.MyReview = &v
			return
		}
	default:
		v := m.version()
		incoming.GitHub.MyReview = &v
		return
	}
	incoming.GitHub.MyReview = nil
	if s := stored.GitHub.MyReview; s != nil {
		v := s.version()
		incoming.GitHub.MyReview = &v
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
		if m.Over != nil {
			if over := NewReviewMark(m.Over.Commit, m.Over.At, m.Over.Head); over != nil {
				over.Unconfirmed = m.Over.Unconfirmed // bounded: no Over of its own
				b.Over = over
			}
		}
	}
	return b
}
