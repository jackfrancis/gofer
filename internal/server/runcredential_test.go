package server

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/config"
	"github.com/jackfrancis/gofer/internal/identity"
	"github.com/jackfrancis/gofer/internal/ingest"
	"github.com/jackfrancis/gofer/internal/vault"
	"github.com/jackfrancis/gofer/internal/worklist"
)

// agentRoutes is every route of the agent plane with the scope it requires. The
// model-access route is served only in the gateway profile, which agentPlane sets up.
var agentRoutes = []struct {
	method, path, scope string
}{
	{http.MethodPost, "/agent/worklist", "metadata:write"},
	{http.MethodGet, "/agent/worklist", "signals:read"},
	{http.MethodGet, "/agent/worklist/select", "signals:read"},
	{http.MethodGet, "/agent/worklist/item", "signals:read"},
	{http.MethodPost, "/agent/worklist/reply", "metadata:write"},
	{http.MethodPost, "/agent/worklist/research", "metadata:write"},
	{http.MethodPost, "/agent/worklist/turns", "metadata:write"},
	{http.MethodPost, "/agent/worklist/refs", "metadata:write"},
	{http.MethodGet, "/agent/session", "signals:read"},
	{http.MethodPost, "/agent/session/reply", "metadata:write"},
	{http.MethodGet, "/agent/credential", "signals:read"},
	{http.MethodPost, "/agent/model-access", "signals:read"},
}

// agentPlane builds gofer's real router accepting run credentials for origin, and the
// signing key of the control plane that mints them (AEI's, here a test key).
func agentPlane(t *testing.T, origin identity.Origin) (http.Handler, func(identity.Claims) string) {
	t.Helper()
	pub, priv, err := identity.GenerateEd25519()
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		SessionSecret:       []byte(strings.Repeat("s", 32)),
		Audience:            "gofer-agent",
		AgentOrigin:         origin,
		MintPublicKey:       pub,
		ConversationEnabled: true,
		AIConnections: []config.AIConnection{{
			Endpoint: "http://gw/v1/chat/completions", Models: []string{"m"}, Gateway: true, ID: "x",
		}},
	}
	h, _, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), ingest.NoopDispatcher{},
		vault.NewMemoryVault(), worklist.NewMemoryStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// An authority with no default audience mints exactly the claims it is given, so
	// a token with no audience can be made.
	minter := identity.NewEd25519Authority(priv, "", 0)
	return h, func(c identity.Claims) string {
		t.Helper()
		tok, err := minter.Mint(c)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
}

