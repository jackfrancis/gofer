package worklist

import (
	"strings"
	"time"
)

// ReviewMark records the user's latest submitted review of a pull request (the head
// commit GitHub says it was made on, and when) beside the pull request's head commit
// as enrich's CI read observed it, so the radar can say whether that review still
// covers the pull request as it is (WorkItem.ReviewState), shown only while that
// head is the one the stored CI summary describes. It is display-only: nothing scores on it.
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
	// Over is set only on a mark in a run's write-back, never stored: the mark the run
	// read, which this one replaces (OverRead), or a zero mark when it read none. The
	// merge applies the write only while the stored mark is still exactly that one
	// (KeepReviewMark), since arrival order is not observation order: two runs may
	// judge the same review against heads they read in either order.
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
// names changes nothing. The result is made over m (OverRead).
func (m *ReviewMark) Observe(head string) *ReviewMark {
	if !m.Valid() || !validSHA(head) || strings.EqualFold(m.Head, head) {
		return nil
	}
	return (&ReviewMark{Commit: m.Commit, At: m.At, Head: strings.ToLower(head), Unconfirmed: true}).OverRead(m)
}

// Supersede returns the mark to store when a read confirmed the user's latest review
// was made on commit, at at, but read no head to judge it against, or nil when m
// needs no change. A review of another commit than m's means m's is no longer the
// latest, so it must not stay current: the new review is kept, Unconfirmed against
// m's head, until a head read judges it. The result is made over m (OverRead).
func (m *ReviewMark) Supersede(commit string, at time.Time) *ReviewMark {
	if !m.Valid() || !validSHA(commit) || strings.EqualFold(m.Commit, commit) {
		return nil
	}
	return (&ReviewMark{Commit: strings.ToLower(commit), At: at.UTC(), Head: m.Head, Unconfirmed: true}).OverRead(m)
}

// OverRead returns m as a conditional write-back made over read, the mark the run
// read (nil: none): the merge applies it only while that is still the mark stored.
// A nil m stays nil.
func (m *ReviewMark) OverRead(read *ReviewMark) *ReviewMark {
	if m == nil {
		return nil
	}
	c := m.version()
	c.Over = &ReviewMark{}
	if read != nil {
		v := read.version()
		c.Over = &v
	}
	return &c
}

// overMatches reports whether stored is the mark a write-back was made over: over
// itself, or none when over is the zero mark.
func overMatches(stored, over *ReviewMark) bool {
	if over.Commit == "" && over.Head == "" {
		return stored == nil
	}
	return stored.Equal(over)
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
// none either: which review is the latest is unknown. Nor does a mark judged against
// another head than the stored CI summary's: the badge sits beside the CI and must
// describe the same head. A run's mark and CI come from one head read, so they differ
// only when they were not stored together: the mark or the CI lost a race to an
// overlapping run (a mark's write is conditional, a CI write is not, and either may
// travel alone, since a run sends only what changed), or the run read a head but not
// its CI. Which head is the later one is unknown, so the badge shows nothing until a
// refresh stores both from one read. Judging it here, on every read of the stored
// item, covers every way the two can come apart.
func (w WorkItem) ReviewState() ReviewState {
	m := w.GitHub.MyReview
	if w.Type != TypePullRequest || !w.OnRadar() || !m.Valid() || m.Unconfirmed {
		return ReviewNone
	}
	if ci := w.GitHub.CI; ci != nil && ci.SHA != "" && !strings.EqualFold(ci.SHA, m.Head) {
		return ReviewNone
	}
	if strings.EqualFold(m.Commit, m.Head) {
		return ReviewCurrent
	}
	return ReviewStale
}

// KeepReviewMark settles a pull request's review mark in a write-back's merge,
// inside the store's update (and for a new item, with stored the zero item). A
// write-back that carries none keeps the stored one, as KeepCI does for the CI
// summary. One made over the mark the run read (Over, as every enrich write is)
// applies only while the stored mark is still exactly that one: another writer may
// have stored a newer reading since (a review confirmed, or the same review judged
// against a head read later), and an older write that arrives later must not undo
// it, confirmed or not. An unconfirmed mark with no Over never applies; a confirmed
// one with no Over is taken as sent. Nothing stored keeps Over, and an item that is
// not a pull request keeps no mark.
func KeepReviewMark(incoming *WorkItem, stored WorkItem) {
	if incoming.Type != TypePullRequest {
		incoming.GitHub.MyReview = nil
		return
	}
	m := incoming.GitHub.MyReview
	switch {
	case m == nil:
	case m.Over != nil:
		if overMatches(stored.GitHub.MyReview, m.Over) {
			v := m.version()
			incoming.GitHub.MyReview = &v
			return
		}
	case !m.Unconfirmed:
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

// SettleDisplay hides the badge a merge would show when the write-back carried CI
// for another head than the CI another run stored after this one read it (ciRead,
// the write's CIRead: the commit it read; incoming, after KeepCI and KeepReviewMark).
// A CI write is not conditional, so a delayed run that read head A rolls the CI back
// from B, which a later read had put there, to A; with its review of A (its mark's
// precondition held: the later run stored no mark) the two would agree on a head
// GitHub has left. Which run read the later head is unknown, so the result shows
// nothing: a mark that would show (confirmed, on the CI's head) is kept Unconfirmed
// until the next refresh judges it again from one read. CI stored meanwhile for the
// same head as this write's, a write carrying no CI, and one with no CIRead (only
// enrich sends one) change nothing here; a mark-only write beside CI for another
// head shows nothing already (ReviewState).
func SettleDisplay(incoming *WorkItem, stored WorkItem, ciRead *string) {
	ci := incoming.GitHub.CI
	if ciRead == nil || ci == nil {
		return
	}
	now := ""
	if s := stored.GitHub.CI; s != nil {
		now = s.SHA
	}
	if strings.EqualFold(now, *ciRead) || strings.EqualFold(now, ci.SHA) {
		return
	}
	m := incoming.GitHub.MyReview
	if !m.Valid() || m.Unconfirmed || (ci.SHA != "" && !strings.EqualFold(ci.SHA, m.Head)) {
		return // shows nothing already (ReviewState)
	}
	v := m.version()
	v.Unconfirmed = true
	incoming.GitHub.MyReview = &v
}

// boundCIRead returns the CI head a write-back says it read, held to a commit SHA:
// anything else is recorded as none.
func boundCIRead(r *string) *string {
	if r == nil {
		return nil
	}
	v := ""
	if validSHA(*r) {
		v = strings.ToLower(*r)
	}
	return &v
}

// boundReviewMark returns m normalized, or nil when it is not a valid mark: the
// store keeps only marks ReviewState can read.
func boundReviewMark(m *ReviewMark) *ReviewMark {
	if m == nil {
		return nil
	}
	b := NewReviewMark(m.Commit, m.At, m.Head)
	if b == nil {
		return nil
	}
	b.Unconfirmed = m.Unconfirmed
	if o := m.Over; o != nil {
		switch over := NewReviewMark(o.Commit, o.At, o.Head); {
		case o.Commit == "" && o.Head == "":
			b.Over = &ReviewMark{} // made over no mark
		case over == nil:
			// A precondition no stored mark can meet: dropping it would make the write
			// unconditional, so the write is dropped instead.
			return nil
		default:
			over.Unconfirmed = o.Unconfirmed // bounded: no Over of its own
			b.Over = over
		}
	}
	return b
}
