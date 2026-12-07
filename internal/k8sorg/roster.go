package k8sorg

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Membership is what gofer knows of one login.
type Membership struct {
	// Org is the highest-reach organization (Orgs order) listing the login, or ""
	// for none.
	Org string
	// Admin reports that Org lists the login among its admins (org owners).
	Admin bool
	// Complete reports that every organization's list was read, so an empty Org
	// means "not a member" rather than "not known".
	Complete bool
}

// Resolve looks login up in lists (Parse's result, by organization), in Orgs order.
func Resolve(lists map[string]map[string]bool, login string) Membership {
	key := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(login), "@"))
	complete := true
	for _, org := range Orgs {
		l, ok := lists[org]
		if !ok {
			complete = false
			continue
		}
		if admin, in := l[key]; in && key != "" {
			return Membership{Org: org, Admin: admin, Complete: complete}
		}
	}
	return Membership{Complete: complete}
}

// DefaultSource is where the web tier reads membership files: GitHub's raw file host,
// anonymously (the repository is public), at kubernetes/org's main branch.
const DefaultSource = "https://raw.githubusercontent.com/" + ConfigRepo + "/main"

// RefreshEvery is how often a Roster re-reads the files. Membership changes a few
// times a week; an unchanged file costs a 304.
const RefreshEvery = 24 * time.Hour

// Retry bounds: after a failed read a Roster tries again sooner, doubling from
// retryMin up to retryMax, keeping whatever lists it already holds meanwhile.
const (
	retryMin = 5 * time.Minute
	retryMax = time.Hour
)

// Roster is the web tier's copy of the Kubernetes organizations' members. It is
// read on every page render (Lookup) and refreshed in the background (Start). A
// list that fails to read or parse leaves the previous one in place; until the first
// read succeeds the org is unknown, and nothing is marked.
type Roster struct {
	source string
	client *http.Client
	log    *slog.Logger

	mu    sync.RWMutex
	lists map[string]map[string]bool
	etags map[string]string

	cancel context.CancelFunc
	done   chan struct{}
}

// NewRoster builds a Roster reading <source>/config/<org>/org.yaml for each of Orgs.
// A nil client gets one with a timeout that follows no redirect.
func NewRoster(source string, client *http.Client, log *slog.Logger) *Roster {
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			// The file is served where it is asked for; a redirect would name a host
			// gofer did not choose.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Roster{
		source: strings.TrimRight(source, "/"),
		client: client,
		log:    log,
		lists:  map[string]map[string]bool{},
		etags:  map[string]string{},
	}
}

// Lookup reports login's membership from the lists held now. A nil Roster knows
// nothing.
func (r *Roster) Lookup(login string) Membership {
	if r == nil {
		return Membership{}
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return Resolve(r.lists, login)
}

// Refresh reads every organization's file once, keeping each list that fails, and
// returns the failures joined.
func (r *Roster) Refresh(ctx context.Context) error {
	var errs []error
	for _, org := range Orgs {
		if err := r.refreshOrg(ctx, org); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", org, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Roster) refreshOrg(ctx context.Context, org string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.source+"/"+ConfigPath(org), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "gofer")
	r.mu.RLock()
	etag, have := r.etags[org], r.lists[org] != nil
	r.mu.RUnlock()
	if etag != "" && have {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotModified && have:
		return nil
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxConfigBytes+1))
	if err != nil {
		return err
	}
	if len(body) > MaxConfigBytes {
		return fmt.Errorf("file is over %d bytes", MaxConfigBytes)
	}
	list, err := Parse(body)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.lists[org] = list
	r.etags[org] = resp.Header.Get("ETag")
	r.mu.Unlock()
	r.log.Info("kubernetes org roster read", "org", org, "members", len(list))
	return nil
}

// Start refreshes now and then every RefreshEvery in the background, retrying a
// failed read sooner. Stop ends it.
func (r *Roster) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan struct{})
	go func() {
		defer close(r.done)
		retry := retryMin
		for {
			wait := RefreshEvery
			if err := r.Refresh(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				r.log.Warn("kubernetes org roster refresh failed; keeping the lists held", "err", err, "retry_in", retry)
				wait, retry = retry, min(retry*2, retryMax)
			} else {
				retry = retryMin
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
}

// Stop ends the background refresh and waits for it. It is a no-op before Start.
func (r *Roster) Stop() {
	if r == nil || r.cancel == nil {
		return
	}
	r.cancel()
	<-r.done
}
