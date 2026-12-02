// Filter checklists (projects, labels, authors): reveals each menu's "Select all" and keeps it in
// step with that menu's own boxes. Checking "Select all" checks every option in its
// menu, clearing it clears them; checking or clearing an option sets "Select all" to
// whether every option in the menu is now checked. Without this script "Select all"
// stays hidden and disabled, and the option boxes alone decide the selection (all
// checked = everything).
(function () {
  "use strict";
  document.addEventListener("DOMContentLoaded", function () {
    Array.prototype.forEach.call(document.querySelectorAll("[data-filter-all]"), function (all) {
      var form = all.closest("form");
      if (!form) {
        return;
      }
      var boxes = Array.prototype.slice.call(form.querySelectorAll("[data-filter-project], [data-filter-label], [data-filter-author]"));
      var allChecked = function () {
        return boxes.length > 0 && boxes.every(function (x) { return x.checked; });
      };
      // Start from the boxes as rendered (or as the browser restored them), not from
      // whether a filter is saved: a deselected option that left the radar leaves
      // every remaining one checked.
      all.checked = allChecked();
      all.disabled = false;
      all.closest("label").hidden = false;
      all.addEventListener("change", function () {
        boxes.forEach(function (b) { b.checked = all.checked; });
      });
      boxes.forEach(function (b) {
        b.addEventListener("change", function () {
          all.checked = allChecked();
        });
      });
    });
  });
})();
