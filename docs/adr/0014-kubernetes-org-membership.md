# ADR 0014 — Kubernetes org membership on the radar

Status: proposed — implemented.
Date: 2026-12-07

## Context

Whether an issue or pull request comes from a Kubernetes org member changes how a
maintainer reads it: a member has been sponsored through Kubernetes' own process; a
first report from an unknown account may be a drive-by or worse. gofer showed the
author's login and avatar but said nothing about membership, and Discuss could not
answer "is the author a Kubernetes org member?": it was not told who opened the item,
and none of its tools could check.

GitHub's own signals fall short. `author_association: MEMBER` and the
`/orgs/{org}/members/{login}` API both depend on whether the reader may see the
membership: a member who keeps it private is invisible to a reader outside the org.

Kubernetes records membership in its own repository: a request issue in
`kubernetes/org` with two sponsors, then an entry in `config/<org>/org.yaml`, which
peribolos applies to GitHub. That file is public and complete, hidden members
included. `kubernetes` is the broader membership; `kubernetes-sigs` covers the SIG
subproject repositories.

## Decision

1. **The web tier keeps a roster** (`internal/k8sorg.Roster`) of the `kubernetes`
   and `kubernetes-sigs` members, read from
   `https://raw.githubusercontent.com/kubernetes/org/main/config/<org>/org.yaml`
   at startup and every 24 hours after (5m to 1h retries after a failure),
   conditionally (ETag), anonymously (no credential; the repository is public),
   following no redirect, at most 4 MiB a file. A master list is simpler and more
   complete than looking up each login gofer meets. It is held in memory only: after
   a restart the marks return with the first read, seconds later.
2. **The file is decoded as YAML, strictly** (`k8sorg.Parse`, over `gopkg.in/yaml.v3`,
   already a dependency): only the top-level `admins` and `members` lists count
   (teams repeat them), and each item is the whole scalar YAML reads, so a layout
   slip such as an over-indented `- bob` (YAML's one string `alice - bob`) is no
   login rather than two members. Every spelling YAML reads the same way (quoted or
   escaped keys, flow collections, comments before the `---`) is the same roster.
   More than one document, a top-level value that is not a mapping, a repeated or
   merge key, either list missing or not a sequence of string logins (a bare
   `members:` is null; an alias, number or boolean is refused), or an empty members
   list fails the parse. A failed read or parse keeps the list the roster had, so a
   changed or broken file fails loudly instead of publishing a partial or wrong
   roster; until a first read succeeds, nobody is marked.
3. **Members' avatars sit in a helm.** Wherever gofer shows a GitHub login with an
   avatar (each item's author on the radar and its thread, the header, the author
   filter), a member's name starts with a `zz-helm` span: a seven-spoked wheel drawn
   for gofer (`static/helm-k8s.svg`, Kubernetes blue), lighter for a kubernetes-sigs
   member who is not a kubernetes one (`helm-sigs.svg`), shown only once the
   kubernetes list has been read, since before then a sigs listing may belong to a
   kubernetes member. `avatar.js` puts the avatar inside it; without script or an
   avatar the helm shows alone. Its label is the tooltip and the accessible name:
   "Kubernetes org member" or "kubernetes-sigs org member" (or admin), kept short.
   Peribolos lists a person once Kubernetes admits them, possibly before they accept
   GitHub's invitation, so the label can run ahead of GitHub for a while; the Discuss
   tool, where conclusions are drawn, says "listed". The mark is
   computed at render from the roster (`Handler.helm`), never stored on an item, so a
   roster change shows on the next render, the radar's background swap included.
4. **Discuss gets the facts.** The item context names who opened the item; the
   discussion names the opener and the author of each comment, review summary and
   inline review comment with GitHub's `author_association` (only values GitHub
   defines); and a tool, `k8s_org_membership`, checks up to 20 logins against the
   same files, read through the workload's public-only GitHub client once per run,
   in the same "listed" terms. An unreadable file is "unknown", never "not listed".
   A GitHub App bot login (`dependabot[bot]`, the suffix in any case) is named as one
   and never listed.
5. **`K8S_MEMBERSHIP=false`** turns the roster off: no request is made and nothing
   is marked. It is on by default. The Discuss tool is unaffected.

## Consequences

- The web tier makes one new kind of outbound request: two anonymous GETs a day to
  `raw.githubusercontent.com`. No credential is sent, nothing about the user or their
  work is in the request, and the answer only ever selects a CSS class.
- The look depends on the file's layout staying a block list of logins; a change
  stops refreshes (logged as a warning) without changing what is shown.
- The runtime and web images should ship together for the Discuss half (the tool,
  the opener line); the radar marks need only the web image.
- Other organizations kept in `kubernetes/org` (kubernetes-client, kubernetes-csi,
  etcd-io, ...) are a one-line change to `k8sorg.Orgs`, with a look to match.
