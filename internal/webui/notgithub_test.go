package webui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// notGitHubPipeline answers the empty radar's backfill as the Ingestor does for an
// account that is not GitHub's: nothing dispatched, and BackfillFailure says why.
type notGitHubPipeline struct{ recordPipeline }

func (notGitHubPipeline) BackfillFailure(context.Context, string) (bool, string, error) {
	return true, ingest.NotGitHubAccount, nil
}

type providerList []string

func (p providerList) Providers() []string { return p }

// A Google or Microsoft session has no GitHub work, so retrying is pointless: the radar
// offers GitHub sign-in (which replaces the session) when it is enabled, and otherwise
// says an operator must enable it. Never "Try again".
func TestRadarOffersGitHubSignInToOtherAccounts(t *testing.T) {
	user := &session.User{ID: "google:7", Provider: "google", Name: "G"}
	for _, tc := range []struct {
		providers providerList
		link      bool
	}{
		{providerList{"github", "google"}, true},
		{providerList{"google"}, false},
	} {
		h := New(fakeSessions{user}, worklist.NewMemoryStore(), &notGitHubPipeline{}, tc.providers, true, nil)
		rec := httptest.NewRecorder()
		h.Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		body := rec.Body.String()
		if !strings.Contains(body, "gofer needs a GitHub account") || !strings.Contains(body, "signed in with Google") {
			t.Fatalf("providers %v: no explanation:\n%s", tc.providers, body)
		}
		if got := strings.Contains(body, `href="/auth/github/login">Sign in with GitHub</a>`); got != tc.link {
			t.Errorf("providers %v: GitHub sign-in link shown = %v, want %v", tc.providers, got, tc.link)
		}
		if !tc.link && !strings.Contains(body, "Ask its operator to enable it") {
			t.Errorf("providers %v: does not say GitHub sign-in must be enabled", tc.providers)
		}
		if strings.Contains(body, "Try again") || strings.Contains(body, "Something went wrong") {
			t.Errorf("providers %v: offers a retry that cannot help", tc.providers)
		}
	}
}

// A GitHub account's failed backfill still shows its reason and a retry.
func TestRadarFailedBackfillForGitHubAccounts(t *testing.T) {
	out := renderPage(t, pageData{View: "error", User: &session.User{Provider: "github"}, Message: "the runtime fell over"})
	if !strings.Contains(out, "the runtime fell over") || !strings.Contains(out, "Try again") || strings.Contains(out, "needs a GitHub account") {
		t.Fatalf("failed backfill page:\n%s", out)
	}
}
