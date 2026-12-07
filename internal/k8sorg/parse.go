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
// It reads the file's own layout (top-level keys at column 0, each list item a
// "- login" line, a login optionally quoted) rather than general YAML, and refuses
// anything else in those two lists: a changed format fails loudly, and the caller
// keeps the roster it had, instead of reading a wrong one.
func Parse(data []byte) (map[string]bool, error) {
	out := map[string]bool{}
	section := ""
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), MaxConfigBytes)
	line := 0
	for sc.Scan() {
		line++
		raw := strings.TrimRight(sc.Text(), " \t\r")
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == "---" {
			continue
		}
		if raw[0] != ' ' && raw[0] != '\t' && raw[0] != '-' {
			// A top-level key.
			key, value, ok := strings.Cut(raw, ":")
			if !ok {
				return nil, fmt.Errorf("line %d: expected a top-level key", line)
			}
			section = strings.TrimSpace(key)
			if section != "admins" && section != "members" {
				continue
			}
			switch v := strings.TrimSpace(stripComment(value)); v {
			case "", "[]":
			default:
				return nil, fmt.Errorf("line %d: %s must be a block list, got %q", line, section, v)
			}
			continue
		}
		if section != "admins" && section != "members" {
			continue // nested content of another key (teams, repos, ...)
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
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no admins or members listed")
	}
	return out, nil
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
