// Tracks the owner's edits on a pending request page: marks each edited field,
// shows its diff against what the agent submitted, and offers revert. Edits
// the gate cannot apply (pushed commit messages and files) disable the
// approve buttons; the server refuses such approvals too.
"use strict";
(() => {
  const form = document.getElementById("decide-form");
  const inputs = [...document.querySelectorAll("[data-edit-input]")];
  if (!form || inputs.length === 0) return;
  const bar = document.querySelector("[data-edits-bar]");
  const count = bar && bar.querySelector("[data-edits-count]");
  const approveButtons = [...document.querySelectorAll("[data-approve]")];
  const denyButton = document.querySelector("[data-deny]");
  const blockNote = document.querySelector("[data-block-note]");

  // Mirrors the server's comparison: CRLF and lone CR are LF, and trailing blank lines of
  // commit messages do not count.
  const normalize = (el, v) => {
    v = v.replace(/\r\n?/g, "\n");
    // Single-line inputs drop line breaks from their value.
    if (el.tagName === "INPUT") v = v.replace(/\n/g, "");
    return "trim" in el.dataset ? v.replace(/[ \t\n]+$/, "") : v;
  };
  const isBox = (el) => el.type === "checkbox";
  const edited = (el) => isBox(el) ? el.checked !== el.defaultChecked : normalize(el, el.value) !== normalize(el, el.defaultValue);
  const revert = (el) => { if (isBox(el)) el.checked = el.defaultChecked; else el.value = el.defaultValue; };

  // Line numbers of file editors, counted as the server counts them.
  const lineNumbers = (v) => {
    let n = v.split("\n").length;
    if (v.endsWith("\n")) n--;
    return Array.from({ length: Math.max(n, 1) }, (_, i) => i + 1).join("\n") + "\n";
  };
  for (const g of document.querySelectorAll("[data-gutter]")) {
    const ta = g.parentElement.querySelector("textarea");
    const sync = () => { g.scrollTop = ta.scrollTop; };
    ta.addEventListener("input", () => { g.textContent = lineNumbers(ta.value); sync(); });
    ta.addEventListener("scroll", sync);
  }

  // Line diff with up to `context` unchanged lines around each change.
  function lineDiff(a, b, context) {
    const A = a.split("\n"), B = b.split("\n");
    // Unchanged leading and trailing lines are matched directly, so a small
    // edit of a long file stays cheap.
    let pre = 0;
    while (pre < A.length && pre < B.length && A[pre] === B[pre]) pre++;
    let suf = 0;
    while (suf < A.length - pre && suf < B.length - pre && A[A.length - 1 - suf] === B[B.length - 1 - suf]) suf++;
    const al = A.slice(pre, A.length - suf), bl = B.slice(pre, B.length - suf);
    const n = al.length, m = bl.length;
    let ops = A.slice(0, pre).map((l) => [" ", l]);
    const tail = A.slice(A.length - suf).map((l) => [" ", l]);
    if (n * m > 1000000) {
      ops = ops.concat(al.map((l) => ["-", l]), bl.map((l) => ["+", l]));
    } else {
      const lcs = Array.from({ length: n + 1 }, () => new Int32Array(m + 1));
      for (let i = n - 1; i >= 0; i--)
        for (let j = m - 1; j >= 0; j--)
          lcs[i][j] = al[i] === bl[j] ? lcs[i + 1][j + 1] + 1 : Math.max(lcs[i + 1][j], lcs[i][j + 1]);
      let i = 0, j = 0;
      while (i < n || j < m) {
        if (i < n && j < m && al[i] === bl[j]) { ops.push([" ", al[i]]); i++; j++; }
        else if (i < n && (j === m || lcs[i + 1][j] >= lcs[i][j + 1])) { ops.push(["-", al[i]]); i++; }
        else { ops.push(["+", bl[j]]); j++; }
      }
    }
    ops = ops.concat(tail);
    const keep = ops.map(() => false);
    ops.forEach(([op], k) => {
      if (op === " ") return;
      for (let c = Math.max(0, k - context); c <= Math.min(ops.length - 1, k + context); c++) keep[c] = true;
    });
    const out = [];
    let skipped = false;
    ops.forEach((o, k) => {
      if (keep[k]) { out.push(o); skipped = false; }
      else if (!skipped) { out.push(["…", ""]); skipped = true; }
    });
    return out;
  }

  function renderDiff(pre, a, b) {
    pre.replaceChildren();
    for (const [op, text] of lineDiff(a, b, 2)) {
      const span = document.createElement("span");
      span.className = op === "+" ? "add" : op === "-" ? "del" : op === "…" ? "meta" : "";
      span.textContent = op === "…" ? "…" : op + text;
      pre.append(span);
    }
  }

  function update() {
    let n = 0, blocking = 0;
    for (const el of inputs) {
      const field = el.closest("[data-edit]");
      const on = edited(el);
      field.classList.toggle("is-edited", on);
      field.querySelector(".edit-badge").hidden = !on;
      field.querySelector(".edit-revert").hidden = !on;
      const pre = field.querySelector(".edit-diff");
      pre.hidden = !on || isBox(el);
      if (on) {
        n++;
        if ("blocksApprove" in el.dataset) blocking++;
        if (!isBox(el)) renderDiff(pre, normalize(el, el.defaultValue), normalize(el, el.value));
      }
      // Marks the collapsible sections that hold the field.
      for (let d = field.closest("details"); d; d = d.parentElement.closest("details")) {
        d.classList.toggle("has-edits", [...d.querySelectorAll("[data-edit-input]")].some(edited));
      }
    }
    if (bar) {
      bar.hidden = n === 0;
      count.textContent = n === 1 ? "1 field edited." : `${n} fields edited.`;
    }
    for (const b of approveButtons) b.disabled = blocking > 0;
    if (blockNote) blockNote.hidden = blocking === 0;
    if (denyButton) denyButton.textContent = n > 0 ? "Deny and request changes" : "Deny";
  }

  for (const el of inputs) {
    el.addEventListener(isBox(el) ? "change" : "input", update);
    el.closest("[data-edit]").querySelector(".edit-revert").addEventListener("click", () => {
      revert(el);
      el.dispatchEvent(new Event("input"));
      update();
    });
  }
  if (bar) {
    bar.querySelector("[data-clear-edits]").addEventListener("click", () => {
      for (const el of inputs) {
        revert(el);
        el.dispatchEvent(new Event("input"));
      }
      update();
    });
  }
  // Unedited fields are left out of the decision; the server treats a missing
  // field as unchanged, and file contents would make the request large.
  form.addEventListener("formdata", (e) => {
    for (const el of inputs) if (!edited(el)) e.formData.delete(el.name);
  });
  // Restored values on reload need their line numbers.
  for (const g of document.querySelectorAll("[data-gutter]")) g.parentElement.querySelector("textarea").dispatchEvent(new Event("input"));

  // Browsers may restore edited values on reload; show those fields.
  update();
  for (const el of inputs) {
    if (edited(el)) for (let d = el.closest("details"); d; d = d.parentElement.closest("details")) d.open = true;
  }
})();
