"use strict";

const $ = (id) => document.getElementById(id);
const appName = document.title; // set in main.go

const token = location.hash.slice(1) || sessionStorage.getItem("token") || "";
sessionStorage.setItem("token", token);
if (location.hash) history.replaceState(null, "", "/");

let state = { branches: [] };
let ticked = new Set();
let edits = []; // { path, number, text, find, replace, remove } for each picked line
let plan = null;
let busy = false;

function el(tag, props = {}, ...children) {
  const node = Object.assign(document.createElement(tag), props);
  node.append(...children);
  return node;
}

const plural = (n, word) => `${n} ${word}${n === 1 ? "" : word.endsWith("ch") ? "es" : "s"}`;

class ApiError extends Error {}

async function api(name, body = {}) {
  let answer;
  try {
    const response = await fetch(`/api/${name}`, {
      method: "POST",
      headers: { "X-Branchwide-Token": token },
      body: JSON.stringify(body),
    });
    if (response.status === 403) {
      throw new ApiError(`This page is from an earlier run. Use the page that opened when ${appName} last started.`);
    }
    if (!response.ok) throw new ApiError(await response.text());
    answer = await response.json();
  } catch (e) {
    if (e instanceof ApiError) throw e;
    throw new ApiError(`Lost contact with ${appName}. Is it still running?`);
  }
  if (answer.error) {
    const error = new ApiError(answer.error[0].toUpperCase() + answer.error.slice(1));
    error.authKind = answer.authKind;
    error.authHost = answer.authHost;
    throw error;
  }
  return answer.data;
}

function notify(message, good = false) {
  $("notice").classList.toggle("good", good);
  $("notice").textContent = message || "";
  $("notice").hidden = !message;
}

// Runs one action at a time, showing progress on the button that started it.
async function act(button, label, work) {
  if (busy) return;
  busy = true;
  notify("");
  const original = button.textContent;
  button.textContent = label;
  button.disabled = true;
  try {
    await work();
  } catch (e) {
    if (e.authKind) openCredentials(e.message, e.authKind, e.authHost);
    else if (e.message.includes("under Credentials")) openCredentials(e.message);
    else notify(e.message);
  } finally {
    busy = false;
    button.disabled = false;
    if (button.textContent === label) button.textContent = original;
  }
}

//-- Repository and branches --\\

$("open-form").addEventListener("submit", (event) => {
  event.preventDefault();
  openRepository();
});

async function openRepository() {
  $("open").hidden = false; // it shows the progress
  await act($("open"), "Loading…", async () => {
    const before = state.url;
    applyState(await api("open", { url: $("url").value }));
    const same = state.url === before;
    if (!same) {
      ticked = new Set();
      edits = [];
      drawEdits();
      $("path").value = "";
      $("viewer").hidden = true;
      $("results-section").hidden = true;
    }
    clearPlan();
    if (!same) $("reference").replaceChildren();
    drawBranches();
    await syncReference(true);
  });
  drawOpen();
}

function applyState(next) {
  state = next;
  state.branches ||= [];
  const names = new Set(state.branches.map((b) => b.name));
  ticked = new Set([...ticked].filter((n) => names.has(n)));
  $("workspace").hidden = !state.url;
  $("empty").hidden = !!state.url;
  drawOpen();
  drawBranches();
  drawSquashable();
  drawCredentials();
}

// Open is only of use for an address that isn't open already.
function drawOpen() {
  $("open").hidden = !!state.url && $("url").value.trim() === state.url;
  $("reload").disabled = !state.url;
}
$("url").addEventListener("input", drawOpen);

function drawBranches() {
  const filter = $("branch-filter").value.trim().toLowerCase();
  $("branches").replaceChildren(...state.branches
    .filter((b) => b.name.toLowerCase().includes(filter))
    .map((b) => {
      const box = el("input", { type: "checkbox", checked: ticked.has(b.name) });
      box.addEventListener("change", () => {
        box.checked ? ticked.add(b.name) : ticked.delete(b.name);
        branchesChanged();
      });
      return el("li", {}, el("label", { title: `${b.subject}\n${b.age}` }, box, el("b", { textContent: b.name }),
        el("small", { textContent: b.subject })));
    }));
  $("picked").textContent = `${ticked.size} of ${state.branches.length} ticked`;
}

