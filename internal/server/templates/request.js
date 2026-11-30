// Tracks the owner's edits on a pending request page: marks each edited field,
// shows its diff against what the agent submitted, and offers revert. When
// the gate cannot apply edits (pushed commits), the approve buttons are
// disabled while anything is edited; the server refuses such approvals too.
"use strict";
(() => {
  const form = document.getElementById("decide-form");
  const inputs = [...document.querySelectorAll("[data-edit-input]")];
  if (!form || inputs.length === 0) return;
  const blockApprove = form.dataset.blockApprove === "true";
  const bar = document.querySelector("[data-edits-bar]");
  const count = bar && bar.querySelector("[data-edits-count]");
  const approveButtons = [...document.querySelectorAll("[data-approve]")];
  const denyButton = document.querySelector("[data-deny]");

  // Mirrors the server's comparison: CRLF is LF, and trailing blank lines of
  // commit messages do not count.
  const normalize = (el, v) => {
    v = v.replace(/\r\n/g, "\n");
    return "trim" in el.dataset ? v.replace(/[ \t\n]+$/, "") : v;
  };
  const edited = (el) => normalize(el, el.value) !== normalize(el, el.defaultValue);

  // Line diff with up to `context` unchanged lines around each change.
  function lineDiff(a, b, context) {
    const al = a.split("\n"), bl = b.split("\n");
    const n = al.length, m = bl.length;
    let ops = [];
    if (n * m > 1000000) {
      ops = al.map((l) => ["-", l]).concat(bl.map((l) => ["+", l]));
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
    let n = 0;
    for (const el of inputs) {
      const field = el.closest("[data-edit]");
      const on = edited(el);
      field.classList.toggle("is-edited", on);
      field.querySelector(".edit-badge").hidden = !on;
      field.querySelector(".edit-revert").hidden = !on;
      const pre = field.querySelector(".edit-diff");
      pre.hidden = !on;
      if (on) {
        n++;
        renderDiff(pre, normalize(el, el.defaultValue), normalize(el, el.value));
      }
      // Marks the collapsed section that holds the field.
      const holder = field.closest("details");
      if (holder) holder.classList.toggle("has-edits", [...holder.querySelectorAll("[data-edit-input]")].some(edited));
    }
    if (bar) {
      bar.hidden = n === 0;
      count.textContent = n === 1 ? "1 field edited." : `${n} fields edited.`;
    }
    if (blockApprove) for (const b of approveButtons) b.disabled = n > 0;
    if (denyButton) denyButton.textContent = n > 0 ? "Deny and request changes" : "Deny";
  }

  for (const el of inputs) {
    el.addEventListener("input", update);
    el.closest("[data-edit]").querySelector(".edit-revert").addEventListener("click", () => {
      el.value = el.defaultValue;
      update();
    });
  }
  if (bar) {
    bar.querySelector("[data-clear-edits]").addEventListener("click", () => {
      for (const el of inputs) el.value = el.defaultValue;
      update();
    });
  }
  // Browsers may restore edited values on reload; show those fields.
  update();
  for (const el of inputs) {
    if (edited(el)) for (let d = el.closest("details"); d; d = d.parentElement.closest("details")) d.open = true;
  }
})();
