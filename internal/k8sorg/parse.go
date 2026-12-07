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
	"bufio"
	"bytes"
	"fmt"
	"regexp"
	"strings"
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
// It reads the file's own layout (one YAML document, top-level keys at column 0,
// each list item a "- login" line, a login optionally quoted) rather than general
// YAML, and refuses what it cannot read for certain: a second document, a top-level
// key in another syntax (a complex or merge key, a quoted key with escapes), a
// repeated key, either list missing or anything but a sequence of logins (a bare
// "members:" with no items is null, not a list), or an empty members list, which
// would drop everyone. A changed format fails loudly, and the caller keeps the roster
// it had, rather than publishing a partial one in which everyone left out reads as a
// nonmember.
func Parse(data []byte) (map[string]bool, error) {
	out := map[string]bool{}
	seen := map[string]bool{}
	items := map[string]int{} // per list
	section := ""
	open := false // section is a block list that may still take items
	// closeSection checks the list being left: a block list's key with no items under
	// it holds null.
	closeSection := func() error {
		if open && items[section] == 0 {
			return fmt.Errorf("%s is empty (null), not a list of logins", section)
		}
		open = false
		return nil
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), MaxConfigBytes)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimRight(sc.Text(), " \t\r")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(raw, "---") || strings.HasPrefix(raw, "...") {
			if line == 1 && raw == "---" {
				continue // the document's own start marker
			}
			return nil, fmt.Errorf("line %d: a second YAML document (or a document marker) is not supported", line)
		}
		if raw[0] != ' ' && raw[0] != '\t' && raw[0] != '-' {
			key, value, err := topLevelKey(raw)
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", line, err)
			}
			if err := closeSection(); err != nil {
				return nil, fmt.Errorf("line %d: %w", line, err)
			}
			if seen[key] {
				return nil, fmt.Errorf("line %d: top-level key %q repeated", line, key)
			}
			seen[key] = true
			section = key
			if section != "admins" && section != "members" {
				continue
			}
			switch v := strings.TrimSpace(stripComment(value)); v {
			case "":
				open = true
			case "[]":
			default:
				return nil, fmt.Errorf("line %d: %s must be a block list, got %q", line, section, v)
			}
			continue
		}
		if section != "admins" && section != "members" {
			continue // nested content of another key (teams, repos, ...)
		}
		if !open {
			return nil, fmt.Errorf("line %d: a list item after %s: []", line, section)
		}
		item, ok := strings.CutPrefix(trimmed, "- ")
		if !ok {
			return nil, fmt.Errorf("line %d: expected a %q list item", line, section)
		}
		login := unquote(strings.TrimSpace(stripComment(item)))
		if !loginRE.MatchString(login) {
			return nil, fmt.Errorf("line %d: %q is not a GitHub login", line, login)
		}
		key := strings.ToLower(login)
		out[key] = out[key] || section == "admins"
		items[section]++
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if err := closeSection(); err != nil {
		return nil, err
	}
	for _, k := range []string{"admins", "members"} {
		if !seen[k] {
			return nil, fmt.Errorf("no top-level %s list", k)
		}
	}
	if items["members"] == 0 {
		return nil, fmt.Errorf("the members list is empty")
	}
	return out, nil
}

// topLevelKey splits a column-0 line into its mapping key, plain or quoted as YAML
// allows ("members": and 'members': name the members list too), and the rest of the
// line. It refuses the key syntaxes it cannot read for certain, so a membership list
// written in one of them is never passed over as another key.
func topLevelKey(raw string) (key, value string, err error) {
	switch raw[0] {
	case '"', '\'':
		end := strings.IndexByte(raw[1:], raw[0])
		if end < 0 {
			return "", "", fmt.Errorf("unterminated quoted key")
		}
		key, rest := raw[1:1+end], raw[2+end:]
		if strings.ContainsAny(key, "\\\"'") {
			return "", "", fmt.Errorf("quoted key %q holds an escape or quote", key)
		}
		value, ok := strings.CutPrefix(strings.TrimLeft(rest, " "), ":")
		if !ok {
			return "", "", fmt.Errorf("expected ':' after quoted key %q", key)
		}
		return key, value, nil
	case '?', '{', '[', '&', '*', '!', '|', '>', '%', '@', '`':
		return "", "", fmt.Errorf("unsupported top-level syntax %q", raw)
	}
	key, value, ok := strings.Cut(raw, ":")
	if !ok {
		return "", "", fmt.Errorf("expected a top-level key")
	}
	key = strings.TrimSpace(key)
	if key == "<<" {
		return "", "", fmt.Errorf("merge keys are not supported")
	}
	return key, value, nil
}

// stripComment drops a trailing YAML comment (" #..."). Logins hold no '#'.
func stripComment(s string) string {
	if i := strings.Index(s, " #"); i >= 0 {
		return s[:i]
	}
	return s
}

// unquote removes one pair of matching YAML quotes ("249043822" is a quoted login).
func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}
