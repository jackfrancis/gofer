package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackfrancis/gofer/internal/github"
	"github.com/jackfrancis/gofer/internal/github/githubtest"
)

// The membership tool reads kubernetes/org's two config files once per run, through
// the public-only client, and reports each login per organization, case-insensitively.
func TestK8sMembershipTool(t *testing.T) {
	var reads atomic.Int32
	var sigsDown atomic.Bool
	srv := httptest.NewServer(githubtest.PublicRepos(func(w http.ResponseWriter, r *http.Request) {
		var body string
		switch r.URL.Path {
		case "/repos/kubernetes/org/contents/config/kubernetes/org.yaml":
			body = "admins:\n- Owner\nmembers:\n- K8sDev\n- both\n"
		case "/repos/kubernetes/org/contents/config/kubernetes-sigs/org.yaml":
			if sigsDown.Load() {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			body = "admins: []\nmembers:\n- sigsdev\n- both\n"
		default:
			http.NotFound(w, r)
			return
		}
		reads.Add(1)
		enc := base64.StdEncoding.EncodeToString([]byte(body))
		_, _ = w.Write([]byte(`{"type":"file","encoding":"base64","content":"` + enc + `"}`))
	}))
	defer srv.Close()

	box := newGitHubToolBox(github.NewClient(srv.Client(), srv.URL), "tok", "o/r")
	ctx := context.Background()
	got, err := box.Invoke(ctx, k8sMembershipTool, json.RawMessage(`{"logins":["k8sdev","@SigsDev","both","owner","newcomer","not a login","dependabot[bot]","@Dependabot[BOT]","both[bot]","[bot]"]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"- @k8sdev: kubernetes: listed as a member; kubernetes-sigs: not listed\n",
		"- @SigsDev: kubernetes: not listed; kubernetes-sigs: listed as a member\n",
		"- @both: kubernetes: listed as a member; kubernetes-sigs: listed as a member\n",
		"- @owner: kubernetes: listed as an admin; kubernetes-sigs: not listed\n",
		"- @newcomer: kubernetes: not listed; kubernetes-sigs: not listed\n",
		`- "not a login": not a GitHub login`,
		"- @dependabot[bot] (a GitHub App bot account, not a user): kubernetes: not listed; kubernetes-sigs: not listed\n",
		// The suffix in any case, the login shown as written.
		"- @Dependabot[BOT] (a GitHub App bot account, not a user): kubernetes: not listed; kubernetes-sigs: not listed\n",
		// An App's bot is never the user whose login it shares a prefix with.
		"- @both[bot] (a GitHub App bot account, not a user): kubernetes: not listed; kubernetes-sigs: not listed\n",
		`- "[bot]": not a GitHub login`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if _, err := box.Invoke(ctx, k8sMembershipTool, json.RawMessage(`{"logins":["k8sdev"]}`)); err != nil {
		t.Fatal(err)
	}
	if n := reads.Load(); n != 2 {
		t.Errorf("config files read %d times over two calls, want 2", n)
	}

	// A file that cannot be read is unknown, never "not a member", and is tried again.
	sigsDown.Store(true)
	fresh := newGitHubToolBox(github.NewClient(srv.Client(), srv.URL), "tok", "o/r")
	got, err = fresh.Invoke(ctx, k8sMembershipTool, json.RawMessage(`{"logins":["sigsdev"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "kubernetes-sigs: unknown") || strings.Contains(got, "kubernetes-sigs: not listed") {
		t.Errorf("unreadable org reported as:\n%s", got)
	}
	sigsDown.Store(false)
	if got, _ = fresh.Invoke(ctx, k8sMembershipTool, json.RawMessage(`{"logins":["sigsdev"]}`)); !strings.Contains(got, "kubernetes-sigs: listed as a member") {
		t.Errorf("after the file came back:\n%s", got)
	}

	for _, args := range []string{`{}`, `{"logins":[]}`, `{"logins":[` + strings.Repeat(`"a",`, 20) + `"a"]}`} {
		if _, err := box.Invoke(ctx, k8sMembershipTool, json.RawMessage(args)); err == nil {
			t.Errorf("%s: no error", args)
		}
	}
}

// The discussion names who opened the item and GitHub's association for each
// author, so a question about them starts from facts, not the description's text.
func TestFormatDiscussionNamesTheOpener(t *testing.T) {
	text := formatDiscussion(github.Discussion{
		Author: "dheerajdwivedi", AuthorAssociation: "NONE", Body: "Report by CBOM Security",
		Comments:       []github.Comment{{Author: "maintainer", Association: "MEMBER", Body: "thanks"}, {Author: "", Body: "gone"}},
		Reviews:        []github.Review{{Author: "carol", Association: "MEMBER", State: "changes_requested", Body: "needs work"}, {Author: "dan", State: "approved"}},
		ReviewComments: []github.Comment{{Author: "carol", Association: "MEMBER", Body: "[main.go] nit"}},
	})
	for _, want := range []string{
		"Opened by: dheerajdwivedi (GitHub author_association on this repository: NONE)\n",
		"- maintainer (MEMBER): thanks\n",
		"- someone: gone\n",
		"- carol (MEMBER) [changes_requested]: needs work\n",
		"- dan [approved]\n",
		"- carol (MEMBER): [main.go] nit\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
}
