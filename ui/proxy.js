"use strict";

const proxyPath = "/modules/lte-proxy";
const confirmDialog = document.getElementById("proxy-confirm");

function confirmAction(title, detail, label) {
  if (typeof confirmDialog.showModal !== "function") return Promise.resolve(window.confirm(title + "\n\n" + detail));
  if (confirmDialog.open) return Promise.resolve(false);
  document.getElementById("proxy-confirm-title").textContent = title;
  document.getElementById("proxy-confirm-detail").textContent = detail;
  document.getElementById("proxy-confirm-apply").textContent = label;
  confirmDialog.returnValue = "";
  return new Promise((resolve) => {
    confirmDialog.addEventListener("close", () => resolve(confirmDialog.returnValue === "apply"), { once: true });
    confirmDialog.showModal();
  });
}

async function requestProxy(body) {
  let response;
  try {
    response = await fetch(proxyPath, {
      method: "POST", credentials: "same-origin", headers: { Accept: "application/json" }, body,
    });
  } catch {
    throw new Error("连接中断，设备尚未返回结果。重新连接后请先刷新状态，核对操作是否生效。");
  }
  if (response.redirected) {
    const error = new Error("登录已过期。");
    error.loginRequired = true;
    throw error;
  }
  if (!(response.headers.get("content-type") || "").includes("application/json")) {
    if (response.status === 429) throw new Error("设备正在处理其他请求，请稍后重试。");
    throw new Error("无法读取设备响应，请刷新状态后核对结果。");
  }
  const data = await response.json();
  if (!response.ok || !data.ok) throw new Error(data.error || "操作未完成，请刷新状态后重试。");
  return data;
}

function appendRecovery(element, error, offerFreshPage = false) {
  if (!error.loginRequired && !offerFreshPage) return;
  const link = document.createElement("a");
  // Reopen this read-only page through the normal sign-in flow. Never replay
  // a write after signing in to a new session.
  link.href = location.pathname + location.search;
  link.textContent = error.loginRequired ? "重新登录" : "重新读取页面";
  element.append(" ", link);
}

function initImport() {
  const kind = document.getElementById("proxy-source-kind");
  if (!kind) return;
  function syncSource() {
    for (const section of document.querySelectorAll("[data-source]")) {
      section.hidden = section.dataset.source !== kind.value;
      const input = section.querySelector("input, textarea");
      input.disabled = section.hidden;
      input.required = !section.hidden;
    }
  }
  kind.addEventListener("change", syncSource);
  syncSource();

  const importer = document.getElementById("proxy-import");
  const options = document.getElementById("proxy-import-options");
  function showFragment() {
    if (location.hash !== "#proxy-import" && location.hash !== "#proxy-import-options") return;
    importer.open = true;
    if (location.hash === "#proxy-import-options") options.open = true;
    document.getElementById(location.hash.slice(1)).scrollIntoView({ block: "start" });
  }
  document.querySelector("[data-open-import]")?.addEventListener("click", () => { importer.open = true; });
  window.addEventListener("hashchange", showFragment);
  showFragment();

  const file = document.getElementById("proxy-source-file");
  const text = document.getElementById("proxy-source-yaml");
  const name = document.getElementById("proxy-profile-name");
  const max = 2 * 1024 * 1024;
  file.addEventListener("change", () => {
    file.setCustomValidity(file.files[0]?.size > max ? "请选择不超过 2 MiB 的文件。" : "");
  });
  const bytes = new TextEncoder();
  text.addEventListener("input", () => {
    // UTF-8 uses at most three bytes for each UTF-16 code unit.
    const tooLarge = text.value.length > max / 3 && bytes.encode(text.value).length > max;
    text.setCustomValidity(tooLarge ? "YAML 内容最多为 2 MiB。" : "");
  });
  name.addEventListener("input", () => {
    name.setCustomValidity(bytes.encode(name.value.trim()).length > 96 ? "配置名称最多为 96 字节。" : "");
  });
}

