(() => {
  "use strict";
  const refreshLinks = document.querySelectorAll(".page-header .refresh, [data-refresh]");
  const preserveRefresh = () => {
    for (const link of refreshLinks) link.href = "/services" + location.hash;
  };
  preserveRefresh();
  const tools = document.getElementById("service-tools");
  if (!tools) return;
  const search = document.getElementById("service-search");
  const normalize = value => value.normalize("NFKC").toLowerCase();
  const rows = Array.from(document.querySelectorAll("#service-table tbody tr"), element => ({
    element, text: normalize(element.querySelector("th").textContent),
  }));
  const states = Array.from(tools.querySelectorAll("[name=state]"));
  const count = document.getElementById("filter-count");
  const empty = document.getElementById("filter-empty");

  function filter(store) {
    const query = search.value.trim();
    const words = normalize(query).split(/\s+/).filter(Boolean);
    const state = states.find(radio => radio.checked).value;
    let visible = 0;
    for (const {element, text} of rows) {
      element.hidden = !(words.every(word => text.includes(word)) && (state === "all" || state === element.dataset.state));
      if (!element.hidden) visible++;
    }
    empty.hidden = visible > 0;
    empty.querySelector("p").textContent = state === "failed" && !query ? "本次采样没有失败的服务。" : "没有匹配当前条件的服务。";
    count.hidden = !query && state === "all";
    count.textContent = "显示 " + visible + " / " + rows.length + " 项服务";
    if (store) {
      const hash = new URLSearchParams();
      if (state !== "all") hash.set("state", state);
      if (query) hash.set("q", query);
      history.replaceState(null, "", location.pathname + location.search + (hash.size ? "#" + hash : ""));
    }
    preserveRefresh();
  }
  function restore() {
    const hash = new URLSearchParams(location.hash.slice(1));
    const selected = states.find(radio => radio.value === hash.get("state")) || states[0];
    selected.checked = true;
    search.value = hash.get("q") || "";
    filter(false);
  }
  window.addEventListener("hashchange", restore);
  tools.addEventListener("input", () => filter(true));
  document.getElementById("reset-services").addEventListener("click", () => {
    search.value = "";
    states[0].checked = true;
    filter(true);
    search.focus();
  });
  tools.hidden = false;
  restore();

  const dialog = document.getElementById("unit-dialog");
  if (typeof dialog.showModal !== "function") return;
  const shellArgument = value => "'" + value.replaceAll("'", "'\\''") + "'";
  const table = document.getElementById("service-table");
  for (const cell of table.querySelectorAll(".dv-inspect-column")) cell.hidden = false;
  const facts = document.getElementById("unit-facts");
  const message = document.getElementById("unit-detail-message");
  const retry = document.getElementById("unit-retry");
  const signIn = document.getElementById("unit-signin");
  const labels = {
    loaded: "已加载", active: "已激活", inactive: "已停止", running: "运行中", failed: "失败",
    activating: "启动中", deactivating: "停止中", success: "成功", "exit-code": "非零退出", signal: "信号终止",
  };
  let activeRequest;
  let selectedUnit;
  async function showDetails() {
    activeRequest?.abort();
    const request = new AbortController();
    activeRequest = request;
    facts.hidden = true;
    retry.hidden = true;
    signIn.hidden = true;
    message.textContent = "正在读取单元状态…";
    try {
      const response = await fetch("/services/detail?" + new URLSearchParams({unit: selectedUnit}), {
        signal: request.signal, headers: {Accept: "application/json"}, cache: "no-store",
      });
      if (response.redirected || response.status === 401) {
        message.textContent = "登录会话已结束，请重新登录。";
        signIn.hidden = false;
        return;
      }
      const data = await response.json();
      if (request.signal.aborted) return;
      if (!response.ok) throw new Error(data.error || "暂时无法读取此单元的详情。");
      for (const field of facts.querySelectorAll("[data-fact]")) {
        let value = data[field.dataset.fact] || "未提供";
        if (Object.hasOwn(labels, value)) value = labels[value] + "（" + value + "）";
        if (field.dataset.fact === "PID" && value === "0") value = "无主进程";
        field.textContent = value;
      }
      facts.hidden = false;
      message.textContent = "";
    } catch (error) {
      if (request.signal.aborted) return;
      message.textContent = error instanceof TypeError || error instanceof SyntaxError ? "未取得详情，请检查管理连接并重试。" : error.message;
      retry.hidden = false;
    }
  }
  retry.addEventListener("click", showDetails);
  dialog.addEventListener("close", () => activeRequest?.abort());
  table.addEventListener("click", event => {
    const button = event.target.closest("[data-inspect]");
    if (!button) return;
    const row = button.closest("tr");
    const unit = row.querySelector(".unit-name").textContent;
    const description = row.querySelector(".unit-description")?.textContent;
    document.getElementById("unit-title").textContent = unit;
    document.getElementById("unit-description").textContent = description || "";
    document.getElementById("unit-status-command").textContent = "systemctl --no-pager status -- " + shellArgument(unit);
    document.getElementById("unit-log-command").textContent = "journalctl --no-pager -n 30 -u " + shellArgument(unit);
    document.getElementById("unit-copy-notice").textContent = "";
    selectedUnit = unit;
    dialog.querySelector(".dv-deeper").open = false;
    dialog.showModal();
    showDetails();
  });
  document.getElementById("unit-close").addEventListener("click", () => dialog.close());
})();
