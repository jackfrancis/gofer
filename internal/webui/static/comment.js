// Bulk comment box (ADR 0009). Progressive enhancement over a plain form: without
// this script the checkboxes and the textarea still post, and the server checks the
// form and posts it. With it, the box shows how many items are checked, Post refuses
// to send with none checked and says "Posting…" while gofer posts (a second click
// would only show the same results: the form's key posts once), and typing "@" suggests logins
// that can be assigned in the checked items' repositories (GET /items/mentions),
// ranked by how many of them can assign each. The count is always against every
// selected repository: one that cannot be assigned in all of them says so, since a
// /assign for it would fail in some, and repositories gofer could not check are
// shown as unknown, never as assignable. Approve PR (ADR 0012), when gofer offers
// it, shows only while the comment asks for an approval (approvalWords, mirroring
// comment.ApprovalWords, which the server checks again).
//
// On a thread page the same script drives the composer's comment mode
// (#zz-thread-comment): its mode picker (Review, the default, or Comment) decides what
// Send does. In Comment mode the model picker is hidden, the hint and @ suggestions
// (for the item's repository) show, and Approve PR shows while the comment asks for
// an approval; in Review mode the form is the plain question for the assistant and
// this script leaves its submit alone. The server reads the mode itself, so without
// this script the picker still works (the model picker just stays in view).
(function () {
  "use strict";
  var form = document.getElementById("zz-bulk-comment") || document.getElementById("zz-thread-comment");
  if (!form) {
    return;
  }
  // getAttribute, not form.id: the thread's form has a field named "id", which
  // form.id returns instead.
  var thread = form.getAttribute("id") === "zz-thread-comment";
  var modeSel = form.querySelector("[data-compose-mode]");
  var box = form.querySelector("textarea[data-mentions]");
  var count = thread ? null : document.querySelector("[data-selected-count]");
  var maxShown = 8;

  // commenting reports whether the form posts a comment now: always on the radar, and
  // in Comment mode on a thread.
  function commenting() {
    return !thread || !modeSel || modeSel.value === "comment";
  }
  function checked() {
    return Array.prototype.slice.call(document.querySelectorAll("[data-comment-item]:checked"));
  }
  function updateCount() {
    if (!count) {
      return;
    }
    // An item can be checked on more than one copy of its row (attached to the items
    // that reference it); gofer posts to it once, so the count is of items.
    var ids = {};
    var n = 0;
    checked().forEach(function (c) {
      var id = c.getAttribute("data-item-id") || c.value;
      if (!ids[id]) {
        ids[id] = true;
        n++;
      }
    });
    count.textContent = n ? "(" + n + " selected)" : "(none selected)";
  }
  document.addEventListener("change", function (e) {
    if (e.target && e.target.hasAttribute && e.target.hasAttribute("data-comment-item")) {
      updateCount();
    }
  });
  updateCount();

  var post = form.querySelector("[data-comment-post]");
  var postLabel = post ? post.textContent : "Post";
  // Approve PR and its hint are looked up when used: on a thread a background swap
  // replaces them (reload.js, data-swap-slot) while the composer is untouched, so
  // they follow the revision the page shows, or go when gofer no longer vouches for
  // one.
  function approveButton() {
    return form.querySelector("[data-comment-approve]");
  }
  var postNote = null;

  // approvalWords mirrors comment.ApprovalWords: "lgtm", "approve" or "/hold cancel"
  // in any case, and no line cancelling one (/lgtm or /approve with "cancel" anywhere
  // in its arguments, as Prow's approve plugin reads it, or /remove-lgtm,
  // /remove-approve).
  function approvalWords(body) {
    var low = body.toLowerCase();
    if (low.indexOf("lgtm") < 0 && low.indexOf("approve") < 0 && low.indexOf("/hold cancel") < 0) {
      return false;
    }
    var lines = low.split("\n");
    for (var i = 0; i < lines.length; i++) {
      var f = lines[i].trim().split(/\s+/);
      if ((f[0] === "/lgtm" || f[0] === "/approve") && f.slice(1).join(" ").indexOf("cancel") >= 0) {
        return false;
      }
      if (f[0] === "/remove-lgtm" || f[0] === "/remove-approve") {
        return false;
      }
    }
    return true;
  }
  function updateApprove() {
    var approve = approveButton();
    if (!approve) {
      return;
    }
    var show = commenting() && !!box && approvalWords(box.value);
    approve.hidden = !show;
    var hint = form.querySelector("[data-approve-hint]");
    if (hint) {
      hint.hidden = !show;
    }
  }
  if (box) {
    box.addEventListener("input", updateApprove);
  }
  document.addEventListener("gofer:swapped", updateApprove);
  // applyMode shows what the thread composer's mode uses and hides the rest.
  function applyMode() {
    if (!thread) {
      return;
    }
    var on = commenting();
    form.querySelectorAll("[data-review-only]").forEach(function (el) { el.hidden = on; });
    form.querySelectorAll("[data-comment-only]").forEach(function (el) { el.hidden = !on; });
    if (box) {
      var ph = box.getAttribute(on ? "data-comment-placeholder" : "data-review-placeholder");
      if (ph !== null) {
        box.placeholder = ph;
      }
    }
    if (postNote) {
      postNote.textContent = "";
    }
    updateApprove();
  }
  if (modeSel) {
    modeSel.addEventListener("change", function () {
      applyMode();
      if (!commenting()) {
        seq++; // drop any lookup still in flight
        close();
      }
    });
  }
  applyMode();
  function say(text) {
    if (!post) {
      return;
    }
    if (!postNote) {
      postNote = document.createElement("span");
      postNote.className = "zz-compose-note";
      postNote.setAttribute("role", "status");
      post.parentNode.insertBefore(postNote, post);
    }
    postNote.textContent = text;
  }
  form.addEventListener("submit", function (e) {
    if (!commenting()) {
      return; // a question for the assistant: the thread's own post
    }
    if (thread && box && box.value.trim() === "") {
      e.preventDefault();
      say("Write a comment first.");
      return;
    }
    if (!thread && !checked().length) {
      e.preventDefault();
      say("Check at least one item to comment on.");
      return;
    }
    var approve = approveButton();
    var approving = !!approve && e.submitter === approve;
    if (approving && !approvalWords(box ? box.value : "")) {
      e.preventDefault();
      updateApprove();
      return;
    }
    say("");
    // Disabled only after this event: a disabled submitter would drop its
    // action=approve from the form.
    window.setTimeout(function () {
      if (post) {
        post.disabled = true;
      }
      if (approve) {
        approve.disabled = true;
      }
      var busy = approving ? approve : post;
      if (busy) {
        busy.textContent = approving ? "Posting and approving…" : "Posting…";
      }
    }, 0);
  });
  // A page restored from the back/forward cache keeps the disabled buttons.
  window.addEventListener("pageshow", function (e) {
    if (!e.persisted) {
      return;
    }
    if (post) {
      post.disabled = false;
      post.textContent = postLabel;
    }
    var approve = approveButton();
    if (approve) {
      approve.disabled = false;
      approve.textContent = "Approve PR";
    }
    applyMode();
    updateApprove();
  });

  if (!box || !window.fetch) {
    close = function () {};
    return;
  }

  // --- @ suggestions -------------------------------------------------------------
  var list = document.createElement("ul");
  list.className = "zz-mentions";
  list.id = "zz-mentions";
  list.setAttribute("role", "listbox");
  list.hidden = true;
  box.parentNode.appendChild(list);
  box.setAttribute("aria-autocomplete", "list");
  box.setAttribute("aria-controls", list.id);
  box.setAttribute("aria-expanded", "false");

  var cache = {};     // repo-set key -> Promise of the server's answer
  var shown = [];     // the suggestions in the list
  var active = -1;    // the highlighted one
  var token = null;   // {start, end, prefix} of the @word at the caret
  var seq = 0;        // drops answers to stale lookups

  function repos() {
    if (thread) {
      var r = form.getAttribute("data-repo");
      return r ? [r] : [];
    }
    var seen = {};
    var out = [];
    checked().forEach(function (c) {
      var r = c.getAttribute("data-repo");
      if (r && !seen[r.toLowerCase()]) {
        seen[r.toLowerCase()] = true;
        out.push(r);
      }
    });
    return out.sort();
  }
  function lookup(rs) {
    var key = rs.join(",");
    if (!cache[key]) {
      var q = rs.map(function (r) { return "repo=" + encodeURIComponent(r); }).join("&");
      cache[key] = fetch("/items/mentions?" + q, { credentials: "same-origin" })
        .then(function (r) {
          if (!r.ok) {
            throw new Error("status " + r.status);
          }
          return r.json();
        })
        .catch(function (err) {
          delete cache[key]; // try again next time
          throw err;
        });
    }
    return cache[key];
  }
  // The @word ending at the caret: "@" at the start or after whitespace or "(",
  // then GitHub login characters.
  function currentToken() {
    if (box.selectionStart !== box.selectionEnd) {
      return null;
    }
    var end = box.selectionStart;
    var before = box.value.slice(0, end);
    var m = /(^|[\s(])@([A-Za-z0-9-]{0,39})$/.exec(before);
    if (!m) {
      return null;
    }
    return { start: end - m[2].length - 1, end: end, prefix: m[2].toLowerCase() };
  }
  function close() {
    list.hidden = true;
    list.textContent = "";
    shown = [];
    active = -1;
    box.setAttribute("aria-expanded", "false");
    box.removeAttribute("aria-activedescendant");
  }
  function note(text) {
    list.textContent = "";
    var li = document.createElement("li");
    li.className = "zz-mention-empty";
    li.textContent = text;
    list.appendChild(li);
    list.hidden = false;
    box.setAttribute("aria-expanded", "true");
  }
  function highlight(i) {
    var items = list.querySelectorAll("[role=option]");
    for (var k = 0; k < items.length; k++) {
      items[k].setAttribute("aria-selected", k === i ? "true" : "false");
    }
    active = i;
    if (items[i]) {
      box.setAttribute("aria-activedescendant", items[i].id);
      items[i].scrollIntoView({ block: "nearest" });
    }
  }
  function render(answer, total) {
    list.textContent = "";
    var unchecked = total - (answer.checked || 0);
    if (!shown.length) {
      note((token.prefix ? "No assignable user starts with “" + token.prefix + "”" : "No assignable users found") +
        (unchecked > 0 ? " (" + unchecked + " of " + total + " repositories not checked)" : ""));
      return;
    }
    shown.forEach(function (u, i) {
      var li = document.createElement("li");
      li.id = "zz-mention-" + i;
      li.setAttribute("role", "option");
      var name = document.createElement("span");
      name.textContent = "@" + u.login;
      li.appendChild(name);
      if (u.repos < total) {
        var n = document.createElement("span");
        n.className = "zz-mention-note";
        n.textContent = "assignable in " + u.repos + " of " + total +
          (u.unknown ? "; " + u.unknown + " not checked" : "");
        li.appendChild(n);
      }
      li.addEventListener("mousedown", function (e) {
        e.preventDefault(); // keep focus (and the caret) in the box
        choose(i);
      });
      list.appendChild(li);
    });
    list.hidden = false;
    box.setAttribute("aria-expanded", "true");
    highlight(0);
  }
  function suggest() {
    if (!commenting()) {
      close();
      return;
    }
    token = currentToken();
    if (!token) {
      close();
      return;
    }
    var rs = repos();
    if (!rs.length) {
      note("Check an item to see who can be assigned in its repository");
      return;
    }
    var mine = ++seq;
    var t = token;
    lookup(rs).then(function (answer) {
      // A lookup that ends after the thread composer left Comment mode is dropped:
      // its list would open over the review box and take its Enter or Tab.
      if (mine !== seq || !commenting()) {
        return;
      }
      var users = answer.users || [];
      var starts = [];
      var contains = [];
      users.forEach(function (u) {
        var l = u.login.toLowerCase();
        if (l.indexOf(t.prefix) === 0) {
          starts.push(u);
        } else if (t.prefix && l.indexOf(t.prefix) > 0) {
          contains.push(u);
        }
      });
      shown = starts.concat(contains).slice(0, maxShown);
      render(answer, answer.selected || rs.length);
    }, function () {
      if (mine === seq && commenting()) {
        note("Suggestions are unavailable right now");
      }
    });
  }
  function choose(i) {
    var u = shown[i];
    if (!u || !token) {
      return;
    }
    var v = box.value;
    var insert = "@" + u.login + " ";
    box.value = v.slice(0, token.start) + insert + v.slice(token.end);
    var caret = token.start + insert.length;
    box.setSelectionRange(caret, caret);
    close();
    box.focus();
  }

  box.addEventListener("input", suggest);
  box.addEventListener("click", suggest);
  box.addEventListener("blur", function () { setTimeout(close, 100); });
  box.addEventListener("keydown", function (e) {
    if (list.hidden || !shown.length) {
      if (e.key === "Escape" && !list.hidden) {
        close();
      }
      return;
    }
    switch (e.key) {
      case "ArrowDown":
        e.preventDefault();
        highlight((active + 1) % shown.length);
        break;
      case "ArrowUp":
        e.preventDefault();
        highlight((active - 1 + shown.length) % shown.length);
        break;
      case "Enter":
      case "Tab":
        if (active >= 0) {
          e.preventDefault();
          choose(active);
        }
        break;
      case "Escape":
        e.preventDefault();
        close();
        break;
    }
  });
  // A changed selection changes whom to suggest.
  document.addEventListener("change", function (e) {
    if (e.target && e.target.hasAttribute && e.target.hasAttribute("data-comment-item") && !list.hidden) {
      suggest();
    }
  });
})();
