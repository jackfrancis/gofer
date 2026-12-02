package worklist

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A write the runtime encodes reads back exactly.
func TestDecodeRefUpdatesRoundTrip(t *testing.T) {
	dest := RefKey{Repo: "new/r", Number: 3}
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	w := PackRefUpdates([]ItemRefInfo{
		{ID: "github:o/r#1", IssueID: 7, Type: TypeIssue, OpenedAt: at, RefInfo: []RefSummary{
			{Repo: "ext/r", Number: 9, Type: TypePullRequest, Title: "t", State: "closed", StateReason: "completed", Draft: true, Merged: true,
				Author: "a", AuthorAvatar: "u/1", Labels: []string{"x"}, LabelColors: map[string]string{"x": "d73a4a"}, CheckedAt: at, TriedAt: at},
			{Repo: "old/r", Number: 3, Gone: true, Resolved: &dest, CheckedAt: at},
			{Repo: "ext/r", Number: 10, Superseded: true, SupersededAt: at, CheckedAt: at.Add(-time.Hour)},
		}},
		{ID: "github:o/r#2", RefInfo: []RefSummary{{Repo: "ext/r", Number: 11, Unread: true, TriedAt: at}}},
	})
	b, _ := json.Marshal(w)
	got, err := DecodeRefUpdates(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, w) {
		t.Fatalf("decoded = %+v\nwant      %+v", got, w)
	}
}

// Every collection is held to its bound as it is read: a summary is cut to the
// stored bounds, and a write with one summary, item or index too many, an unknown
// field, or anything after it is refused.
func TestDecodeRefUpdatesBounds(t *testing.T) {
	labels := make([]string, 10000)
	colors := map[string]string{}
	for i := range labels {
		labels[i] = fmt.Sprintf("l%d", i)
		colors[labels[i]] = "d73a4a"
	}
	big := map[string]any{"repo": "ext/r", "number": 9, "title": strings.Repeat("t", 100000), "labels": labels, "label_colors": colors}
	b, _ := json.Marshal(map[string]any{"summaries": []any{big}, "items": []any{map[string]any{"id": "a", "refs": []int{0}}}})
	w, err := DecodeRefUpdates(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	s := w.Summaries[0]
	if len(s.Labels) != MaxRefLabels || len(s.LabelColors) > MaxRefLabels || len(s.Title) != MaxRefTitleBytes {
		t.Fatalf("decoded summary: %d labels, %d colors, %d-byte title; want them cut as read", len(s.Labels), len(s.LabelColors), len(s.Title))
	}

	refuse := func(name, body string) {
		t.Helper()
		if _, err := DecodeRefUpdates(strings.NewReader(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	refuse("too many summaries", `{"summaries":[`+strings.TrimSuffix(strings.Repeat("{},", MaxRefEntries+1), ",")+`]}`)
	refuse("too many items", `{"items":[`+strings.TrimSuffix(strings.Repeat(`{"id":"a"},`, MaxRefInfoBatch+1), ",")+`]}`)
	refuse("too many indexes", `{"items":[{"id":"a","refs":[`+strings.TrimSuffix(strings.Repeat("0,", MaxRefInfo+1), ",")+`]}]}`)
	var over strings.Builder
	over.WriteString(`{"items":[`)
	for n := 0; n <= MaxRefEntries/MaxRefInfo; n++ {
		if n > 0 {
			over.WriteString(",")
		}
		over.WriteString(`{"id":"a","refs":[` + strings.TrimSuffix(strings.Repeat("0,", MaxRefInfo), ",") + `]}`)
	}
	over.WriteString(`]}`)
	refuse("too many indexes across items", over.String())
	refuse("unknown field", `{"summaries":[],"items":[],"extra":1}`)
	refuse("unknown resolved field", `{"summaries":[{"repo":"o/r","number":1,"resolved":{"repo":"n/r","nubmer":2}}]}`)
	refuse("unknown summary field", `{"summaries":[{"blob":[1,2,3]}]}`)
	refuse("an overlong ID", `{"items":[{"id":"`+strings.Repeat("x", maxRefWireID+1)+`"}]}`)
	refuse("data after the write", `{"summaries":[]} {}`)
	refuse("not an object", `[]`)
}

// Only the summaries an item names are normalized and kept.
func TestBoundedSkipsUnreferencedSummaries(t *testing.T) {
	w := RefUpdates{
		Summaries: []RefSummary{{Repo: "ext/r", Number: 1, Title: "used", State: "open"}, {Repo: "ext/r", Number: 2, Title: "unused", State: "open"}},
		Items:     []ItemRefRefs{{ID: "a", Refs: []int{0}}},
	}
	sums, err := w.bounded()
	if err != nil {
		t.Fatal(err)
	}
	if sums[0] == nil || sums[1] != nil {
		t.Fatalf("bounded = %v, want only the named summary", sums)
	}
}