function initMode() {
  const form = document.querySelector(".proxy-mode-form");
  if (!form) return;
  function revealMode() {
    if (location.hash !== "#proxy-mode") return;
    const panel = document.getElementById("proxy-mode");
    panel.open = true;
    panel.scrollIntoView({ block: "start" });
  }
  window.addEventListener("hashchange", revealMode);
  revealMode();
  const fields = form.querySelector(".px-lan-fields");
  const ssid = form.elements.ssid;
  const password = form.elements.wifi_password;
  const button = form.querySelector("button[type=submit]");
  function sync() {
    const mode = form.elements.mode.value;
    const lan = mode === "lan";
    fields.hidden = !lan;
    ssid.disabled = password.disabled = !lan;
    ssid.required = lan;
    password.required = lan && (!form.dataset.savedSsid || ssid.value !== form.dataset.savedSsid);
    ssid.setCustomValidity(lan && new TextEncoder().encode(ssid.value).length > 32 ? "Wi-Fi 名称最多为 32 字节。" : "");
    const changed = mode !== form.dataset.currentMode || (lan && (ssid.value !== form.dataset.savedSsid || !!password.value));
    const reconnect = lan && !changed && form.dataset.connected !== "true";
    button.textContent = reconnect ? "重新连接 Wi-Fi" : "保存连接模式";
    button.disabled = !(changed || reconnect);
  }
  form.addEventListener("input", sync);
  form.addEventListener("change", sync);
  sync();
}

function createElement(tag, className, text) {
  const element = document.createElement(tag);
  if (className) element.className = className;
  if (text) element.textContent = text;
  return element;
}

function initForms() {
  let pending = false;
  const forms = [...document.querySelectorAll("form[data-confirm-title]")];
  forms.forEach((form) => {
    const button = form.querySelector("button[data-needs-js]");
    button.disabled = false;
    form.addEventListener("submit", async (event) => {
      event.preventDefault();
      if (pending || button.disabled) return;
      pending = true;
      const label = button.textContent;
      const { confirmTitle, confirmDetail } = form.dataset;
      const op = form.elements.op.value;
      let detail = confirmDetail;
      if (op === "mode") {
        const mode = form.elements.mode.value;
        const network = mode === "lan" ? "局域网显式代理 · " + form.elements.ssid.value : "蜂窝透明代理 · 设备热点";
        detail = "目标连接：" + network + "。\n" + detail;
      } else if (op === "stage") {
        const kind = document.getElementById("proxy-source-kind");
        const source = kind.value === "file" ? form.elements.source_file.files[0]?.name : kind.selectedOptions[0].textContent;
        detail = "导入来源：" + source + (form.elements.profile_name.value ? "，名称：" + form.elements.profile_name.value : "") + "。\n" + detail;
      } else if (op === "edit-rules") {
        const count = form.elements.extra_rules.value.split("\n").filter(line => line.trim() && !line.trim().startsWith("#")).length;
        detail = "优先规则 " + count + " 条，默认出口：" + form.elements.fallback.selectedOptions[0].textContent + "。\n" + detail;
      }
      if (!await confirmAction(confirmTitle, detail, label)) {
        pending = false;
        return;
      }

      // Keep the form editable after errors; credentials and subscription URLs
      // stay within this page and are never written to browser storage.
      const fields = new FormData(form);
      fields.set("confirm", "1");
      const body = form.enctype === "multipart/form-data" ? fields : new URLSearchParams(fields);
      const message = form.querySelector(".px-submit-message") || createElement("p", "px-submit-message");
      message.setAttribute("role", "status");
      message.textContent = "设备正在处理，请稍候…";
      message.classList.remove("form-error");
      form.append(message);
      const disabled = forms.map((item) => {
        const action = item.querySelector("button[data-needs-js]");
        const wasDisabled = action.disabled;
        action.disabled = true;
        return [action, wasDisabled];
      });
      form.setAttribute("aria-busy", "true");
      try {
        const result = await requestProxy(body);
        const next = new URL(result.location, location.href);
        if (next.origin !== location.origin || next.pathname !== proxyPath) throw new Error("操作已完成，请刷新状态。");
        if (next.pathname === location.pathname && next.search === location.search) {
          // Repeating an import can produce the same draft fragment. A
          // fragment-only navigation would leave the old form on screen.
          history.replaceState(null, "", next.href);
          location.reload();
        } else {
          location.replace(next.href);
        }
      } catch (error) {
        message.setAttribute("role", "alert");
        message.textContent = error.message;
        appendRecovery(message, error);
        message.classList.add("form-error");
        for (const [action, wasDisabled] of disabled) action.disabled = wasDisabled;
        form.removeAttribute("aria-busy");
        pending = false;
        if (form.matches(".proxy-mode-form")) form.dispatchEvent(new Event("change"));
      }
    });
  });
}