function branchesChanged() {
  $("picked").textContent = `${ticked.size} of ${state.branches.length} ticked`;
  clearPlan();
  syncReference();
}

function tickShown(on) {
  const filter = $("branch-filter").value.trim().toLowerCase();
  for (const b of state.branches) {
    if (b.name.toLowerCase().includes(filter)) on ? ticked.add(b.name) : ticked.delete(b.name);
  }
  drawBranches();
  clearPlan();
  syncReference();
}
$("all").addEventListener("click", () => tickShown(true));
$("clear").addEventListener("click", () => tickShown(false));
$("branch-filter").addEventListener("input", drawBranches);

//-- Choosing the line --\\

// Reads a version from the last part of a branch name: 1.0, v3.4,
// release/3.0, release-12, 3.0-rc1. Anything looser would take the number in
// something like fix/issue-123 for a version.
function versionOf(name) {
  const m = /^(?:(?:release|rel|version|stable)[-_])?v?(\d+(?:\.\d+)*)(?:([-_+]?)([a-z].*))?$/i.exec(name.split("/").pop());
  if (!m || (m[3] && !m[2] && !/^(a|b|rc|x)\d*$/i.test(m[3]))) return null;
  return { parts: m[1].split(".").map(Number), early: /^(alpha|beta|a\d|b\d|rc|pre|dev)/i.test(m[3] || "") };
}

function compareVersions(a, b) {
  for (let i = 0; i < Math.max(a.parts.length, b.parts.length); i++) {
    const difference = (a.parts[i] || 0) - (b.parts[i] || 0);
    if (difference) return difference;
  }
  return b.early - a.early;
}

// The highest version among the ticked branches or, when none has one, the
// first ticked in the list, which is in order of latest commit.
function automaticBranch() {
  const names = state.branches.map((b) => b.name).filter((n) => ticked.has(n));
  let best = null;
  for (const name of names) {
    const version = versionOf(name);
    if (version && (!best || compareVersions(version, best.version) > 0)) best = { name, version };
  }
  if (best) return best.name;
  if (names.length) return names[0];
  return state.branches.some((b) => b.name === state.defaultBranch) ? state.defaultBranch : state.branches[0]?.name || "";
}

const referenceBranch = () => $("reference").value || automaticBranch();

let shownBranch = "";

// Brings the reference branch, file list and viewer in line with the ticks.
async function syncReference(reload) {
  const chosen = $("reference").value;
  $("reference").replaceChildren(el("option", { value: "", textContent: `${automaticBranch()} (automatic)` }),
    ...state.branches.map((b) => el("option", { value: b.name, textContent: b.name })));
  $("reference").value = state.branches.some((b) => b.name === chosen) ? chosen : "";
  const branch = referenceBranch();
  if (!branch || (branch === shownBranch && !reload)) return;
  shownBranch = branch;
  await showFile(loadFiles);
}

// Says what went wrong where the file would be, as this also runs on its own
// after a tick (jumping to a message at the top could be a surprise)
async function showFile(first) {
  const branch = shownBranch;
  try {
    if (first) await first();
    if ($("path").value.trim()) await loadFile();
  } catch (e) {
    if (branch !== shownBranch) return;
    $("viewer").hidden = true;
    $("viewer-hint").textContent = e.message;
    $("viewer-hint").classList.add("error");
  }
}

async function loadFiles() {
  const branch = referenceBranch();
  const files = await api("files", { branch });
  if (branch !== referenceBranch()) return;
  $("files").replaceChildren(...(files || []).map((f) => el("option", { value: f })));
}

