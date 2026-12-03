package identity

import (
	"crypto/ed25519"
	"encoding/base64"
	"strconv"
	"testing"
	"time"
)

func TestEd25519RoundTrip(t *testing.T) {
	_, priv, err := GenerateEd25519()
	if err != nil {
		t.Fatal(err)
	}
	a := NewEd25519Authority(priv, "gofer-agent", time.Minute)
	tok, err := a.Mint(Claims{RunID: "r1", Subject: "u1", Scopes: []string{"github:read"}})
	if err != nil {
		t.Fatal(err)
	}
	c, ok := a.Verify(tok)
	if !ok {
		t.Fatal("verify failed")
	}
	if c.RunID != "r1" || c.Subject != "u1" || c.Audience != "gofer-agent" {
		t.Fatalf("bad claims: %+v", c)
	}
}

func TestAudienceEnforced(t *testing.T) {
	pub, priv, _ := GenerateEd25519()
	a := NewEd25519Authority(priv, "gofer-agent", time.Minute)
	tok, _ := a.Mint(Claims{RunID: "r1", Subject: "u1"})

	if _, ok := NewEd25519Verifier(pub, "other-audience").Verify(tok); ok {
		t.Fatal("expected audience mismatch to fail")
	}
	if _, ok := NewEd25519Verifier(pub, "gofer-agent").Verify(tok); !ok {
		t.Fatal("expected matching audience to pass")
	}
}

// A verify-only tier holding the wrong (or any) public key must never accept a
// token it did not sign — the web tier cannot forge a job token.
func TestVerifierCannotForge(t *testing.T) {
	_, priv1, _ := GenerateEd25519()
	pub2, _, _ := GenerateEd25519()
	a := NewEd25519Authority(priv1, "gofer-agent", time.Minute)
	tok, _ := a.Mint(Claims{RunID: "r1", Subject: "u1"})
	if _, ok := NewEd25519Verifier(pub2, "gofer-agent").Verify(tok); ok {
		t.Fatal("verifier with the wrong key must reject")
	}
}

func TestExpiry(t *testing.T) {
	_, priv, _ := GenerateEd25519()
	pub := priv.Public().(ed25519.PublicKey)
	// Mint two minutes in the past with a one-minute TTL, so the token is expired.
	s := &ed25519Signer{
		priv: priv,
		ttl:  time.Minute,
		now:  func() time.Time { return time.Now().Add(-2 * time.Minute) },
		ver:  &ed25519Verifier{pub: pub, audience: "gofer-agent", now: time.Now},
	}
	tok, _ := s.Mint(Claims{RunID: "r1", Subject: "u1"})
	if _, ok := s.Verify(tok); ok {
		t.Fatal("expected expired token to fail")
	}
}

// A token with no audience is a lifecycle credential (it may complete its run, never
// reach a workload), and a verifier built without an audience accepts nothing: the
// web tier must never fall back to "any audience".
func TestAudienceRequired(t *testing.T) {
	pub, priv, _ := GenerateEd25519()
	noAud, err := NewEd25519Authority(priv, "", time.Minute).Mint(Claims{RunID: "r1", Subject: "u1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := NewEd25519Verifier(pub, "gofer-agent").Verify(noAud); ok {
		t.Fatal("a token with no audience must be rejected")
	}
	withAud, _ := NewEd25519Authority(priv, "gofer-agent", time.Minute).Mint(Claims{RunID: "r1", Subject: "u1"})
	if _, ok := NewEd25519Verifier(pub, "").Verify(withAud); ok {
		t.Fatal("a verifier with no audience must accept no token")
	}
	if _, ok := NewEd25519Verifier(pub, "").Verify(noAud); ok {
		t.Fatal("a verifier with no audience must not accept a token with none either")
	}
}

func TestOrigin(t *testing.T) {
	pub, priv, _ := GenerateEd25519()
	a := NewEd25519Authority(priv, "gofer-agent", time.Minute)
	mint := func(ns, app string) string {
		t.Helper()
		tok, err := a.Mint(Claims{RunID: "r1", Subject: "github:1", Namespace: ns, App: app})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	gofer := Origin{Namespace: "gofer", App: "gofer"}
	required := Origin{Namespace: "gofer", App: "gofer", Required: true}
	cases := []struct {
		name    string
		origin  Origin
		ns, app string
		want    bool
	}{
		{"no expected origin, no claims", Origin{}, "", "", true},
		{"no expected origin, stamped with another app", Origin{}, "team-a", "pyfer", false},
		{"no expected origin, stamped with gofer's", Origin{}, "gofer", "gofer", false},
		{"app only (image-only upgrade), no claims", Origin{App: "gofer"}, "", "", true},
		{"app only (image-only upgrade), stamped with another app", Origin{App: "gofer"}, "team-a", "pyfer", false},
		{"app only (image-only upgrade), stamped with gofer's", Origin{App: "gofer"}, "gofer", "gofer", false},
		{"namespace only, stamped with another app in it", Origin{Namespace: "gofer"}, "gofer", "pyfer", false},
		{"matching", gofer, "gofer", "gofer", true},
		{"pre-origin control plane", gofer, "", "", true},
		{"wrong namespace", gofer, "team-a", "gofer", false},
		{"wrong app", gofer, "gofer", "pyfer", false},
		{"declarative AgentRun in gofer's namespace", gofer, "gofer", "", false},
		{"app with no namespace", gofer, "", "gofer", false},
		{"required, matching", required, "gofer", "gofer", true},
		{"required, no claims", required, "", "", false},
		{"required, wrong app", required, "gofer", "pyfer", false},
		{"required with no namespace fails closed", Origin{App: "gofer", Required: true}, "gofer", "gofer", false},
		{"required with nothing fails closed", Origin{Required: true}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, ok := NewEd25519Verifier(pub, "gofer-agent", WithOrigin(tc.origin)).Verify(mint(tc.ns, tc.app))
			if ok != tc.want {
				t.Fatalf("Verify = %v, want %v", ok, tc.want)
			}
			if ok && (c.Namespace != tc.ns || c.App != tc.app) {
				t.Fatalf("origin claims = %q/%q, want %q/%q", c.Namespace, c.App, tc.ns, tc.app)
			}
		})
	}
}

// AEI's control plane mints the claims gofer verifies; its JSON names must stay the
// ones this package reads. This is the payload agent-execution-interface's
// control.Claims marshals, origin claims and actor host included.
func TestReadsControlPlaneClaims(t *testing.T) {
	pub, priv, _ := GenerateEd25519()
	payload := `{"run":"r1","sub":"github:1","scp":["signals:read"],"aud":"gofer-agent","actor_host":"","namespace":"gofer","app":"gofer","exp":` +
		strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10) + `}`
	b := base64.RawURLEncoding.EncodeToString([]byte(payload))
	tok := b + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(b)))
	c, ok := NewEd25519Verifier(pub, "gofer-agent", WithOrigin(Origin{Namespace: "gofer", App: "gofer", Required: true})).Verify(tok)
	if !ok {
		t.Fatal("a control-plane token with gofer's origin must verify")
	}
	if c.RunID != "r1" || c.Subject != "github:1" || len(c.Scopes) != 1 || c.Namespace != "gofer" || c.App != "gofer" {
		t.Fatalf("bad claims: %+v", c)
	}
}