function initNodes(view) {
  const status = document.getElementById("proxy-node-status");
  if (!status) return;
  const groupInput = document.getElementById("proxy-node-group");
  const search = document.getElementById("proxy-node-search");
  const sort = document.getElementById("proxy-node-sort");
  const groupStatus = document.getElementById("proxy-group-status");
  const findCurrent = document.getElementById("proxy-find-current");
  const resultFilter = document.getElementById("proxy-result-filter");
  const list = document.getElementById("proxy-node-list");
  const testAll = document.getElementById("proxy-test-all");
  const pendingOnly = document.getElementById("proxy-test-pending");
  const cancel = document.getElementById("proxy-test-cancel");
  const reload = document.getElementById("proxy-node-reload");
  const offlineLink = document.getElementById("proxy-enable-link");
  const paging = document.getElementById("proxy-node-paging");
  const prev = document.getElementById("proxy-node-prev");
  const next = document.getElementById("proxy-node-next");
  const pageLabel = document.getElementById("proxy-node-page");
  const pageSize = 24;
  const delays = new Map();
  const names = new Intl.Collator("zh-CN", { numeric: true });
  const groupTypes = { select: "手动选择", "url-test": "自动测速", fallback: "故障转移", "load-balance": "负载均衡", relay: "链式代理" };
  const builtins = new Map([["DIRECT", "直连"], ["REJECT", "拒绝"], ["REJECT-DROP", "丢弃"], ["PASS", "继续匹配"]]);
  let nodes = new Map();
  let groups = new Map();
  // Only the selected group's membership is returned by the device. Keep
  // previously read groups for this page; explicit refresh discards them.
  const members = new Map();
  let group = "";
  let running = false;
  let loaded = false;
  let stale = false;
  let reading = false;
  let choosing = false;
  let testing = false;
  let stopping = false;
  let page = 0;

  function broker(op, fields) {
    return requestProxy(new URLSearchParams({ op, csrf: view.dataset.csrf, digest: view.dataset.digest, ...fields }));
  }
  function say(message, error = false) {
    status.textContent = message;
    status.classList.toggle("form-error", error);
  }
  function filteredNodes() {
    const source = group ? members.get(group) || [] : [...nodes.keys()];
    const query = search.value.trim().toLocaleLowerCase();
    const entries = source.map((name) => {
      if (nodes.has(name)) return nodes.get(name);
      if (groups.has(name)) return { name, type: groupTypes[groups.get(name).type] || "策略组" };
      return { name, type: builtins.get(name) || "内置出口" };
    }).filter((entry) => {
      if (query && !(entry.name + " " + entry.type).toLocaleLowerCase().includes(query)) return false;
      if (resultFilter.value === "all") return true;
      return nodes.has(entry.name) && (delays.get(entry.name)?.status || "untested") === resultFilter.value;
    });
    if (sort.value === "delay") {
      const delay = (entry) => delays.get(entry.name)?.ms ?? Infinity;
      entries.sort((a, b) => delay(a) - delay(b) || names.compare(a.name, b.name));
    } else if (sort.value === "name") {
      entries.sort((a, b) => names.compare(a.name, b.name));
    }
    return entries;
  }
  function eligibleForTest(entries) {
    return entries.filter(({name}) => nodes.has(name) && (!pendingOnly.checked || !delays.has(name)));
  }
  function summary() {
    const note = stale ? " · 显示上次读取的清单，请刷新节点后再操作。" : running ? "" : " · 当前为离线清单，启用代理后可选择节点和测速。";
    say("共 " + filteredNodes().length + " 项" + note);
  }
  function rowButton(label, action, name) {
    const button = createElement("button", "secondary-button", label);
    button.type = "button";
    button.dataset.nodeAction = action;
    button.dataset.node = name;
    button.setAttribute("aria-label", label + " " + name);
    button.disabled = stale || !running || reading || choosing || testing;
    return button;
  }
  function nodeRow(node) {
    const { name, type } = node;
    const result = delays.get(name);
    const physical = nodes.has(name);
    const current = groups.get(group);
    const selected = current?.selected === name;
    const row = createElement("li", "px-node" + (selected ? " px-selected" : ""));
    if (selected) row.tabIndex = -1;
    const title = createElement("div", "px-node-title");
    title.append(createElement("strong", "", name), createElement("small", "", type));
    if (selected) title.append(createElement("span", "px-status px-ok", "当前出口"));
    row.append(title);
    let text = "—";
    let state = "";
    if (physical) {
      text = result?.status === "ok" ? result.ms + " ms" : result?.status === "timeout" ? "超时" : result ? "不可测" : "未测试";
      if (result) state = result.status === "ok" ? " px-delay-ok" : " px-delay-failed";
    }
    row.append(createElement("span", "px-delay" + state, text));
    const actions = createElement("div", "px-node-actions");
    if (physical) actions.append(rowButton("测速", "test", name));
    if (current?.type === "select" && !selected) actions.append(rowButton("选择", "select", name));
    row.append(actions);
    return row;
  }
  function render() {
    const focus = list.contains(document.activeElement) ? document.activeElement.dataset : null;
    const current = groups.get(group);
    const entries = filteredNodes();
    const totalPages = Math.max(1, Math.ceil(entries.length / pageSize));
    page = Math.min(page, totalPages - 1);
    const fragment = document.createDocumentFragment();
    if (loaded && !entries.length) fragment.append(createElement("li", "px-empty", search.value || resultFilter.value !== "all" ? "没有匹配项，请调整关键词或测速结果筛选。" : "此范围没有节点。"));
    const start = page * pageSize;
    for (const node of entries.slice(start, start + pageSize)) fragment.append(nodeRow(node));
    list.replaceChildren(fragment);
    groupStatus.hidden = !current;
    findCurrent.hidden = !current?.selected || !(members.get(group) || []).includes(current.selected);
    findCurrent.disabled = reading || choosing || testing;
    if (current) {
      groupStatus.textContent = (groupTypes[current.type] || current.type) + (current.selected ? " · 当前出口 " + current.selected : "");
    }
    paging.hidden = totalPages <= 1;
    pageLabel.textContent = "第 " + (page + 1) + " / " + totalPages + " 页";
    prev.disabled = page === 0;
    next.disabled = page >= totalPages - 1;
    const eligible = eligibleForTest(entries).length;
    pendingOnly.disabled = !running || testing || reading || choosing;
    testAll.textContent = eligible ? "测试筛选结果（" + eligible + "）" : "测试筛选结果";
    testAll.disabled = stale || !running || !eligible || reading || choosing || testing;
    cancel.hidden = !testing;
    cancel.disabled = stopping;
    reload.disabled = reading || choosing || testing;
    offlineLink.hidden = !loaded || running || stale;
    groupInput.disabled = !loaded || reading || choosing || testing;
    search.disabled = sort.disabled = resultFilter.disabled = !loaded || reading;
    if (focus?.node) {
      const target = [...list.querySelectorAll("[data-node-action]")].find((button) =>
        button.dataset.node === focus.node && button.dataset.nodeAction === focus.nodeAction);
      if (target && !target.disabled) target.focus({ preventScroll: true });
    }
  }

  async function load(requestedGroup, reset = false) {
    if (reading || choosing || testing) return;
    reading = true;
    render();
    say("正在读取节点清单…");
    try {
      const data = await broker("inventory", requestedGroup ? { group: requestedGroup } : {});
      const returned = data.selected_group || "";
      if (reset || running !== !!data.running) members.clear();
      if (reset) delays.clear();
      nodes = new Map((data.nodes || []).map((node) => [node.name, node]));
      const previousGroups = groups;
      groups = new Map((data.groups || []).map((item) => {
        // Non-requested groups only carry the saved/default selection. Keep
        // their last live outlet with their cached membership.
        if (item.name !== returned && members.has(item.name)) item.selected = previousGroups.get(item.name)?.selected;
        return [item.name, item];
      }));
      if (returned && groups.has(returned)) members.set(returned, groups.get(returned).members || []);
      // The first request lands on the device's default policy. When the user
      // refreshes the all-nodes view, keep that scope.
      group = requestedGroup === "" || !groups.has(returned) ? "" : returned;
      groupInput.replaceChildren(new Option("全部节点", ""));
      for (const item of groups.values()) groupInput.add(new Option(item.name, item.name));
      groupInput.value = group;
      running = !!data.running;
      loaded = true;
      stale = false;
      page = 0;
      summary();
    } catch (error) {
      stale = true;
      groupInput.value = group;
      say(error.message, true);
      appendRecovery(status, error, true);
    } finally {
      reading = false;
      render();
    }
  }

  async function runTests(nodeNames) {
    if (stale || !nodeNames.length || reading || choosing || testing) return;
    testing = true;
    stopping = false;
    render();
    let completed = 0;
    try {
      // One request at a time; the device limits each batch to eight probes.
      for (let offset = 0; offset < nodeNames.length && !stopping; offset += 8) {
        say("正在测速 · " + completed + " / " + nodeNames.length);
        const batch = nodeNames.slice(offset, offset + 8);
        const data = await broker("delay", { nodes: JSON.stringify(batch) });
        for (const result of data.delays || []) delays.set(result.name, result);
        completed += batch.length;
        render();
      }
      say((stopping && completed < nodeNames.length ? "已停止" : "测速完成") + " · " + completed + " / " + nodeNames.length);
    } catch (error) {
      say("已完成 " + completed + " / " + nodeNames.length + " · " + error.message, true);
      appendRecovery(status, error, true);
    } finally {
      testing = stopping = false;
      render();
    }
  }
  groupInput.addEventListener("change", () => {
    const value = groupInput.value;
    if (value && !members.has(value)) { void load(value); return; }
    group = value;
    page = 0;
    render();
    summary();
  });
  reload.addEventListener("click", () => { void load(loaded ? group : undefined, true); });
  findCurrent.addEventListener("click", () => {
    const target = groups.get(group)?.selected;
    if (!target) return;
    search.value = "";
    resultFilter.value = "all";
    const index = filteredNodes().findIndex(item => item.name === target);
    if (index < 0) return;
    page = Math.floor(index / pageSize);
    render();
    list.querySelector(".px-selected")?.focus();
    say("当前出口 · " + target);
  });
  for (const input of [search, sort, resultFilter]) {
    input.addEventListener(input === search ? "input" : "change", () => {
      page = 0;
      render();
      if (!testing && !choosing) summary();
    });
  }
  prev.addEventListener("click", () => { page--; render(); });
  next.addEventListener("click", () => { page++; render(); });
  pendingOnly.addEventListener("change", render);
  testAll.addEventListener("click", () => {
    void runTests(eligibleForTest(filteredNodes()).map(({ name }) => name));
  });
  cancel.addEventListener("click", () => {
    stopping = true;
    cancel.disabled = true;
    say("将在当前批次完成后停止测速。");
  });
  list.addEventListener("click", async (event) => {
    const button = event.target.closest("[data-node-action]");
    if (!button || stale || !running || choosing || reading || testing) return;
    const { nodeAction, node } = button.dataset;
    if (nodeAction === "test") { await runTests([node]); return; }
    if (!await confirmAction("切换节点", "将「" + group + "」的出口切换为「" + node + "」。", "切换节点")) return;
    choosing = true;
    render();
    try {
      await broker("select", { group, node, confirm: "1" });
      groups.get(group).selected = node;
      say("已切换到「" + node + "」。");
    } catch (error) {
      say(error.message, true);
      appendRecovery(status, error, true);
    } finally {
      choosing = false;
      render();
    }
  });
  void load();
}