async function loadFile() {
  const path = $("path").value.trim();
  const branch = referenceBranch();
  const lines = await api("file", { branch, path }) || [];
  if (branch !== referenceBranch() || path !== $("path").value.trim()) return; // changed while loading
  const shown = lines.slice(0, 20000);
  const inner = el("div", {}, ...shown.map((text, i) =>
    el("div", { className: "code-line" }, el("i", { textContent: i + 1 }), el("span", { textContent: text }))));
  inner.addEventListener("mouseup", (event) => {
    const row = event.target.closest(".code-line");
    if (!row || event.button !== 0) return;
    // Clicking on highlighted text only clears it after this event.
    setTimeout(() => pickLine(path, [...inner.children].indexOf(row), row, event.detail === 2));
  });
  $("viewer").replaceChildren(inner);
  $("viewer").hidden = false;
  $("viewer-hint").classList.remove("error");
  $("viewer-hint").textContent = lines.length > shown.length
    ? "Only the first 20,000 lines are shown." : "Click each line to change, or highlight text to copy it. Double-clicking a word picks its line and fills in the old text. Picked lines are kept when you switch files.";

  viewed = path;
  markPicked();
}

let viewed = "";

function markPicked() {
  const texts = new Set(edits.filter((e) => e.path === viewed).map((e) => e.text));
  for (const row of $("viewer").querySelectorAll(".code-line")) {
    row.classList.toggle("picked", texts.has(row.lastChild.textContent));
  }
}

function pickLine(path, index, row, doubleClick) {
  const text = row.lastChild.textContent;
  if (!text.trim()) return;
  const selection = getSelection();
  const selected = selection.toString();
  const same = edits.filter((e) => e.path === path && e.number === index + 1 && e.text === text);

  const add = () => {
    const edit = { path, number: index + 1, text, find: "", replace: "", remove: false };
    edits.push(edit);
    clearPlan();
    drawEdits();
    return edit;
  };

  // Text highlighted by dragging may only be wanted for copying, so it doesn't
  // pick a line. The focus stays, as moving it would drop the highlight.
  if (selected) {
    const empty = same.find((e) => !e.find && !e.remove) || (doubleClick && !same.length && add());
    if (empty && selected.trim() && row.contains(selection.anchorNode) && text.includes(selected)) {
      empty.find = selected;
      clearPlan();
      drawEdits();
    }
    return;
  }

  focusEdit(same[0] || add());
}

function focusEdit(edit) {
  // Scrolling here would move the line from under a double-click.
  $("edits").children[edits.indexOf(edit)].querySelector(edit.remove ? "select" : edit.find ? ".replace" : ".find").focus({ preventScroll: true });
}

function drawEdits() {
  $("edits").replaceChildren(...edits.map((edit) => {
    const input = (key, label) => {
      const box = el("input", { className: `code ${key}`, value: edit[key], autocomplete: "off", spellcheck: false });
      box.addEventListener("input", () => { edit[key] = box.value; clearPlan(); });
      return el("label", {}, label, box);
    };
    const whole = el("button", { type: "button", className: "icon whole", textContent: "Whole line", title: "Whole line: fill in the line's original text" });
    whole.addEventListener("click", () => {
      // Without the indentation, which can differ between branches.
      edit.find = edit.text.trim();
      clearPlan();
      drawEdits();
      focusEdit(edit);
    });
    const oldText = el("div", { className: "with-button" }, input("find", "Old text"), whole);
    const remove = el("button", { type: "button", className: "icon unpick", textContent: "Unpick", title: "Unpick: forget this change and leave the line as it is" });
    remove.addEventListener("click", () => {
      edits.splice(edits.indexOf(edit), 1);
      clearPlan();
      drawEdits();
    });
    const another = el("button", { type: "button", className: "icon plus", textContent: "Add another", title: "Add another change on this line" });
    another.addEventListener("click", () => {
      const extra = { ...edit, find: "", replace: "" };
      edits.splice(edits.indexOf(edit) + 1, 0, extra);
      clearPlan();
      drawEdits();
      focusEdit(extra);
    });
    const action = el("select", { ariaLabel: `What to do with ${edit.path} line ${edit.number}` },
      el("option", { value: "replace", textContent: "Replace text" }), el("option", { value: "remove", textContent: "Remove the whole line" }));
    action.value = edit.remove ? "remove" : "replace";
    action.addEventListener("change", () => {
      edit.remove = action.value === "remove";
      clearPlan();
      drawEdits();
      focusEdit(edit);
    });
    const title = el("p", {}, el("b", { textContent: `${edit.path}, line ${edit.number}` }), el("code", { textContent: edit.text.trim() }));
    if (edit.remove) return el("li", { className: "removing" }, title, action, el("div", { className: "row" }, remove));
    return el("li", {},
      title, action,
      oldText, input("replace", "New text"), el("div", { className: "row" }, another, remove));
  }));
  $("need-all-option").hidden = edits.length < 2;
  markPicked();
}

