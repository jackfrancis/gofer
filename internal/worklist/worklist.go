// Package worklist models the user's ordered set of work — GitHub issues and PRs
// enriched with gofer metadata — plus the persistence and ingestion seams behind
// it.
//
// Ordering depends on gofer metadata that cannot be inferred from the GitHub item
// alone, so sorting happens server-side (see sort.go). Scoring is a pure function
// of an item's Signals (see score.go), so the worklist can be re-scored at read
// time without re-fetching from the provider.
package worklist

import (
	"context"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Priority is a coarse, gofer-assigned importance band.
type Priority string

const (
	PriorityNone   Priority = ""
	PriorityLow    Priority = "low"
	PriorityMedium Priority = "medium"
	PriorityHigh   Priority = "high"
)

// ItemType distinguishes the kind of work item.
type ItemType string

const (
	TypeIssue       ItemType = "issue"
	TypePullRequest ItemType = "pull_request"
)

// Reason records why an item is on the user's radar. An item may surface for
// several reasons at once (e.g. authored and review-requested); they are the
// raw relationship facts that feed the Relevance and Urgency axes.
type Reason string

const (
	ReasonReviewRequested Reason = "review_requested"
	ReasonAssignee        Reason = "assignee"
	ReasonAuthor          Reason = "author"
	ReasonCommented       Reason = "commented"
	ReasonMentioned       Reason = "mentioned"
	ReasonTeamMentioned   Reason = "team_mentioned"
	ReasonCodeowner       Reason = "codeowner"
	// ReasonInvolved is the honest fallback when the provider can only prove that the
	// user is involved, not how: GitHub's involves: qualifier is a union (authored,
	// assigned, mentioned, commented) and does not report which member matched. The
	// specific relationships that the item payload proves are used instead where
	// possible, and enrich upgrades this to ReasonCommented once the timeline shows the
	// user actually spoke.
	ReasonInvolved Reason = "involved"
	// ReasonAdded marks an item the owner added to the radar by hand (Add Work,
	// WorkItem.AddedAt): ingest keeps it on the radar while it is open, whatever the
	// searches return, and gives it this reason alongside any the payload proves.
	ReasonAdded Reason = "added"
	// ReasonDependabot marks a pull request Dependabot opened (a ProjectAuthor).
	// Ingest searches every project (repository) the user's own work puts on the
	// radar for the open ones (github.projectQueries), so each such update is on the
	// radar whether or not the user is involved in it. It is read from the payload
	// (the author is DependabotLogin), so every read of the item carries it, not only
	// that search's.
	ReasonDependabot Reason = "dependabot"
	// ReasonCherryPick marks a pull request the Kubernetes cherry-pick robot opened
	// (CherryPickLogin): on the radar for its project, as a Dependabot update is.
	ReasonCherryPick Reason = "cherry_pick"
)

// DependabotLogin is the login GitHub gives Dependabot's pull requests' author.
const DependabotLogin = "dependabot[bot]"

// CherryPickLogin is the Kubernetes cherry-pick robot's login, the author of the
// pull requests its /cherry-pick command opens.
const CherryPickLogin = "k8s-infra-cherrypick-robot"

// ProjectAuthor is an account whose every open pull request in a project on the
// radar is on the radar too, whether or not the user is involved in it. Ingest
// searches each project for them (github.projectQueries), and the reason is read
// from the payload (the author is Login), so every read of the item carries it, not
// only that search's.
type ProjectAuthor struct {
	// Login is the pull requests' author as GitHub reports it.
	Login string
	// Search is the search qualifier that finds them.
	Search string
	// Reason is the reason such a pull request is on the radar.
	Reason Reason
}

var projectAuthors = []ProjectAuthor{
	{Login: DependabotLogin, Search: "author:app/dependabot", Reason: ReasonDependabot},
	{Login: CherryPickLogin, Search: "author:" + CherryPickLogin, Reason: ReasonCherryPick},
}

// ProjectAuthors returns the accounts whose pull requests join the radar for their
// project alone.
func ProjectAuthors() []ProjectAuthor { return slices.Clone(projectAuthors) }

// ProjectAuthorReason returns the reason a pull request login opened is on the radar
// for its project, if login is a ProjectAuthor (case ignored, as GitHub compares
// logins).
func ProjectAuthorReason(login string) (Reason, bool) {
	for _, a := range projectAuthors {
		if login != "" && strings.EqualFold(login, a.Login) {
			return a.Reason, true
		}
	}
	return "", false
}

// IsProjectReason reports a reason that puts a pull request on the radar for its
// project alone (a ProjectAuthor's): it proves no involvement of the user.
func IsProjectReason(r Reason) bool {
	for _, a := range projectAuthors {
		if r == a.Reason {
			return true
		}
	}
	return false
}

// Origin records who set the metadata, so human overrides outrank agent values.
const (
	OriginAgent = "agent"
	OriginUser  = "user"
)

// GitHubRef identifies the upstream GitHub item.
type GitHubRef struct {
	// IssueID is GitHub's own immutable ID for the issue (for a pull request, its
	// issue's), which a reused path and number never share: the item's identity
	// (identity.go). An item stored before it was recorded has none until the next
	// refresh.
	IssueID   int64     `json:"issue_id,omitempty"`
	Number    int       `json:"number"`
	Repo      string    `json:"repo"`
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	State     string    `json:"state"`
	UpdatedAt time.Time `json:"updated_at"`

	// Draft marks a draft pull request, Merged a closed pull request that was
	// merged, and StateReason is GitHub's reason a closed issue was closed
	// ("completed", "not_planned"). Only the radar's state icon reads them; an
	// item stored before they were recorded reads as plain open/closed.
	Draft       bool   `json:"draft,omitempty"`
	Merged      bool   `json:"merged,omitempty"`
	StateReason string `json:"state_reason,omitempty"`

	// Author is the login that opened the item. The radar names it as who a waiting
	// item waits on (WorkItem.Waiting); an item stored before it was recorded has
	// none until the next refresh.
	Author string `json:"author,omitempty"`

	// AuthorAvatar is where GitHub serves the author's avatar, as a path on its
	// avatar host: "u/<account id>" for a user, "in/<app id>" for an app's bot. It
	// is display-only, and it reaches the page, so read it only through
	// AuthorAvatarPath, which refuses anything but those two forms. An item stored
	// before it was recorded has none until the next refresh.
	AuthorAvatar string `json:"author_avatar,omitempty"`

	// LabelColors maps each of the item's labels (Signals.Labels) to its GitHub
	// color, six hex digits without '#', for display only. Read a color through
	// LabelColor, which refuses anything but six hex digits.
	LabelColors map[string]string `json:"label_colors,omitempty"`

	// CI summarizes the CI jobs on a pull request's head commit, for display only;
	// nil when unknown (an issue, a pull request enrich has not read yet, or one
	// whose CI could not be read). Enrich sets it; a refresh keeps the stored one.
	CI *CISummary `json:"ci,omitempty"`

	// MyReview records the user's latest submitted review of a pull request and the
	// head commit when it was read, for display only (WorkItem.ReviewState); nil
	// when the user has submitted none or enrich has not read it. Enrich sets it; a
	// refresh keeps the stored one (KeepReviewMark).
	MyReview *ReviewMark `json:"my_review,omitempty"`

	// SubmittedReview is the GitHub ID of the user's newest review of a pull request
	// enrich saw submitted (a state GitHub gives a submitted review, and a
	// submission time), or 0: the evidence that settles a draft's receipt whose
	// review it names (SettleSubmittedReceipts). Kept apart from MyReview, which
	// needs a head to judge: this needs none. GitHub's review IDs grow over time, so
	// the merge keeps the larger (KeepSubmittedReview) and no older copy a run read
	// lowers it.
	SubmittedReview int64 `json:"submitted_review,omitempty"`

	// BodyRefs are the issues and pull requests the item's body refers to, found by
	// the refresh from the search hit; CommentRefs those its comments and reviews
	// refer to, found by enrich from the timeline; RefInfo what enrich last read of
	// the referenced items, for the radar to show those that are not on it. All
	// three are display-only and kept like CI: a write-back that carries none keeps
	// the stored one (KeepReferences). See references.go.
	BodyRefs    *RefList     `json:"body_refs,omitempty"`
	CommentRefs *RefList     `json:"comment_refs,omitempty"`
	RefInfo     []RefSummary `json:"ref_info,omitempty"`

	// CIRead travels only in an enrich write-back that carries CI, and is never
	// stored: the commit of the CI summary the run read ("" for none), so the merge
	// can tell when another run stored CI for another head since (SettleCI).
	CIRead *string `json:"ci_read,omitempty"`
	// CIReadRev travels with CIRead, never stored: the ContestRev of the CI summary
	// the run read, so only a run that read a contest can clear it (SettleCI).
	CIReadRev uint64 `json:"ci_read_rev,omitempty"`
	// CIReadBase travels with CIRead, never stored: the base branch of the CI
	// summary the run read, so a retarget is a conflict like a push (SettleCI).
	CIReadBase string `json:"ci_read_base,omitempty"`
	// AtPath travels only in a write-back, and is never stored: the run read this
	// item directly from GitHub at its repository and number just now and found the
	// same issue ID there (agent.confirmReturns), so the item is at that path even if
	// GitHub has not updated it since it was archived from its ID (MergeRunItems).
	AtPath bool `json:"at_path,omitempty"`
	// Relocate travels only in a write-back, and is never stored: the run observed
	// this item at this path while the store holds rows of the same GitHub issue ID
	// under other IDs (its repository renamed, maybe back), so the merge may move the
	// item's owner state here from the row that holds it (MergeRunItems), chosen
	// inside the store's transaction, where threads and archives are visible.
	Relocate bool `json:"relocate,omitempty"`
	// DirectAt is set by the run, never sent or stored: when it read these GitHub
	// fields directly (github.Client.FetchItem, Item, the contested-path read), zero
	// for a search hit or a stored copy. It travels with the snapshot, so whichever
	// stage replaces the fields replaces it too. A direct read is current: it wins a
	// same-second tie with any other copy (agent.newerState), and of two direct reads
	// naming different items at one path, the later one says which holds it (SeenAt).
	DirectAt time.Time `json:"-"`
	// SeenAt is set by the run, never sent or stored: when a direct read of this
	// path named this item, whichever snapshot supplies the write's state (a stored
	// row the read confirmed, say). Which item holds a path is decided by the latest
	// such read (agent.oneWritePerItem), apart from which version of it is newest.
	SeenAt time.Time `json:"-"`
}

// CISummary is the CI picture of one pull request's head commit: how many jobs
// succeeded and are still running, and every failed job, by name and link.
type CISummary struct {
	SHA string `json:"sha,omitempty"` // the commit the jobs ran on
	// Base is the pull request's base branch, read with SHA as its head ("" when
	// unknown, or the checks were not on the head read). Approve PR approves the
	// commit against this base and refuses if the pull request was retargeted.
	Base    string `json:"base,omitempty"`
	Passed  int    `json:"passed"`
	Pending int    `json:"pending"`
	// Failed names each failed job, in the order GitHub's checks were read (by name).
	// At most MaxCIFailedNames are kept, each at most MaxCINameBytes; FailedOmitted
	// counts the failed jobs past that bound.
	Failed []string `json:"failed,omitempty"`
	// FailedURLs holds, index for index with Failed, the link GitHub shows for that
	// job on the pull request (a status's target URL, such as a Prow job page, or a
	// check run's details URL); "" for none. It is a list beside Failed rather than
	// a field of each entry so the stored shape of Failed stays a list of names,
	// which an older web tier still reads. Read the pairs through FailedJobs, which
	// admits only http(s) links.
	FailedURLs    []string `json:"failed_urls,omitempty"`
	FailedOmitted int      `json:"failed_omitted,omitempty"`
	// Partial is set when part of the CI could not be read (check runs refused,
	// more jobs than were paged), so the counts may be short.
	Partial bool `json:"partial,omitempty"`
	// Stale marks a summary read before the item was hidden and not read again
	// since it was unhidden (UnhideItem): it may describe an older head commit, so
	// the page labels it as the last known result. Enrich's next read replaces it
	// (Equal tells the two apart, so an unchanged read is still written).
	Stale bool `json:"stale,omitempty"`
	// Contested marks a summary whose head is in doubt: an enrich write carried CI
	// for another head than the CI stored after its run read it (GitHubRef.CIRead),
	// so overlapping runs read different heads and which is the later is unknown.
	// The stored summary was kept, since a write never rolls the CI back to a head it
	// cannot show is later, the review badge shows nothing beside it
	// (WorkItem.ReviewState), whatever mark lands later, and the page labels it as
	// the last known result. The next enrich write made over it (its run read this
	// summary, contest included: CIRead and CIReadRev) clears it (SettleCI); Equal
	// tells it apart, so an unchanged read is still written.
	Contested bool `json:"contested,omitempty"`
	// ContestRev counts the contests recorded on this pull request's CI: SettleCI
	// raises it with each one and carries it across every other write, so it never
	// moves back. A write clears a contest only if its run read this revision
	// (GitHubRef.CIReadRev): a contest leaves the SHA as it was, so a run that read
	// the same summary before the contest would otherwise look as if it had read
	// it. Equal ignores it, since a fresh read never carries it.
	ContestRev uint64 `json:"contest_rev,omitempty"`
}

// CIJob is one failed job as FailedJobs returns it.
type CIJob struct {
	Name string
	URL  string // an absolute http(s) link, or "" for none
}

// Bounds on a stored CISummary.
const (
	MaxCIFailedNames = 50
	MaxCINameBytes   = 256
	MaxCIURLBytes    = 2048
	// MaxCIBaseBytes bounds a stored base branch name (git allows longer, GitHub's
	// interface not).
	MaxCIBaseBytes = 255
)

// BoundCIBase returns branch if it can be a stored base branch (at most
// MaxCIBaseBytes, no control characters or spaces), and "" otherwise.
func BoundCIBase(branch string) string {
	if len(branch) > MaxCIBaseBytes {
		return ""
	}
	for _, r := range branch {
		if r <= ' ' || r == 0x7f || r == utf8.RuneError {
			return ""
		}
	}
	return branch
}

// AddFailed records a failed job's name and link within the bounds. A link that is
// not an absolute http(s) URL, or is longer than MaxCIURLBytes, is stored as none.
func (c *CISummary) AddFailed(name, link string) {
	if len(c.Failed) >= MaxCIFailedNames {
		c.FailedOmitted++
		return
	}
	c.Failed = append(c.Failed, truncateUTF8(name, MaxCINameBytes))
	c.FailedURLs = append(c.FailedURLs, CIJobURL(link))
}

// FailedJobs returns each failed job with its link. The link is re-checked here,
// since the store holds whatever a run wrote, and a list misaligned with Failed
// leaves the unmatched jobs without one.
func (c *CISummary) FailedJobs() []CIJob {
	out := make([]CIJob, len(c.Failed))
	for i, name := range c.Failed {
		out[i].Name = name
		if i < len(c.FailedURLs) {
			out[i].URL = CIJobURL(c.FailedURLs[i])
		}
	}
	return out
}

// CIJobURL returns link if it is an absolute http or https URL with a host and at
// most MaxCIURLBytes, and "" otherwise. A CI link reaches a page's href.
func CIJobURL(link string) string {
	if link == "" || len(link) > MaxCIURLBytes {
		return ""
	}
	u, err := url.Parse(link)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return ""
	}
	return link
}

