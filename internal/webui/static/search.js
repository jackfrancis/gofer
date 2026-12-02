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
// clears it. Without this script the box stays hidden.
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

  document.addEventListener("DOMContentLoaded", function () {
    var form = document.querySelector("[data-search]");
    var input = form && form.querySelector("[data-search-input]");
    if (!input) {
      return;
    }
    var account = form.getAttribute("data-account") || "";
    // Lower-case each title once, so a keystroke is one pass of indexOf over strings.
    var rows = Array.prototype.map.call(document.querySelectorAll("[data-search-title]"), function (el) {
      return {
        el: el,
        title: el.getAttribute("data-search-title").toLowerCase(),
        // Every checkbox of the row: an item's group holds its references' rows too,
        // and any of them checked keeps the group visible.
        boxes: el.querySelectorAll("[data-comment-item]"),
      };
    });
    var sections = Array.prototype.map.call(document.querySelectorAll("[data-search-section]"), function (el) {
      var count = el.querySelector("[data-search-section-count]");
      return { el: el, count: count, total: count ? count.textContent : "" };
    });
    var total = document.querySelector("[data-search-total]");
    var matches = document.querySelector("[data-search-count]");
    var empty = document.querySelector("[data-search-empty]");
    var scope = document.querySelector("[data-search-scope]");

    function anyChecked(boxes) {
      for (var i = 0; i < boxes.length; i++) {
        if (boxes[i].checked) {
          return true;
        }
      }
      return false;
    }

    function apply() {
      var q = input.value.trim().toLowerCase();
      var shown = 0;
      for (var i = 0; i < rows.length; i++) {
        var r = rows[i];
        var hit = !q || r.title.indexOf(q) !== -1;
        if (hit) {
          shown++;
        }
        r.el.hidden = !(hit || anyChecked(r.boxes));
      }
      sections.forEach(function (s) {
        var n = s.el.querySelectorAll("[data-search-title]:not([hidden])").length;
        s.el.hidden = !!q && n === 0;
        if (s.count) {
          s.count.textContent = q ? s.total.replace(/\d+/, String(n)) : s.total;
        }
      });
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
    // A checked row is kept visible; once unchecked, the search decides again.
    document.addEventListener("change", function (e) {
      if (e.target && e.target.matches && e.target.matches("[data-comment-item]")) {
        apply();
      }
    });
    document.addEventListener("keydown", function (e) {
      if (e.key !== "/" || e.ctrlKey || e.metaKey || e.altKey || e.defaultPrevented) {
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

    var q = load(account);
    if (q) {
      input.value = q;
      apply();
    }
  });
})();