$("path").addEventListener("change", () => {
  clearPlan();
  showFile();
});
$("reference").addEventListener("change", () => { clearPlan(); syncReference(); });
$("need-all").addEventListener("change", clearPlan);
for (const radio of document.getElementsByName("scope")) radio.addEventListener("change", clearPlan);

//-- Searching all files --\\

let searching = false;

function setMode(search) {
  searching = search;
  $("mode-lines").ariaPressed = String(!search);
  $("mode-search").ariaPressed = String(search);
  $("lines-mode").hidden = search;
  $("search-mode").hidden = !search;
  clearPlan();
}
$("mode-lines").addEventListener("click", () => setMode(false));
$("mode-search").addEventListener("click", () => { setMode(true); $("search-find").focus(); });

const searchRemoves = () => document.querySelector("[name=search-action]:checked").value === "remove";

for (const radio of document.getElementsByName("search-action")) {
  radio.addEventListener("change", () => { $("search-replace-box").hidden = searchRemoves(); clearPlan(); });
}
for (const id of ["search-find", "search-replace", "search-files"]) $(id).addEventListener("input", clearPlan);

//-- Preview, commit and push --\\

function clearPlan() {
  plan = null;
  $("preview-section").hidden = true;
}

$("preview").addEventListener("click", () => act($("preview"), "Checking branches…", async () => {
  clearPlan();
  const scope = document.querySelector("[name=scope]:checked").value;
  const branches = state.branches.map((b) => b.name).filter((n) => ticked.has(n));
  plan = searching ? await api("search", {
    search: {
      find: $("search-find").value, replace: searchRemoves() ? "" : $("search-replace").value,
      remove: searchRemoves(), files: $("search-files").value,
    },
    branches,
  }) : await api("preview", {
    edits: edits.map((e) => ({
      path: e.path, line: e.number, lineText: e.text, find: e.find, replace: e.replace, remove: e.remove,
      // "Everywhere the old text is" has no old text to go by when removing.
      scope: e.remove && scope === "all" ? "same" : scope,
    })),
    needAll: $("need-all").checked,
    branches,
  });
  $("results-section").hidden = true;
  drawPlan();
}));

function drawPlan() {
  const changing = plan.items.filter((i) => i.files.length);
  const skipped = plan.items.filter((i) => !i.files.length);
  const groups = new Map();
  for (const item of changing) {
    const key = JSON.stringify([item.files, item.missing]);
    if (!groups.has(key)) groups.set(key, { ...item, branches: [] });
    groups.get(key).branches.push(item.branch);
  }
  $("preview-title").textContent = changing.length
    ? `${plural(changing.length, "branch")} will change` : "Nothing to change on the ticked branches";
  $("changes").replaceChildren(...[...groups.values()].map(({ files, missing, branches }) => {
    const lines = files.reduce((n, f) => n + f.changes.length, 0);
    const box = el("div", { className: "change" }, el("h3", { textContent: branches.join(", ") }),
      el("p", { className: "hint", textContent: `${plural(lines, "line")} in ${plural(files.length, "file")}` }));
    for (const m of missing) {
      box.append(el("p", { className: "error", textContent: `${m.path} line ${m.line} is left out: ${m.reason}` }));
    }
    for (const { path, changes } of files) {
      const diff = el("pre");
      for (const c of changes.slice(0, 200)) {
        const [before, after] = shorten(c);
        diff.append(el("span", { className: "old", textContent: `${String(c.line).padStart(5)} - ${before}` }));
        if (!c.removed) diff.append(el("span", { className: "new", textContent: `${String(c.line).padStart(5)} + ${after}` }));
      }
      if (changes.length > 200) diff.append(el("span", { textContent: `…and ${changes.length - 200} more lines` }));
      const file = el("details", { open: files.length <= 8 },
        el("summary", { textContent: files.length > 8 ? `${path} (${changes.length})` : path }), diff);
      box.append(file);
    }
    return box;
  }));
  $("skipped").hidden = !skipped.length;
  $("skipped").open = !changing.length;
  $("skipped").querySelector("summary").textContent = `${plural(skipped.length, "branch")} left alone`;
  $("skipped").querySelector("ul").replaceChildren(...skipped.map((i) =>
    el("li", {}, el("b", { textContent: i.branch }), `: ${i.reason}`)));
  $("commit-box").hidden = !changing.length;
  $("message").value = suggestMessage();
  $("commit").textContent = `Commit and push to ${plural(changing.length, "branch")}`;
  $("preview-section").hidden = false;
  $("preview-section").scrollIntoView({ behavior: "smooth", block: "nearest" });
}

