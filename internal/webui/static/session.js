// session.js: the work session box (ADR 0015, worksession.go). Atop the radar the box
// is about the rows the filters and the title search select; the server renders it
// for no search, so this script reads it again (GET /sessions/panel) whenever the
// search changes, after a background swap of the radar (reload.js keeps the box as an
// island), and every few seconds while a reply is pending. On a session's own page it
// polls the conversation while a reply is pending. It never replaces the box while
// the user has typed in it, and refuses a send whose search no longer matches the box
// (it reads the box for the new search instead).
(function () {
  "use strict";
  var box, searchTimer, pollTimer, retryTimer, reading = false;

  function panel() {
    return box && box.querySelector("[data-session-panel]");
  }
  function searchQuery() {
    var input = document.querySelector("[data-search-input]");
    return input ? input.value.trim().toLowerCase() : "";
  }
  function boxSearch() {
    var p = panel();
    return p ? p.getAttribute("data-search") || "" : "";
  }
  function typing() {
    var t = box && box.querySelector("textarea");
    return !!t && t.value !== "";
  }
  function readURL() {
    var p = panel();
    if (!p) {
      return null;
    }
    if (p.getAttribute("data-mode") === "page") {
      return "/sessions/panel?id=" + encodeURIComponent(p.getAttribute("data-id") || "");
    }
    var params = new URLSearchParams();
    var scope = p.querySelector("[data-session-scope]");
    if (scope) {
      Array.prototype.forEach.call(scope.querySelectorAll("input[name]"), function (i) {
        params.append(i.name, i.value);
      });
    }
    params.set("q", searchQuery());
    return "/sessions/panel?" + params.toString();
  }
  function schedule() {
    clearTimeout(pollTimer);
    var p = panel();
    if (p && p.getAttribute("data-pending") === "1") {
      pollTimer = setTimeout(read, 3000);
    }
  }
  function read() {
    var url = readURL();
    if (!url || reading) {
      return;
    }
    if (typing()) {
      // The user is writing: keep the box, and try again shortly.
      clearTimeout(retryTimer);
      retryTimer = setTimeout(read, 2000);
      return;
    }
    reading = true;
    fetch(url, { credentials: "same-origin", headers: { "X-Gofer-Swap": "1" } })
      .then(function (r) {
        if (r.status === 401) {
          window.location.reload();
          return null;
        }
        return r.ok ? r.text() : null;
      })
      .then(function (html) {
        reading = false;
        if (html === null || typing()) {
          schedule();
          return;
        }
        box.innerHTML = html;
        schedule();
        if (panel() && panel().getAttribute("data-mode") === "radar" && boxSearch() !== searchQuery()) {
          read(); // the search moved on while this read was out
        }
      })
      .catch(function () {
        reading = false;
        schedule();
      });
  }
  function searchChanged() {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(function () {
      if (boxSearch() !== searchQuery()) {
        read();
      }
    }, 300);
  }

  function init() {
    box = document.querySelector("[data-session-box]");
    if (!box) {
      return;
    }
    ["input", "search", "keyup"].forEach(function (type) {
      document.addEventListener(type, function (e) {
        if (e.target && e.target.matches && e.target.matches("[data-search-input]")) {
          searchChanged();
        }
      }, true); // capture: an input event need not bubble
    });
    document.addEventListener("gofer:swapped", read);
    box.addEventListener("submit", function (e) {
      var p = panel();
      if (p && p.getAttribute("data-mode") === "radar" && boxSearch() !== searchQuery()) {
        // The box is about another search than the page shows: read it for this one
        // first, keeping what was typed.
        e.preventDefault();
        var t = box.querySelector("textarea");
        var text = t ? t.value : "";
        if (t) {
          t.value = "";
        }
        reading = false;
        var url = readURL();
        fetch(url, { credentials: "same-origin", headers: { "X-Gofer-Swap": "1" } })
          .then(function (r) { return r.ok ? r.text() : null; })
          .then(function (html) {
            if (html !== null) {
              box.innerHTML = html;
            }
            var nt = box.querySelector("textarea");
            if (nt) {
              nt.value = text;
              nt.focus();
            }
            schedule();
          });
      }
    });
    // After search.js has put back the search kept for the tab (its DOMContentLoaded
    // handler runs before this one), the box may be about another search.
    setTimeout(function () {
      if (panel() && panel().getAttribute("data-mode") === "radar" && boxSearch() !== searchQuery()) {
        read();
      }
    }, 0);
    schedule();
  }

  // A deferred script runs before DOMContentLoaded, while readyState is already
  // "interactive": wait for it, so search.js has restored the search first.
  if (document.readyState === "complete") {
    init();
  } else {
    document.addEventListener("DOMContentLoaded", init);
  }
})();
