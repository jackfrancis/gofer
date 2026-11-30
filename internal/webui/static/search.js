// Radar title search: a case-insensitive substring filter over the items already on the
// page (ranked, waiting and hidden), applied on every keystroke with no request to the
// server. It is a view only, narrower than the project and label filters: bulk actions
// (Review all PRs, Get 2nd Opinion, Reset Conversations) still cover what those filters
// select, and an item checked for a bulk comment stays visible whatever the search says,
// so a comment never goes to an item the user cannot see. The query is kept for the tab
// (sessionStorage) so a refresh reload or a trip to Discuss and back keeps it. "/"
// focuses the box and Escape clears it. Without this script the box stays hidden.
(function () {
  "use strict";
  var KEY = "gofer.search";

  function load() {
    try { return window.sessionStorage.getItem(KEY) || ""; } catch (e) { return ""; }
  }
  function save(q) {
    try {
      if (q) {
        window.sessionStorage.setItem(KEY, q);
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
    // Lower-case each title once, so a keystroke is one pass of indexOf over strings.
    var rows = Array.prototype.map.call(document.querySelectorAll("[data-search-title]"), function (el) {
      return {
        el: el,
        title: el.getAttribute("data-search-title").toLowerCase(),
        box: el.querySelector("[data-comment-item]"),
      };
    });
    var sections = Array.prototype.map.call(document.querySelectorAll("[data-search-section]"), function (el) {
      var count = el.querySelector("[data-search-section-count]");
      return { el: el, count: count, total: count ? count.textContent : "" };
    });
    var matches = document.querySelector("[data-search-count]");
    var empty = document.querySelector("[data-search-empty]");

    function apply() {
      var q = input.value.trim().toLowerCase();
      var shown = 0;
      for (var i = 0; i < rows.length; i++) {
        var r = rows[i];
        var hit = !q || r.title.indexOf(q) !== -1;
        if (hit) {
          shown++;
        }
        r.el.hidden = !(hit || (r.box && r.box.checked));
      }
      sections.forEach(function (s) {
        var n = s.el.querySelectorAll("[data-search-title]:not([hidden])").length;
        s.el.hidden = !!q && n === 0;
        if (s.count) {
          s.count.textContent = q ? s.total.replace(/\d+/, String(n)) : s.total;
        }
      });
      if (matches) {
        matches.hidden = !q;
        matches.textContent = q ? " · " + shown + (shown === 1 ? " match" : " matches") : "";
      }
      if (empty) {
        empty.hidden = !q || shown > 0;
      }
    }

    form.hidden = false;
    form.addEventListener("submit", function (e) { e.preventDefault(); });
    input.addEventListener("input", function () {
      save(input.value);
      apply();
    });
    input.addEventListener("keydown", function (e) {
      if (e.key === "Escape" && input.value) {
        e.preventDefault();
        input.value = "";
        save("");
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

    var q = load();
    if (q) {
      input.value = q;
      apply();
    }
  });
})();
