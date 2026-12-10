// Keeps the radar where the user was across a Hide or Unhide. Each is a form post
// that redirects back to the radar (Post/Redirect/Get), which would otherwise open
// at its top. Before one submits, this script notes the item's own row and where
// it is on screen, and the row that will take its place: the next one on the page
// after the item's group (its attached references go with it), else the one before
// it, which stays put. A Hide from an attached copy hides a referenced item, so the
// group holding the copy stays put. The next load of the radar puts back, at the
// first that is there:
//   - the item's own row, where it was (the post failed, and the error page's
//     "Try again" came back);
//   - the row that took its place, where the item's row was;
//   - the item's row in its new section (hidden, or back on the radar), where the
//     item's row was: a title search can leave it the only row shown;
//   - else the same scroll offset.
// Rows are matched by data-key ("group-<id>", "hidden-<id>"), which every top-level
// row of the radar carries.
//
// A Hide or Unhide pressed from the keyboard (a click with no pointer, detail 0)
// also moves focus, without scrolling, to where the user can go on: the button they
// pressed, when its own row is still there (by the row's id, so an attached copy's
// button, never its parent's); else the same button in the row that took its place;
// else a title link (the parent's, after an attached copy's item was hidden; the
// item's own in its new section), never a button that would act on another item or
// undo the action.
//
// The place is tied to its submission: the script puts a one-time token on the
// form ("place"), the server names it in the redirect and in the error page's
// "Try again" link (webui.radarReturn), and only a load whose address names that
// token restores it, which then drops it from the address. A post the user stopped
// is never restored by a later visit. The place is kept in sessionStorage, briefly,
// the time counted from when the old page leaves (pagehide), never from the submit,
// since Unhide may wait on a refresh dispatch before it redirects. A submission
// another script cancelled saves nothing.
//
// Without this script, or without a saved place, the radar opens at its top.
(function () {
  "use strict";
  var KEY = "gofer:radar-place";
  // Long enough for the redirect, or a look at the error page, short enough that a
  // later visit starts afresh.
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
  function find(key) {
    var found = null;
    if (key) {
      units().some(function (u) {
        if (u.getAttribute("data-key") === key && shown(u)) {
          found = u;
          return true;
        }
        return false;
      });
    }
    return found;
  }
  function byId(id) {
    var el = id ? document.getElementById(id) : null;
    return el && shown(el) ? el : null;
  }
  function hideButton(el) {
    return el.querySelector('form[action="/items/hide"] button');
  }
  function token() {
    var b = new Uint8Array(8);
    try {
      window.crypto.getRandomValues(b);
    } catch (err) {
      for (var i = 0; i < b.length; i++) {
        b[i] = Math.floor(Math.random() * 256);
      }
    }
    return Array.prototype.map.call(b, function (x) { return (x < 16 ? "0" : "") + x.toString(16); }).join("");
  }

  // place is where to keep the page for a post from form, or null: the row pressed
  // (row, by its id), the item's own top-level row (source) and the row that takes
  // its place (key), with the screen position each should have, and the item's ID.
  function place(form) {
    var row = form.closest(".zz-item");
    var unit = row && row.closest(".zz-group, .zz-item--hidden");
    if (!unit) {
      return null;
    }
    var idField = form.querySelector('input[name="id"]');
    var p = { row: row.getAttribute("id") || "", item: idField ? idField.value : "",
      source: unit.getAttribute("data-key"), sourceTop: unit.getBoundingClientRect().top, key: "", top: 0 };
    if (row.classList.contains("zz-item--attached")) {
      // A referenced item is hidden: the group holding this copy stays.
      p.key = p.source;
      p.top = p.sourceTop;
      return p;
    }
    var all = units().filter(function (u) { return u === unit || shown(u); });
    var i = all.indexOf(unit);
    if (i + 1 < all.length) {
      // The next row moves up into the place the item's row leaves.
      p.key = all[i + 1].getAttribute("data-key");
      p.top = p.sourceTop;
    } else if (i > 0) {
      p.key = all[i - 1].getAttribute("data-key");
      p.top = all[i - 1].getBoundingClientRect().top;
    }
    return p;
  }

  // A click with detail 0 came from the keyboard (Enter or Space on the button).
  var keyboard = null;
  document.addEventListener("click", function (e) {
    keyboard = e.detail === 0 ? e.target : null;
  }, true);

  var pending = false;
  document.addEventListener("submit", function (e) {
    var form = e.target;
    if (e.defaultPrevented || !form || form.getAttribute("action") !== "/items/hide") {
      return;
    }
    var p = place(form) || {};
    var kb = !!keyboard && keyboard === e.submitter;
    var t = token();
    try {
      window.sessionStorage.setItem(KEY, JSON.stringify({ u: account, place: t, row: p.row || "", item: p.item || "",
        source: p.source || "", sourceTop: p.sourceTop || 0, key: p.key || "", top: p.top || 0,
        y: window.scrollY, keyboard: kb }));
      pending = true;
    } catch (err) {
      return; // storage blocked: the radar opens at its top, as without script
    }
    // Read after this event, as the form's data is.
    var field = form.querySelector('input[name="place"]');
    if (!field) {
      field = document.createElement("input");
      field.type = "hidden";
      field.name = "place";
      form.appendChild(field);
    }
    field.value = t;
  });
  // The clock starts as the old page leaves, after however long the post took.
  window.addEventListener("pagehide", function () {
    if (!pending) {
      return;
    }
    try {
      var s = JSON.parse(window.sessionStorage.getItem(KEY) || "null");
      if (s) {
        s.left = Date.now();
        window.sessionStorage.setItem(KEY, JSON.stringify(s));
      }
    } catch (err) {}
  });

  // Taken on every load, so a saved place never outlives the next one, and used
  // only by the load its submission's redirect (or retry link) leads to.
  var params = new URLSearchParams(window.location.search);
  var named = params.get("place");
  if (named !== null && window.history.replaceState) {
    params.delete("place");
    var q = params.toString();
    window.history.replaceState(window.history.state, "", window.location.pathname + (q ? "?" + q : "") + window.location.hash);
  }
  var saved = null;
  try {
    var raw = window.sessionStorage.getItem(KEY);
    window.sessionStorage.removeItem(KEY);
    var s = raw && JSON.parse(raw);
    if (s && s.u === account && named && s.place === named && typeof s.y === "number" &&
        typeof s.left === "number" && Date.now() - s.left < MAX_AGE_MS) {
      saved = s;
    }
  } catch (err) {}
  // An address naming an anchor (a refreshed row) is sent there on purpose.
  var hash = window.location.hash;
  if (!saved || (hash && hash !== "#")) {
    return;
  }

  // target is the row to put back, where, and what to focus for a keyboard press.
  function target() {
    var src = find(saved.source);
    if (src) {
      // Nothing was hidden (the row pressed is still here), or an attached copy's
      // item was, and its parent's title is where to go on, not its Hide.
      var pressed = byId(saved.row);
      return { el: src, top: saved.sourceTop, focus: pressed ? hideButton(pressed) : src.querySelector(".zz-title a") };
    }
    var next = find(saved.key);
    if (next) {
      return { el: next, top: saved.top, focus: hideButton(next) };
    }
    var moved = saved.item ? find("hidden-" + saved.item) || find("group-" + saved.item) : null;
    if (moved) {
      return { el: moved, top: saved.sourceTop, focus: moved.querySelector(".zz-title a") };
    }
    return null;
  }
  function restore() {
    var t = target();
    if (t) {
      window.scrollBy(0, t.el.getBoundingClientRect().top - t.top);
    } else {
      window.scrollTo(0, saved.y);
    }
    return t;
  }
  var first = restore();
  if (saved.keyboard && first) {
    var f = first.focus || first.el.querySelector("a[href]");
    if (f) {
      try {
        f.focus({ preventScroll: true });
      } catch (err) {}
    }
  }
  // Again once loading ends: late layout (avatars are added at load) can move the
  // page after the first try. A user who scrolled meanwhile keeps their place.
  var scrolled = false;
  var mark = function () { scrolled = true; };
  window.addEventListener("wheel", mark, { passive: true });
  window.addEventListener("touchmove", mark, { passive: true });
  window.addEventListener("keydown", mark);
  window.addEventListener("load", function () {
    if (!scrolled) {
      restore();
    }
  });
})();
