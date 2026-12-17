package registrypurge_test

import (
	"encoding/json"
	"strings"
	"testing"
)

// A rejected deployment never set this lock and never ran the image. A manual
// lock placed later must not be treated as this cluster's when its claim expires.
func TestDeniedAttemptDoesNotOwnLaterManualLock(t *testing.T) {
	w := newWorld(t)
	runtime := acr + "gofer-runtime:aaa1111"
	w.deploy(t, acr+"gofer:aaa1111", runtime)
	attempt := deployEnv(acr+"gofer:bbb2222", runtime)
	r := w.script(t, "lock", append(attempt, "MOCK_FAIL_IMAGE=gofer:bbb2222")...)
	manual := host + " gofer:bbb2222"
	if r.err == nil || !strings.Contains(r.output, "DENIED") || w.isLocked(t, manual) {
		t.Fatalf("expected a refused pre-deploy lock: %s", r.output)
	}
	w.expireClaims(t)
	w.set(t, "registry-locks", w.get(t, "registry-locks")+manual+"\n")
	r = w.protect(t)
	if !w.isLocked(t, manual) {
		t.Fatalf("released a manual lock after the failed deployment: %s", r.output)
	}
}

// A transport error may include the image path. A legal tag containing an
// ACR error code is not itself a response that confirms the image is gone.
func TestTagInNetworkErrorIsNotAConfirmedAbsence(t *testing.T) {
	w := newWorld(t)
	oldWeb := acr + "gofer:fix-manifest_unknown"
	runtime := acr + "gofer-runtime:aaa1111"
	w.deploy(t, oldWeb, runtime)
	w.cluster(t, acr+"gofer:bbb2222", "", runtime)
	wrapRegistryTool(t, w, "az", `
case "$*" in
*"--delete-enabled true"*)
    echo "ERROR: HTTPSConnectionPool(host='fakeregistry.azurecr.io', port=443): Max retries exceeded with url: /acr/v1/gofer/_tags/fix-manifest_unknown (Caused by ProxyError('Connection reset'))" >&2
    exit 1 ;;
esac
exec "$MOCK_DIR/az-fake" "$@"
`)
	r := w.protect(t)
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(w.get(t, "cm.json")), &cm); err != nil {
		t.Fatal(err)
	}
	if r.err == nil || !strings.Contains(cm.Data["releasing"], "gofer:fix-manifest_unknown") {
		t.Fatalf("expected a failed, in-flight release; record=%v\n%s", cm.Data, r.output)
	}
}