// Equal reports whether c and o summarize the same CI (nil only equals nil).
func (c *CISummary) Equal(o *CISummary) bool {
	if c == nil || o == nil {
		return c == o
	}
	return c.SHA == o.SHA && c.Base == o.Base && c.Passed == o.Passed && c.Pending == o.Pending &&
		c.FailedOmitted == o.FailedOmitted && c.Partial == o.Partial && c.Stale == o.Stale && c.Contested == o.Contested &&
		slices.Equal(c.Failed, o.Failed) && slices.Equal(c.FailedURLs, o.FailedURLs)
}

// LabelColor returns the GitHub color of the item's label name, normalized to six
// lowercase hex digits, or "" if none is stored or the stored value is not a color.
// The value reaches a stylesheet, so nothing else may pass.
func (g GitHubRef) LabelColor(name string) string {
	return NormalizeLabelColor(g.LabelColors[name])
}

// AuthorAvatarPath returns the author's avatar path (AuthorAvatar), or "" if none
// is stored or the stored value is not one NormalizeAvatarPath admits.
func (g GitHubRef) AuthorAvatarPath() string {
	return NormalizeAvatarPath(g.AuthorAvatar)
}

// maxAvatarIDDigits bounds the id in an avatar path: GitHub ids are int64s.
const maxAvatarIDDigits = 19