// Cuts very long lines, such as minified code, down to where they change.
function shorten({ old: before, new: after }) {
  if (before.length <= 400 && after.length <= 400) return [before, after];
  let at = 0;
  while (at < before.length && before[at] === after[at]) at++;
  const start = Math.max(0, at - 80);
  return [before, after].map((s) => (start ? "…" : "") + s.slice(start, start + 320) + (s.length > start + 320 ? "…" : ""));
}

function suggestMessage() {
  if (searching) {
    const find = $("search-find").value.trim();
    if (searchRemoves()) return `Remove lines containing ${find}`;
    const replace = $("search-replace").value.trim();
    return replace ? `Replace ${find} with ${replace}` : `Remove ${find}`;
  }
  const parts = [...new Set(edits.map((e) => e.remove ? `remove ${e.text.trim().replace(/\s*[\\,;]$/, "")}` : e.replace.trim()
    ? `change ${e.find.trim()} to ${e.replace.trim()}` : `remove ${e.find.trim()}`))];
  const message = parts.join(", ");
  if (message.length > 72) return `Update ${[...new Set(edits.map((e) => e.path.split("/").pop()))].join(", ")}`;
  return message[0].toUpperCase() + message.slice(1);
}

$("commit").addEventListener("click", () => act($("commit"), "Pushing…", async () => {
  const branches = plan.items.filter((i) => i.files.length).map((i) => i.branch);
  const done = await api("commit", { id: plan.id, branches, message: $("message").value });
  applyState(done.state);
  clearPlan();
  drawResults(done.results, "pushed");
  if (!searching && done.results.every((r) => r.ok)) {
    edits = [];
    drawEdits();
  }
  await syncReference(true);
}));

function runsNote(r) {
  if (r.runsDeleted === undefined) return [];
  const count = r.runsDeleted ? `deleted ${plural(r.runsDeleted, state.ci.noun)}` : `no ${state.ci.noun}s deleted`;
  return [`, ${count}`, ...(r.runsError ? [el("span", { className: "error", textContent: `\nDeleting ${state.ci.noun}s: ${r.runsError}` })] : [])];
}

function drawResults(results, verb) {
  $("results").replaceChildren(...results.map((r) => r.ok
    ? el("li", {}, "✓ ", el("b", { textContent: r.branch }), ` ${verb} `, el("code", { textContent: r.commit.slice(0, 8) }), ...runsNote(r))
    : el("li", { className: "error" }, "✗ ", el("b", { textContent: r.branch }), ` not ${verb}: ${r.error}`)));
  $("results-section").hidden = false;
  $("results-section").scrollIntoView({ behavior: "smooth", block: "nearest" });
}

//-- Squash --\\

function drawSquashable() {
  const branches = state.branches.filter((b) => b.canSquash);
  $("squash-section").hidden = !branches.length;
  $("squashable").replaceChildren(...branches.map((b) => el("li", {}, el("label", {},
    el("input", { type: "checkbox", checked: true, value: b.name }), el("span", {}, el("b", { textContent: b.name }), `: ${b.subject}`)))));
}

