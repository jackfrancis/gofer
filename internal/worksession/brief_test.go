package worksession

import (
	"context"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// The rows a page shows agree with the items gofer selects only as the same set, or
// as more than MaxItems on both sides; a malformed or oversized list is unusable.
func TestTokens(t *testing.T) {
	a, b := pr("a", 1, "A"), pr("b", 2, "B")
	ms := Members([]worklist.WorkItem{a, b})
	ta, tb := Token(a), Token(b)
	replaced := a
	replaced.GitHub.IssueID = 99 // another GitHub item at a's path
	if Token(replaced) == ta {
		t.Fatal("the token names the GitHub item, not only the row's ID")
	}
	for name, c := range map[string]struct {
		tokens []string
		count  int
		ms     []Member
		want   bool
	}{
		"the same rows, any order": {[]string{tb, ta}, 2, ms, true},
		"a row missing":            {[]string{ta}, 2, ms, false},
		"a row too many":           {[]string{ta, tb, Token(pr("c", 3, "C"))}, 2, ms, false},
		"a repeated row":           {[]string{ta, ta}, 2, ms, false},
		"the replaced item":        {[]string{Token(replaced), tb}, 2, ms, false},
		"too many on both sides":   {make([]string, MaxItems+1), MaxItems + 3, nil, true},
		"too many on one side":     {make([]string, MaxItems+1), 2, ms, false},
		"no rows, no items":        {nil, 0, nil, true},
	} {
		if got := TokensAgree(c.tokens, c.count, c.ms); got != c.want {
			t.Errorf("%s: agree = %v, want %v", name, got, c.want)
		}
	}
	if _, ok := ParseShown(nil, false); ok {
		t.Fatal("rows not sent at all are unusable")
	}
	if got, ok := ParseShown([]string{""}, true); !ok || len(got) != 0 {
		t.Fatalf("an empty field sends no rows, got %v %v", got, ok)
	}
	if _, ok := ParseShown([]string{"not-a-token"}, true); ok {
		t.Fatal("a malformed token is refused")
	}
	if _, ok := ParseShown(make([]string, maxShown+1), true); ok {
		t.Fatal("more tokens than a page sends are refused")
	}
}

// A brief is bounded, leaves out research (which may summarize a turn the owner has
// hidden since), and a member gofer no longer stores as that item is unavailable,
// never sent to be looked up by its address.
func TestReadBriefs(t *testing.T) {
	ctx := context.Background()
	a := pr("a", 1, "Alpha")
	a.Signals.Research = &worklist.ResearchAdjustment{Rationale: "SECRET from a hidden turn", AppliedAt: t0, Turns: []string{"t1"}}
	big := pr("b", 2, strings.Repeat("long title ", 400))
	big.Signals.Labels = []string{strings.Repeat("x", 5000)}
	replaced := pr("c", 3, "Old item")
	gone := pr("d", 4, "Gone item")
	s := New(Filters{Projects: Facet{All: true}, Labels: Facet{All: true}, Authors: Facet{All: true}},
		Members([]worklist.WorkItem{a, big, replaced, gone}), t0)

	store := worklist.NewMemoryStore()
	now := replaced
	now.GitHub.IssueID, now.GitHub.Title = 300, "Another item at c's path"
	store.Seed("u", a, big, now)
	briefs, err := ReadBriefs(ctx, store, "u", s, t0)
	if err != nil {
		t.Fatal(err)
	}
	if len(briefs) != len(s.Items) {
		t.Fatalf("one brief per member, got %d", len(briefs))
	}
	by := map[string]string{}
	for i, m := range s.Items {
		by[m.ID] = briefs[i]
		if len(briefs[i]) > MaxBriefBytes {
			t.Errorf("brief of %s is %d bytes, over %d", m.ID, len(briefs[i]), MaxBriefBytes)
		}
	}
	if strings.Contains(by["a"], "SECRET") || !strings.Contains(by["a"], `"Alpha"`) {
		t.Fatalf("research is left out of the brief: %s", by["a"])
	}
	for _, id := range []string{"c", "d"} {
		if !strings.Contains(by[id], "unavailable") || !strings.Contains(by[id], "do not look it up") {
			t.Errorf("member %s is unavailable: %s", id, by[id])
		}
	}
	if strings.Contains(by["c"], "Another item") {
		t.Fatal("nothing of the item now at the path is shown")
	}
}

// A last word that asks nothing of anyone reads as the radar's "Nothing pending",
// never as waiting on others: the model must not suggest chasing a reply nobody owes.
func TestBriefNothingPending(t *testing.T) {
	it := pr("a", 1, "Alpha")
	it.Signals.AwaitingOthersSince = t0
	it.Signals.LastWord = worklist.NewLastWord("comment:1", t0, false, nil, "LGTM, thanks!")
	it.Signals.Turn = &worklist.TurnReading{LastWord: it.Signals.LastWord.Key(), Outcome: worklist.TurnNothingPending}
	if w, ok := it.Waiting(); !ok || !w.NothingPending {
		t.Fatalf("fixture: want nothing pending, got %+v %v", w, ok)
	}
	b := Brief(it, t0)
	if !strings.Contains(b, "nothing pending") || strings.Contains(b, "waiting on") {
		t.Fatalf("brief: %s", b)
	}
	it.Signals.Turn = nil
	if b := Brief(it, t0); !strings.Contains(b, "waiting on") || strings.Contains(b, "nothing pending") {
		t.Fatalf("an item waiting on someone says so: %s", b)
	}
}
