package markdown

import (
	"strings"
	"testing"

	"github.com/jackfrancis/gofer/internal/worklist"
)

func TestRendersFormatting(t *testing.T) {
	out := string(ToSafeHTML("**bold** and _italic_"))
	if !strings.Contains(out, "<strong>bold</strong>") || !strings.Contains(out, "<em>italic</em>") {
		t.Fatalf("formatting not rendered: %s", out)
	}
}

// Untrusted Markdown must never yield executable HTML.
func TestSanitizesScript(t *testing.T) {
	out := string(ToSafeHTML("hi\n\n<script>alert(1)</script>\n\n<img src=x onerror=alert(1)>"))
	if strings.Contains(out, "<script") || strings.Contains(out, "onerror") {
		t.Fatalf("dangerous HTML not sanitized: %s", out)
	}
}

func TestLinkIsSafe(t *testing.T) {
	out := string(ToSafeHTML("[x](https://example.com)"))
	if !strings.Contains(out, `href="https://example.com"`) {
		t.Fatalf("link not rendered: %s", out)
	}
	if !strings.Contains(out, `rel=`) {
		t.Fatalf("fully-qualified link should carry rel attributes: %s", out)
	}
}

// No reply may make the browser fetch anything: every image form renders without an
// <img>, as a link to its source where it can be one, so the page's one third-party
// image host (the header's GitHub avatar) cannot be reached from a reply.
func TestImagesRenderAsLinks(t *testing.T) {
	for _, tc := range []struct {
		name, src, want string
	}{
		{"inline", "![the cat](https://avatars.githubusercontent.com/u/1?leak=secret)",
			`<a href="https://avatars.githubusercontent.com/u/1?leak=secret" rel="nofollow noreferrer noopener" target="_blank">the cat</a>`},
		{"reference", "![cat][c]\n\n[c]: https://example.com/c.png", `href="https://example.com/c.png"`},
		{"no alt", "![](https://example.com/c.png)", `>https://example.com/c.png</a>`},
		{"emphasis in alt", "![*a* b](https://example.com/c.png)", `>a b</a>`},
		{"entity in alt", "![Build &amp; Test](https://example.com/badge.svg)", `>Build &amp; Test</a>`},
		{"escape in alt", `![a \*b\* &lt;c&gt;](https://example.com/c.png)`, `>a *b* &lt;c&gt;</a>`},
		{"line break in alt", "![build\nstatus](https://example.com/badge.svg)", `>build status</a>`},
		{"hard break in alt", "![build  \nstatus](https://example.com/badge.svg)", `>build status</a>`},
		{"code in alt", "![`go test` badge](https://example.com/b.svg)", `>go test badge</a>`},
		{"entity inside a link", "[![Build &amp; Test](https://example.com/b.svg)](https://example.com/ci)", `target="_blank">Build &amp; Test</a>`},
		{"inside a link", "[![badge](https://example.com/b.svg)](https://example.com/ci)", `<a href="https://example.com/ci" rel="nofollow noreferrer noopener" target="_blank">badge</a>`},
		{"dangerous scheme", "![x](javascript:alert(1))", `<p>x</p>`},
		{"data uri", "![x](data:image/png;base64,AAAA)", `<p>x</p>`},
		{"raw html", `<img src="https://avatars.githubusercontent.com/u/1">`, ""}, // goldmark omits raw HTML
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := string(ToSafeHTML(tc.src))
			if strings.Contains(out, "<img") {
				t.Fatalf("rendered an <img>: %s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("got %s, want it to contain %s", out, tc.want)
			}
		})
	}
}

// A companion link follows every link and bare URL the Companion names one for,
// outside the link, and is the only class the sanitizer keeps.
func TestCompanionLinks(t *testing.T) {
	c := func(dest string) (string, string, string, bool) {
		if r, ok := worklist.ItemLinkRef(dest); ok && strings.HasPrefix(r.Repo, "o/r") && r.Number == 42 {
			return "/items/thread?id=github%3Ao%2Fr%2342", "gofer thread", `Open this item's thread in gofer`, true
		}
		return "", "", "", false
	}
	const comp = ` <a class="zz-thread-link" href="/items/thread?id=github%3Ao%2Fr%2342" title="Open this item&#39;s thread in gofer" rel="nofollow">gofer thread</a>`
	for _, tc := range []struct {
		name, src, want string
		n               int
	}{
		{"link", "See [the PR](https://github.com/o/r/pull/42).", `the PR</a>` + comp + `.`, 1},
		{"autolink", "See https://github.com/o/r/pull/42 now", `https://github.com/o/r/pull/42</a>` + comp + ` now`, 1},
		{"angle autolink", "See <https://github.com/o/r/pull/42>", `https://github.com/o/r/pull/42</a>` + comp, 1},
		{"twice", "[a](https://github.com/o/r/pull/42) and [b](https://github.com/o/r/pull/42/files)", comp, 2},
		{"other link", "[x](https://example.com)", `example.com" rel="nofollow noreferrer noopener" target="_blank">x</a></p>`, 0},
		{"image", "![pic](https://github.com/o/r/pull/42)", `>pic</a></p>`, 0},
		{"code", "`https://github.com/o/r/pull/42`", `<code>https://github.com/o/r/pull/42</code>`, 0},
		{"in a table", "| a |\n|---|\n| [p](https://github.com/o/r/pull/42) |", comp, 1},
		{"escaped destination", `[x](https://github.com/o/r\_x/pull/42)`, `r_x/pull/42" rel="nofollow noreferrer noopener" target="_blank">x</a>` + comp, 1},
		{"www link text", "[www.github.com/o/r/pull/42](https://www.github.com/o/r/pull/42)", comp, 1},
		{"host case", "[pr](https://GitHub.com/o/r/pull/42)", `pr</a>` + comp, 1},
		{"www autolink", "see www.github.com/o/r/pull/42 now", comp, 1},
		{"raw class", `<a class="zz-thread-link" href="/x">y</a>`, `<p>y</p>`, 0}, // goldmark omits raw HTML
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := string(ToSafeHTMLWith(tc.src, c))
			if !strings.Contains(out, tc.want) {
				t.Errorf("got %s\nwant it to contain %s", out, tc.want)
			}
			if n := strings.Count(out, `class="zz-thread-link"`); n != tc.n {
				t.Errorf("%d companions, want %d: %s", n, tc.n, out)
			}
			if plain := string(ToSafeHTML(tc.src)); strings.Contains(plain, `class="zz-thread-link"`) {
				t.Errorf("ToSafeHTML placed a companion: %s", plain)
			}
		})
	}
}
