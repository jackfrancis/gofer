package ghcomment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// This file is the pending review (ADR 0010): gofer creates a review with no event,
// which GitHub keeps PENDING, visible only to its author until they submit it, on
// GitHub or, on their explicit click, through gofer (SubmitReview). It adds six calls
// to the client, on a public repository only:
//
//   - GET /repos/{repo}/pulls/{n}/reviews, to find a pending review already there;
//   - GET /repos/{repo}/pulls/{n}/files, to check the commented files' patches are
//     still the ones the comments were anchored to;
//   - GET /repos/{repo}/pulls/{n}, for its state, head commit and base branch, read
//     last, right before the write;
//   - POST /repos/{repo}/pulls/{n}/reviews, with no event;
//   - GET /repos/{repo}/pulls/{n}/reviews/{id}, to find the review gofer created
//     still pending, with the body it was created with;
//   - POST /repos/{repo}/pulls/{n}/reviews/{id}/events, to submit it with that body.

// Bounds on a pending review.
const (
	// MaxReviewComments is the most inline comments one review may carry.
	MaxReviewComments = 50
	// maxReviewPages bounds how many pages (of 100) of reviews are read to look for
	// a pending one.
	maxReviewPages = 10
	// filesPerPage and maxFilePages bound the files read to check patches: GitHub
	// lists at most 3000 files. maxFilesPageBytes bounds one page, patches included.
	filesPerPage      = 50
	maxFilePages      = 60
	maxFilesPageBytes = 8 << 20
)

// Errors a caller distinguishes.
var (
	// ErrHeadMoved means the pull request changed under the draft: its head is no
	// longer the commit the comments are anchored to, its base branch is not the one
	// they were drafted against, or a commented file's patch is not the one they were
	// anchored to (a related change merged into the base moved the merge base). The
	// lines may mean something else now. For Approve PR (Approvable), its head or
	// base branch is no longer the one the user saw when they confirmed.
	ErrHeadMoved = errors.New("the pull request changed since the draft")
	// ErrNotOpen means the pull request is closed or merged.
	ErrNotOpen = errors.New("the pull request is not open")
	// ErrPendingExists means the user already has a pending review on the pull
	// request; GitHub allows one, and its REST API cannot add to it.
	ErrPendingExists = errors.New("a pending review already exists")
	// ErrReviewGone means the review gofer created is no longer pending: GitHub
	// shows it submitted, so there is nothing to submit.
	ErrReviewGone = errors.New("the review is no longer pending")
	// ErrReviewUnseen means GitHub did not show the review (404): it was discarded,
	// or the access gofer holds now cannot read it (a pending review is visible to
	// its author only). gofer cannot tell which, so it records nothing.
	ErrReviewUnseen = errors.New("the pending review could not be seen")
	// ErrReviewEdited means the pending review's summary is no longer the text gofer
	// created it with: it was edited on GitHub, and gofer submits only the text the
	// user confirmed here.
	ErrReviewEdited = errors.New("the pending review's summary was edited")
)

// ReviewComment is one inline comment of a pending review.
type ReviewComment struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Side string `json:"side"`
	Body string `json:"body"`
}

// Review is a pending review to create: the head commit and base branch it is
// anchored to, its summary and inline comments, and, for every commented file, the
// PatchDigest of the patch the comments were anchored to.
type Review struct {
	Commit   string
	BaseRef  string
	Body     string
	Comments []ReviewComment
	Patches  map[string]string // path -> PatchDigest
	// Diff, when set, is the DiffDigest of the whole diff the review approves (ADR
	// 0010): PendingReview reads every file and refuses (ErrHeadMoved) unless the
	// pull request still shows exactly that diff.
	Diff string
}

// File is one changed file as the pull request's files list names it.
type File struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename"`
	Status           string `json:"status"`
	SHA              string `json:"sha"`
	Patch            string `json:"patch"`
}

