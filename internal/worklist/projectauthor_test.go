package worklist

import "testing"

// A cherry-pick is as weak a relationship as a Dependabot update, and says why it
// is on the radar.
func TestRelevanceCherryPick(t *testing.T) {
	var c []Contribution
	if got := relevanceScore(Signals{Reasons: []Reason{ReasonCherryPick}}, &c); got != 0.3 || len(c) != 1 || c[0].Detail != "on your radar as a cherry-pick in your project" {
		t.Fatalf("relevance %v, contributions %+v", got, c)
	}
}

// Every project author is found by login, case ignored, and its reason is a project
// reason; no other login or reason is.
func TestProjectAuthors(t *testing.T) {
	for _, a := range ProjectAuthors() {
		if r, ok := ProjectAuthorReason(a.Login); !ok || r != a.Reason {
			t.Errorf("%s: %q %t", a.Login, r, ok)
		}
		if !IsProjectReason(a.Reason) {
			t.Errorf("%q not a project reason", a.Reason)
		}
	}
	if r, ok := ProjectAuthorReason("K8S-INFRA-CHERRYPICK-ROBOT"); !ok || r != ReasonCherryPick {
		t.Errorf("upper case: %q %t", r, ok)
	}
	for _, login := range []string{"", "me", "dependabot", "k8s-infra-cherrypick-robot[bot]"} {
		if _, ok := ProjectAuthorReason(login); ok {
			t.Errorf("%q counted as a project author", login)
		}
	}
	for _, r := range []Reason{ReasonInvolved, ReasonAuthor, ReasonAdded, ""} {
		if IsProjectReason(r) {
			t.Errorf("%q counted as a project reason", r)
		}
	}
}
