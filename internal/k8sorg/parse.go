// Package k8sorg knows who belongs to the Kubernetes GitHub organizations.
//
// Kubernetes grants org membership by its own process (a request in kubernetes/org,
// two sponsors), and records the result in kubernetes/org's peribolos config,
// config/<org>/org.yaml, which its tooling applies to GitHub. That file is the
// source of truth: it lists every member, including those who hide their membership
// on GitHub, where only an org member's token could see them.
//
// The web tier keeps a roster of kubernetes and kubernetes-sigs, refreshed daily
// (Roster), and marks members' avatars on the radar (ADR 0014). The workload reads
// the same files through its public-only GitHub client for the Discuss tool
// (internal/agent's k8s_org_membership). Parse is shared by both.
package k8sorg

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// The organizations gofer recognizes, by reach: a kubernetes member is shown as
// such even when kubernetes-sigs lists them too.
const (
	Kubernetes = "kubernetes"
	Sigs       = "kubernetes-sigs"
)

// Orgs lists the organizations a Roster loads, highest reach first.
var Orgs = []string{Kubernetes, Sigs}

// ConfigRepo is the repository whose config/<org>/org.yaml records membership, and
// ConfigPath names an org's file in it.
const ConfigRepo = "kubernetes/org"

// ConfigPath is the path of org's membership file in ConfigRepo.
func ConfigPath(org string) string { return "config/" + org + "/org.yaml" }

// MaxConfigBytes bounds a membership file. kubernetes' is about 27 KB today; a
// file past this is refused rather than read.
const MaxConfigBytes = 4 << 20

// loginRE is a GitHub login: letters, digits and hyphens, not starting with a
// hyphen, at most 39 characters. (Some old accounts have hyphens GitHub no longer
// allows elsewhere, so their placement is not checked.)
var loginRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)

// IsLogin reports whether s is shaped like a GitHub login.
func IsLogin(s string) bool { return loginRE.MatchString(s) }

// Parse reads an org.yaml and returns its members, keyed by lower-cased login (GitHub
// logins are case-insensitive), true for an org admin. Only the top-level admins and
// members lists count; teams repeat names from them.
//
// It decodes the file as YAML (yaml.v3), so every list item is the whole scalar YAML
// reads, never a line: an over-indented "- bob" under "- alice" is the one string
// "alice - bob", which is no login. It refuses what it cannot read for certain: more
// than one document, a top-level value that is not a mapping, a repeated or merge
// key, either list missing or anything but a sequence of string logins (a bare
// "members:" is null; an alias, a number or a boolean is no login), and an empty
// members list, which would drop everyone. A changed format fails loudly, and the
// caller keeps the roster it had, rather than publishing a partial or wrong one.
func Parse(data []byte) (map[string]bool, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	var more yaml.Node
	switch err := dec.Decode(&more); {
	case errors.Is(err, io.EOF):
	case err != nil:
		return nil, fmt.Errorf("decode: %w", err)
	default:
		return nil, errors.New("more than one YAML document")
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("the document is not a mapping")
	}
	root := doc.Content[0]

	lists := map[string]*yaml.Node{}
	seen := map[string]bool{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		if k.Kind != yaml.ScalarNode || k.Tag == "!!merge" {
			return nil, fmt.Errorf("line %d: unsupported top-level key", k.Line)
		}
		if seen[k.Value] {
			return nil, fmt.Errorf("line %d: top-level key %q repeated", k.Line, k.Value)
		}
		seen[k.Value] = true
		if k.Value == "admins" || k.Value == "members" {
			lists[k.Value] = v
		}
	}

	out := map[string]bool{}
	for _, section := range []string{"admins", "members"} {
		v, ok := lists[section]
		if !ok {
			return nil, fmt.Errorf("no top-level %s list", section)
		}
		if v.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("line %d: %s is not a list of logins", v.Line, section)
		}
		if section == "members" && len(v.Content) == 0 {
			return nil, errors.New("the members list is empty")
		}
		for _, item := range v.Content {
			if item.Kind != yaml.ScalarNode || item.Tag != "!!str" || !loginRE.MatchString(item.Value) {
				return nil, fmt.Errorf("line %d: %s holds %q, not a GitHub login", item.Line, section, item.Value)
			}
			key := strings.ToLower(item.Value)
			out[key] = out[key] || section == "admins"
		}
	}
	return out, nil
}
