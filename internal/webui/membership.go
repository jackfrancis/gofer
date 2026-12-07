package webui

import "github.com/jackfrancis/gofer/internal/k8sorg"

// Memberships says which Kubernetes GitHub organization lists a login
// (k8sorg.Roster, ADR 0014).
type Memberships interface {
	Lookup(login string) k8sorg.Membership
}

// UseMemberships turns on the Kubernetes membership mark: a helm around the avatar
// of every login a Kubernetes organization lists (the header's, each item's author,
// the author filter's). Call it before serving.
func (h *Handler) UseMemberships(m Memberships) { h.members = m }

// helmView is one login's membership mark: the class picking the helm's look and
// the words that name it, as a tooltip and for a screen reader.
type helmView struct {
	Class, Label string
}

// helm is the "helm" template function: the mark for login, or nil when no
// organization lists it, the roster has not been read, or the mark is off. A
// kubernetes listing is marked as such even when kubernetes-sigs lists them too, so
// the lighter kubernetes-sigs helm waits until the kubernetes list has been read
// (Membership.Complete): before then, a sigs listing may be a kubernetes member's.
//
// The roster names whom Kubernetes' membership process has admitted; peribolos may
// list someone whose GitHub invitation is still pending, so the words say "listed",
// not that they are a member on GitHub.
func (h *Handler) helm(login string) *helmView {
	if h.members == nil || login == "" {
		return nil
	}
	m := h.members.Lookup(login)
	role := "member"
	if m.Admin {
		role = "admin"
	}
	switch {
	case m.Org == k8sorg.Kubernetes:
		return &helmView{Class: "zz-helm--k8s", Label: "Listed as a Kubernetes org " + role}
	case m.Org == k8sorg.Sigs && m.Complete:
		return &helmView{Class: "zz-helm--sigs", Label: "Listed as a kubernetes-sigs org " + role}
	}
	return nil
}
