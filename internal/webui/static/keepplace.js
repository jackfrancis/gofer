// Keeps the radar where the user was across a Hide or Unhide. Each is a form post
// that redirects back to the radar (Post/Redirect/Get), which would otherwise open
// at its top. Before one submits, this script notes the row that will sit where the
// hidden (or unhidden) item's row is now, and where on screen that is
// (sessionStorage, briefly); the next load of the radar puts that row there once and
// forgets it. That row is the next one on the page after the item's group (its
// attached references go with it), else the one before it, which stays put; a Hide
// from an attached copy hides a referenced item, so the group holding the copy stays
// put. When that row is gone (a refresh landed meanwhile), the same scroll offset is
// used. Rows are matched by data-key ("group-<id>", "hidden-<id>"), which every
// top-level row of the radar carries. A submission another script cancelled saves
// nothing.
//
// Without this script, or without a saved place, the radar opens at its top.
(function () {
  "use strict";
  var KEY = "gofer:radar-place";
  // Long enough to outlast a slow post, short enough that a later visit starts
  // afresh.
  var MAX_AGE_MS = 30 * 1000;
  var account = document.body.getAttribute("data-account") || "";

  // units are the radar's top-level rows, in page order: each ranked or waiting
  // item's group and each hidden item.
  function units() {
    return Array.prototype.filter.call(document.querySelectorAll("[data-key]"), function (el) {
      var k = el.getAttribute("data-key");
      return k.indexOf("group-") === 0 || k.indexOf("hidden-") === 0;
    });
  }
  function shown(el) {
    return el.getClientRects().length > 0; // the title search hides rows
  }

  // place is where to keep the page for a post from form, or null.
  function place(form) {
    var row = form.closest(".zz-item");
    if (!row) {
      return null;
    }
    var unit = row.closest(".zz-group, .zz-item--hidden");
    if (!unit) {
      return null;
    }
    if (row.classList.contains("zz-item--attached")) {
      // A referenced item is hidden: the group holding this copy stays.
      return { key: unit.getAttribute("data-key"), top: unit.getBoundingClientRect().top };
    }
    var all = units().filter(function (u) { return u === unit || shown(u); });
    var i = all.indexOf(unit);
    if (i < 0) {
      return null;
    }
    if (i + 1 < all.length) {
      // The next row moves up into the place the item's row leaves.
      return { key: all[i + 1].getAttribute("data-key"), top: unit.getBoundingClientRect().top };
    }
    if (i > 0) {
      return { key: all[i - 1].getAttribute("data-key"), top: all[i - 1].getBoundingClientRect().top };
    }
    return null;
  }

  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (e.defaultPrevented || !form || form.getAttribute("action") !== "/items/hide") {
      return;
    }
    var p = place(form) || {};
    try {
      window.sessionStorage.setItem(KEY, JSON.stringify({ u: account, key: p.key || "", top: p.top || 0, y: window.scrollY, t: Date.now() }));
    } catch (err) {} // storage blocked: the radar opens at its top, as without script
  });

  // Taken on every load, so a saved place never outlives the next one.
  var saved = null;
  try {
    var raw = window.sessionStorage.getItem(KEY);
    window.sessionStorage.removeItem(KEY);
    var s = raw && JSON.parse(raw);
    if (s && s.u === account && typeof s.y === "number" && Date.now() - s.t < MAX_AGE_MS) {
      saved = s;
    }
  } catch (err) {}
  // An address naming an anchor (a refreshed row) is sent there on purpose.
  var hash = window.location.hash;
  if (!saved || (hash && hash !== "#")) {
    return;
  }

  function restore() {
    var target = null;
    if (saved.key) {
      units().some(function (u) {
        if (u.getAttribute("data-key") === saved.key && shown(u)) {
          target = u;
          return true;
        }
        return false;
      });
    }
    if (target) {
      window.scrollBy(0, target.getBoundingClientRect().top - saved.top);
    } else {
      window.scrollTo(0, saved.y);
    }
  }
  restore();
  // Again once loading ends: late layout (avatars are added at load) can move the
  // page after the first try. A user who scrolled meanwhile keeps their place.
  var moved = false;
  var mark = function () { moved = true; };
  window.addEventListener("wheel", mark, { passive: true });
  window.addEventListener("touchmove", mark, { passive: true });
  window.addEventListener("keydown", mark);
  window.addEventListener("load", function () {
    if (!moved) {
      restore();
    }
  });
})();
