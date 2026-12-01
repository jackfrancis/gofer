// The one test of unsaved input that the page's pollers share (reload.js for a
// refresh, thread.js for a pending reply): whether the user changed a control without
// submitting it, so a reload would put it back as rendered. That is typed text, a
// checkbox or radio (such as a draft review's Approval, unchecked), or a choice in a
// select (such as the thread's model picker). It is loaded before either poller, which
// calls window.goferUnsaved() before every reload.
(function () {
  "use strict";
  window.goferUnsaved = function () {
    var i, j;
    var texts = document.querySelectorAll("textarea, input[type=text], input:not([type])");
    for (i = 0; i < texts.length; i++) {
      if (texts[i].value !== texts[i].defaultValue) {
        return true;
      }
    }
    var ticks = document.querySelectorAll("input[type=checkbox], input[type=radio]");
    for (i = 0; i < ticks.length; i++) {
      if (ticks[i].checked !== ticks[i].defaultChecked) {
        return true;
      }
    }
    var picks = document.querySelectorAll("select");
    for (i = 0; i < picks.length; i++) {
      var rendered = 0; // a select with no option marked selected shows its first
      for (j = 0; j < picks[i].options.length; j++) {
        if (picks[i].options[j].defaultSelected) {
          rendered = j;
        }
      }
      if (picks[i].options.length && picks[i].selectedIndex !== rendered) {
        return true;
      }
    }
    return false;
  };
})();
