package registrypurge_test

import (
	"strings"
	"testing"
)

const (
	acr       = registry + ".azurecr.io/"
	digestA   = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB   = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	lockCall  = "az acr repository update --name " + registry + " --image "
	lockFlag  = " --delete-enabled false"
	openFlag  = " --delete-enabled true"
	deployEnv = "KUBE_NS=gofer"
)

func protect(t *testing.T, env ...string) result {
	t.Helper()
	return run(t, append([]string{
		"MOCK_WEB=" + acr + "gofer:b6a58de",
		"MOCK_SNAPSHOT=" + acr + "gofer:b6a58de",
		"MOCK_RUNTIME=" + acr + "gofer-runtime:33e2141",
		"MOCK_LOCKED_TAGS=gofer:b6a58de gofer:8ae3240 gofer-runtime:33e2141 gofer-runtime:02df550",
		"MOCK_LOCKED_DIGESTS=gofer-runtime@" + digestA,
	}, env...), target("registry-protect", "KUBE_CONTEXT=review-fake")...)
}

func (r result) locked(image string) int   { return r.index(lockCall + image + lockFlag) }
func (r result) unlocked(image string) int { return r.index(lockCall + image + openFlag) }

func (r result) unlockedAny() bool {
	for _, c := range r.calls {
		if strings.Contains(c, openFlag) {
			return true
		}
	}
	return false
}

// registry-protect locks what the cluster runs, then unlocks every other lock in
// gofer's repositories, and nothing the cluster runs.
func TestProtectKeepsExactlyWhatRuns(t *testing.T) {
	r := protect(t)
	if r.err != nil {
		t.Fatal(r.output)
	}
	web, rt := r.locked("gofer:b6a58de"), r.locked("gofer-runtime:33e2141")
	if web < 0 || rt < 0 {
		t.Fatalf("the running images were not locked: %v", r.calls)
	}
	for _, image := range []string{"gofer:8ae3240", "gofer-runtime:02df550", "gofer-runtime@" + digestA} {
		i := r.unlocked(image)
		if i < 0 {
			t.Errorf("%s was not unlocked: %v", image, r.calls)
		}
		if i >= 0 && (i < web || i < rt) {
			t.Errorf("%s was unlocked before the running images were locked: %v", image, r.calls)
		}
	}
	for _, image := range []string{"gofer:b6a58de", "gofer-runtime:33e2141"} {
		if r.unlocked(image) >= 0 {
			t.Errorf("unlocked the running %s: %v", image, r.calls)
		}
	}
	for _, c := range r.calls {
		if strings.HasPrefix(c, "az ") && strings.Contains(c, "update") && !strings.Contains(c, "--subscription "+subscription) {
			t.Errorf("a write without the subscription: %s", c)
		}
	}
}

// sync as make deploy runs it: no ACR_NAME (the registry is read from the images)
// and no subscription.
func TestDeploySyncFindsTheRegistry(t *testing.T) {
	r := runTool(t, []string{
		deployEnv, "PURGE_REPOS=gofer gofer-runtime",
		"MOCK_WEB=" + acr + "gofer:abc1234", "MOCK_RUNTIME=" + acr + "gofer-runtime:abc1234",
		"MOCK_LOCKED_TAGS=gofer:abc1234 gofer:b6a58de gofer-runtime:abc1234 gofer-runtime:33e2141",
	}, "bash", "hack/registrypurge/protect.sh", "sync", "kubectl", "--context", "review-fake")
	if r.err != nil {
		t.Fatal(r.output)
	}
	if r.unlocked("gofer:b6a58de") < 0 || r.unlocked("gofer-runtime:33e2141") < 0 ||
		r.unlocked("gofer:abc1234") >= 0 || r.unlocked("gofer-runtime:abc1234") >= 0 {
		t.Errorf("want only the replaced images unlocked: %v", r.calls)
	}
	for _, c := range r.calls {
		if strings.Contains(c, "--subscription") {
			t.Errorf("a subscription nobody gave: %s", c)
		}
	}
}

// The snapshot CronJob can run an older web image than the StatefulSet: both stay.
func TestProtectKeepsTheSnapshotImage(t *testing.T) {
	r := protect(t, "MOCK_SNAPSHOT="+acr+"gofer:8ae3240")
	if r.err != nil {
		t.Fatal(r.output)
	}
	if r.locked("gofer:8ae3240") < 0 || r.unlocked("gofer:8ae3240") >= 0 {
		t.Errorf("the CronJob's image is not kept: %v", r.calls)
	}
}

// An image deployed by digest is kept by locking its manifest; a tag and a digest
// together keep both.
func TestProtectLocksADigest(t *testing.T) {
	r := protect(t, "MOCK_RUNTIME="+acr+"gofer-runtime:33e2141@"+digestA)
	if r.err != nil {
		t.Fatal(r.output)
	}
	for _, image := range []string{"gofer-runtime:33e2141", "gofer-runtime@" + digestA} {
		if r.locked(image) < 0 || r.unlocked(image) >= 0 {
			t.Errorf("%s is not kept: %v", image, r.calls)
		}
	}
	r = protect(t, "MOCK_RUNTIME="+acr+"gofer-runtime@"+digestB)
	if r.err != nil {
		t.Fatal(r.output)
	}
	if r.locked("gofer-runtime@"+digestB) < 0 || r.unlocked("gofer-runtime:33e2141") < 0 {
		t.Errorf("want the digest locked and the old tag unlocked: %v", r.calls)
	}
}

