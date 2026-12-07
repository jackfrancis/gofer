package k8sorg

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const sample = `admins:
- cblecker
- MadhavJivrajani
billing_email: github@kubernetes.io
default_repository_permission: read
description: Production-Grade Container Scheduling and Management
members:
- 08volt
- "249043822"
- 'quoted-single'
- jackfrancis  # a trailing comment
- cblecker
members_can_create_repositories: false
name: Kubernetes
teams:
  sig-autoscaling:
    description: ""
    members:
    - teamonly
    privacy: closed
`

func TestParseReadsTopLevelListsOnly(t *testing.T) {
	got, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"cblecker": true, "madhavjivrajani": true,
		"08volt": false, "249043822": false, "quoted-single": false, "jackfrancis": false,
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if a, ok := got[k]; !ok || a != v {
			t.Errorf("%s: got (%v, %v), want admin=%v", k, a, ok, v)
		}
	}
	if _, ok := got["teamonly"]; ok {
		t.Error("a team's member counted as an org member")
	}
}

func TestParseRefusesAChangedFormat(t *testing.T) {
	for name, in := range map[string]string{
		"empty":              "name: Kubernetes\n",
		"no members list":    "admins:\n- a\n",
		"no admins list":     "members:\n- a\n",
		"inline list":        "admins: []\nmembers: [a, b]\n",
		"mapping in list":    "admins: []\nmembers:\n  login: a\n",
		"not a login":        "admins: []\nmembers:\n- not a login\n",
		"leading hyphen":     "admins: []\nmembers:\n- -bad\n",
		"too long":           "admins: []\nmembers:\n- " + strings.Repeat("a", 40) + "\n",
		"key without colon":  "admins: []\nmembers\n- a\n",
		"repeated key":       "admins: []\nmembers:\n- a\nmembers:\n- b\n",
		"complex key":        "admins: []\n? members\n: - a\n",
		"merge key":          "admins: []\nmembers: []\n<<: *more\n",
		"escaped quoted key": "admins: []\n\"m\\x65mbers\":\n- a\n",
		"unterminated key":   "admins: []\n\"members:\n- a\n",
		"flow mapping":       "{admins: [], members: [a]}\n",
		"alias value":        "admins: []\nmembers: *all\n",
		"second document":    "admins: []\nmembers:\n- a\n---\nmembers:\n- b\n",
		"empty lists":        "admins: []\nmembers: []\n",
		"empty members":      "admins:\n- boss\nmembers: []\n",
		"bare members":       "admins:\n- boss\nmembers:\n",
		"bare members, then": "admins:\n- boss\nmembers:\nname: Kubernetes\n",
		"bare admins":        "admins:\nmembers:\n- dev\n",
		"items after []":     "admins: []\nmembers: []\n- dev\n",
		"documents combined": "admins:\n- boss\nteams: {}\n---\nmembers:\n- dev\n",
		"document end":       "admins: []\nmembers:\n- dev\n...\n",
	} {
		if got, err := Parse([]byte(in)); err == nil {
			t.Errorf("%s: parsed %v, want an error", name, got)
		}
	}
}

// A quoted key names the same list as a plain one, so quoting "members" never drops
// the members (it once returned only the admins, with no error).
// A file's own leading document marker is fine; admins may be an empty list.
func TestParseAcceptsALeadingMarkerAndNoAdmins(t *testing.T) {
	got, err := Parse([]byte("---\nadmins: []\nmembers:\n- dev\n"))
	if err != nil || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
}

// A refresh that reads a malformed file keeps the roster it had: a bare members key
// after the admins once replaced it with the admins alone, reported complete.
func TestRosterKeepsListsOnAMalformedFile(t *testing.T) {
	var body atomic.Value
	body.Store("admins:\n- boss\nmembers:\n- dev\n")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	r := NewRoster(srv.URL, nil, nil)
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	body.Store("admins:\n- boss\nmembers:\n")
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("a malformed file refreshed without error")
	}
	if got := r.Lookup("dev"); got != (Membership{Org: Kubernetes, Complete: true}) {
		t.Errorf("a listed member after a malformed refresh: %+v", got)
	}
}