function initRulePage(view) {
  const list = document.getElementById("proxy-rule-list");
  const editor = document.getElementById("proxy-rule-editor");
  const rows = document.getElementById("proxy-rule-rows");
  const status = document.getElementById("proxy-rule-status");
  const pages = document.getElementById("proxy-rule-pages");
  const prev = document.getElementById("proxy-rule-prev");
  const next = document.getElementById("proxy-rule-next");
  const retry = document.getElementById("proxy-rule-retry");
  const editorRetry = document.getElementById("proxy-editor-retry");
  const editorState = document.getElementById("proxy-rule-editor-state");
  const fallback = document.getElementById("proxy-edit-fallback");
  const extra = document.getElementById("proxy-edit-rules");
  const cache = new Map();
  let offset = 0;
  let requested = 0;
  let reading = false;
  let original = null;

  function enableChanged() {
    if (!original || !editor) return;
    editor.querySelector("button[type=submit]").disabled = (fallback.value === original.fallback && extra.value === original.extra_rules);
  }
  function fillEditor(data) {
    if (!editor || original) return;
    original = data;
    const keep = fallback.querySelector('[value="keep"]');
    keep.disabled = !data.source_fallback;
    if (data.source_fallback) keep.textContent = "沿用订阅原始出口（" + data.source_fallback + "）";
    else editorState.textContent = "此旧配置未保留订阅原始出口，可选择直连或默认代理。";
    fallback.value = data.fallback;
    extra.value = data.extra_rules;
    editor.querySelector("fieldset").disabled = false;
    enableChanged();
  }
  async function read(start) {
    if (reading) return;
    requested = start;
    reading = true;
    prev.disabled = next.disabled = true;
    retry.hidden = true;
    if (editorRetry) editorRetry.hidden = true;
    status.textContent = "正在读取规则…";
    if (editorState && !original) editorState.textContent = "正在读取当前分流设置…";
    try {
      let data = cache.get(start);
      if (!data) {
        const result = await requestProxy(new URLSearchParams({
          op: "rules", csrf: view.dataset.csrf, digest: view.dataset.digest, offset: String(start),
        }));
        data = result.rule_page;
        if (!data || data.offset !== start || !Array.isArray(data.rules) || !data.rules.length) throw new Error("设备未返回有效规则清单，请刷新后重试。");
        // Cache bounded transfer blocks as individual display pages, so
        // switching pages within this block never wakes a broker process.
        const block = data;
        for (let i = 0; i < block.rules.length; i += 24) {
          cache.set(start + i, { ...block, offset: start + i, rules: block.rules.slice(i, i + 24) });
        }
        data = cache.get(start);
      }
      offset = start;
      rows.start = start + 1;
      rows.replaceChildren(...data.rules.map(rule => createElement("li", "", rule)));
      status.textContent = "主规则 " + data.total + " 条，规则集合含 " + data.provider_rows + " 条。";
      pages.hidden = data.total <= 24;
      prev.disabled = offset === 0;
      next.disabled = offset + data.rules.length >= data.total;
      document.getElementById("proxy-rule-index").textContent = (start + 1) + "–" + (start + data.rules.length) + " / " + data.total;
      if (start === 0 && !original) {
        if (editorState) editorState.textContent = "";
        fillEditor(data);
      }
    } catch (error) {
      status.textContent = error.message;
      appendRecovery(status, error, true);
      retry.hidden = false;
      if (editorState && !original) {
        editorState.textContent = error.message;
        appendRecovery(editorState, error, true);
        editorRetry.hidden = false;
      }
    } finally {
      reading = false;
    }
  }
  function onOpen(event) {
    if (event.currentTarget.open && !cache.has(0)) void read(0);
  }
  list.addEventListener("toggle", onOpen);
  editor?.addEventListener("toggle", onOpen);
  fallback?.addEventListener("change", enableChanged);
  extra?.addEventListener("input", () => {
    extra.setCustomValidity(new TextEncoder().encode(extra.value).length > 32768 ? "优先规则最多为 32 KiB。" : "");
    enableChanged();
  });
  prev.addEventListener("click", () => { void read(offset - 24); });
  next.addEventListener("click", () => { void read(offset + 24); });
  retry.addEventListener("click", () => { void read(requested); });
  editorRetry?.addEventListener("click", () => { void read(0); });
  function reveal() {
    const target = location.hash === "#proxy-rule-list" ? list : location.hash === "#proxy-rule-editor" ? editor : null;
    if (target) { target.open = true; target.scrollIntoView({block:"start"}); }
  }
  window.addEventListener("hashchange", reveal);
  reveal();
}

const copyAddress = document.getElementById("proxy-copy");
copyAddress?.addEventListener("click", async () => {
  const state = document.getElementById("proxy-copy-state");
  try {
    await navigator.clipboard.writeText(copyAddress.dataset.address);
    state.textContent = "已复制 " + copyAddress.dataset.address;
  } catch {
    // Local HTTP management pages may not have a clipboard API.
    state.textContent = copyAddress.dataset.address;
    const selection = window.getSelection();
    const range = document.createRange();
    range.selectNodeContents(state);
    selection.removeAllRanges();
    selection.addRange(range);
  }
});

initForms();
initImport();
initMode();
const nodeView = document.getElementById("proxy-node-view");
if (nodeView) initNodes(nodeView);

const ruleView = document.getElementById("proxy-rule-view");
if (ruleView) initRulePage(ruleView);
