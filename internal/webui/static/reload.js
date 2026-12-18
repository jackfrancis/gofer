// Worklist refresh watcher and the background swap of the radar and the Discuss
// thread. On a thread it watches a refresh only while its item awaits one (after
// Unhide), so the header gets its score without a click, or while a refresh runs (an
// item's own refresh), to show that item once it lands; otherwise (data-watch="0") it
// only holds the swap, which thread.js's poll for a pending reply asks for
// (window.goferSwap). The page is rendered with the refresh version read before
// its items (data-done: every refresh up to it had ended) and whether one looked in
// flight (data-active). This script polls /items/refresh-status with that version —
// every data-poll-secs while a refresh runs, every data-idle-poll-secs otherwise —
// and updates the page once the server says a refresh has ended since, so new work
// appears without a click: from a scheduled pass that started and ended between two
// polls, or from one that ended while the next was already running. It shows
// "refreshing from GitHub…" while one runs. The items' refresh buttons
// (data-refresh-item) follow every poll: disabled while a run is in flight (one
// started in another tab, say), since a click would start nothing, and back to idle
// once none is, whoever disabled them (a run the render saw pending may have been
// refused, which ends nothing and so updates nothing); each answer's status (the
// notice, the buttons) shows at once. Every refresh button's tooltip ends with when
// the last refresh started (data-last-refresh), worded here in the viewer's time.
//
// On the radar and a thread (body data-view "worklist" or "thread") the update is a
// background swap: the script fetches the page again and morphs the new render into
// the one on screen
// (swap, below), so the scroll position, focus, open menus, checked items, a search
// and unsent text all stay as they are. Rows are matched by their data-key or id;
// anything the user is in the middle of (the focused control, a control whose value
// differs from what the page rendered, an open <details>, an item row checked for a
// bulk comment) is kept as it is, its surroundings updated around it, and once the
// user lets go of it (on a later poll) the page is swapped again so it catches up.
// Islands marked data-swap-keep (the title search, the bulk comment box, whose
// scripts hold references to them) are never replaced; inside one, a field marked
// data-swap-sync takes the new render's value, and an element marked data-swap-slot is
// replaced by the render's, while the island holds nothing typed (the bulk comment's
// one-time form key; the thread composer's key, the revision Approve PR approves, and
// that button and its hint). After a swap it fires "gofer:swapped" on
// the document, so the page's other scripts (search.js, projects.js, avatar.js) pick
// up the new rows. A swap that cannot be done in place (the render is another view,
// such as the sign-in page, or loads other scripts) falls back to a full reload.
//
// On a thread, turns are keyed (data-key="turn-<key>") and the composer is an island
// (comment.js holds it, and the user may be typing). The swap's read marks nothing
// read (the server sees X-Gofer-Swap): once a swap has put the newest reply on screen
// (the render's data-read-through names it), the page acknowledges it itself
// (POST /items/thread/read), sending it again with backoff while the server fails it.
//
// The refresh-status poll keeps its own timer: a swap (one thread.js's reply poll
// asks for every few seconds) never puts off a status check already due.
//
// Where the page cannot be swapped (another view, a browser without DOMParser) the
// update is a full reload, held while the user is mid-choice: a menu (<details>, such
// as a model picker) is open, a form control has focus, or items are checked for a
// bulk comment (a reload would discard the selection), or any form control differs
// from what the page rendered (unsent text, a draft review's unchecked box). Before
// reloading it fires "gofer:reload" on the document (thread.js saves the scroll
// position).
//
// Once the page starts leaving (a form posts, a link is followed; not a submit a
// script cancelled) it stops, so it never cancels that navigation; a page restored
// from the back-forward cache polls afresh. A failed poll keeps polling. Without
// script, a <noscript> meta refresh reloads during a refresh shown at render.
// With data-stop-idle (a submitted review's receipt, which watches only the refresh
// that submission asked for), it stops polling once the server says no refresh is in
// flight and none ended since: that refresh gave up, and a later, unrelated one must
// not reload the receipt.
(function () {
  "use strict";
  var el = document.currentScript;
  if (!el || !window.fetch) {
    return;
  }
  // What the page watches, from this script's attributes: read at load and again
  // after each swap, which updates them from the new render (a thread starts or stops
  // watching a refresh as its item's state changes).
  // history names the last refresh times the render shows (data-history), which every
  // poll sends back: a success learned late changes them without the version, and the
  // poll then asks for the page as a finished refresh does.
  var done = "0", history = null, active = false, poll = 3, idle = 30, stopIdle = false, watching = true;
  // The items whose refresh buttons spin, from the latest poll (its "items"), or null
  // until a poll since the page's render says: the render's own spinning stands.
  var running = null;
  function readConfig() {
    running = null; // a new render shows its own
    done = el.getAttribute("data-done") || done;
    history = el.getAttribute("data-history");
    active = el.getAttribute("data-active") === "1";
    poll = parseInt(el.getAttribute("data-poll-secs"), 10) || 3;
    idle = parseInt(el.getAttribute("data-idle-poll-secs"), 10) || 30;
    stopIdle = el.getAttribute("data-stop-idle") === "1";
    watching = el.getAttribute("data-watch") !== "0";
  }
  // watchKey names what a render watches: a stop (data-stop-idle) ends that watch
  // alone, so a later render watching another (another refresh in flight, a new
  // version or other refresh times) polls again, while one that re-renders the same
  // watch, as a thread's reply poll does every few seconds, stays stopped.
  function watchKey() {
    return [done, active ? 1 : 0, stopIdle ? 1 : 0, history].join(" ");
  }
  readConfig();
  var view = document.body ? document.body.getAttribute("data-view") : "";
  var swappable = !!window.DOMParser && (view === "worklist" || view === "thread");

  var BUSY_TITLE = "A refresh from GitHub is already running";
  var IDLE_TITLE = "Refresh this item from GitHub";
  var RUNNING_TITLE = "Refreshing this item from GitHub…";
  var RUNNING_LABEL = "Refreshing this item from GitHub";
  var ALL_TITLE = "Pull in newly created or updated work from GitHub";

  // The refresh buttons' tooltips end with when the last refresh started
  // (data-last-refresh: Unix milliseconds, empty when none has finished). The server
  // words it in UTC, relative to the render; this words it in the viewer's time zone,
  // relative to now, whenever the pointer or focus reaches a button (and on every
  // poll), so a page left open never says "just now" an hour later.
  function ago(ms) {
    var m = Math.floor(ms / 60000);
    function plural(n, unit) {
      return n + " " + unit + (n === 1 ? "" : "s") + " ago";
    }
    if (m < 1) {
      return "just now";
    }
    if (m < 60) {
      return plural(m, "minute");
    }
    var h = Math.floor(m / 60);
    if (h < 48) {
      return plural(h, "hour");
    }
    return plural(Math.floor(h / 24), "day");
  }
  function titled(b, base) {
    if (!b.hasAttribute("data-last-refresh")) {
      return base;
    }
    var at = parseInt(b.getAttribute("data-last-refresh"), 10);
    if (!at) {
      return base + "\nLast refresh: none finished yet";
    }
    var when;
    try {
      when = new Date(at).toLocaleString(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" });
    } catch (e) {
      when = new Date(at).toString();
    }
    return base + "\nLast refresh: " + ago(Math.max(0, Date.now() - at)) + " (" + when + ")";
  }
  // baseTitle is what a click on b does now, as showButtons sets it.
  function baseTitle(b) {
    if (b.hasAttribute("data-refresh-all")) {
      return ALL_TITLE;
    }
    if (b.classList.contains("zz-refresh--running")) {
      return RUNNING_TITLE;
    }
    return b.disabled ? BUSY_TITLE : IDLE_TITLE;
  }
  function retitle(e) {
    var b = e.target && e.target.closest ? e.target.closest("button[data-last-refresh]") : null;
    if (b) {
      b.title = titled(b, baseTitle(b));
    }
  }
  document.addEventListener("pointerover", retitle);
  document.addEventListener("focusin", retitle);

  function busy() {
    if (document.querySelector("details[open], [data-comment-item]:checked")) {
      return true;
    }
    var a = document.activeElement;
    if (a && a.form && a.matches("input, select, textarea")) {
      return true;
    }
    return changed();
  }
  // isChanged reports whether a form control holds a choice made since the page
  // loaded (text typed, a box unchecked, another option picked): a reload would put
  // back what the page rendered, such as a draft review's Approval box. A form marked
  // data-reload-free (the title search, whose query search.js restores) is left out.
  function isChanged(c) {
    if (!c.form || c.form.hasAttribute("data-reload-free")) {
      return false;
    }
    var t = c.type;
    if (t === "hidden" || t === "submit" || t === "button" || t === "reset" || t === "image" || t === "file") {
      return false;
    }
    if (t === "checkbox" || t === "radio") {
      return c.checked !== c.defaultChecked;
    }
    if (c.tagName === "SELECT") {
      // A single select with no option marked selected shows its first.
      var d = 0;
      for (var j = 0; j < c.options.length; j++) {
        var o = c.options[j];
        if (c.multiple && o.selected !== o.defaultSelected) {
          return true;
        }
        if (o.defaultSelected) {
          d = j;
        }
      }
      return !c.multiple && c.options.length > 0 && c.selectedIndex !== d;
    }
    return c.value !== c.defaultValue;
  }
  function changed() {
    var els = document.querySelectorAll("input, textarea, select");
    for (var i = 0; i < els.length; i++) {
      if (isChanged(els[i])) {
        return true;
      }
    }
    return false;
  }
  var leaving = false;
  var timer = 0; // the catch-up check, a held reload
  var swapTimer = 0; // a swap put off by a press, which nothing else cancels
  // The refresh-status poll's own timer and when it is due, so a swap never puts off
  // a status check: thread.js asks for one every few seconds while a reply is pending,
  // which would otherwise keep a check (and so a finished refresh's buttons) waiting
  // until the reply landed.
  var statusTimer = 0, statusDue = 0;
  var stopped = null; // data-stop-idle: the watch (watchKey) whose refresh gave up, or none
  // renders counts the renders swapped in: a status answer asked for under an earlier
  // one is dropped, since the render now on screen (and what it watches) is newer
  // than the question, and a late answer must not disable the buttons it freed.
  var renders = 0;
  function leave() {
    leaving = true;
    clearTimeout(timer);
    clearTimeout(swapTimer);
    clearTimeout(statusTimer);
    statusTimer = 0;
  }
  // A submit a form's own script cancels (the title search's Enter, a refused bulk
  // comment) leaves nothing: those listeners run on the form, before this one.
  document.addEventListener("submit", function (e) {
    if (!e.defaultPrevented) {
      leave();
    }
  });
  window.addEventListener("beforeunload", leave);
  window.addEventListener("pageshow", function (e) {
    if (e.persisted) {
      leaving = false;
      statusTimer = 0;
      schedule();
    }
  });
  function showActive() {
    var s = document.querySelector("[data-refreshing]");
    if (s) {
      s.hidden = !active;
    }
    showButtons();
  }
  // The refresh buttons follow every poll: disabled while a run is in flight, those
  // of the items an item refresh covers spinning (the poll's items; as rendered until
  // a poll says), and all back to idle once none is. A refresh owed after a post can
  // be reserved only after the page rendered, so its items start spinning on a poll.
  // The radar's Refresh button takes no state from a poll (a click during a run
  // starts nothing, as the server decides), only its tooltip's time.
  function showButtons() {
    var all = document.querySelector("button[data-refresh-all]");
    if (all) {
      all.title = titled(all, ALL_TITLE);
    }
    var buttons = document.querySelectorAll("button[data-refresh-item]");
    for (var i = 0; i < buttons.length; i++) {
      var b = buttons[i];
      if (active) {
        var on = b.classList.contains("zz-refresh--running");
        if (running) {
          var f = b.form, field = f && f.querySelector('input[name="id"]');
          on = !!field && running.indexOf(field.value) >= 0;
        }
        b.classList.toggle("zz-refresh--running", on);
        b.title = titled(b, on ? RUNNING_TITLE : BUSY_TITLE);
        b.setAttribute("aria-label", on ? RUNNING_LABEL : IDLE_TITLE);
        b.disabled = true;
      } else {
        b.classList.remove("zz-refresh--running");
        b.title = titled(b, IDLE_TITLE);
        b.setAttribute("aria-label", IDLE_TITLE);
        b.disabled = false;
      }
    }
  }
  function reloadWhenFree() {
    if (leaving) {
      return;
    }
    if (busy()) {
      clearTimeout(timer);
      timer = setTimeout(reloadWhenFree, poll * 1000);
      return;
    }
    document.dispatchEvent(new Event("gofer:reload"));
    window.location.reload();
  }

  // --- The background swap (the radar, a thread). ---

  // A press in progress (a click or tap not yet released) holds a swap, so the
  // element under the pointer is not replaced between its press and its click: a tap
  // would land on whatever row moved under the finger. It is checked before the fetch
  // and again right before the page changes. Each pointer counts from pointerdown
  // until its own pointerup or pointercancel, however long it is held (a long press
  // is still a press). The click that follows a release comes after it (a touch's in
  // a later task), so a press counts a moment past its release. A release the page
  // can no longer receive (the window lost focus, the tab was hidden) ends every
  // press, never mere time.
  var pressed = {}; // pointerId -> true, while that pointer is down
  var releasedAt = 0;
  document.addEventListener("pointerdown", function (e) { pressed[e.pointerId] = true; }, true);
  function release(e) {
    if (pressed[e.pointerId]) {
      delete pressed[e.pointerId];
      releasedAt = Date.now();
    }
  }
  function releaseAll() {
    if (Object.keys(pressed).length) {
      pressed = {};
      releasedAt = Date.now();
    }
  }
  document.addEventListener("pointerup", release, true);
  document.addEventListener("pointercancel", release, true);
  window.addEventListener("blur", releaseAll);
  document.addEventListener("visibilitychange", function () {
    if (document.hidden) {
      releaseAll();
    }
  });
  function pressing() {
    return Object.keys(pressed).length > 0 || (releasedAt > 0 && Date.now() - releasedAt < 400);
  }

  var swapping = false;
  // heldBack lists what the last swap kept as the user held it, older than the
  // render; once none of it is held any more, the page swaps again to catch up.
  var heldBack = null;
  var kept = []; // what one swap kept as held, for heldBack
  var holding = []; // what the user holds, which one swap must not replace
  var islands = []; // data-swap-keep elements, which no swap replaces
  var moving = []; // held elements the new render places elsewhere (moveMarks)
  // deferred: the check that put a swap off (scopedHeld or pinHeld), while it holds:
  // the render's bulk selection, or whether the filters select the pinned added item,
  // differs from the page's while the user holds what that decides. null for none.
  var deferred = null;

  function update() {
    if (swappable) {
      swap();
    } else {
      reloadWhenFree();
    }
  }
  if (swappable) {
    // thread.js's poll for a pending reply asks for a swap through this.
    window.goferSwap = swap;
  }
  function swap() {
    if (leaving || swapping) {
      return;
    }
    clearTimeout(timer);
    clearTimeout(swapTimer);
    if (pressing()) {
      swapTimer = setTimeout(swap, 300);
      return;
    }
    swapping = true;
    var fallback = false;
    var pressed = false; // the swap was put off by a press: try again once it ends
    // X-Gofer-Swap marks the read as the page's own, not a visit: the server leaves
    // what only a visit should take (a comment kept through reconnecting) for one.
    fetch(window.location.pathname + window.location.search, {
      credentials: "same-origin",
      cache: "no-store",
      headers: { Accept: "text/html", "X-Gofer-Swap": "1" },
    })
      .then(function (r) {
        if (!r.ok) {
          throw new Error("swap: " + r.status);
        }
        return r.text();
      })
      .then(function (html) {
        if (leaving) {
          return null;
        }
        var doc = new DOMParser().parseFromString(html, "text/html");
        var shell = shellOf(doc);
        if (shell === "account") {
          // Another account signed in (in another tab): nothing on this page is
          // theirs, the user's choices included, so it is never morphed into theirs.
          leave();
          window.location.reload();
          return null;
        }
        if (shell !== "swap") {
          fallback = true;
          return null;
        }
        if (mustWait(doc)) {
          return null;
        }
        return labelsFor(doc).then(function (finish) {
          // Checked again now: the user may have taken hold of a bulk form, or
          // pressed on a row, while the fetch or the stylesheet was in flight. A swap
          // that must wait drops the stylesheet it loaded.
          if (leaving || mustWait(doc) || pressing()) {
            pressed = !leaving && pressing();
            finish(false);
            return;
          }
          try {
            apply(doc);
          } catch (e) {
            fallback = true;
          }
          finish(!fallback);
        });
      })
      .catch(function () { /* a failed fetch: the next poll asks again */ })
      .then(function () {
        swapping = false;
        if (fallback) {
          reloadWhenFree();
          return;
        }
        if (pressed && !leaving) {
          swapTimer = setTimeout(swap, 300); // swap() waits out the press itself
          return;
        }
        schedule();
      });
  }
  // shellOf says what the page on screen can do with doc: "swap" into it (the same
  // view again, for the same account, loading the same scripts), "account" (another
  // account's page: reload now), or "reload" (another view, such as the radar a thread
  // whose item went redirects to, or other scripts: commenting connected or
  // disconnected meanwhile; a full reload starts the right ones). A thread whose
  // address now holds another GitHub item, or names another destination
  // (data-thread-item), is never morphed into: the composer's unsent text was written
  // about the item on screen, and would appear under the other one's header. The
  // reload waits while the user holds anything, and the server refuses a question sent
  // meanwhile (ThreadPost's item_key).
  function shellOf(doc) {
    // Another signed-in account first: whatever else changed, nothing on this page is
    // theirs, so no held reload may keep it on screen under their session. A render
    // naming no account (signed out, the sign-in page) is only another view, whose
    // reload waits for the user to let go of what they wrote.
    var account = doc.body ? doc.body.getAttribute("data-account") || "" : "";
    if (account && account !== (document.body.getAttribute("data-account") || "")) {
      return "account";
    }
    if (!doc.body || doc.body.getAttribute("data-view") !== view) {
      return "reload";
    }
    if ((doc.body.getAttribute("data-thread-item") || "") !== (document.body.getAttribute("data-thread-item") || "")) {
      return "reload";
    }
    if ((doc.body.getAttribute("data-account") || "") !== (document.body.getAttribute("data-account") || "")) {
      return "account";
    }
    if (scripts(doc) !== scripts(document) || !watcher(doc) || !doc.querySelector(".zz-container")) {
      return "reload";
    }
    return "swap";
  }
  // mustWait reports (and records, in deferred) whether the swap into doc must wait:
  // the render's bulk selection differs from the page's (a filtered project left the
  // radar, a filter changed in another tab) while the user holds something that
  // posts or shows it (scopedHeld). Keeping that would leave a bulk form posting, or
  // a filter menu showing, another selection than the rest of the page. The whole
  // swap waits until they let go.
  //
  // Likewise for the item Add Work pinned (data-pin-scope): whether the filters
  // select it decides its comment checkbox and its work session membership, so a
  // held pinned row kept across a render that changes it would keep a checkbox the
  // render took away, or a membership the work session no longer counts.
  function mustWait(doc) {
    deferred = null;
    if (scopeOf(doc) !== scopeOf(document) && scopedHeld()) {
      deferred = scopedHeld;
    } else if (pinScopeOf(doc) !== pinScopeOf(document) && pinHeld()) {
      deferred = pinHeld;
    }
    return !!deferred;
  }
  // pinScopeOf is whether the filters select the pinned added item ("in" or "out"),
  // or "" when nothing is pinned.
  function pinScopeOf(d) {
    var p = d.querySelector('[data-key="pinned"]');
    return p ? p.getAttribute("data-pin-scope") || "" : "";
  }
  // pinHeld reports whether the user holds anything in the pinned added item's
  // section.
  function pinHeld() {
    return holds().some(function (h) {
      return !!(h.closest('[data-key="pinned"]') || h.querySelector('[data-key="pinned"]'));
    });
  }
  // scopeOf is the selection the page's bulk forms post (body data-scope).
  function scopeOf(d) {
    return d.body.getAttribute("data-scope") || "";
  }
  // scopedHeld reports whether the user holds what posts or shows the bulk selection
  // (data-scoped): a bulk form (focused in it, or a menu of them open), a filter
  // menu (open, focused, or with a choice not yet applied), whose summary says what
  // the bulk forms cover, or a link in the list of selected projects, labels or
  // authors, which names it.
  function scopedHeld() {
    return holds().some(function (h) {
      return !!(h.closest("[data-scoped]") || h.querySelector("[data-scoped]"));
    });
  }
  function scripts(d) {
    return Array.prototype.map.call(d.querySelectorAll("head script[src]"), function (s) {
      return s.getAttribute("src");
    }).join(" ");
  }
  function watcher(d) {
    return d.querySelector('head script[src="/static/reload.js"]');
  }
  // labelsFor loads the new render's label stylesheet (its URL names the colors on the
  // page) before the swap, so a new label never shows uncolored, and resolves to a
  // function to call once the swap is done (ok) or abandoned. The old stylesheet goes
  // only once its replacement loaded and the swap happened; a replacement that failed
  // or timed out is dropped, so the page keeps the working one and a later swap
  // tries again.
  function labelsFor(doc) {
    var sel = 'head link[rel="stylesheet"][href^="/labels.css"]';
    var cur = document.querySelector(sel);
    var next = doc.querySelector(sel);
    var href = next ? next.getAttribute("href") : "";
    if ((cur ? cur.getAttribute("href") : "") === href) {
      return Promise.resolve(function () {});
    }
    if (!href) {
      return Promise.resolve(function (ok) {
        if (ok && cur) {
          cur.remove();
        }
      });
    }
    var link = document.createElement("link");
    link.rel = "stylesheet";
    link.href = href;
    return new Promise(function (resolve) {
      var t = setTimeout(function () { resolve(false); }, 3000);
      link.onload = function () {
        clearTimeout(t);
        resolve(true);
      };
      link.onerror = function () {
        clearTimeout(t);
        resolve(false);
      };
      document.head.appendChild(link);
    }).then(function (loaded) {
      if (!loaded) {
        link.remove();
      }
      return function (ok) {
        if (!loaded) {
          return;
        }
        var drop = ok ? cur : link;
        if (drop) {
          drop.remove();
        }
      };
    });
  }
  // The render's last refresh times go onto the refresh buttons on the page after the
  // swap: one the swap kept as it was (a focused toolbar form, a held row, moved into
  // another section in place of the render's copy) would otherwise go on saying the
  // old time while the rest of the page, and the history name the next poll sends
  // (data-history), say the new. They are read from the render BEFORE the swap, which
  // takes a kept row's place in it (stampsOf), and put on after (putStamps). Every
  // copy of an item's button carries the same time. Only the attribute and the
  // tooltip change, so focus stays where it is.
  function stampKey(b) {
    if (b.hasAttribute("data-refresh-all")) {
      return "*";
    }
    var f = b.form, field = f && f.querySelector('input[name="id"]');
    return field ? "#" + field.value : "";
  }
  function stampsOf(doc) {
    var at = {};
    Array.prototype.forEach.call(doc.querySelectorAll("button[data-last-refresh]"), function (b) {
      at[stampKey(b)] = b.getAttribute("data-last-refresh");
    });
    return at;
  }
  function putStamps(at) {
    Array.prototype.forEach.call(document.querySelectorAll("button[data-last-refresh]"), function (b) {
      var k = stampKey(b);
      if (k && Object.prototype.hasOwnProperty.call(at, k) && b.getAttribute("data-last-refresh") !== at[k]) {
        b.setAttribute("data-last-refresh", at[k]);
        b.title = titled(b, baseTitle(b));
      }
    });
  }
  function apply(doc) {
    var root = document.querySelector(".zz-container");
    var next = doc.querySelector(".zz-container");
    // A parsed document has no scripting, so its <noscript> holds live markup, which
    // would show here: leave every <noscript> out of the swap.
    Array.prototype.forEach.call(next.querySelectorAll("noscript"), function (n) {
      n.remove();
    });
    var focus = document.activeElement;
    var range = selection(focus);
    // A data-swap-follow element (the Add Work notice, whose thread link the render
    // may take away: that item is not at its path any more) is never held, so the
    // focus may be in something the swap removes: it then stays on that element.
    var follow = focus && focus.closest ? focus.closest("[data-swap-follow][data-key]") : null;
    var followKey = follow ? follow.getAttribute("data-key") : "";
    var anchor = viewAnchor(root);
    holding = holds();
    islands = Array.prototype.slice.call(root.querySelectorAll("[data-swap-keep]"));
    moving = [];
    kept = [];
    var at = stampsOf(doc);
    moveMarks(doc, next);
    syncChildren(root, next);
    putStamps(at);
    // The body names what the page shows (its account and bulk selection): it must
    // describe the render now on screen, which the next swap compares with.
    syncAttrs(document.body, doc.body);
    // So do the scripts' attributes (the same scripts, or the swap would not run):
    // what this one watches, and whether thread.js polls for a pending reply.
    Array.prototype.forEach.call(doc.querySelectorAll("head script[src]"), function (s) {
      var cur = document.querySelector('head script[src="' + s.getAttribute("src") + '"]');
      if (cur) {
        syncAttrs(cur, s);
      }
    });
    heldBack = kept.length ? kept : null;
    renders++;
    holding = [];
    islands = [];
    moving = [];
    kept = [];
    readConfig();
    if (watching) {
      showActive();
    }
    document.dispatchEvent(new Event("gofer:swapped"));
    receipt();
    // Moving a row that holds the focus drops it: put it back, with the caret.
    if (focus && focus !== document.body && document.activeElement !== focus && document.contains(focus)) {
      try {
        focus.focus({ preventScroll: true });
        if (range) {
          focus.setSelectionRange(range[0], range[1], range[2]);
        }
      } catch (e) { /* not focusable any more */ }
    }
    if (followKey && !document.contains(focus)) {
      var stay = Array.prototype.filter.call(document.querySelectorAll("[data-swap-follow][data-key]"), function (n) {
        return n.getAttribute("data-key") === followKey;
      })[0];
      if (stay) {
        // The render's copy of what had the focus (the same link, rebuilt), else the
        // element itself (tabindex -1), which the user was reading.
        var same = Array.prototype.filter.call(stay.querySelectorAll(focus.tagName), function (n) {
          return n.getAttribute("href") === focus.getAttribute("href") && n.textContent === focus.textContent;
        })[0];
        (same || stay).focus({ preventScroll: true });
      }
    }
    restoreAnchor(anchor);
  }
  function selection(c) {
    try {
      if (c && typeof c.selectionStart === "number") {
        return [c.selectionStart, c.selectionEnd, c.selectionDirection];
      }
    } catch (e) { /* an input type with no selection */ }
    return null;
  }
  // heldUnit is what the swap keeps whole for an element the user holds: its item row
  // (a row's checkbox carries the revision the row shows, which Approve PR approves,
  // and a button names the row's item), else its form (a submitter's label, action
  // and fields stay together; a filter's options stay with their labels), else the
  // element itself. A form here is the form element around it: a row's checkbox is
  // associated with the bulk comment form elsewhere (form="…"), never kept through it.
  function heldUnit(el) {
    return el.closest(".zz-item") || el.closest("form") || el;
  }
  // holds lists what the swap keeps as the user left it: the unit of the focused
  // element (unless it is in a data-swap-follow element, which always takes the
  // render's version: apply then keeps the focus there), every open <details>, the unit of every control whose value the user
  // changed, and the row of every item checked for a bulk comment. A row's comment
  // checkbox holds it only while checked: one the user unchecked (rendered checked,
  // as a comment offered back is) holds nothing, so its row catches up.
  function holds() {
    var out = [];
    var add = function (n) {
      if (n && out.indexOf(n) === -1) {
        out.push(n);
      }
    };
    var a = document.activeElement;
    if (a && a !== document.body && a !== document.documentElement && !a.closest("[data-swap-follow]")) {
      add(heldUnit(a));
    }
    Array.prototype.forEach.call(document.querySelectorAll("details[open]"), add);
    Array.prototype.forEach.call(document.querySelectorAll("[data-comment-item]:checked"), function (c) {
      add(heldUnit(c));
    });
    Array.prototype.forEach.call(document.querySelectorAll("input, textarea, select"), function (c) {
      if (isChanged(c) && !c.matches("[data-comment-item]")) {
        add(heldUnit(c));
      }
    });
    return out;
  }
  // released reports whether anything the last swap kept as held is held no more: the
  // catch-up swap then brings it up to date, and keeps (and goes on tracking) only
  // what is still held.
  function released() {
    var now = holds();
    return heldBack.some(function (h) {
      return !document.contains(h) || !within(h, now);
    });
  }
  function isHeld(n) {
    return holding.indexOf(n) !== -1;
  }
  function within(n, list) {
    for (var i = 0; i < list.length; i++) {
      if (n === list[i] || n.contains(list[i])) {
        return true;
      }
    }
    return false;
  }
  // holdsWithin reports whether n is or contains something the swap must keep: what
  // the user holds, or an island. Such an element is updated around it, not replaced.
  function holdsWithin(n) {
    return within(n, holding) || within(n, islands);
  }
  // keyOf is an element's identity across renders: its data-key, else its id. A
  // data-key comes first: an element whose id is an anchor that whatever it is takes
  // (#draft-review, on the offered draft's form) names what it is with a data-key
  // (that draft's turn and digest), so a held form of one draft is never put in
  // another's place. The id attribute, never .id: on a form with a field named "id"
  // (every per-item form) .id is that field.
  function keyOf(n) {
    var k = n.getAttribute("data-key");
    if (k) {
      return "k:" + k;
    }
    var id = n.getAttribute("id");
    return id ? "#" + id : "";
  }
  // An element with no key matches one of the same tag and classes, in order; a form
  // only one posting to the same action, so a kept or updated form never takes another
  // action's place (Review all PRs and Reset Conversations share their markup).
  function sigOf(n) {
    var s = n.tagName + "." + n.className;
    if (n.tagName === "FORM") {
      s += " " + (n.getAttribute("method") || "") + " " + (n.getAttribute("action") || "");
    }
    return s;
  }
  // moveMarks finds each held, keyed element the new render has somewhere, and marks
  // that place for it, so a held row that moved (from the ranked list to Waiting
  // on others, say) moves with the render instead of staying put beside a fresh copy.
  function moveMarks(doc, next) {
    holding.forEach(function (h) {
      var k = keyOf(h);
      if (!k) {
        return;
      }
      var n = null;
      if (k.charAt(0) === "#") {
        n = doc.getElementById(k.slice(1));
        if (n && !next.contains(n)) {
          n = null;
        }
      } else {
        n = byDataKey(next, k.slice(2));
      }
      if (n && n.tagName === h.tagName) {
        n.setAttribute("data-swap-held", String(moving.length));
        moving.push(h);
      }
    });
  }
  function byDataKey(root, k) {
    var all = root.querySelectorAll("[data-key]");
    for (var i = 0; i < all.length; i++) {
      if (all[i].getAttribute("data-key") === k) {
        return all[i];
      }
    }
    return null;
  }
  // heldFor is the held element the new render's n stands for, or null.
  function heldFor(n) {
    var i = n.getAttribute("data-swap-held");
    return i === null ? null : moving[parseInt(i, 10)] || null;
  }
  // keep records a held element the swap leaves as it was.
  function keep(h) {
    if (kept.indexOf(h) === -1) {
      kept.push(h);
    }
    return h;
  }
  // adopt takes n from the new render, with any held element it stands in for put in
  // its place.
  function adopt(n) {
    var h = heldFor(n);
    if (h) {
      return keepFor(h, n);
    }
    var a = document.adoptNode(n);
    Array.prototype.forEach.call(a.querySelectorAll("[data-swap-held]"), function (m) {
      var held = heldFor(m);
      if (held) {
        m.parentNode.replaceChild(keepFor(held, m), m);
      }
    });
    return a;
  }
  // keepFor keeps the held element h in place of the render's n. A held island (the
  // composer, held because its empty box has the focus) still takes what an untouched
  // island takes from the render (syncKept).
  function keepFor(h, n) {
    if (h.hasAttribute("data-swap-keep")) {
      syncKept(h, n);
    }
    return keep(unretire(h, n));
  }
  // syncChildren makes oldP's children those of newP, reusing old elements only where
  // something in them is held, and keeping a held element the new render no longer has
  // where it was.
  function syncChildren(oldP, newP) {
    var olds = Array.prototype.slice.call(oldP.childNodes);
    var byKey = {};
    var bySig = {};
    olds.forEach(function (o) {
      if (o.nodeType !== 1) {
        return;
      }
      var k = keyOf(o);
      if (k) {
        if (!byKey[k]) {
          byKey[k] = o;
        }
      } else {
        (bySig[sigOf(o)] = bySig[sigOf(o)] || []).push(o);
      }
    });
    var used = [];
    var into = []; // parallel to used: what each matched old element became
    var result = [];
    Array.prototype.slice.call(newP.childNodes).forEach(function (n) {
      if (n.nodeType !== 1) {
        result.push(document.adoptNode(n));
        return;
      }
      var k = keyOf(n);
      var o = null;
      if (k) {
        o = byKey[k] || null;
        delete byKey[k];
      } else {
        var q = bySig[sigOf(n)];
        o = q && q.length ? q.shift() : null;
      }
      var r = heldFor(n) ? adopt(n) : o ? sync(o, n) : adopt(n);
      if (o) {
        used.push(o);
        into.push(r);
      }
      result.push(r);
    });
    // A held element the new render left out stays, after what preceded it; one the
    // render placed elsewhere has moved there (moveMarks).
    var after = null;
    olds.forEach(function (o) {
      var i = used.indexOf(o);
      if (i !== -1) {
        after = into[i];
        return;
      }
      if (o.nodeType !== 1 || o.parentNode !== oldP || result.indexOf(o) !== -1 || !within(o, holding)) {
        return; // an island the new render has no place for goes with it
      }
      if (isHeld(o)) {
        retire(keep(o));
      } else {
        prune(o); // keeps (and tracks) each held element inside, not o itself
      }
      var at = after ? result.indexOf(after) + 1 : 0;
      result.splice(at, 0, o);
      after = o;
    });
    place(oldP, result);
  }
  // prune strips an element the new render left out down to what is held in it and
  // the wrappers that hold it: a section that went away keeps its checked row, never
  // its other rows, which may now be elsewhere on the page or gone.
  // Each held element it keeps is tracked on its own (keep), so releasing one row
  // catches it up while another still holds the wrapper.
  function prune(o) {
    Array.prototype.slice.call(o.children).forEach(function (c) {
      if (!within(c, holding)) {
        o.removeChild(c);
      } else if (isHeld(c)) {
        retire(keep(c));
      } else {
        prune(c);
      }
    });
  }
  // retire marks a held element the new render no longer has, if it says it must be
  // (data-swap-retire, the offered draft's forms): what the user chose stays to see,
  // but it loses its anchor id and its submit buttons are disabled, under a note (the
  // attribute's text), so only the current draft's form can be sent, or reached by
  // #draft-review. A selection of a draft edited or replaced since would only be
  // refused.
  function retire(h) {
    var why = h.getAttribute("data-swap-retire");
    if (why === null || h.hasAttribute("data-swap-retired")) {
      return h;
    }
    h.setAttribute("data-swap-retired", "");
    h.removeAttribute("id");
    Array.prototype.forEach.call(h.querySelectorAll('button, input[type="submit"]'), function (b) {
      b.disabled = true;
    });
    var note = document.createElement("p");
    note.className = "zz-stalled";
    note.setAttribute("role", "status");
    note.setAttribute("data-swap-note", "");
    note.textContent = why;
    h.insertBefore(note, h.firstChild);
    return h;
  }
  // unretire puts a retired element back in service once the render has it again (n,
  // the same key: a draft whose confirmation in another tab was released, say, is
  // offered again): its id comes back and its buttons take the render's state, the
  // note goes, and what the user chose in it stays.
  function unretire(h, n) {
    if (!h.hasAttribute("data-swap-retired")) {
      return h;
    }
    h.removeAttribute("data-swap-retired");
    var id = n.getAttribute("id");
    if (id) {
      h.setAttribute("id", id);
    }
    Array.prototype.forEach.call(h.querySelectorAll("[data-swap-note]"), function (x) {
      x.remove();
    });
    var sel = 'button, input[type="submit"]';
    var from = n.querySelectorAll(sel);
    Array.prototype.forEach.call(h.querySelectorAll(sel), function (b, i) {
      b.disabled = i < from.length ? from[i].hasAttribute("disabled") : false;
    });
    return h;
  }
  // place puts result in oldP in order. What is dropped goes first, so an element kept
  // in its old order is never moved (a move loses focus); only new ones are inserted.
  function place(parent, result) {
    var keepSet = typeof Set === "function" ? new Set(result) : null;
    Array.prototype.slice.call(parent.childNodes).forEach(function (n) {
      if (keepSet ? !keepSet.has(n) : result.indexOf(n) === -1) {
        parent.removeChild(n);
      }
    });
    for (var i = 0; i < result.length; i++) {
      var cur = parent.childNodes[i];
      if (cur !== result[i]) {
        parent.insertBefore(result[i], cur || null);
      }
    }
  }
  // sync returns what the old element o becomes for the new render's n: n itself,
  // unless something in o is held.
  function sync(o, n) {
    if (o.tagName !== n.tagName) {
      return adopt(n);
    }
    if (o.hasAttribute("data-swap-keep")) {
      syncKept(o, n);
      return isHeld(o) ? keep(o) : o;
    }
    if (isHeld(o)) {
      return keep(unretire(o, n));
    }
    if (!holdsWithin(o)) {
      return adopt(n);
    }
    syncAttrs(o, n);
    syncChildren(o, n);
    return o;
  }
  function syncAttrs(o, n) {
    Array.prototype.slice.call(o.attributes).forEach(function (a) {
      if (!n.hasAttribute(a.name)) {
        o.removeAttribute(a.name);
      }
    });
    Array.prototype.forEach.call(n.attributes, function (a) {
      if (o.getAttribute(a.name) !== a.value) {
        o.setAttribute(a.name, a.value);
      }
    });
  }
  // syncKept updates a kept island from the new render, only while nothing in it was
  // typed or changed: no control differs from what the page rendered, and no text
  // field holds text (a comment offered back is text the user has not sent). A menu's
  // value is its rendered choice, not something typed. Its data-swap-sync fields take
  // the render's values, and each data-swap-slot element is replaced by the render's
  // (the thread composer's Approve PR and its hint, which name the revision the
  // composer's item field approves, or are gone when gofer vouches for none). Once
  // the user has typed, the island keeps all of it: an approval in progress stays
  // pinned to the revision they saw.
  function syncKept(o, n) {
    var fields = o.querySelectorAll("input, textarea, select");
    for (var i = 0; i < fields.length; i++) {
      var c = fields[i];
      var text = c.tagName === "TEXTAREA" || (c.tagName === "INPUT" && !/^(hidden|checkbox|radio|submit|button|reset|image|file)$/.test(c.type));
      if (isChanged(c) || (text && c.value)) {
        return;
      }
    }
    Array.prototype.forEach.call(n.querySelectorAll("[data-swap-sync][name]"), function (s) {
      var name = s.getAttribute("name");
      Array.prototype.forEach.call(o.querySelectorAll("[data-swap-sync]"), function (t) {
        if (t.getAttribute("name") === name) {
          t.setAttribute("value", s.getAttribute("value") || "");
          t.value = s.getAttribute("value") || "";
        }
      });
    });
    Array.prototype.forEach.call(o.querySelectorAll("[data-swap-slot]"), function (t) {
      var slot = t.getAttribute("data-swap-slot");
      var from = null;
      Array.prototype.forEach.call(n.querySelectorAll("[data-swap-slot]"), function (c) {
        if (!from && c.getAttribute("data-swap-slot") === slot) {
          from = c;
        }
      });
      if (from && !t.contains(document.activeElement)) {
        t.parentNode.replaceChild(document.adoptNode(from), t);
      }
    });
  }
  // ROWS are what the view anchors to: item rows and a thread's turns, never the
  // sections around them.
  var ROWS = ".zz-item[id], .zz-item[data-key], .zz-chat > [data-key]";
  // viewAnchor names the first item row on screen and where it sits, so the swap can
  // keep it there however much changed above it. Only a row in the viewport counts
  // (one below it says nothing about what the user is looking at); with none on
  // screen the swap leaves the scroll alone.
  function viewAnchor(root) {
    if (window.scrollY <= 0) {
      return null;
    }
    var rows = root.querySelectorAll(ROWS);
    for (var i = 0; i < rows.length; i++) {
      var r = rows[i].getBoundingClientRect();
      if (r.height > 0 && r.bottom > 0 && r.top < window.innerHeight) {
        return { key: keyOf(rows[i]), top: r.top };
      }
      if (r.height > 0 && r.top >= window.innerHeight) {
        return null; // rows are in page order: the rest are further down
      }
    }
    return null;
  }
  function restoreAnchor(a) {
    if (!a) {
      return;
    }
    var n = a.key.charAt(0) === "#" ? document.getElementById(a.key.slice(1)) : byDataKey(document, a.key.slice(2));
    if (!n) {
      return;
    }
    var r = n.getBoundingClientRect();
    if (r.height > 0 && r.top !== a.top) {
      window.scrollBy(0, r.top - a.top);
    }
  }

  // --- The thread's read receipt. ---

  // acked is the newest reply the server knows this page showed: the one the page was
  // delivered with (that read marked it), then each one a swap put on screen.
  var acked = readThrough();
  function readThrough() {
    var c = document.querySelector(".zz-chat[data-read-through]");
    return c ? c.getAttribute("data-read-through") : "";
  }
  // receipt acknowledges the newest reply once a swap shows it: the render names it,
  // and its turn is on the page (not only named by a render kept off screen).
  function receipt() {
    var seen = readThrough();
    var id = view === "thread" ? new URLSearchParams(window.location.search).get("id") : "";
    if (!id || !seen || seen === acked || !byDataKey(document, "turn-" + seen)) {
      return;
    }
    acked = seen;
    clearTimeout(receiptTimer);
    sendReceipt(id, seen, 0);
  }
  // sendReceipt posts the receipt, and sends it again while it fails for a reason that
  // may pass (no answer, a 5xx such as a store write that failed, a 429), backing off
  // from 1s to RECEIPT_TRIES tries in all, on its own timer: the render that
  // delivered the last reply also stopped the reply poll, so on an idle thread no
  // later swap would send it. Any other refusal (signed out, a stale page) would only
  // repeat. A newer receipt replaces it (the cursor only moves forward); one that
  // gave up leaves acked clear, so a later swap tries again.
  var receiptTimer = 0;
  var RECEIPT_TRIES = 6;
  function sendReceipt(id, seen, tries) {
    var retry = function () {
      if (acked !== seen || leaving) {
        return;
      }
      if (tries + 1 >= RECEIPT_TRIES) {
        acked = "";
        return;
      }
      receiptTimer = setTimeout(function () {
        sendReceipt(id, seen, tries + 1);
      }, 1000 * Math.pow(2, tries));
    };
    fetch("/items/thread/read", {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/x-www-form-urlencoded" },
      body: new URLSearchParams({ id: id, seen: seen }).toString(),
    }).then(function (r) {
      if (!r.ok && (r.status >= 500 || r.status === 429)) {
        retry();
      }
    }, retry);
  }

  // --- Polling. ---

  // schedule polls the refresh status while the page watches a refresh; otherwise
  // (a thread watching none) it only checks, locally, whether the user let go of what
  // the last swap kept, to swap again once they have. A status check already due
  // keeps its time, so the swaps a pending reply asks for never put it off; one the
  // render now wants sooner (a refresh started) moves up.
  function schedule() {
    if (leaving) {
      return;
    }
    clearTimeout(timer);
    timer = 0;
    if (watching && stopped !== watchKey()) {
      var due = Date.now() + (active ? poll : idle) * 1000;
      if (!statusTimer || due < statusDue) {
        clearTimeout(statusTimer);
        statusDue = due;
        statusTimer = setTimeout(check, Math.max(0, due - Date.now()));
      }
    } else {
      clearTimeout(statusTimer);
      statusTimer = 0;
      if (heldBack) {
        timer = setTimeout(catchUp, 1000);
      }
    }
  }
  function catchUp() {
    if (leaving || swapping) {
      return;
    }
    if (heldBack && released() && !(deferred && deferred())) {
      update();
      return;
    }
    schedule();
  }
  function check() {
    statusTimer = 0;
    if (leaving) {
      return;
    }
    if (swapping) {
      // Right after the swap: what it brings may already answer, and the status then
      // describes the page as it is.
      statusDue = Date.now() + 250;
      statusTimer = setTimeout(check, 250);
      return;
    }
    var asked = renders;
    var q = "/items/refresh-status?done=" + encodeURIComponent(done);
    if (history !== null) {
      q += "&history=" + encodeURIComponent(history);
    }
    fetch(q, { credentials: "same-origin", cache: "no-store" })
      .then(function (r) { return r.json(); })
      .then(function (s) {
        if (asked !== renders || leaving) {
          schedule(); // asked under a render since replaced: its answer is stale
          return;
        }
        // The status shows at once, even when the reload must wait for the user's
        // unsaved input: a run that ended stops spinning and frees the buttons.
        active = !!s.active;
        running = Array.isArray(s.items) ? s.items : null;
        showActive();
        var due = s.reload || (swappable && heldBack && released());
        if (due && !(deferred && deferred())) {
          update();
          return;
        }
        if (!active && stopIdle && !s.settling) {
          // The refresh this page watched for gave up, or the backend has said how an
          // expired one went (settling): stop.
          stopped = watchKey();
          return;
        }
        schedule();
      })
      .catch(schedule);
  }
  schedule();
})();
