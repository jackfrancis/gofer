package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/jackfrancis/gofer/internal/k8sorg"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// The Kubernetes membership tool: whether GitHub users belong to the kubernetes and
// kubernetes-sigs GitHub organizations, read from kubernetes/org's membership config
// (k8sorg.ConfigPath) through the public-only GitHub client, the same source the web
// tier's radar marks come from (ADR 0014). GitHub's own answers fall short: an
// author_association of MEMBER and the org members API both depend on whether the
// reader may see a hidden membership.

const k8sMembershipTool = "k8s_org_membership"

// maxMembershipLogins bounds one call's logins.
const maxMembershipLogins = 20

var schemaK8sMembership = json.RawMessage(`{"type":"object","properties":{` +
	`"logins":{"type":"array","items":{"type":"string"},"description":"GitHub logins to check, e.g. [\"octocat\"]; at most 20"}` +
	`},"required":["logins"]}`)

func k8sToolDefs() []worklist.ToolDef {
	return []worklist.ToolDef{{
		Name: k8sMembershipTool,
		Description: "Check whether GitHub users are listed as members of the Kubernetes GitHub organizations, kubernetes and kubernetes-sigs. " +
			"It reads kubernetes/org's membership config (config/<org>/org.yaml), the roster Kubernetes' own membership process maintains and applies to GitHub, which includes members who hide their membership on GitHub. " +
			"A listed person has been admitted by that process, though their GitHub invitation may still be pending, so say they are listed in the Kubernetes roster rather than that GitHub shows them as a member. " +
			"Use it whenever a question turns on whether an author, reviewer or commenter is a Kubernetes (org) member, instead of guessing from the text or from author_association. " +
			"kubernetes is the broader membership; kubernetes-sigs covers the SIG subproject repositories. GitHub App bot accounts (login ending in [bot]) are never listed. Several logins can be checked in one call.",
		Parameters: schemaK8sMembership,
	}}
}

// k8sRosters caches the organizations' lists for a run: each file is read at most
// once, successfully; a failed read is tried again on the next call.
type k8sRosters struct {
	mu    sync.Mutex
	lists map[string]map[string]bool
}

func (t *githubToolBox) k8sMembership(ctx context.Context, args json.RawMessage) (string, error) {
	var a struct {
		Logins []string `json:"logins"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("bad arguments: %w", err)
	}
	if len(a.Logins) == 0 {
		return "", fmt.Errorf("logins is required")
	}
	if len(a.Logins) > maxMembershipLogins {
		return "", fmt.Errorf("at most %d logins per call", maxMembershipLogins)
	}

	t.k8s.mu.Lock()
	defer t.k8s.mu.Unlock()
	if t.k8s.lists == nil {
		t.k8s.lists = map[string]map[string]bool{}
	}
	failed := map[string]error{}
	for _, org := range k8sorg.Orgs {
		if t.k8s.lists[org] != nil {
			continue
		}
		list, err := t.readK8sOrg(ctx, org)
		if err != nil {
			failed[org] = err
			continue
		}
		t.k8s.lists[org] = list
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Kubernetes GitHub org roster, from %s config/<org>/org.yaml (\"listed\" means admitted by Kubernetes' membership process; the GitHub invitation may still be pending):\n", k8sorg.ConfigRepo)
	for _, raw := range a.Logins {
		login := strings.TrimPrefix(strings.TrimSpace(raw), "@")
		// A GitHub App's bot account (dependabot[bot]) is a real author login, but
		// an App is no org member and the roster never lists one.
		name, bot := appBot(login)
		if !k8sorg.IsLogin(name) {
			fmt.Fprintf(&b, "- %q: not a GitHub login\n", raw)
			continue
		}
		var parts []string
		for _, org := range k8sorg.Orgs {
			if err, bad := failed[org]; bad {
				parts = append(parts, fmt.Sprintf("%s: unknown (could not read its config: %v)", org, err))
				continue
			}
			admin, in := t.k8s.lists[org][strings.ToLower(login)]
			switch {
			case bot || !in:
				parts = append(parts, org+": not listed")
			case admin:
				parts = append(parts, org+": listed as an admin")
			default:
				parts = append(parts, org+": listed as a member")
			}
		}
		who := "@" + login
		if bot {
			who += " (a GitHub App bot account, not a user)"
		}
		fmt.Fprintf(&b, "- %s: %s\n", who, strings.Join(parts, "; "))
	}
	return b.String(), nil
}

// readK8sOrg reads and parses one organization's membership file.
func (t *githubToolBox) readK8sOrg(ctx context.Context, org string) (map[string]bool, error) {
	raw, err := t.gh.FileBytes(ctx, t.token, k8sorg.ConfigRepo, k8sorg.ConfigPath(org), "")
	if err != nil {
		return nil, err
	}
	if len(raw) > k8sorg.MaxConfigBytes {
		return nil, fmt.Errorf("file is over %d bytes", k8sorg.MaxConfigBytes)
	}
	return k8sorg.Parse(raw)
}

// appBot reports whether login names a GitHub App's bot account (the "[bot]" suffix,
// in any case, as GitHub's activity reader matches it), and the login without it.
func appBot(login string) (name string, bot bool) {
	const suffix = "[bot]"
	if len(login) > len(suffix) && strings.EqualFold(login[len(login)-len(suffix):], suffix) {
		return login[:len(login)-len(suffix)], true
	}
	return login, false
}