const squashNames = () => [...$("squashable").querySelectorAll(":checked")].map((box) => box.value);

$("squash").addEventListener("click", () => act($("squash"), "Checking…", async () => {
  const names = squashNames();
  if (!names.length) throw new ApiError("Tick at least one branch to squash.");
  const items = await api("squash-check", { branches: names });
  $("squash-list").replaceChildren(...items.map((i) => el("li", {},
    el("b", { textContent: i.branch }),
    el("p", { textContent: `“${i.subject}” goes into “${i.previous}”` }),
    ...i.warnings.map((w) => el("p", { className: "error", textContent: w })))));
  $("add-message").checked = false;
  $("runs-option").hidden = !state.ci.offer;
  $("delete-runs").disabled = !state.ci.ready;
  $("delete-runs").checked = state.ci.ready;
  $("runs-label").textContent = `Delete the squashed commit’s ${state.ci.noun}s`;
  $("runs-hint").textContent = state.ci.ready
    ? `Any still in progress are cancelled first. They and their logs can’t be recovered. ${state.ci.limits}` : state.ci.problem;
  $("squash-dialog").showModal();
}));

$("squash-cancel").addEventListener("click", () => $("squash-dialog").close());
$("squash-confirm").addEventListener("click", () => {
  $("squash-dialog").close();
  act($("squash"), "Squashing…", async () => {
    const done = await api("squash", {
      branches: squashNames(), addMessage: $("add-message").checked, deleteRuns: $("delete-runs").checked,
    });
    applyState(done.state);
    clearPlan();
    drawResults(done.results, "squashed");
    await syncReference(true);
  });
});

//-- Credentials --\\

let reopen = false; // carry on opening the repository once a login is added

function openCredentials(reason, kind, host) {
  $("credentials-reason").textContent = reason || "";
  $("credentials-reason").hidden = !reason;
  $("credential-error").hidden = true;
  $("kind").value = kind || state.kind || "https";
  if (!["https", "ssh"].includes($("kind").value)) $("kind").value = "https";
  $("host").value = host || state.host || "";
  showKind();
  reopen = !!kind && $("preview-section").hidden && $("squash-section").hidden;
  drawCredentials();
  $("credentials").showModal();
  if (host) $(kind === "ssh" ? "key" : "username").focus();
}

const requirements = (service) => `${state.needs?.[service] || ""} ${state.limits?.[service] || ""}`.trim();

function drawServiceHint() {
  const names = [...$("service").options].filter((o) => o.value);
  $("services").querySelector("ul").replaceChildren(...names.map((o) =>
    el("li", {}, el("b", { textContent: o.textContent }), `: ${requirements(o.value)}`)));
  $("service-hint").textContent = $("kind").value === "ssh"
    ? "An SSH key covers everything except deleting old workflow runs or pipelines after a squash. For that, add an HTTPS login for the same host too."
    : $("service").value ? `Deleting old runs: ${requirements($("service").value)}`
      : "This only matters for deleting old workflow runs or pipelines after a squash. Everything else works on any host.";
}
$("service").addEventListener("change", drawServiceHint);

function showKind() {
  drawServiceHint();
  $("https-fields").hidden = $("kind").value !== "https";
  $("ssh-fields").hidden = $("kind").value !== "ssh";
}
$("kind").addEventListener("change", showKind);
$("show-credentials").addEventListener("click", () => { $("menu").hidePopover(); openCredentials(); });