// NormalizeAvatarPath returns p if it is an avatar path on GitHub's avatar host,
// "u/" or "in/" followed by a decimal id, or "" otherwise. Nothing else can pass, so
// a run cannot point the page at another path or host through the stored value.
func NormalizeAvatarPath(p string) string {
	id, ok := strings.CutPrefix(p, "u/")
	if !ok {
		id, ok = strings.CutPrefix(p, "in/")
	}
	if !ok || id == "" || len(id) > maxAvatarIDDigits {
		return ""
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return ""
		}
	}
	return p
}

// NormalizeLabelColor returns c as six lowercase hex digits (a leading '#' is
// allowed), or "" if c is not a color in that form.
func NormalizeLabelColor(c string) string {
	c = strings.TrimPrefix(c, "#")
	if len(c) != 6 {
		return ""
	}
	for i := 0; i < len(c); i++ {
		switch b := c[i]; {
		case '0' <= b && b <= '9', 'a' <= b && b <= 'f', 'A' <= b && b <= 'F':
		default:
			return ""
		}
	}
	return strings.ToLower(c)
}

// Metadata is gofer's judgment about an item, derived from its Signals. The four
// axes are orthogonal, each normalized 0..1 and independently sortable; Rank is
// their weighted blend (the default "most important first"). It cannot be derived
// from the GitHub item alone.
type Metadata struct {
	// Score axes (0..1).
	Relevance  float64 `json:"relevance"`  // closeness to me / my active work
	Impact     float64 `json:"impact"`     // strategic / org importance
	Engagement float64 `json:"engagement"` // social heat: level + velocity
	Urgency    float64 `json:"urgency"`    // time pressure / someone blocked on me
	Rank       float64 `json:"rank"`       // weighted blend of the axes

	// Priority is a coarse, human-facing band derived from Rank.
	Priority Priority `json:"priority"`

	// Contributions explain the score: which signals drove which axis, so the
	// Rationale is derived rather than authored.
	Contributions []Contribution `json:"contributions,omitempty"`
	Rationale     string         `json:"rationale,omitempty"`

	Origin    string    `json:"origin"` // OriginAgent | OriginUser
	ScoredAt  time.Time `json:"scored_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// HiddenAt is when the user hid this item; zero means visible. Only the user
	// sets or clears it (HideItem, UnhideItem): a hidden item stays hidden however
	// it changes on GitHub, and carries no score while it does (see hide.go).
	HiddenAt time.Time `json:"hidden_at,omitempty"`

	// AwaitingRefresh marks an item the user unhid: it came back with no signals
	// or score, and the radar says it waits for the next refresh. A run owns
	// Metadata, so the refresh that writes the item back clears it.
	AwaitingRefresh bool `json:"awaiting_refresh,omitempty"`

	// CompletedAt is when the underlying GitHub item was closed or merged; zero
	// means still open. An agent sets it when the item leaves the open radar;
	// re-ingesting the item as open clears it, so a reopened item resurfaces.
	CompletedAt time.Time `json:"completed_at,omitempty"`
}

// Contribution is one explainable factor in a score: a signal's signed weight
// toward an axis, with a human-readable detail for the UI.
type Contribution struct {
	Axis   string  `json:"axis"`   // relevance | impact | engagement | urgency
	Signal string  `json:"signal"` // e.g. "review_requested", "comment_accel"
	Weight float64 `json:"weight"` // signed contribution
	Detail string  `json:"detail,omitempty"`
}

// WorkItem is one unit of work owned by a user.
type WorkItem struct {
	ID      string    `json:"id"`
	OwnerID string    `json:"owner_id"`
	Source  string    `json:"source"` // "github"
	Type    ItemType  `json:"type"`
	GitHub  GitHubRef `json:"github"`
	Signals Signals   `json:"signals"`          // observed facts that feed scoring
	Meta    Metadata  `json:"gofer"`            // gofer's judgment derived from Signals
	Thread  []Message `json:"thread,omitempty"` // assistive conversation (ported later)
	// ThreadReadThrough is the read cursor: the key (TurnKey) of the newest agent
	// turn the owner has seen, set when the thread page renders it (MarkRead). An
	// agent turn after it in the thread is "unread", so the radar can flag threads
	// with a response the user hasn't seen yet. Empty means never read; a key no
	// longer in the thread (it was cleared) reads as nothing seen.
	//
	// The cursor names a turn rather than a time because a reply's time is stamped
	// by the run that wrote it, and replies land out of order: a reply that arrives
	// after the page was built can carry an older time than the one shown.
	ThreadReadThrough string `json:"thread_read_through,omitempty"`
	// ThreadReadAt is the legacy, time-based read cursor: an agent reply newer than
	// it is unread. It applies only while ThreadReadThrough is empty, and gofer no
	// longer sets it.
	ThreadReadAt time.Time `json:"thread_read_at,omitempty"`
	// AddedAt is when the owner added this item by hand (Add Work, added.go); zero
	// for an item only the searches found. It is the owner's state, like the thread:
	// a run never sets or clears it (MergeRunItems). While the item is open, ingest
	// reads it directly instead of retiring it when the searches do not return it.
	AddedAt time.Time `json:"added_at,omitzero"`
	// AddedSeen is GitHub's update time of the open snapshot Add Work read before
	// the owner's add (worklist.AddItem), owner state like AddedAt and moving with
	// it: the version the owner saw open, on GitHub's clock. Ingest compares GitHub
	// states with it, never with AddedAt (gofer's clock, saved after the read
	// returned). Zero for an add saved before it was recorded.
	AddedSeen time.Time `json:"added_seen,omitzero"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Projected is set only on an item a run read cut to size (Project): it names
	// each cut field with a fingerprint of the value the run received, so the
	// write-back restores the stored value (MergeRunItems). It is never stored.
	Projected map[string]string `json:"projected,omitempty"`
}

