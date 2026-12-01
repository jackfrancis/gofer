// Worklist refresh watcher. The page is rendered with the refresh version read before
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
// refused, which ends nothing and so reloads nothing). It never reloads while the user
// is mid-choice: a menu (<details>, such as the project filter or a model picker) is
// open, a form control has focus, items are checked for a bulk comment, or the user
// changed a control without submitting it (typed text, a checkbox or a choice that
// differs from the page as rendered, such as an Approval unchecked in a draft
// review), since a reload would put it back. A failed poll keeps polling.
//
// It stops for good once the page starts leaving (beforeunload, or a submit nothing
// cancelled), as the Discuss thread's poll does (thread.js): a reload would cancel a
// post or a followed link still waiting on the server (a bulk comment, a pending
// review being created), so the user would never see where it went. A submit a
// script cancelled (the title search's Enter) leaves nothing, so polling goes on. A
// page restored from the back-forward cache polls afresh. The thread page loads it too, while a refresh runs (an item's
// own refresh), to show that item once it lands. Without script, a <noscript> meta
// refresh reloads during a refresh shown at render.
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
  var BUSY_TITLE = "A refresh from GitHub is already running";
  var IDLE_TITLE = "Refresh this item from GitHub";

  var url = "/items/refresh-status?done=" + encodeURIComponent(done);
  var leaving = false;
  var timer = 0;

  function leave() {
    leaving = true;
    clearTimeout(timer);
  }
  // On window, so every listener on the form and the document has had its say: a
  // submission one cancelled navigates nowhere.
  window.addEventListener("submit", function (e) {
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
  // changed reports a control the user changed without submitting it: a reload would
  // put it back as rendered.
  function changed() {
    var i, j;
    var boxes = document.querySelectorAll("textarea");
    for (i = 0; i < boxes.length; i++) {
      if (boxes[i].value !== boxes[i].defaultValue) {
        return true;
      }
    }
    var ticks = document.querySelectorAll("input[type=checkbox], input[type=radio]");
    for (i = 0; i < ticks.length; i++) {
      if (ticks[i].checked !== ticks[i].defaultChecked) {
        return true;
      }
    }
    var picks = document.querySelectorAll("select");
    for (i = 0; i < picks.length; i++) {
      var rendered = 0; // a select with no option marked selected shows its first
      for (j = 0; j < picks[i].options.length; j++) {
        if (picks[i].options[j].defaultSelected) {
          rendered = j;
        }
      }
      if (picks[i].options.length && picks[i].selectedIndex !== rendered) {
        return true;
      }
    }
    return false;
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
  function showActive() {
    var s = document.querySelector("[data-refreshing]");
    if (s) {
      s.hidden = !active;
    }
    showButtons();
  }
  function reloadWhenFree() {
    if (leaving) {
      return;
    }
    if (busy()) {
      timer = setTimeout(reloadWhenFree, poll * 1000);
      return;
    }
    window.location.reload();
  }
  function schedule() {
    clearTimeout(timer);
    if (!leaving) {
      timer = setTimeout(check, (active ? poll : idle) * 1000);
    }
  }
  function check() {
    if (leaving) {
      return;
    }
    fetch(url, { credentials: "same-origin", cache: "no-store" })
      .then(function (r) { return r.json(); })
      .then(function (s) {
        if (s.reload) {
          reloadWhenFree();
          return;
        }
        active = !!s.active;
        showActive();
        schedule();
      })
      .catch(schedule);
  }
  schedule();
})();