func TestParseReadsQuotedKeys(t *testing.T) {
	for _, in := range []string{
		"admins:\n- boss\n\"members\":\n- dev\n",
		"'admins' :\n- boss\n'members': # comment\n- dev\n",
	} {
		got, err := Parse([]byte(in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if a, ok := got["dev"]; !ok || a || !got["boss"] || len(got) != 2 {
			t.Errorf("%q: got %v", in, got)
		}
	}
}

func TestResolveByReach(t *testing.T) {
	lists := map[string]map[string]bool{
		Kubernetes: {"both": false, "owner": true},
		Sigs:       {"both": false, "sigsonly": false},
	}
	for login, want := range map[string]Membership{
		"both":     {Org: Kubernetes, Complete: true},
		"@Owner":   {Org: Kubernetes, Admin: true, Complete: true},
		"SigsOnly": {Org: Sigs, Complete: true},
		"nobody":   {Complete: true},
		"":         {Complete: true},
	} {
		if got := Resolve(lists, login); got != want {
			t.Errorf("%q: got %+v, want %+v", login, got, want)
		}
	}
	// Without the kubernetes list, a sigs member is still found, and a non-member is
	// unknown rather than "not a member".
	partial := map[string]map[string]bool{Sigs: {"sigsonly": false}}
	if got := Resolve(partial, "sigsonly"); got != (Membership{Org: Sigs}) {
		t.Errorf("partial sigs member: %+v", got)
	}
	if got := Resolve(partial, "nobody"); got.Complete {
		t.Errorf("partial non-member reported complete: %+v", got)
	}
}

func TestRosterRefreshKeepsListsOnFailure(t *testing.T) {
	var fail atomic.Bool
	var notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		var body string
		switch r.URL.Path {
		case "/config/kubernetes/org.yaml":
			body = "admins: []\nmembers:\n- k8smember\n"
		case "/config/kubernetes-sigs/org.yaml":
			body = "admins:\n- sigsadmin\nmembers:\n- k8smember\n"
		default:
			http.NotFound(w, r)
			return
		}
		etag := `"` + r.URL.Path + `"`
		if r.Header.Get("If-None-Match") == etag {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", etag)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	r := NewRoster(srv.URL+"/", nil, nil)
	if got := r.Lookup("k8smember"); got != (Membership{}) {
		t.Fatalf("before any read: %+v", got)
	}
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.Lookup("K8sMember"); got != (Membership{Org: Kubernetes, Complete: true}) {
		t.Errorf("k8s member: %+v", got)
	}
	if got := r.Lookup("sigsadmin"); got != (Membership{Org: Sigs, Admin: true, Complete: true}) {
		t.Errorf("sigs admin: %+v", got)
	}

	// An unchanged file is a 304 and keeps the list.
	if err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if notModified.Load() != 2 {
		t.Errorf("conditional reads answered 304: %d, want 2", notModified.Load())
	}

	// A failed read keeps what the roster held.
	fail.Store(true)
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("refresh against a failing source succeeded")
	}
	if got := r.Lookup("k8smember"); got.Org != Kubernetes {
		t.Errorf("after a failed refresh: %+v", got)
	}
}

func TestRosterRefusesRedirectsAndBadFiles(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "kubernetes-sigs") {
			http.Redirect(w, r, "https://example.com/org.yaml", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("admins: []\nmembers: [inline]\n"))
	}))
	defer srv.Close()
	r := NewRoster(srv.URL, nil, nil)
	if err := r.Refresh(context.Background()); err == nil {
		t.Fatal("refresh succeeded")
	}
	if got := r.Lookup("inline"); got != (Membership{}) {
		t.Errorf("a refused file was read: %+v", got)
	}
}

func TestNilRosterKnowsNothing(t *testing.T) {
	var r *Roster
	if got := r.Lookup("anyone"); got != (Membership{}) {
		t.Errorf("nil roster: %+v", got)
	}
	r.Stop()
}
