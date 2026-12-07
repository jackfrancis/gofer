package webui

import (
	"bytes"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/k8sorg"
	"github.com/jackfrancis/gofer/internal/session"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// fakeMembers answers from a fixed map, as a read k8sorg.Roster would.
type fakeMembers map[string]k8sorg.Membership

func (f fakeMembers) Lookup(login string) k8sorg.Membership { return f[strings.ToLower(login)] }

func renderWith(t *testing.T, h *Handler, data pageData) string {
	t.Helper()
	var buf bytes.Buffer
	if err := h.tmpl.ExecuteTemplate(&buf, "page.html", data); err != nil {
		t.Fatalf("render: %v", err)
	}
	return buf.String()
}

// A Kubernetes org member's name carries a helm, kubernetes over kubernetes-sigs, on
// the item's author, in the header and in the author filter; a non-member's carries
// none, and neither does anyone's while the mark is off.
func TestKubernetesMembershipHelm(t *testing.T) {
	item := func(id, author string) worklist.WorkItem {
		return worklist.WorkItem{ID: id, Type: worklist.TypeIssue, GitHub: worklist.GitHubRef{Number: 1, Repo: "o/r", Title: id, Author: author, AuthorAvatar: "u/7"}}
	}
	items := []worklist.WorkItem{item("a", "K8sDev"), item("b", "sigsdev"), item("c", "newcomer"), item("d", "owner")}
	viewer := &session.User{ID: "github:583231", Provider: "github", Login: "k8sdev", Name: "K8s Dev"}
	data := pageData{View: "worklist", User: viewer, Items: items, Authors: authorOptions(items, nil, nil)}

	h := New(nil, nil, nil, nil, false, nil)
	h.UseMemberships(fakeMembers{
		"k8sdev":  {Org: k8sorg.Kubernetes, Complete: true},
		"sigsdev": {Org: k8sorg.Sigs, Complete: true},
		"owner":   {Org: k8sorg.Kubernetes, Admin: true, Complete: true},
	})
	out := renderWith(t, h, data)

	k8s := `<span class="zz-helm zz-helm--k8s" role="img" aria-label="Listed as a Kubernetes org member" title="Listed as a Kubernetes org member"></span>`
	for _, want := range []string{
		`title="Opened by K8sDev · Listed as a Kubernetes org member" data-avatar="https://avatars.githubusercontent.com/u/7?s=40&amp;v=4">` + k8s + `K8sDev</span>`,
		`title="Opened by sigsdev · Listed as a kubernetes-sigs org member" data-avatar="https://avatars.githubusercontent.com/u/7?s=40&amp;v=4"><span class="zz-helm zz-helm--sigs" role="img" aria-label="Listed as a kubernetes-sigs org member" title="Listed as a kubernetes-sigs org member"></span>sigsdev</span>`,
		`title="Opened by owner · Listed as a Kubernetes org admin"`,
		`title="Opened by newcomer" data-avatar="https://avatars.githubusercontent.com/u/7?s=40&amp;v=4">newcomer</span>`,
		`<span class="zz-user" data-avatar="https://avatars.githubusercontent.com/u/583231?s=48&amp;v=4">` + k8s + `K8s Dev</span>`,
		`data-avatar="https://avatars.githubusercontent.com/u/7?s=40&amp;v=4">` + k8s + `K8sDev</span> <span class="zz-filter-count">`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(out, "<img") {
		t.Error("the helm put an <img> in the markup")
	}

	// Off (no roster), or a roster that lists nobody: no helm anywhere.
	for name, h := range map[string]*Handler{
		"off":   New(nil, nil, nil, nil, false, nil),
		"empty": func() *Handler { h := New(nil, nil, nil, nil, false, nil); h.UseMemberships(fakeMembers{}); return h }(),
	} {
		if out := renderWith(t, h, data); strings.Contains(out, "zz-helm") {
			t.Errorf("%s: a helm was shown", name)
		}
	}

	// Before the kubernetes list is read, a kubernetes-sigs listing gets no helm: the
	// lighter one would claim they are not in kubernetes, which nobody knows yet.
	partial := New(nil, nil, nil, nil, false, nil)
	partial.UseMemberships(fakeMembers{"sigsdev": {Org: k8sorg.Sigs}, "k8sdev": {Org: k8sorg.Kubernetes}})
	out = renderWith(t, partial, data)
	if strings.Contains(out, "zz-helm--sigs") || !strings.Contains(out, "zz-helm--k8s") {
		t.Error("an incomplete roster showed the kubernetes-sigs helm, or hid a kubernetes listing")
	}

	// A non-GitHub viewer whose handle matches a member's login gets no helm: the
	// roster names GitHub accounts.
	other := &session.User{ID: "google:1", Provider: "google", Login: "k8sdev", Name: "G"}
	out = renderWith(t, h, pageData{View: "worklist", User: other})
	if strings.Contains(out, "zz-helm") {
		t.Error("a non-GitHub viewer got a helm")
	}
}