// Whatever cannot be read or locked, nothing is unlocked: the purge would delete it.
func TestProtectUnlocksNothingOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		env        []string
	}{
		{"statefulset read", "could not read the gofer StatefulSet", []string{"MOCK_KFAIL=statefulset"}},
		{"cronjob read", "could not read the gofer-snapshot CronJob", []string{"MOCK_KFAIL=cronjob"}},
		{"agentapp read", "could not read the gofer AgentApp", []string{"MOCK_KFAIL=agentapp"}},
		{"no web image", "names no image", []string{"MOCK_WEB="}},
		{"no runtime image", "names no image", []string{"MOCK_RUNTIME="}},
		{"lock refused", "could not lock", []string{"MOCK_FAIL=lock"}},
		{"tags unreadable", "could not read the locked tags", []string{"MOCK_FAIL=show-tags"}},
		{"manifests unreadable", "could not read the locked manifests", []string{"MOCK_FAIL=manifests"}},
		{"unreadable reference", "cannot read the image reference", []string{"MOCK_RUNTIME=" + acr + "Gofer-Runtime:1"}},
		{"another registry", "runs no image from", []string{"MOCK_WEB=other12345.azurecr.io/gofer:1", "MOCK_SNAPSHOT=", "MOCK_RUNTIME=other12345.azurecr.io/gofer-runtime:1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := protect(t, tc.env...)
			if r.err == nil {
				t.Fatalf("passed: %s", r.output)
			}
			if !strings.Contains(r.output, tc.want) {
				t.Errorf("output lacks %q: %s", tc.want, r.output)
			}
			if tc.name == "tags unreadable" || tc.name == "manifests unreadable" {
				return // the locks before it stand; it stops before unlocking that repository
			}
			if r.unlockedAny() {
				t.Errorf("unlocked something: %v", r.calls)
			}
		})
	}
}

// lock, as make deploy runs it before applying anything: the images being deployed,
// on their Azure registry; any other reference calls no az.
func TestLockBeforeDeploy(t *testing.T) {
	script := []string{"hack/registrypurge/protect.sh", "lock"}
	r := runTool(t, []string{deployEnv, "IMAGE=" + acr + "gofer:abc1234", "RUNTIME_IMAGE=" + acr + "gofer-runtime:abc1234"}, "bash", script...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	if r.locked("gofer:abc1234") < 0 || r.locked("gofer-runtime:abc1234") < 0 {
		t.Errorf("calls: %v", r.calls)
	}

	r = runTool(t, []string{deployEnv, "MOCK_FAIL=lock", "IMAGE=" + acr + "gofer:abc1234", "RUNTIME_IMAGE=" + acr + "gofer-runtime:abc1234"}, "bash", script...)
	if r.err == nil || !strings.Contains(r.output, "could not lock") {
		t.Errorf("a refused lock must stop the deploy: %v %s", r.err, r.output)
	}

	r = runTool(t, []string{deployEnv, "IMAGE=localhost/gofer:dev", "RUNTIME_IMAGE=ghcr.io/you/gofer-runtime:v1"}, "bash", script...)
	if r.err != nil || len(r.calls) > 0 {
		t.Errorf("want no calls for other registries: %v %v %s", r.err, r.calls, r.output)
	}

	r = runTool(t, []string{deployEnv, "IMAGE=" + acr + "gofer:$(id)", "RUNTIME_IMAGE=" + acr + "gofer-runtime:1"}, "bash", script...)
	if r.err == nil || r.has("acr repository update") {
		t.Errorf("an unreadable reference must lock nothing and fail: %v %v", r.err, r.calls)
	}
}

// make deploy locks the new images before it applies anything and releases the old
// ones only after it applied everything; a deploy from any other registry does
// neither.
func TestDeployLocksFirstAndReleasesLast(t *testing.T) {
	images := []string{"IMAGE=" + acr + "gofer:abc1234", "RUNTIME_IMAGE=" + acr + "gofer-runtime:abc1234"}
	r := runTool(t, nil, "make", append([]string{"-n", "--no-print-directory", "KUBE_CONTEXT=review-fake", "deploy-apply"}, images...)...)
	if r.err != nil {
		t.Fatal(r.output)
	}
	lines := strings.Split(r.output, "\n")
	find := func(part string) int {
		for i, l := range lines {
			if strings.Contains(l, part) {
				return i
			}
		}
		return -1
	}
	lock, sync := find("protect.sh lock"), find("protect.sh sync")
	firstApply, cronjob := find(" apply -f "), find("set image cronjob/gofer-snapshot")
	if lock < 0 || sync < 0 || firstApply < 0 || cronjob < 0 {
		t.Fatalf("missing a step: %s", r.output)
	}
	if lock > firstApply {
		t.Errorf("the images are locked after something is applied: %s", r.output)
	}
	if sync < cronjob {
		t.Errorf("the old images are released before the deploy is done: %s", r.output)
	}

	for _, args := range [][]string{
		{"IMAGE=localhost/gofer:dev", "RUNTIME_IMAGE=localhost/gofer-runtime:dev"},
		append([]string{"REGISTRY_PROTECT=false"}, images...),
	} {
		r = runTool(t, nil, "make", append([]string{"-n", "--no-print-directory", "KUBE_CONTEXT=review-fake", "deploy-apply"}, args...)...)
		if r.err != nil || strings.Contains(r.output, "protect.sh") {
			t.Errorf("%v: want no locking: %v %s", args, r.err, r.output)
		}
	}
}
