package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/jackfrancis/gofer/internal/github/githubtest"
	"github.com/jackfrancis/gofer/internal/worklist"
)

func TestItem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/priv":
			_, _ = w.Write([]byte(`{"id":2,"full_name":"o/priv","private":true}`))
		case "/repos/o/r/issues/5":
			_, _ = w.Write([]byte(`{"number":5,"title":"T","html_url":"https://github.com/o/r/pull/5","state":"open","draft":true,
				"repository_url":"https://api.github.com/repos/o/r","user":{"login":"other"},"assignees":[{"login":"Me"}],"pull_request":{"url":"x"}}`))
		case "/repos/o/r/issues/6":
			w.WriteHeader(http.StatusGone)
		case "/repos/o/r/issues/7":
			w.WriteHeader(http.StatusInternalServerError)
		case "/repos/o/r/issues/8":
			http.Redirect(w, r, "/repos/o/moved/issues/41", http.StatusMovedPermanently)
		case "/repos/o/r/issues/9":
			http.Redirect(w, r, "/repositories/2/issues/41", http.StatusMovedPermanently)
		case "/repositories/2":
			_, _ = w.Write([]byte(`{"id":2,"full_name":"o/priv","private":true}`))
		case "/repos/o/r/issues/10":
			http.Redirect(w, r, "/repos/o/flaky/issues/3", http.StatusMovedPermanently)
		case "/repos/o/flaky":
			w.WriteHeader(http.StatusInternalServerError)
		case "/repos/o/r/issues/11":
			http.Redirect(w, r, "/repositories/3/issues/11", http.StatusTemporaryRedirect)
		case "/repositories/3":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"Resource not accessible by integration"}`))
		case "/repos/o/r/issues/12":
			http.Redirect(w, r, "/user", http.StatusFound)
		case "/repos/o/r/issues/13":
			_, _ = w.Write([]byte(`{"number":13,"repository_url":"https://api.github.com/repos/o/r"}`))
		case "/repos/o/r/issues/14":
			http.Redirect(w, r, "/repositories/4/issues/14", http.StatusMovedPermanently)
		case "/repositories/4":
			w.WriteHeader(http.StatusNotFound)
		case "/repos/o/moved/issues/41":
			_, _ = w.Write([]byte(`{"number":41,"state":"open","repository_url":"https://api.github.com/repos/o/moved"}`))
		default:
			githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) }).ServeHTTP(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.Client(), srv.URL)
	it, err := c.Item(context.Background(), "tok", "o/r", 5, "me")
	if err != nil {
		t.Fatal(err)
	}
	if it.ID != "github:o/r#5" || !it.GitHub.Draft || it.Type != worklist.TypePullRequest ||
		!slices.Equal(it.Signals.Reasons, []worklist.Reason{worklist.ReasonAdded, worklist.ReasonAssignee}) {
		t.Errorf("item: %+v", it)
	}
	for _, tc := range []struct {
		repo string
		n    int
		gone bool
	}{
		{"o/r", 4, true},    // 404
		{"o/r", 6, true},    // 410
		{"o/priv", 1, true}, // private
		{"o/r", 7, false},   // a server error says nothing
		{"o/r", 8, true},    // transferred to another number on a public repository
		{"o/r", 9, true},    // transferred to a private repository
		{"o/r", 10, false},  // transferred where visibility could not be confirmed
		{"o/r", 11, false},  // transferred where the token was refused access (403)
		{"o/r", 12, false},  // a redirect naming no repository is refused, not proof
		{"o/r", 13, false},  // an answer with no state
		{"o/r", 14, true},   // transferred to a repository GitHub answers 404 for
		{"not a repo", 1, true},
	} {
		_, err := c.Item(context.Background(), "tok", tc.repo, tc.n, "me")
		if err == nil || errors.Is(err, ErrItemGone) != tc.gone {
			t.Errorf("%s#%d: %v, gone want %v", tc.repo, tc.n, err, tc.gone)
		}
	}
}
