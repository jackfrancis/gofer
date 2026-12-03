package principal

import "testing"

// The wildcard is the interactive user's full scope over their own data. A workload's
// scopes are whatever its signed run credential lists, so a credential listing "*"
// must not pass every route's scope check.
func TestScopeAllIsForUsersOnly(t *testing.T) {
	user := &Principal{Kind: KindUser, Scopes: []Scope{ScopeAll}}
	workload := &Principal{Kind: KindWorkload, Scopes: []Scope{ScopeAll}}
	unknown := &Principal{Scopes: []Scope{ScopeAll}}
	for _, s := range []Scope{ScopeSignalsRead, ScopeMetadataWrite} {
		if !user.HasScope(s) {
			t.Errorf("user with %q lacks %q", ScopeAll, s)
		}
		if workload.HasScope(s) {
			t.Errorf("workload with %q holds %q", ScopeAll, s)
		}
		if unknown.HasScope(s) {
			t.Errorf("principal of no kind with %q holds %q", ScopeAll, s)
		}
	}
	named := &Principal{Kind: KindWorkload, Scopes: []Scope{ScopeSignalsRead}}
	if !named.HasScope(ScopeSignalsRead) || named.HasScope(ScopeMetadataWrite) {
		t.Error("a workload holds exactly the scopes it names")
	}
}
