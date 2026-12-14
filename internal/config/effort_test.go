package config

import (
	"os"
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
		"unknown model":                   {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"b":{"max":"high"}}}]`, "not one of its models"},
		"unknown level":                   {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"low":"low"}}}]`, "names level"},
		"empty value":                     {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":""}}}]`, "lowercase word"},
		"uppercase":                       {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"High"}}}]`, "lowercase word"},
		"space":                           {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"hi gh"}}}]`, "lowercase word"},
		"too long":                        {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"` + strings.Repeat("h", maxEffortValue+1) + `"}}}]`, "lowercase word"},
		"not an object":                   {`[{"endpoint":"https://x/responses","models":["a"],"effort":"high"}]`, "effort is not an object"},
		"value a number":                  {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":3}}}]`, "effort is not an object"},
		"last repeat bad":                 {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"}},"Effort":5}]`, "effort is not an object"},
		"last repeat names another model": {`[{"endpoint":"https://x/responses","models":["a"],"effort":{"a":{"max":"high"}},"effort":{"b":{"max":"high"}}}]`, "not one of its models"},
	} {
		if _, err := load(tc.conns); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want one mentioning %q", name, err, tc.want)
		}
	}
}

// The shipped AI_CONNECTIONS (deploy/k8s/base/configmap.yaml) loads, with every model
// mapped to the effort values hack/effortprobe found it accepts.
func TestShippedConnectionsEffort(t *testing.T) {
	b, err := os.ReadFile("../../deploy/k8s/base/configmap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "  AI_CONNECTIONS: "); ok {
			raw = strings.Trim(v, "'")
		}
	}
	conns, err := LoadConnections(env(map[string]string{"AI_TOKEN": "t", "AI_CONNECTIONS": raw}))
	if err != nil {
		t.Fatalf("the shipped AI_CONNECTIONS does not load: %v", err)
	}
	if got := (&Config{AIConnections: conns}).DefaultConnection().Default(); got != "gpt-6.3-astra" {
		t.Errorf("the shipped default model is %q, want gpt-6.3-astra", got)
	}
	want := map[string]string{"gpt-6.3-astra": "max", "gemini-4-neon": "xhigh", "claude-opus-5.5": "max"}
	for _, c := range conns {
		for _, m := range c.Models {
			e := c.Efforts(m)
			if e[EffortMedium] != "medium" || e[EffortMax] != want[m] {
				t.Errorf("%s: efforts %v, want medium->medium, max->%s", m, e, want[m])
			}
		}
	}
}

// Repeated effort fields (in any case) are read as the model-gateway script reads
// them: the last one alone, never merged, so direct and gateway mode agree.
func TestRepeatedEffortLastWins(t *testing.T) {
	for name, conns := range map[string]string{
		"case variants": `[{"endpoint":"https://x/responses","models":["a","b"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"xhigh"}}}]`,
		"exact repeat":  `[{"endpoint":"https://x/responses","models":["a","b"],"effort":{"a":{"max":"high"}},"effort":{"b":{"max":"xhigh"}}}]`,
		"earlier bad":   `[{"endpoint":"https://x/responses","models":["a","b"],"EFFORT":5,"effort":{"b":{"max":"xhigh"}}}]`,
		// A repeated nested key keeps its last value, whatever an earlier one was.
		"nested repeat": `[{"endpoint":"https://x/responses","models":["a","b"],"effort":{"b":{"max":5,"max":"xhigh"},"a":{"max":"high"},"a":null}}]`,
		// jq keeps "effort" first (its later value) and "Effort" last: Effort wins.
		"repeat around a variant": `[{"endpoint":"https://x/responses","models":["a","b"],"effort":{"a":{"max":"high"}},"Effort":{"b":{"max":"xhigh"}},"effort":{"a":{"max":"low"}}}]`,
	} {
		got, err := LoadConnections(env(map[string]string{"AI_TOKEN": "t", "AI_CONNECTIONS": conns}))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if e := got[0].Efforts("a"); e != nil {
			t.Errorf("%s: a's efforts = %v, want none (an earlier field is replaced, not merged)", name, e)
		}
		if e := got[0].Efforts("b"); e[EffortMax] != "xhigh" {
			t.Errorf("%s: b's efforts = %v, want max->xhigh", name, e)
		}
	}
}
