package ghcomment

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// issueAPI answers the repository check (o/pub public, o/priv private, anything
// else 404) and GET /repos/o/pub/issues/{n} with issues[n] or a 404.
func issueAPI(t *testing.T, issues map[string]string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/pub":
			_, _ = w.Write([]byte(`{"full_name":"O/Pub","private":false}`))
		case "/repos/o/priv":
			_, _ = w.Write([]byte(`{"full_name":"o/priv","private":true}`))
		default:
			if body, ok := issues[r.URL.Path]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"Not Found"}`))
		}
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, nil)
}

func TestIssue(t *testing.T) {
	c := issueAPI(t, map[string]string{
		"/repos/O/Pub/issues/5": `{"id":905,"number":5,"title":"Fix it","html_url":"https://github.com/O/Pub/pull/5","state":"open","draft":true,
			"repository_url":"https://api.github.com/repos/O/Pub","user":{"login":"alice","avatar_url":"https://avatars.githubusercontent.com/u/9?v=4"},
			"assignees":[{"login":"bob"}],"labels":[{"name":"bug","color":"d73a4a"}],"pull_request":{"merged_at":null}}`,
		"/repos/O/Pub/issues/6": `{"number":7,"state":"open","repository_url":"https://api.github.com/repos/O/Pub"}`,
	})
	is, err := c.Issue(context.Background(), token, "o/pub", 5)
	if err != nil {
		t.Fatal(err)
	}
	if is.ID != 905 || is.Repo != "O/Pub" || is.Number != 5 || !is.PullRequest || !is.Draft || is.Merged || is.Author != "alice" ||
		len(is.Assignees) != 1 || len(is.Labels) != 1 || is.URL != "https://github.com/O/Pub/pull/5" {
		t.Errorf("issue: %+v", is)
	}
	for _, tc := range []struct {
		repo string
		n    int
		want error
	}{
		{"o/priv", 1, ErrNotPublic},
		{"o/gone", 1, ErrNotPublic},
		{"o/pub", 404, ErrIssueNotFound},
		{"o/pub", 0, ErrIssueNotFound},
		{"bad name", 1, ErrInvalidRepo},
	} {
		if _, err := c.Issue(context.Background(), token, tc.repo, tc.n); !errors.Is(err, tc.want) {
			t.Errorf("%s#%d: %v, want %v", tc.repo, tc.n, err, tc.want)
		}
	}
	// An answer naming another item is refused.
	if _, err := c.Issue(context.Background(), token, "o/pub", 6); err == nil {
		t.Error("an answer for another number was accepted")
	}
}