// Signals are the observed FACTS about an item — measured, not judged. They are
// the inputs to scoring and are kept verbatim so an item can be re-scored when
// the weighting changes, and so any score can be explained. ObservedAt records
// the freshness of the measurement.
type Signals struct {
	// Relationship to the acting user (why it's on the radar).
	Reasons       []Reason `json:"reasons,omitempty"`        // review_requested | assignee | author | ...
	RelatedActive []string `json:"related_active,omitempty"` // IDs of my active items this overlaps
	// ReviewRequestedBy is the GitHub login that requested the user's review;
	// empty when none is pending. gofer derives ReviewRequestedByBot from it
	// against the configured bot list, so an automated assignment is not mistaken
	// for an explicit human request.
	ReviewRequestedBy    string `json:"review_requested_by,omitempty"`
	ReviewRequestedByBot bool   `json:"review_requested_by_bot,omitempty"`

	// Engagement / heat.
	Comments          int     `json:"comments"`
	Participants      int     `json:"participants"`
	Reactions         int     `json:"reactions"`
	InfluentialActors int     `json:"influential_actors"`
	InboundRefs       int     `json:"inbound_refs"`
	OtherReviewers    int     `json:"other_reviewers"`
	CommentVelocity   float64 `json:"comment_velocity"`
	CommentAccel      float64 `json:"comment_accel"`

	// Temporal.
	OpenedAt            time.Time `json:"opened_at"`
	LastActivityAt      time.Time `json:"last_activity_at"`
	AwaitingMeSince     time.Time `json:"awaiting_me_since"`
	AwaitingOthersSince time.Time `json:"awaiting_others_since"`
	DeadlineAt          time.Time `json:"deadline_at"`
	Reopened            bool      `json:"reopened"`
	// LastWord is the user's own comment or review when it is the last human word,
	// whoever's turn it is (see WorkItem.Waiting); nil otherwise.
	LastWord *LastWord `json:"last_word,omitempty"`
	// TeamConfirmed records the team review requests a refresh's
	// review-requested:@me search confirmed as the user's, so a later partial search
	// does not undo that while the same requests are outstanding.
	TeamConfirmed *TeamConfirmation `json:"team_confirmed,omitempty"`

	// Strategic context.
	RepoTier      int      `json:"repo_tier"`
	Labels        []string `json:"labels,omitempty"`
	Blocking      int      `json:"blocking"`
	RoadmapThemes []string `json:"roadmap_themes,omitempty"`

	// Soft / external (probabilistic; never treated as ground truth).
	Topics          []string `json:"topics,omitempty"`
	TrendScore      float64  `json:"trend_score"`
	DiffuseInterest float64  `json:"diffuse_interest"`

	// Proposed holds an LLM-proposed set of axes. It is an INPUT gofer ratifies
	// against the deterministic baseline; nil when no ranker has run.
	Proposed *AxisProposal `json:"proposed,omitempty"`

	// Research holds the discussion-derived per-axis re-weighting. Score
	// multiplies the foundation axes by these factors; nil when no research pass
	// has run.
	Research *ResearchAdjustment `json:"research,omitempty"`

	// Turn holds a model's reading of LastWord: whether the user still owes the next
	// step. Like Proposed and Research it is model-derived (KeepModelSignals); read it
	// through CurrentTurnReading, which drops a reading of a replaced last word.
	Turn *TurnReading `json:"turn,omitempty"`

	ObservedAt time.Time `json:"observed_at"` // freshness of this measurement
}

