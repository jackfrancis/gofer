// Worklist refresh watcher, also loaded on a Discuss thread whose item awaits its
// refresh (after Unhide), so the header gets its score without a click, or while a
// refresh runs (an item's own refresh), to show that item once it lands. The page is rendered with the refresh version read before
// its items (data-done: every refresh up to it had ended) and whether one looked in
// flight (data-active). This script polls /items/refresh-status with that version —
// every data-poll-secs while a refresh runs, every data-idle-poll-secs otherwise —
// and reloads the page once the server says a refresh has ended since, so new work
// appears without a click: from a scheduled pass that started and ended between two
// polls, or from one that ended while the next was already running. It shows
// "refreshing from GitHub…" while one runs. The items' refresh buttons
// (data-refresh-item) follow every poll: disabled while a run is in flight (one
// started in another tab, say), since a click would start nothing, and back to idle
// once none is, whoever disabled them (a run the render saw pending may have been
// refused, which ends nothing and so reloads nothing); each answer's status (the
// notice, the buttons) shows at once, even while a reload waits. It never reloads
// while the user is mid-choice: a menu (<details>, such as the project filter or a
// model picker) is open, a form control has focus, or items are checked for a bulk
// comment (a reload would discard the selection), or any form control differs from
// what the page rendered (unsent text, a draft review's unchecked box). Before
// reloading it fires "gofer:reload" on the document (thread.js saves the scroll
// position). Once the page starts leaving (a form posts, a link is followed; not a
// submit a script cancelled) it stops, so it never cancels that navigation; a page
// restored from the back-forward cache polls afresh. A failed poll keeps polling.
// Without script, a <noscript> meta refresh reloads during a refresh shown at render.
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
  var done = el.getAttribute("data-done") || "0";
  var active = el.getAttribute("data-active") === "1";
  var poll = parseInt(el.getAttribute("data-poll-secs"), 10) || 3;
  var idle = parseInt(el.getAttribute("data-idle-poll-secs"), 10) || 30;
  var stopIdle = el.getAttribute("data-stop-idle") === "1";

  var url = "/items/refresh-status?done=" + encodeURIComponent(done);
  var BUSY_TITLE = "A refresh from GitHub is already running";
  var IDLE_TITLE = "Refresh this item from GitHub";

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
  // changed reports whether a form control holds a choice made since the page
  // loaded (text typed, a box unchecked, another option picked): a reload would put
  // back what the page rendered, such as a draft review's Approval box. A form marked
  // data-reload-free (the title search, whose query search.js restores) is left out.
  function changed() {
    var els = document.querySelectorAll("input, textarea, select");
    for (var i = 0; i < els.length; i++) {
      var c = els[i];
      if (!c.form || c.form.hasAttribute("data-reload-free")) {
        continue;
      }
      var t = c.type;
      if (t === "hidden" || t === "submit" || t === "button" || t === "reset" || t === "image" || t === "file") {
        continue;
      }
      if (t === "checkbox" || t === "radio") {
        if (c.checked !== c.defaultChecked) {
          return true;
        }
      } else if (c.tagName === "SELECT") {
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
        if (!c.multiple && c.options.length && c.selectedIndex !== d) {
          return true;
        }
      } else if (c.value !== c.defaultValue) {
        return true;
      }
    }
    return false;
  }
  var leaving = false;
  var timer = 0;
  function leave() {
    leaving = true;
    clearTimeout(timer);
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
  // The refresh buttons follow every poll: disabled while a run is in flight (the one
  // spinning for its own item stays as rendered), and all back to idle once none is.
  function showButtons() {
    var buttons = document.querySelectorAll("button[data-refresh-item]");
    for (var i = 0; i < buttons.length; i++) {
      var b = buttons[i];
      if (active) {
        if (!b.disabled) {
          b.title = BUSY_TITLE;
          b.disabled = true;
        }
      } else {
        b.classList.remove("zz-refresh--running");
        b.title = IDLE_TITLE;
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
  function schedule() {
    if (leaving) {
      return;
    }
    clearTimeout(timer);
    timer = setTimeout(check, (active ? poll : idle) * 1000);
  }
  function check() {
    if (leaving) {
      return;
    }
    fetch(url, { credentials: "same-origin", cache: "no-store" })
      .then(function (r) { return r.json(); })
      .then(function (s) {
        // The status shows at once, even when the reload must wait for the user's
        // unsaved input: a run that ended stops spinning and frees the buttons.
        active = !!s.active;
        showActive();
        if (s.reload) {
          reloadWhenFree();
          return;
        }
        if (!active && stopIdle) {
          return; // the refresh this page watched for gave up: stop
        }
        schedule();
      })
      .catch(schedule);
  }
  schedule();
})();