func agentCall(h http.Handler, method, path, bearer string) int {
	req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// gofer's half of AEI's identity grants (agent-execution-interface PR #32): a validly
// signed run credential reaches no agent route unless it carries gofer's audience,
// gofer's origin (when it carries any, or always once origin is required), a subject,
// and the route's scope. A control plane may sign for many apps, and an administrator
// may grant another app gofer's audience, so a signature and an audience alone are
// not enough.
func TestAgentPlaneRefusesForeignRunCredentials(t *testing.T) {
	gofer := identity.Origin{Namespace: "gofer", App: "gofer"}
	required := gofer
	required.Required = true
	all := []string{"signals:read", "metadata:write"}
	good := identity.Claims{RunID: "r1", Subject: "github:1", Scopes: all, Audience: "gofer-agent", Namespace: "gofer", App: "gofer"}
	with := func(edit func(*identity.Claims)) identity.Claims {
		c := good
		c.Scopes = append([]string(nil), good.Scopes...)
		edit(&c)
		return c
	}
	refused := map[string]identity.Claims{
		"another app's origin":               with(func(c *identity.Claims) { c.Namespace, c.App = "team-a", "pyfer" }),
		"another app in gofer's namespace":   with(func(c *identity.Claims) { c.App = "pyfer" }),
		"gofer's app name in another tenant": with(func(c *identity.Claims) { c.Namespace = "team-a" }),
		"a declarative AgentRun":             with(func(c *identity.Claims) { c.App = "" }),
		"no audience (a lifecycle token)":    with(func(c *identity.Claims) { c.Audience = "" }),
		"another audience":                   with(func(c *identity.Claims) { c.Audience = "pyfer-agent" }),
		"no subject":                         with(func(c *identity.Claims) { c.Subject = "" }),
		"no scopes":                          with(func(c *identity.Claims) { c.Scopes = nil }),
		"the interactive wildcard scope":     with(func(c *identity.Claims) { c.Scopes = []string{"*"} }),
	}
	for _, origin := range []identity.Origin{gofer, required} {
		h, mint := agentPlane(t, origin)
		for name, claims := range refused {
			tok := mint(claims)
			for _, r := range agentRoutes {
				if code := agentCall(h, r.method, r.path, tok); code != http.StatusUnauthorized && code != http.StatusForbidden {
					t.Errorf("required=%v, %s: %s %s answered %d, want 401 or 403", origin.Required, name, r.method, r.path, code)
				}
			}
		}
		// A token lacking only the route's scope is refused on that route.
		for _, r := range agentRoutes {
			other := "metadata:write"
			if r.scope == other {
				other = "signals:read"
			}
			tok := mint(with(func(c *identity.Claims) { c.Scopes = []string{other} }))
			if code := agentCall(h, r.method, r.path, tok); code != http.StatusForbidden {
				t.Errorf("required=%v, missing %s: %s %s answered %d, want 403", origin.Required, r.scope, r.method, r.path, code)
			}
		}
		// gofer's own run credential passes authentication on every route (what the
		// handler then makes of an empty request is not this test's concern).
		tok := mint(good)
		for _, r := range agentRoutes {
			if code := agentCall(h, r.method, r.path, tok); code == http.StatusUnauthorized || code == http.StatusForbidden {
				t.Errorf("required=%v, gofer's token: %s %s answered %d", origin.Required, r.method, r.path, code)
			}
		}
	}
}

// A control plane from before origin claims mints none. Until AGENT_REQUIRE_ORIGIN is
// on, gofer accepts those, so it keeps working while AEI is upgraded; once it is on,
// they are refused.
func TestAgentPlaneTokensWithoutOrigin(t *testing.T) {
	legacy := identity.Claims{RunID: "r1", Subject: "github:1", Scopes: []string{"signals:read"}, Audience: "gofer-agent"}
	for _, tc := range []struct {
		required bool
		ok       bool
	}{{false, true}, {true, false}} {
		h, mint := agentPlane(t, identity.Origin{Namespace: "gofer", App: "gofer", Required: tc.required})
		code := agentCall(h, http.MethodGet, "/agent/worklist/select", mint(legacy))
		if got := code != http.StatusUnauthorized && code != http.StatusForbidden; got != tc.ok {
			t.Errorf("required=%v: answered %d, accepted=%v, want %v", tc.required, code, got, tc.ok)
		}
	}
}

// An image-only upgrade leaves AGENT_ORIGIN_NAMESPACE unset while AEI_APP is set:
// gofer then cannot name its own origin, and must refuse every token stamped with
// one, another app's above all, on every route, while a token from before origin
// claims still works.
func TestAgentPlaneWithoutItsOwnNamespace(t *testing.T) {
	h, mint := agentPlane(t, identity.Origin{App: "gofer"})
	base := identity.Claims{RunID: "r1", Subject: "github:1", Scopes: []string{"signals:read", "metadata:write"}, Audience: "gofer-agent"}
	for name, origin := range map[string][2]string{
		"another app's": {"team-a", "pyfer"},
		"gofer's":       {"gofer", "gofer"},
	} {
		c := base
		c.Namespace, c.App = origin[0], origin[1]
		tok := mint(c)
		for _, r := range agentRoutes {
			if code := agentCall(h, r.method, r.path, tok); code != http.StatusUnauthorized && code != http.StatusForbidden {
				t.Errorf("token stamped with %s origin: %s %s answered %d, want 401 or 403", name, r.method, r.path, code)
			}
		}
	}
	legacy := mint(base)
	for _, r := range agentRoutes {
		if code := agentCall(h, r.method, r.path, legacy); code == http.StatusUnauthorized || code == http.StatusForbidden {
			t.Errorf("token from before origin claims: %s %s answered %d", r.method, r.path, code)
		}
	}
}