function drawCredentials() {
  if (!$("credentials").open) {
    $("name").value = state.name || "";
    $("email").value = state.email || "";
  }
  $("remember").checked = !!state.remember;
  $("remember-hint").textContent = state.remember
    ? `Saved unencrypted in ${state.savedAt}, readable only by your user account.`
    : `Logins are forgotten when ${appName} closes. Your name and email are kept.`;
  $("saved").replaceChildren(...(state.credentials || []).map((c) => {
    const forget = el("button", { type: "button", textContent: "Remove" });
    forget.addEventListener("click", () => credentialAct(() => api("forget", { kind: c.kind, host: c.host })));
    const name = el("span", {}, el("b", { textContent: c.host }), c.kind === "ssh" ? " (SSH key)" : ` (${c.username})`);
    if (c.kind === "ssh") return el("li", {}, name, forget);
    const service = $("service").cloneNode(true);
    service.removeAttribute("id");
    service.ariaLabel = `What ${c.host} runs`;
    const names = Object.fromEntries([...service.options].map((o) => [o.value, o.textContent]));
    service.options[0].textContent = c.detected ? `${names[c.detected]} (detected)` : c.service ? names[""] : "Not recognised: choose one";
    service.value = c.service;
    service.addEventListener("change", () => credentialAct(() => api("service", { host: c.host, service: service.value })));
    const kind = c.service || c.detected;
    return el("li", {}, name, el("div", { className: "row" }, service, forget),
      el("p", { className: "hint", textContent: kind ? `Deleting old runs: ${requirements(kind)}` : "Old runs can’t be deleted until you choose what this host runs. Everything else works." }));
  }));
}

async function credentialAct(work) {
  $("credential-error").hidden = true;
  try {
    applyState(await work());
    return true;
  } catch (e) {
    $("credential-error").textContent = e.message;
    $("credential-error").hidden = false;
    return false;
  }
}

const saveIdentity = () => credentialAct(() => api("identity", { name: $("name").value, email: $("email").value }));

$("identity-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = event.submitter;
  if (await saveIdentity()) {
    button.textContent = "Saved";
    setTimeout(() => { button.textContent = "Save name"; }, 1500);
  }
});

$("credential-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const added = await credentialAct(() => api("credential", {
    kind: $("kind").value, host: $("host").value, username: $("username").value,
    token: $("token").value, key: $("key").value, passphrase: $("passphrase").value,
    service: $("service").value,
  }));
  if (!added) return;
  for (const id of ["username", "token", "key", "key-file", "passphrase"]) $(id).value = "";
  $("service").value = "";
  drawServiceHint();
  $("credentials-reason").hidden = true;
  if ($("name").value && $("email").value) await saveIdentity();
  if (reopen && $("url").value.trim()) {
    $("credentials").close();
    openRepository();
  }
});

$("key-file").addEventListener("change", async () => {
  const file = $("key-file").files[0];
  if (file) $("key").value = await file.text();
});
$("remember").addEventListener("change", () =>
  credentialAct(() => api("remember", { remember: $("remember").checked })));

//-- Menu --\\

$("show-legal").addEventListener("click", () => { $("menu").hidePopover(); $("legal").showModal(); });

$("reload").addEventListener("click", () => {
  $("menu").hidePopover();
  $("url").value = state.url;
  openRepository();
});

const themeButtons = document.querySelectorAll("#menu [data-theme]");

$("install").addEventListener("click", () => {
  $("menu").hidePopover();
  return act($("install"), "Installing…", async () => {
    notify(await api("install"), true);
    $("install").hidden = true;
  });
});

function drawTheme() {
  const current = document.documentElement.dataset.theme || "";
  for (const button of themeButtons) button.ariaPressed = String(button.dataset.theme === current);
}

for (const button of themeButtons) {
  button.addEventListener("click", () => {
    document.documentElement.dataset.theme = button.dataset.theme;
    drawTheme();
    // Kept by the program: each run has its own port, and browsers treat that
    // as a different site with its own storage.
    api("theme", { theme: button.dataset.theme }).catch((e) => notify(e.message));
  });
}
drawTheme();

//-- Start and stop --\\

$("quit").addEventListener("click", () => act($("quit"), "Closing…", async () => {
  await api("quit");
  document.body.replaceChildren(el("p", { className: "closed", textContent: `${appName} has closed. You can close this tab.` }));
}));

api("state").then(async (s) => {
  applyState(s);
  $("install").hidden = s.installed;
  if (s.problem) notify(s.problem);
  if (!s.url) return;
  $("url").value = s.url;
  drawOpen();
  await syncReference(true);
}).catch((e) => notify(e.message));
