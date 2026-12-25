// Hides grant form fields that do not apply to the selected action.
"use strict";
(() => {
  const kind = document.querySelector("[data-grant-kind]");
  if (!kind) return;
  const targetField = document.querySelector("[data-grant-target]");
  const targetLabel = document.querySelector("[data-grant-target-label]");
  const targetInput = targetField && targetField.querySelector("input");
  const pushField = document.querySelector("[data-grant-push]");

  function sync() {
    const v = kind.value;
    const isPush = v === "push";
    const isNumber = v === "comment" || v === "edit";
    if (pushField) pushField.hidden = !isPush;
    if (targetField) targetField.hidden = !isPush && !isNumber;
    if (targetLabel && targetInput) {
      if (isPush) {
        targetLabel.textContent = "Branch";
        targetInput.placeholder = "branch name";
      } else if (isNumber) {
        targetLabel.textContent = "PR or issue number";
        targetInput.placeholder = "#123";
      }
    }
  }

  kind.addEventListener("change", sync);
  sync();
})();
