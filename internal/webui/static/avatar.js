// GitHub avatars: the signed-in user's in the header, each work item's author, and
// each author in the radar's author filter. The page ships only their URLs
// (data-avatar on the user's name and on each author's login) and this script adds the images once the page has finished loading.
// An <img> in the markup would hold up the load event until the avatar arrived, and
// a meta refresh (the processing and pending-reply views poll with one) waits for
// that event, so a slow avatar host would delay the page noticing finished work.
// A background swap of the radar (reload.js, "gofer:swapped") brings new rows: they
// get theirs then, and a name that already shows its avatar is left alone.
// Without this script the page shows the names alone (a member's with its empty helm).
(function () {
  "use strict";

  function addTo(el) {
    // A Kubernetes org member's name starts with a helm (the "helm" template): the
    // avatar goes inside it, framed by the wheel.
    var host = el;
    var first = el.firstElementChild;
    if (first && first.classList.contains("zz-helm")) {
      host = first;
      first = host.firstElementChild;
    }
    if (first && first.classList.contains("zz-avatar")) {
      return; // kept by a swap with its avatar
    }
    var img = document.createElement("img");
    img.className = "zz-avatar";
    img.alt = "";
    img.width = 24;
    img.height = 24;
    img.referrerPolicy = "no-referrer";
    img.decoding = "async";
    img.loading = "lazy";
    // A failed load leaves the name alone, not a broken-image glyph.
    img.addEventListener("error", function () {
      img.remove();
    });
    img.src = el.getAttribute("data-avatar");
    host.insertBefore(img, host.firstChild);
  }

  function add() {
    var els = document.querySelectorAll(".zz-user[data-avatar], .zz-author[data-avatar], .zz-filter-author[data-avatar]");
    for (var i = 0; i < els.length; i++) {
      addTo(els[i]);
    }
  }

  if (document.readyState === "complete") {
    add();
  } else {
    window.addEventListener("load", add);
  }
  document.addEventListener("gofer:swapped", function () {
    if (document.readyState === "complete") {
      add();
    }
  });
})();