// DiffDigest identifies a pull request's diff as GitHub lists its files: hex SHA-256
// over the files sorted by path, one JSON line each of [path, previous path, status,
// blob SHA, SHA-256 of the patch]. The workload records it when a review reads the
// diff (github.DiffDigest computes the same), and PendingReview compares it.
func DiffDigest(files []File) string {
	sorted := append([]File(nil), files...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Filename < sorted[j].Filename })
	h := sha256.New()
	for _, f := range sorted {
		line, _ := json.Marshal([]string{f.Filename, f.PreviousFilename, f.Status, f.SHA, PatchDigest(f.Patch)})
		h.Write(append(line, '\n'))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PatchDigest identifies one file's patch as GitHub lists it on the pull request's
// files: hex SHA-256 of the patch text. The workload records it when it drafts
// (worklist.PatchDigest computes the same), and PendingReview compares it.
func PatchDigest(patch string) string {
	sum := sha256.Sum256([]byte(patch))
	return hex.EncodeToString(sum[:])
}

// PendingReview creates rv as a PENDING review on repo's pull request number. First
// it checks the repository is public, the token's scopes are still exactly
// public_repo (ErrTokenScopes), and the user has no pending review there. Then
// it checks every commented file's patch is still the one its comments were anchored
// to, so a change merged into the base that moved the merge base refuses the review,
// while one that left these files' hunks alone does not. Last, as close to the write
// as the API allows, it checks the pull request is open with its head still
// rv.Commit and its base branch still rv.BaseRef. GitHub takes commit_id as an
// anchor, not a precondition (it accepts an older commit), so these checks are
// gofer's. It returns the review's web URL when GitHub gave one. A POST whose answer
// was lost, or that got a server error, is ErrOutcomeUnknown.
func (c *Client) PendingReview(ctx context.Context, token, repo string, number int, rv Review) (string, error) {
	if number <= 0 {
		return "", errors.New("github: no pull request number")
	}
	if rv.Commit == "" || rv.BaseRef == "" {
		return "", errors.New("github: no commit and base branch to anchor the review to")
	}
	if strings.TrimSpace(rv.Body) == "" && len(rv.Comments) == 0 {
		return "", errors.New("github: an empty review")
	}
	if len(rv.Body) > MaxBodyBytes || len(rv.Comments) > MaxReviewComments {
		return "", errors.New("github: the review is too large")
	}
	want := map[string]string{}
	for _, cm := range rv.Comments {
		if cm.Path == "" || cm.Line < 1 || (cm.Side != "RIGHT" && cm.Side != "LEFT") || cm.Body == "" || len(cm.Body) > MaxBodyBytes {
			return "", errors.New("github: an invalid review comment")
		}
		d := rv.Patches[cm.Path]
		if d == "" {
			return "", errors.New("github: a review comment on a file with no patch to check")
		}
		want[cm.Path] = d
	}
	canon, err := c.writeRepo(ctx, token, repo)
	if err != nil {
		return "", err
	}
	pull := "/repos/" + canon + "/pulls/" + strconv.Itoa(number)
	pending, err := c.hasPendingReview(ctx, token, pull)
	if err != nil {
		return "", err
	}
	if pending {
		return "", ErrPendingExists
	}
	if err := c.checkRevision(ctx, token, pull, rv, want); err != nil {
		return "", err
	}
	// No "event": GitHub creates the review PENDING.
	payload, err := json.Marshal(struct {
		CommitID string          `json:"commit_id"`
		Body     string          `json:"body,omitempty"`
		Comments []ReviewComment `json:"comments,omitempty"`
	}{rv.Commit, rv.Body, rv.Comments})
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, token, http.MethodPost, pull+"/reviews", payload, http.StatusOK)
	if err != nil && !errors.Is(err, errBodyLost) {
		return "", err
	}
	var out struct {
		HTMLURL string `json:"html_url"`
		State   string `json:"state"`
	}
	_ = json.Unmarshal(resp, &out)
	if u, perr := url.Parse(out.HTMLURL); perr != nil || u.Scheme != "https" {
		out.HTMLURL = ""
	}
	if out.State != "" && !strings.EqualFold(out.State, "PENDING") {
		// GitHub never submits a review without an event; say so if it ever did.
		return out.HTMLURL, fmt.Errorf("github: the review was created %s, not pending", strings.ToLower(out.State))
	}
	return out.HTMLURL, nil
}

