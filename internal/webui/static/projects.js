// Filter checklists (projects, labels, authors): reveals each menu's "Select all" and keeps it in
// step with that menu's own boxes. Checking "Select all" checks every option in its
// menu, clearing it clears them; checking or clearing an option sets "Select all" to
// whether every option in the menu is now checked. Without this script "Select all"
// stays hidden and disabled, and the option boxes alone decide the selection (all
// checked = everything). A background swap of the radar (reload.js) replaces a closed
// menu with the new render's; "gofer:swapped" reveals its "Select all" too.
(function () {
  "use strict";
  var OPTIONS = "[data-filter-project], [data-filter-label], [data-filter-author]";

  function allChecked(form) {
    var boxes = form.querySelectorAll(OPTIONS);
    for (var i = 0; i < boxes.length; i++) {
      if (!boxes[i].checked) {
        return false;
      }
    }
    return boxes.length > 0;
  }
  // init reveals every "Select all" not yet revealed. It starts from the boxes as
  // rendered (or as the browser restored them), not from whether a filter is saved: a
  // deselected option that left the radar leaves every remaining one checked.
  function init() {
    Array.prototype.forEach.call(document.querySelectorAll("[data-filter-all]"), function (all) {
      var form = all.closest("form");
      if (!form || all.hasAttribute("data-filter-ready")) {
        return;
      }
      all.setAttribute("data-filter-ready", "");
      all.checked = allChecked(form);
      all.disabled = false;
      all.closest("label").hidden = false;
    });
  }
  document.addEventListener("change", function (e) {
    var t = e.target;
    var form = t && t.closest && t.closest("form");
    if (!form) {
      return;
    }
    if (t.matches("[data-filter-all]")) {
      Array.prototype.forEach.call(form.querySelectorAll(OPTIONS), function (b) { b.checked = t.checked; });
    } else if (t.matches(OPTIONS)) {
      var all = form.querySelector("[data-filter-all]");
      if (all) {
        all.checked = allChecked(form);
      }
    }
  });
  document.addEventListener("DOMContentLoaded", init);
  document.addEventListener("gofer:swapped", init);
})();
