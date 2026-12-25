// Shows and hides grant builder scope fields based on the checked permissions.
"use strict";
(() => {
  const numbered = new Set(["pr-edit", "pr-draft", "pr-merge", "issue-edit", "comment"]);
  for (const root of document.querySelectorAll("[data-grant-builder]")) {
    const boxes = [...root.querySelectorAll('input[type="checkbox"][data-action]')];
    if (boxes.length === 0) continue;
    const pushSub = root.querySelector("[data-grant-push]");
    const numSub = root.querySelector("[data-grant-numbered]");
    const prEditSub = root.querySelector("[data-grant-pr-edit]");
    const submit = root.querySelector("[data-grant-submit]");

    function sync() {
      let any = false;
      let hasPush = false;
      let hasNumbered = false;
      let hasPREdit = false;
      for (const b of boxes) {
        if (!b.checked) continue;
        any = true;
        const a = b.dataset.action;
        if (a === "push") hasPush = true;
        if (numbered.has(a)) hasNumbered = true;
        if (a === "pr-edit") hasPREdit = true;
      }
      if (pushSub) pushSub.hidden = !hasPush;
      if (numSub) numSub.hidden = !hasNumbered;
      if (prEditSub) prEditSub.hidden = !hasPREdit;
      if (submit) {
        submit.dataset.noActions = any ? "" : "1";
        submit.disabled = !any || submit.dataset.editBlocked === "1";
      }
    }

    for (const b of boxes) b.addEventListener("change", sync);
    sync();
  }
})();
