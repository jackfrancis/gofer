// Package githubtest has test helpers for code that talks to GitHub through
// internal/github. It imports nothing of gofer's, so the github package's own tests
// can use it too.
package githubtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// PublicRepos wraps a stub GitHub API handler so it answers the public-only gate's
// repository lookup, GET /repos/{owner}/{name}, as a public repository whose
// canonical name is the one asked for. Every other request goes to h, through
// OnePull.
func PublicRepos(h http.HandlerFunc) http.Handler {
	inner := OnePull(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := RepoLookup(r); ok {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "full_name": name, "private": false})
			return
		}
		inner.ServeHTTP(w, r)
	})
}

// OnePull wraps a stub GitHub API handler whose issue and pull fixtures name no node
// ID: a fixture that names none on either read of a path describes one pull request,
// so the issue answer is given a node ID (from its id) and the pull answer at the
// same path afterwards the same one, and a pull answer naming no base repository is
// given the one it was served from. A fixture naming a node ID on either read is
// served as written, so a test can describe two items, or an answer with no node ID.
func OnePull(h http.Handler) http.Handler {
	var mu sync.Mutex
	nodes := map[string]string{} // owner/name#number -> node ID given to its issue
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, kind := itemPath(r.URL.Path)
		if kind == "" || r.Method != http.MethodGet {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		body := rec.Body.Bytes()
		var obj map[string]any
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if rec.Code == http.StatusOK && dec.Decode(&obj) == nil && obj != nil {
			mu.Lock()
			_, named := obj["node_id"]
			switch {
			case kind == "issues" && !named:
				node := fmt.Sprintf("N_%s_%v", key, obj["id"])
				nodes[key] = node
				obj["node_id"] = node
			case kind == "issues":
				delete(nodes, key)
			case kind == "pulls" && !named && nodes[key] != "":
				obj["node_id"] = nodes[key]
			}
			if _, ok := obj["base"]; kind == "pulls" && !ok {
				obj["base"] = map[string]any{"repo": map[string]any{"full_name": key[:strings.IndexByte(key, '#')]}}
			}
			mu.Unlock()
			if b, err := json.Marshal(obj); err == nil {
				body = b
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

// itemPath reports whether p reads one issue or pull request
// (/repos/{owner}/{name}/issues|pulls/{number}), as owner/name#number and the kind.
func itemPath(p string) (string, string) {
	rest, ok := strings.CutPrefix(p, "/repos/")
	if !ok {
		return "", ""
	}
	segs := strings.Split(rest, "/")
	if len(segs) != 4 || (segs[2] != "issues" && segs[2] != "pulls") || segs[3] == "" {
		return "", ""
	}
	return segs[0] + "/" + segs[1] + "#" + segs[3], segs[2]
}

// RepoLookup reports whether r is the gate's repository lookup, and for which
// owner/name.
func RepoLookup(r *http.Request) (string, bool) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/repos/")
	if !ok || r.Method != http.MethodGet {
		return "", false
	}
	segs := strings.Split(rest, "/")
	if len(segs) != 2 || segs[0] == "" || segs[1] == "" {
		return "", false
	}
	return segs[0] + "/" + segs[1], true
}