// Submission submits a pending review gofer created (ADR 0010). GitHub's submit
// sets the review's body to the one it is sent, and its own "Finish your review"
// dialog can send an empty one, so gofer sends the body the review was created with.
type Submission struct {
	ReviewID int64
	Body     string
	// Approve submits it as an approval (event APPROVE); otherwise it is submitted as
	// a comment (event COMMENT).
	Approve bool
	// Commit, BaseRef and Diff (a DiffDigest), when Diff is set, are the revision the
	// body's approval commands are of: it is submitted only while the pull request is
	// open with that head, base branch and whole diff, whatever the event, since a bot
	// such as Prow acts on /approve in a review body whether or not GitHub records an
	// approval. Approve requires them.
	Commit, BaseRef, Diff string
}

// SubmitReview submits the pending review s.ReviewID on repo's pull request number,
// with s.Body. First it checks the repository is public and the token's scopes are
// still exactly public_repo (ErrTokenScopes). Then it reads the review: it must be
// visible (ErrReviewUnseen: discarded, or unreadable with this access) and still
// pending (ErrReviewGone: submitted) with exactly s.Body as its body
// (ErrReviewEdited), so gofer never replaces text the user changed on GitHub. For a
// body carrying approval commands (s.Diff set), whatever the event, it then checks the
// revision as PendingReview does (ErrHeadMoved, ErrNotOpen), which can page through
// the whole diff, and reads the review again
// after that, right before the submit, so an edit made during the walk is not
// overwritten. GitHub offers no precondition on the submit, so an edit in the moment
// between that last read and the POST can still be replaced: the check is as close
// to the write as the API allows, no more. Inline comments are left as they stand on
// GitHub. It returns the review's web URL when GitHub gave one. A POST whose answer
// was lost, or that got a server error, is ErrOutcomeUnknown.
func (c *Client) SubmitReview(ctx context.Context, token, repo string, number int, s Submission) (string, error) {
	if number <= 0 || s.ReviewID <= 0 {
		return "", errors.New("github: no pull request and review to submit")
	}
	if strings.TrimSpace(s.Body) == "" || len(s.Body) > MaxBodyBytes {
		return "", fmt.Errorf("github: a submitted review's summary must be 1 to %d bytes", MaxBodyBytes)
	}
	if (s.Approve || s.Diff != "") && (s.Commit == "" || s.BaseRef == "" || s.Diff == "") {
		return "", errors.New("github: no reviewed revision to approve")
	}
	canon, err := c.writeRepo(ctx, token, repo)
	if err != nil {
		return "", err
	}
	pull := "/repos/" + canon + "/pulls/" + strconv.Itoa(number)
	review := pull + "/reviews/" + strconv.FormatInt(s.ReviewID, 10)
	if err := c.checkPendingBody(ctx, token, review, s.Body); err != nil {
		return "", err
	}
	if s.Diff != "" {
		if err := c.checkRevision(ctx, token, pull, Review{Commit: s.Commit, BaseRef: s.BaseRef, Diff: s.Diff}, map[string]string{}); err != nil {
			return "", err
		}
		// The diff walk can take a while: read the review again, last, so an edit
		// made meanwhile is seen.
		if err := c.checkPendingBody(ctx, token, review, s.Body); err != nil {
			return "", err
		}
	}
	event := "COMMENT"
	if s.Approve {
		event = "APPROVE"
	}
	payload, err := json.Marshal(struct {
		Body  string `json:"body"`
		Event string `json:"event"`
	}{s.Body, event})
	if err != nil {
		return "", err
	}
	resp, err := c.do(ctx, token, http.MethodPost, review+"/events", payload, http.StatusOK)
	if err != nil && !errors.Is(err, errBodyLost) {
		return "", err
	}
	var out struct {
		HTMLURL string `json:"html_url"`
	}
	_ = json.Unmarshal(resp, &out)
	if u, perr := url.Parse(out.HTMLURL); perr != nil || u.Scheme != "https" {
		out.HTMLURL = ""
	}
	return out.HTMLURL, nil
}

