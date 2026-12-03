package config

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// deployCheckURLs is the shared corpus for SecureOrLoopback and the deploy's shell
// mirror of it (hack/deploycheck/lib.sh, secure_or_loopback), which refuses a deploy
// whose pod would refuse to start. Extend it whenever either changes.
var deployCheckURLs = []string{
	// https: any host url.Parse accepts.
	"https://gofer.example.test",
	"https://gofer.example.test:8443/x?y#z",
	"HTTPS://gofer.example.test",
	"https://user:pw@gofer.example.test",
	"https://:8443",
	"https://gofer.example.test:",
	"https://a:80:90",
	"https://[::1]",
	"https://[2001:db8::1]:443",
	"https://[::1%25eth0]",
	"https://[abc]",
	"https://[127.0.0.1]",
	"https://[::1",
	"https://",
	"https://user@",
	"https://exa mple.com",
	"https://gofer.example.test/%zz",
	"https://gofer.example.test?%zz",
	"https://gofer.example.test#%zz",
	"https://%6Cocalhost",
	"https://gofer%2Eexample.test",
	"https://us{er@gofer.example.test",
	"https://gofer.example.test:99999",
	"https://gofer.example.test:8x",
	"https://gofer_example.test",
	"https://gofer.example.test\x7f",
	"https://münchen.example",
	"https://xn--mnchen-3ya.example",
	"https://münchen.example:8443/pfad",
	"https://m%C3%BCnchen.example",
	"https://user:pässword@münchen.example",
	// http: loopback only.
	"http://localhost",
	"http://localhost:8080",
	"http://localhost:",
	"http://localhost:not-a-port",
	"http://LOCALHOST:8080/",
	"http://gofer.localhost",
	"http://.localhost",
	"http://localhost.example.test",
	"http://user@localhost",
	"http://127.0.0.1",
	"http://127.1.2.3:9",
	"http://127.255.255.254",
	"http://127.0.0.01",
	"http://127.1",
	"http://127.0.0.256",
	"http://127.0.0.1.example.test",
	"http://10.0.0.1",
	"http://0.0.0.0",
	"http://[::1]",
	"http://[::1]:8080",
	"http://[0:0:0:0:0:0:0:1]:8080",
	"http://[0000:0000:0000:0000:0000:0000:0000:0001]",
	"http://[::0:1]",
	"http://[::2]",
	"http://[::]",
	"http://[::ffff:127.0.0.1]",
	"http://[::ffff:7f00:1]",
	"http://[::ffff:10.0.0.1]",
	"http://[::127.0.0.1]",
	"http://[::1%25eth0]",
	"http://[1::2::3]",
	"http://[::1]x",
	"http://::1",
	"http://",
	"http:localhost",
	"http:///localhost",
	"http://gofer.example.test",
	"http://localhost/%zz",
	"http://localhost#%zz",
	"http://localhost?x=%zz",
	"http://münchen.localhost",
	"http://MÜNCHEN.LOCALHOST:8080",
	"http://münchen.example",
	"http://ünicode",
	// neither.
	"ftp://localhost",
	"localhost:8080",
	"localhost",
	"//localhost",
	"",
	":",
	"http://local\thost",
}

// The deploy's preflight and gofer's startup must agree on every URL: a deploy the
// preflight passes must start, and one it refuses must be one gofer would refuse.
func TestDeployCheckMatchesSecureOrLoopback(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skipf("needs bash: %v", err)
	}
	script, err := filepath.Abs("../../hack/deploycheck/config.sh")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range deployCheckURLs {
		want := SecureOrLoopback(u)
		cmd := exec.Command(bash, script, "url", u)
		out, err := cmd.CombinedOutput()
		got := err == nil
		if err != nil {
			if _, ok := err.(*exec.ExitError); !ok {
				t.Fatalf("%q: %v", u, err)
			}
		}
		if got != want {
			t.Errorf("%q: deploy check %v, SecureOrLoopback %v %s", u, got, want, out)
		}
	}
}
