// Radar title search: a case-insensitive substring filter over the items already on the
// page (ranked, waiting and hidden), applied on every keystroke with no request to the
// server. It is a view only, narrower than the project, label and author filters: bulk actions
// (Review all PRs, Get 2nd Opinion, Reset Conversations) still cover what those filters
// select, and while a search is active a note beside them says so. An item checked for
// a bulk comment stays visible whatever the search says, so a comment never goes to an
// item the user cannot see; unchecking it applies the search to it again. The query is
// kept for the tab (sessionStorage), bound to the signed-in account (the form's
// data-account), so a refresh reload or a trip to Discuss and back keeps it and another
// account signing in to the same tab never inherits it. "/" focuses the box and Escape
// clears it. A background swap of the radar (reload.js) keeps the box and its query
// and fires "gofer:swapped", and the search applies to the new rows. Without this
// script the box stays hidden.
(function () {
  "use strict";
  var KEY = "gofer.search";

  // load returns the query saved for account, or "" (none, another account's, or
  // storage unreadable).
  function load(account) {
    try {
      var v = JSON.parse(window.sessionStorage.getItem(KEY) || "null");
      return v && v.u === account && typeof v.q === "string" ? v.q : "";
    } catch (e) { return ""; }
  }
  function save(account, q) {
    try {
      if (q) {
        window.sessionStorage.setItem(KEY, JSON.stringify({ u: account, q: q }));
      } else {
        window.sessionStorage.removeItem(KEY);
      }
    } catch (e) { /* storage blocked: the search still works for this page */ }
  }

  var form = null;
  var input = null;

  // rows reads the rows on the page now: a swap replaces them.
  function rows() {
    return Array.prototype.map.call(document.querySelectorAll("[data-search-title]"), function (el) {
      return {
        el: el,
        title: el.getAttribute("data-search-title").toLowerCase(),
        // Every checkbox of the row: an item's group holds its references' rows too,
        // and any of them checked keeps the group visible.
        boxes: el.querySelectorAll("[data-comment-item]"),
        // The item Add Work just pinned: counted when it matches, never hidden, since
        // it is the add's only confirmation.
        keep: el.hasAttribute("data-search-keep"),
      };
    });
  }

  function anyChecked(boxes) {
    for (var i = 0; i < boxes.length; i++) {
      if (boxes[i].checked) {
        return true;
      }
    }
    return false;
  }

  function apply() {
    if (!input) {
      return;
    }
    var q = input.value.trim().toLowerCase();
    var shown = 0;
    rows().forEach(function (r) {
      var hit = !q || r.title.indexOf(q) !== -1;
      if (hit) {
        shown++;
      }
      r.el.hidden = !(hit || r.keep || anyChecked(r.boxes));
    });
    Array.prototype.forEach.call(document.querySelectorAll("[data-search-section]"), function (el) {
      var count = el.querySelector("[data-search-section-count]");
      var n = el.querySelectorAll("[data-search-title]:not([hidden])").length;
      el.hidden = !!q && n === 0;
      if (count) {
        // The count as rendered, kept on the element the first time it is rewritten.
        if (!count.hasAttribute("data-search-rendered")) {
          count.setAttribute("data-search-rendered", count.textContent);
        }
        var total = count.getAttribute("data-search-rendered");
        count.textContent = q ? total.replace(/\d+/, String(n)) : total;
      }
    });
    var total = document.querySelector("[data-search-total]");
    var matches = document.querySelector("[data-search-count]");
    var empty = document.querySelector("[data-search-empty]");
    var scope = document.querySelector("[data-search-scope]");
    // The radar's count covers ranked items only; the matches span every section, so
    // they replace it while searching rather than sit beside it.
    if (total) {
      total.hidden = !!q;
    }
    if (matches) {
      matches.hidden = !q;
      matches.textContent = q ? shown + (shown === 1 ? " item matches" : " items match") + " your search" : "";
    }
    if (empty) {
      empty.hidden = !q || shown > 0;
    }
    if (scope) {
      scope.hidden = !q;
    }
  }

  // init wires the box once it is on the page: at load, or after a swap that brought
  // the first items (and with them the box).
  function init() {
    form = document.querySelector("[data-search]");
    var box = form && form.querySelector("[data-search-input]");
    if (!box) {
      return false;
    }
    input = box;
    var account = form.getAttribute("data-account") || "";
    form.hidden = false;
    form.addEventListener("submit", function (e) { e.preventDefault(); });
    input.addEventListener("input", function () {
      save(account, input.value);
      apply();
    });
    input.addEventListener("keydown", function (e) {
      if (e.key === "Escape" && input.value) {
        e.preventDefault();
        input.value = "";
        save(account, "");
        apply();
      }
    });
    var q = load(account);
    if (q) {
      input.value = q;
      apply();
    }
    return true;
  }

  // A checked row is kept visible; once unchecked, the search decides again.
  document.addEventListener("change", function (e) {
    if (e.target && e.target.matches && e.target.matches("[data-comment-item]")) {
      apply();
    }
  });
  document.addEventListener("keydown", function (e) {
    if (!input || e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || e.defaultPrevented) {
      return;
    }
    var a = document.activeElement;
    if (a && (a.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(a.tagName))) {
      return;
    }
    e.preventDefault();
    input.focus();
    input.select();
  });
  document.addEventListener("DOMContentLoaded", init);
  document.addEventListener("gofer:swapped", function () {
    if (input && document.contains(input)) {
      apply();
    } else {
      input = null;
      init();
    }
  });
})();
