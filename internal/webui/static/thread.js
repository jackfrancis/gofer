// Keeps the Discuss thread where the user left it across the page's own reloads.
// Every action on the thread is a form post that redirects back to the thread
// (Post/Redirect/Get), and a pending reply polls by reloading, so without this
// script each one lands the page at a fixed place. Before a form on the page submits,
// and before the poll reloads, this script saves the scroll position for the item
// (sessionStorage, briefly); the next load of the same item puts it back once and
// forgets it. The page grows or shrinks as turns land or hide, so the same offset
// keeps what was on screen there; a page now shorter ends at its bottom.
//
// A redirect that names another anchor (a draft review's receipt) lands there instead.
// Without this script, or without a saved position, the redirects' #end fragment
// opens the thread at its bottom, where the newest turn and the composer are, and a
// <noscript> meta refresh polls for a pending reply.
//
// With data-refresh-secs, this script is the poll: that many seconds after the load
// event (when the meta refresh would have), and every as many after, it asks
// reload.js for a background swap (window.goferSwap), which brings in the reply
// without a page load and keeps what the user is in the middle of (text typed, a
// focused control, an open menu). A swap updates this script's attributes from the
// new render, so the poll stops once the render has no reply pending, and starts
// again if a swap shows one. Where no swap is offered it reloads instead, but not
// while the user is mid-input (a form control has focus, a menu is open, or a control
// differs from what the page rendered: unsent text, a draft review's unchecked box);
// it checks again a poll later, as reload.js does. It stops once the page starts
// navigating away, so it never cancels a post or a followed link; a submission
// another script cancelled is not leaving.
(function () {
  "use strict";
  var el = document.currentScript;
  var id = new URLSearchParams(window.location.search).get("id");
  if (!id) {
    return;
  }
  var key = "gofer:thread-scroll:" + id;
  // Long enough to outlast a slow post (a dispatch is bounded at 30s), short enough
  // that opening the item again later starts afresh.
  var MAX_AGE_MS = 60 * 1000;

  // Storage can be missing or throw (private windows, blocked site data); the page
  // then behaves as it does without script.
  function save() {
    try {
      window.sessionStorage.setItem(key, JSON.stringify({ y: window.scrollY, t: Date.now() }));
    } catch (e) {}
  }
  function take() {
    try {
      var raw = window.sessionStorage.getItem(key);
      window.sessionStorage.removeItem(key);
      var s = raw && JSON.parse(raw);
      if (s && typeof s.y === "number" && Date.now() - s.t < MAX_AGE_MS) {
        return s.y;
      }
    } catch (e) {}
    return null;
  }

  // Taken whatever the address says, so a saved offset never outlives this load.
  var y = take();
  // An address naming another anchor is sent to a place on purpose (a confirmed draft
  // review lands on its receipt, #pending-review): the browser goes there, never to
  // the saved offset. Only #end, the fallback, gives way to it.
  var hash = window.location.hash;
  if (hash && hash !== "#" && hash !== "#end") {
    y = null;
  }
  function restore() {
    if (y !== null) {
      window.scrollTo(0, y);
    }
  }
  if (y !== null) {
    // The fragment was only the fallback: drop it, so a manual reload doesn't jump
    // to the bottom.
    if (window.location.hash === "#end" && window.history.replaceState) {
      window.history.replaceState(window.history.state, "", window.location.pathname + window.location.search);
    }
    restore();
    // Again once loading ends: late layout (avatars are added at load) or the
    // browser's own scroll to the fragment can move the page after the first try.
    // A user who scrolled meanwhile keeps their place.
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
  }

  // changed reports whether a form control holds a choice made since the page
  // loaded (text typed, a box unchecked, another option picked): a reload would put
  // back what the page rendered, such as a draft review's Approval box. A form marked
  // data-reload-free (the radar's title search) is left out;
  // reload.js keeps this same rule.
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
  // A submission another script cancelled (comment.js refusing an empty comment) does
  // not leave the page, so it saves no offset.
  document.addEventListener("submit", function (e) {
    if (!e.defaultPrevented) {
      save();
    }
  });
  // reload.js reloads the thread once a refresh it awaits has ended.
  document.addEventListener("gofer:reload", save);

  // The poll's interval, read afresh each time: a swap updates the attribute.
  var secsOf = function () {
    return el ? parseInt(el.getAttribute("data-refresh-secs"), 10) || 0 : 0;
  };
  if (el) {
    // Once the page starts leaving (a form posts, a link is followed, Back), the poll
    // stops for good: a reload would cancel a navigation still waiting on the server,
    // so the user would never see where it went (a pending review created on GitHub
    // with no confirmation shown). beforeunload fires as any same-tab navigation
    // starts; submit is caught too, in case it does not. A navigation the user stops
    // leaves the page without its poll; a reload starts it again. A page restored from
    // the back-forward cache polls afresh.
    var leaving = false;
    var timer = 0;
    var leave = function () {
      leaving = true;
      clearTimeout(timer);
    };
    document.addEventListener("submit", function (e) {
      if (!e.defaultPrevented) { // a submit a form's script cancelled leaves nothing
        leave();
      }
    });
    window.addEventListener("beforeunload", leave);
    window.addEventListener("pageshow", function (e) {
      if (e.persisted) {
        leaving = false;
        start();
      }
    });
    var busy = function () {
      if (document.querySelector("details[open]")) {
        return true;
      }
      var a = document.activeElement;
      if (a && a.form && a.matches("input, select, textarea")) {
        return true;
      }
      return changed();
    };
    var reload = function () {
      timer = 0;
      if (leaving || secsOf() <= 0) {
        return;
      }
      if (window.goferSwap) {
        window.goferSwap(); // does nothing while a swap is already under way
        start();
        return;
      }
      if (busy()) {
        start();
        return;
      }
      save();
      window.location.reload();
    };
    var start = function () {
      clearTimeout(timer);
      timer = 0;
      var secs = secsOf();
      if (!leaving && secs > 0) {
        timer = setTimeout(reload, secs * 1000);
      }
    };
    // A swap that shows a reply pending (a turn posted in another tab) starts the
    // poll; one that shows none stops it at its next tick.
    document.addEventListener("gofer:swapped", function () {
      if (secsOf() > 0 && !timer) {
        start();
      }
    });
    if (document.readyState === "complete") {
      start();
    } else {
      window.addEventListener("load", start);
    }
  }
})();
