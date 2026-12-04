package config

import (
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

// gofer's effort level names are the worklist's.
func TestEffortLevelsMatchWorklist(t *testing.T) {
	if EffortMedium != worklist.EffortMedium || EffortMax != worklist.EffortMax {
		t.Fatalf("config levels %q/%q, worklist levels %q/%q", EffortMedium, EffortMax, worklist.EffortMedium, worklist.EffortMax)
	}
}

func TestLoadConnectionsEffort(t *testing.T) {
	load := func(conns string) ([]AIConnection, error) {
		return LoadConnections(env(map[string]string{"AI_TOKEN": "t", "AI_CONNECTIONS": conns}))
	}
	conns, err := load(`[{"endpoint":"https://x/responses","models":[" a ","b"],"effort":{"a":{"medium":"medium","max":"xhigh"},"b":null}}]`)
	if err != nil {
		t.Fatal(err)
	}
	if e := conns[0].Efforts("a"); len(e) != 2 || e[EffortMedium] != "medium" || e[EffortMax] != "xhigh" {
		t.Fatalf("a's efforts = %v", e)
	}
	if e := conns[0].Efforts("b"); e != nil {
		t.Fatalf("b's efforts = %v, want none", e)
	}
	e := conns[0].Efforts("a")
	e[EffortMax] = "changed"
	if conns[0].Efforts("a")[EffortMax] != "xhigh" {
		t.Fatal("Efforts returned the connection's own map")
	}
	choices := (&Config{AIConnections: conns}).ModelChoices()
	if len(choices) != 2 || !choices[0].Effort || choices[1].Effort {
		t.Fatalf("choices = %+v, want a with effort and b without", choices)
	}

	for name, tc := range map[string]struct{ conns, want string }{
		"unknown model":  {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"b":{"max":"high"}}}]`, "not one of its models"},
		"unknown level":  {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"low":"low"}}}]`, "names level"},
		"empty value":    {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":""}}}]`, "lowercase word"},
		"uppercase":      {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"High"}}}]`, "lowercase word"},
		"space":          {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"hi gh"}}}]`, "lowercase word"},
		"too long":       {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"` + strings.Repeat("h", maxEffortValue+1) + `"}}}]`, "lowercase word"},
		"not an object":  {`[{"endpoint":"https://x/responses","models":["a"],"effort":"high"}]`, "not valid JSON"},
		"value a number": {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":3}}}]`, "not valid JSON"},
	} {
		if _, err := load(tc.conns); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", name, err, tc.want)
		}
	}
}
