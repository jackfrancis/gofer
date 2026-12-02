package comment

import (
	"context"

	"github.com/jackfrancis/gofer/internal/auth"
	"github.com/jackfrancis/gofer/internal/ghcomment"
	"github.com/jackfrancis/gofer/internal/vault"
)

// ReadCredentials vends the user's read credential (auth.Handler.Credential), never
// the write grant.
type ReadCredentials interface {
	Credential(ctx context.Context, userID, provider string, req auth.VendRequest) (vault.Credential, error)
}

// IssueReader reads one issue or pull request (ghcomment.Client.Issue).
type IssueReader interface {
	Issue(ctx context.Context, token, repo string, number int) (ghcomment.Issue, error)
}

// Finder reads one issue or pull request on a public repository with the user's
// read credential, for Add Work. It needs no write grant, so it works whether or not
// commenting is configured.
type Finder struct {
	creds ReadCredentials
	gh    IssueReader
}

// NewFinder builds a Finder.
func NewFinder(creds ReadCredentials, gh IssueReader) *Finder {
	return &Finder{creds: creds, gh: gh}
}

// FindWork reads repo#number as the user. A user with no usable read credential
// gets vault.ErrSignInRequired (or the vault's own error).
func (f *Finder) FindWork(ctx context.Context, userID, repo string, number int) (ghcomment.Issue, error) {
	cred, err := f.creds.Credential(ctx, userID, "github", auth.VendRequest{})
	if err != nil {
		return ghcomment.Issue{}, err
	}
	return f.gh.Issue(ctx, cred.AccessToken, repo, number)
}