// Store is the owner-scoped persistence contract for work items. The cloud
// persistence backend will implement this without changing callers.
type Store interface {
	List(ctx context.Context, ownerID string) ([]WorkItem, error)
	// Upsert adds or replaces an owner's items, keyed by WorkItem.ID.
	// Implementations scope every item to ownerID so an agent cannot write another
	// user's data. It is a BLIND write: it replaces whatever is stored, so a caller
	// that read the items first can overwrite a change made in between. Use Update
	// to change items that already exist.
	Upsert(ctx context.Context, ownerID string, items ...WorkItem) error
	// Update atomically reads, changes and writes an owner's items. fn receives a
	// copy of the owner's current items and returns the items to write (added or
	// replaced by ID, as Upsert); no other write to the store interleaves between
	// the read and the write. fn must be quick and do no I/O. If fn returns an
	// error, nothing is written and Update returns it.
	Update(ctx context.Context, ownerID string, fn func(current []WorkItem) ([]WorkItem, error)) error
	// Get returns the owner's item with id, thread included; ok is false if the
	// owner has none. It reads that one item, never another owner's.
	Get(ctx context.Context, ownerID, id string) (item WorkItem, ok bool, err error)
	// Briefs returns the owner's items that q names, without their threads
	// (ApplyBriefQuery is the reference), reading no more than it returns. It backs
	// the bounded reads a run makes (SelectFrom).
	Briefs(ctx context.Context, ownerID string, q BriefQuery) ([]WorkItem, error)
}

// Lister enumerates stored items across all owners. It is a cross-owner
// CONTROL-PLANE read used by the staleness reconciler; the request path never
// uses it.
type Lister interface {
	All(ctx context.Context) (map[string][]WorkItem, error)
}

// OwnerLister names every owner with at least one stored item. It is a cross-owner
// CONTROL-PLANE read used by the scheduled refresh (ingest.Refresher), which needs
// only the owners, not their items; the request path never uses it.
type OwnerLister interface {
	Owners(ctx context.Context) ([]string, error)
}

// Ingestor starts the serialized agentic flow that backfills a user's work
// items. Implementations MUST be idempotent and MUST return promptly —
// EnsureBackfill is invoked from the request path when a worklist is empty, so it
// should enqueue work rather than block on it.
type Ingestor interface {
	EnsureBackfill(ctx context.Context, ownerID string) error
}
