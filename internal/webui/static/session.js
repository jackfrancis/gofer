// session.js: the work session box (ADR 0015, worksession.go). Atop the radar the box
// is about the rows the filters and the title search select; the server renders it
// for no search, so this script reads it again (GET /sessions/panel) whenever what
// the page shows changes: the search, or a background swap of the radar (reload.js
// keeps the box as an island, so the filters are read from the radar's own
// [data-session-scope], outside it), and every few seconds while a reply is pending.
// Each read and each send names the rows the page shows (their data-member tokens)
// and the account the page was rendered for, so the server never starts a session
// about items the user has not seen, or under another account. When the server says
// the page is behind (a refresh landed), the radar is swapped in, once per state.
// On a session's own page it polls the conversation while a reply is pending. It
// never replaces the box over typed text, and never loses it: text the new box has
// no composer for stays on screen, marked unsent. A session the server says is gone
// (404: deleted, here or in another tab) is final: the page says so, links back to
// Work Sessions and stops polling; only a failed read is tried again.
(function () {
  "use strict";
  // retryTimer is the backoff's (retryLater), and only a read that takes over cancels
  // it; typingTimer is an ordinary read waiting for the composer to empty, which
  // never cancels a retry (a Send's read must be tried again whatever the search does).
  var box, pollTimer, retryTimer, typingTimer, searchTimer;
  var failures = 0; // box reads failed in a row (a 5xx, or no answer): the backoff's step
  var reading = false;
  var seq = 0; // each box read's number: only the latest one's answer is put on screen
  var heldPicks = null; // the composer's choices while a box without one holds its text
  var askedFor = null; // what the box on screen was read for (wanted())
  var behindFor = null; // the state for which a radar swap was last asked
  var GONE = {}; // fetchPanel's answer for a session that is no longer stored
  var gone = false; // the box's session (or work sessions) is gone: nothing more to read

  function panel() {
    return box && box.querySelector("[data-session-panel]");
  }
  function radarMode() {
    var p = panel();
    return !!p && p.getAttribute("data-mode") === "radar";
  }
  function composer() {
    return box && box.querySelector("textarea[name=content]");
  }
  function typing() {
    var t = composer();
    return !!t && t.value !== "";
  }
  function account() {
    return document.body.getAttribute("data-account") || "";
  }
  // searchQuery is the title search as search.js applies it.
  function searchQuery() {
    var input = document.querySelector("[data-search-input]");
    return input ? input.value.trim().toLowerCase() : "";
  }
  // scopeFields are the filters the radar shows now: the render's own, outside the box.
  function scopeFields() {
    var out = [];
    var scope = document.querySelector("[data-session-scope]");
    if (scope && !(box && box.contains(scope))) {
      Array.prototype.forEach.call(scope.querySelectorAll("input[name]"), function (i) {
        out.push([i.name, i.getAttribute("value") || ""]);
      });
    }
    return out;
  }
  // shownTokens are the rows of the radar (ranked and waiting, never the hidden
  // section, which carries no data-member) whose titles the search matches, as
  // search.js matches them (a row it keeps visible only because it is checked does
  // not count). Both are read from the item's own row, which a swap keeps whole
  // while the user holds it: the item and title they see, even while the group
  // around it already names a newer one.
  function shownTokens(q) {
    var out = [];
    Array.prototype.forEach.call(document.querySelectorAll("[data-member]"), function (el) {
      if (box && box.contains(el)) {
        return;
      }
      var title = (el.getAttribute("data-member-title") || "").toLowerCase();
      if (!q || title.indexOf(q) !== -1) {
        out.push(el.getAttribute("data-member"));
      }
    });
    return out.slice(0, 51); // one past worksession.MaxItems says "too many"
  }
  // params is what a read for search q names: the filters, the search, the rows shown
  // and the account.
  function params(q) {
    var p = new URLSearchParams();
    scopeFields().forEach(function (f) { p.append(f[0], f[1]); });
    p.set("q", q);
    var tokens = shownTokens(q);
    if (tokens.length === 0) {
      p.append("shown", "");
    }
    tokens.forEach(function (t) { p.append("shown", t); });
    p.set("account", account());
    return p;
  }
  // wanted names what the box should be about now; a box read for anything else is
  // read again.
  function wanted() {
    return params(searchQuery()).toString();
  }
  function readURL() {
    var p = panel();
    if (!p) {
      return null;
    }
    if (p.getAttribute("data-mode") === "page") {
      return "/sessions/panel?" + new URLSearchParams({ id: p.getAttribute("data-id") || "", account: account() }).toString();
    }
    return "/sessions/panel?" + wanted();
  }

  // unsent is text the user wrote that no composer holds (the box they wrote it in
  // was replaced by one without a composer).
  function unsentText() {
    var t = box && box.querySelector("[data-session-unsent] textarea");
    return t ? t.value : "";
  }
  // place puts text the user wrote back: into the composer, or, without one, into a
  // block that keeps it to copy until it can go back into a composer.
  function place(text, focus, note) {
    if (!text) {
      return;
    }
    var t = composer();
    if (t) {
      t.value = text;
      if (focus) {
        t.focus();
      }
      return;
    }
    var holder = panel() || box;
    var div = document.createElement("div");
    div.className = "zz-stalled zz-session-unsent";
    div.setAttribute("data-session-unsent", "");
    div.setAttribute("role", "alert");
    var p = document.createElement("p");
    p.textContent = note || "Not sent: the items changed, and there is no work session to send it to now. Your message is kept here, and goes back into the box when one can take it.";
    var ta = document.createElement("textarea");
    ta.readOnly = true;
    ta.rows = 3;
    ta.value = text;
    ta.setAttribute("aria-label", "Your unsent message");
    var dismiss = document.createElement("button");
    dismiss.type = "button";
    dismiss.className = "btn btn-sm";
    dismiss.textContent = "Dismiss";
    dismiss.addEventListener("click", function () { div.remove(); });
    div.appendChild(p);
    div.appendChild(ta);
    div.appendChild(dismiss);
    holder.appendChild(div);
  }
  // picks are the composer's choices (Model, Effort), which a new render of the box
  // would put back to their defaults.
  function picks() {
    var out = {};
    Array.prototype.forEach.call(box.querySelectorAll("form[data-session-form] select[name]"), function (sel) {
      out[sel.name] = sel.value;
    });
    return out;
  }
  function putPicks(p) {
    Array.prototype.forEach.call(box.querySelectorAll("form[data-session-form] select[name]"), function (sel) {
      if (!Object.prototype.hasOwnProperty.call(p, sel.name)) {
        return;
      }
      for (var i = 0; i < sel.options.length; i++) {
        if (sel.options[i].value === p[sel.name]) {
          sel.value = p[sel.name]; // only a choice the new render still offers
          return;
        }
      }
    });
  }
  // replace puts a new render of the box on screen, carrying over what the user did
  // in the old one as it is at this moment: the composer's text (or what an unsent
  // block holds) and its Model and Effort choices. Through a box with no composer
  // the choices are held with the text, until a composer can take both back.
  // A composer the user is in keeps the focus and its caret or selection in the new
  // box, whatever read replaced it; focus elsewhere is left where it is.
  function replace(html, focus) {
    var t = composer();
    var carry = (t && t.value) || unsentText();
    var p = t ? picks() : heldPicks || {};
    var caret = null;
    if (t && document.activeElement === t) {
      caret = { start: t.selectionStart, end: t.selectionEnd, dir: t.selectionDirection, top: t.scrollTop };
    }
    box.innerHTML = html;
    if (composer()) {
      putPicks(p);
      heldPicks = null;
    } else {
      heldPicks = p;
    }
    place(carry, focus && !caret);
    var n = composer();
    if (caret && n && n.value === carry) {
      n.focus({ preventScroll: true });
      n.setSelectionRange(caret.start, caret.end, caret.dir);
      n.scrollTop = caret.top;
    }
  }

  function schedule() {
    clearTimeout(pollTimer);
    if (gone || failures > 0) {
      return; // after a failed read only the backoff (retryLater) reads again
    }
    var p = panel();
    if (p && p.getAttribute("data-pending") === "1") {
      pollTimer = setTimeout(read, 3000);
    }
  }
  // behind handles a box that says the page shows other rows than gofer has: the
  // radar is swapped in (then read again, on gofer:swapped), once for this state, so
  // a disagreement a swap cannot settle never loops.
  function behind(asked) {
    var p = panel();
    if (!p || p.getAttribute("data-state") !== "behind" || behindFor === asked) {
      return;
    }
    behindFor = asked;
    if (window.goferSwap) {
      window.goferSwap();
    }
  }
  function fetchPanel(url) {
    return fetch(url, { credentials: "same-origin", headers: { "X-Gofer-Swap": "1" } }).then(function (r) {
      if (r.status === 401 || r.status === 409) {
        // Signed out, or the page is another account's now: start over.
        window.location.reload();
        return null;
      }
      if (r.status === 404) {
        return GONE; // deleted, or work sessions are off: no later read brings it back
      }
      return r.ok ? r.text() : null;
    });
  }
  // goneNow ends the box's reads for good. Its conversation (a session's page) or the
  // feature itself (the radar: work sessions were turned off) is gone, so the box is
  // replaced by a note saying so, with no Send to post into nothing, and any text the
  // user wrote stays, to copy.
  function goneNow() {
    gone = true;
    clearTimeout(pollTimer);
    clearTimeout(retryTimer);
    clearTimeout(typingTimer);
    var mode = radarMode() ? "radar" : "page";
    var t = composer();
    var carry = (t && t.value) || unsentText();
    box.textContent = "";
    var section = document.createElement("section");
    section.className = "zz-session";
    section.setAttribute("data-session-panel", "");
    section.setAttribute("data-mode", mode);
    section.setAttribute("data-state", "gone");
    var note = document.createElement("p");
    note.className = "zz-meta";
    note.setAttribute("role", "status");
    if (mode === "radar") {
      note.textContent = "Work sessions are not available now, so there is nothing to send to. Reload the page later.";
    } else {
      note.appendChild(document.createTextNode("This work session was deleted, here or in another tab, so no reply will show here. "));
      var back = document.createElement("a");
      back.href = "/sessions";
      back.textContent = "Back to Work Sessions";
      note.appendChild(back);
    }
    section.appendChild(note);
    box.appendChild(section);
    place(carry, false, mode === "radar" ?
      "Not sent: work sessions are not available now. Your message is kept here to copy." :
      "Not sent: this work session was deleted. Your message is kept here to copy.");
  }
  // retryLater reads the box again after a failed read, whether or not a reply is
  // pending: the box on screen may be about other rows or another search than the
  // page shows (a read for a new search failed), and nothing else would ask again.
  // again is the read that failed: read, or carryRead for a Send's read, which keeps
  // the text typed. The wait doubles from 2s to at most 30s, and the reply poll
  // (schedule) waits meanwhile, so only this timer reads; a read that succeeds resets
  // it and resumes the poll.
  function retryLater(again) {
    clearTimeout(pollTimer);
    clearTimeout(retryTimer);
    retryTimer = setTimeout(again, Math.min(30000, 2000 * Math.pow(2, failures)));
    failures++;
  }
  function read() {
    var url = readURL();
    if (!url || reading || gone) {
      return;
    }
    if (typing()) {
      // The user is writing: keep the box, and try again shortly. A retry the
      // backoff holds (a Send's read, which carries the text) stays scheduled.
      clearTimeout(typingTimer);
      typingTimer = setTimeout(read, 2000);
      return;
    }
    var asked = radarMode() ? wanted() : null;
    var mine = ++seq;
    reading = true;
    clearTimeout(retryTimer); // this read takes over from any retry
    fetchPanel(url)
      .then(function (html) {
        if (mine !== seq) {
          return; // a later read (a send's) took over
        }
        reading = false;
        if (html === GONE) {
          goneNow();
          return;
        }
        if (html === null) {
          retryLater(read);
          return;
        }
        failures = 0;
        if (typing()) {
          if (radarMode() && wanted() !== askedFor) {
            clearTimeout(typingTimer);
            typingTimer = setTimeout(read, 2000); // the answer was set aside for the text typed meanwhile
          }
          schedule();
          return;
        }
        replace(html, false);
        if (asked !== null) {
          askedFor = asked;
          behind(asked);
        }
        schedule();
        if (radarMode() && wanted() !== askedFor) {
          read(); // the page moved on while this read was out
        }
      })
      .catch(function () {
        if (mine === seq) {
          reading = false;
          retryLater(read);
        }
      });
  }
  // carryRead reads the box for what the page shows, as Send does before it lets a
  // message go when the box was read for something else: unlike read it does not wait
  // for the composer to be empty, since the text typed is carried into the new box
  // (replace), as it is when the answer lands. A failed one is tried again the same
  // way, text and all. focus (Send's own read) puts the caret in the new composer; a
  // retry or a follow-up read, which the user did not just ask for, leaves focus where
  // it is.
  function carryRead(focus) {
    if (gone) {
      return;
    }
    var asked = wanted();
    var mine = ++seq;
    reading = true;
    clearTimeout(retryTimer); // this read takes over from any retry
    fetchPanel(readURL())
      .then(function (html) {
        if (mine !== seq) {
          return; // superseded by a later read
        }
        reading = false;
        if (html === GONE) {
          goneNow();
          return;
        }
        if (html === null) {
          retryLater(carryRead);
          return;
        }
        failures = 0;
        replace(html, focus === true);
        askedFor = asked;
        behind(asked);
        schedule();
        if (radarMode() && wanted() !== askedFor) {
          carryRead(false); // the page moved on while this read was out (a search no read could start meanwhile)
        }
      })
      .catch(function () {
        if (mine === seq) {
          reading = false; // the old box and its text stay as they were
          retryLater(carryRead);
        }
      });
  }
  function searchChanged() {
    clearTimeout(searchTimer);
    searchTimer = setTimeout(function () {
      if (radarMode() && wanted() !== askedFor) {
        read();
      }
    }, 300);
  }
  // putShown names the rows the page shows on the form about to be sent.
  function putShown(form) {
    var span = form.querySelector("[data-session-shown]");
    if (!span) {
      return;
    }
    span.textContent = "";
    var tokens = shownTokens(searchQuery());
    if (tokens.length === 0) {
      tokens = [""];
    }
    tokens.forEach(function (t) {
      var i = document.createElement("input");
      i.type = "hidden";
      i.name = "shown";
      i.value = t;
      span.appendChild(i);
    });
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
    // After search.js has handled the swap (it binds first), read for what it shows.
    document.addEventListener("gofer:swapped", function () { setTimeout(read, 0); });
    box.addEventListener("submit", function (e) {
      var form = e.target;
      if (!radarMode() || !form.matches("[data-session-form]")) {
        return;
      }
      if (wanted() === askedFor) {
        putShown(form);
        return;
      }
      // The box was read for other filters, another search or other rows than the
      // page shows: read it for what it shows first. What was typed stays in the
      // composer, still editable, and is carried into the new box as it is when the
      // answer lands (replace), never as it was when it was asked for.
      e.preventDefault();
      carryRead(true);
    });
    // The server rendered the box for the radar's rows with no search. After
    // search.js has put back the search kept for the tab (its DOMContentLoaded
    // handler runs before this one), the box may be about another search.
    if (radarMode()) {
      askedFor = params("").toString();
    }
    setTimeout(function () {
      if (radarMode() && wanted() !== askedFor) {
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