// checkPendingBody reads the review (its API path) and checks it is visible
// (ErrReviewUnseen), pending, and has body (ErrReviewEdited). Only a state GitHub
// gives a submitted review is ErrReviewGone, which retires the receipt for good; a
// missing or unrecognized state is an error that leaves it retryable.
func (c *Client) checkPendingBody(ctx context.Context, token, review, body string) error {
	raw, err := c.do(ctx, token, http.MethodGet, review, nil, http.StatusOK)
	var se *StatusError
	if errors.As(err, &se) && se.Status == http.StatusNotFound {
		return ErrReviewUnseen
	}
	if err != nil {
		return err
	}
	var cur struct {
		State string `json:"state"`
		Body  string `json:"body"`
	}
	if err := json.Unmarshal(raw, &cur); err != nil {
		return errors.New("github: unreadable review")
	}
	switch strings.ToUpper(cur.State) {
	case "PENDING":
	case "APPROVED", "COMMENTED", "CHANGES_REQUESTED", "DISMISSED":
		return ErrReviewGone
	default:
		return errors.New("github: the review's state is unknown")
	}
	if lf(cur.Body) != lf(body) {
		return ErrReviewEdited
	}
	return nil
}

// lf normalizes line endings, so a body GitHub returns with CRLF compares equal to
// the LF text gofer sent.
func lf(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

// checkRevision checks the pull request still stands where rv is anchored: every
// path in want still has the patch of that PatchDigest (for an approval, rv.Diff, the
// whole diff is still the one approved, which covers them), and, read after the
// files, the pull request is open with head rv.Commit and base branch rv.BaseRef (for
// an approval, with the base commit unmoved since the files were read, re-read if it
// moved). ErrHeadMoved or ErrNotOpen when it does not.
func (c *Client) checkRevision(ctx context.Context, token, pull string, rv Review, want map[string]string) error {
	for attempt := 1; ; attempt++ {
		read, baseSHA := -1, "" // for an approval: files read and the base commit they were read against
		var err error
		if rv.Diff != "" {
			// An approval: the whole diff must still be the one reviewed, and that read
			// covers the commented files' patches too.
			if read, baseSHA, err = c.checkDiff(ctx, token, pull, rv.Diff, want); err != nil {
				return err
			}
		} else if err := c.checkPatches(ctx, token, pull, want); err != nil {
			return err
		}
		// The pull request is read after the lists are paged, right before the POST, so
		// its state, head and base are as fresh as the API lets gofer check. A push since
		// the files were read shows here as a new head.
		pr, err := c.readPull(ctx, token, pull)
		if err != nil {
			return err
		}
		if !strings.EqualFold(pr.State, "open") {
			return ErrNotOpen
		}
		if !strings.EqualFold(pr.Head.SHA, rv.Commit) || pr.Base.Ref != rv.BaseRef || (read >= 0 && pr.ChangedFiles != read) {
			return ErrHeadMoved
		}
		// For an approval, the base commit must not have moved since the files were
		// read: a stacked dependency merged in between changes a patch without moving
		// the head, the base's name or the file count. If it moved, read the diff again
		// against the new base: an unrelated advance leaves the digest as it was.
		if rv.Diff == "" || strings.EqualFold(pr.Base.SHA, baseSHA) {
			break
		}
		if attempt == maxDiffAttempts {
			return errors.New("github: the base branch kept moving while gofer checked the approved diff; nothing was sent, try again in a moment")
		}
	}
	return nil
}

// checkPatches pages the pull request's files until every path in want is found,
// and refuses (ErrHeadMoved) if one is gone from the diff, has no patch now, or has a
// patch whose PatchDigest differs. A list too long to read whole is an error, never a
// pass.
func (c *Client) checkPatches(ctx context.Context, token, pull string, want map[string]string) error {
	if len(want) == 0 {
		return nil
	}
	left := len(want)
	for page := 1; page <= maxFilePages; page++ {
		raw, err := c.doLimit(ctx, token, http.MethodGet, pull+"/files?per_page="+strconv.Itoa(filesPerPage)+"&page="+strconv.Itoa(page), nil, http.StatusOK, maxFilesPageBytes)
		if err != nil {
			return err
		}
		var files []struct {
			Filename string `json:"filename"`
			Patch    string `json:"patch"`
		}
		if err := json.Unmarshal(raw, &files); err != nil {
			return errors.New("github: unreadable file list")
		}
		for _, f := range files {
			d, ok := want[f.Filename]
			if !ok {
				continue
			}
			if f.Patch == "" || PatchDigest(f.Patch) != d {
				return ErrHeadMoved
			}
			delete(want, f.Filename)
			left--
		}
		if left == 0 {
			return nil
		}
		if len(files) < filesPerPage {
			return ErrHeadMoved // a commented file is no longer in the diff
		}
	}
	return errors.New("github: too many files to check the commented ones")
}

// diffFilesPerPage and maxDiffFilePages read an approved diff exactly as the
// workload's github.PullDiff reads the diff it records: 100 files a page, up to the
// 3000 GitHub lists, complete only when as many files were read as the pull request
// reports (changed_files). The same boundary on both sides means a comparison the
// workload read whole is read whole here too, and one it could not is never offered.
const (
	diffFilesPerPage = 100
	maxDiffFilePages = 30
	// maxDiffAttempts bounds re-reading an approved diff while the base commit moves.
	maxDiffAttempts = 3
)

// checkDiff reads the pull request's changed-file count, then every file, and
// refuses (ErrHeadMoved) unless they are all of them, their DiffDigest is diff, and
// every path in want is among them with a patch of that PatchDigest. It returns how
// many files it read, which the caller checks against the pull request's count
// again right before the write. A list longer than GitHub lists is an error, never
// a pass.
func (c *Client) checkDiff(ctx context.Context, token, pull, diff string, want map[string]string) (int, string, error) {
	pr, err := c.readPull(ctx, token, pull)
	if err != nil {
		return 0, "", err
	}
	if pr.ChangedFiles > diffFilesPerPage*maxDiffFilePages {
		// The approved diff was read whole, so it was within the cap: this is another
		// diff now, and the draft is out of date.
		return 0, "", ErrHeadMoved
	}
	var all []File
	for page := 1; page <= maxDiffFilePages && len(all) < pr.ChangedFiles; page++ {
		raw, err := c.doLimit(ctx, token, http.MethodGet, pull+"/files?per_page="+strconv.Itoa(diffFilesPerPage)+"&page="+strconv.Itoa(page), nil, http.StatusOK, maxFilesPageBytes)
		if err != nil {
			return 0, "", err
		}
		var files []File
		if err := json.Unmarshal(raw, &files); err != nil {
			return 0, "", errors.New("github: unreadable file list")
		}
		all = append(all, files...)
		if len(files) < diffFilesPerPage {
			break
		}
	}
	if len(all) != pr.ChangedFiles || DiffDigest(all) != diff {
		return 0, "", ErrHeadMoved
	}
	found := 0
	for _, f := range all {
		d, ok := want[f.Filename]
		if !ok {
			continue
		}
		if f.Patch == "" || PatchDigest(f.Patch) != d {
			return 0, "", ErrHeadMoved
		}
		found++
	}
	if found != len(want) {
		return 0, "", ErrHeadMoved // a commented file is not in the diff
	}
	return len(all), pr.Base.SHA, nil
}

// pullState is what PendingReview checks on the pull request.
type pullState struct {
	State string `json:"state"`
	Head  struct {
		SHA string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"base"`
	ChangedFiles int `json:"changed_files"`
}

// readPull reads the pull request (its API path).
func (c *Client) readPull(ctx context.Context, token, pull string) (pullState, error) {
	raw, err := c.do(ctx, token, http.MethodGet, pull, nil, http.StatusOK)
	if err != nil {
		return pullState{}, err
	}
	var pr pullState
	if err := json.Unmarshal(raw, &pr); err != nil {
		return pullState{}, errors.New("github: unreadable pull request")
	}
	return pr, nil
}

// hasPendingReview reports whether the pull request (its API path) has a pending
// review. GitHub lists a pending review only to its author, so any one is the
// user's own.
func (c *Client) hasPendingReview(ctx context.Context, token, pull string) (bool, error) {
	for page := 1; page <= maxReviewPages; page++ {
		raw, err := c.do(ctx, token, http.MethodGet, pull+"/reviews?per_page=100&page="+strconv.Itoa(page), nil, http.StatusOK)
		if err != nil {
			return false, err
		}
		var reviews []struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(raw, &reviews); err != nil {
			return false, errors.New("github: unreadable review list")
		}
		for _, r := range reviews {
			if strings.EqualFold(r.State, "PENDING") {
				return true, nil
			}
		}
		if len(reviews) < 100 {
			return false, nil
		}
	}
	// Too many reviews to tell: refuse rather than risk GitHub's refusal halfway.
	return false, errors.New("github: too many reviews to check for a pending one")
}
