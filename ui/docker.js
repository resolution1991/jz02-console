(() => {
  "use strict";

  // Docker identifies the service port inside the container. Its published host port can differ.
  const webProtocols = {80: "http", 8000: "http", 8080: "http", 443: "https", 8443: "https"};
  function localAddress(value) {
    const host = value.replace(/^\[|\]$/g, "").toLowerCase();
    if (/^(fc|fd)[0-9a-f]{2}:[0-9a-f:]+$/.test(host)) {
      try { return new URL("http://[" + host + "]").hostname; } catch { return ""; }
    }
    const parts = host.split(".");
    if (parts.length !== 4 || parts.some(part => !/^\d{1,3}$/.test(part) || Number(part) > 255)) return "";
    const [a,b] = parts.map(Number);
    return a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168) || (a === 169 && b === 254) ? host : "";
  }
  function publishedHost(binding) {
    if (binding !== "0.0.0.0" && binding !== "::") return localAddress(binding);
    const hostname = location.hostname.toLowerCase();
    const address = localAddress(hostname);
    if (address) return address;
    if (hostname === "debian" || hostname === "jz02v10" || /^(debian|jz02v10)\.(local|lan|home\.arpa)$/.test(hostname)) return hostname;
    return "";
  }
  for (const mapping of document.querySelectorAll(".dk-port[data-host-port]")) {
    const protocol = webProtocols[mapping.dataset.servicePort];
    const host = publishedHost(mapping.dataset.bind);
    const port = Number(mapping.dataset.hostPort);
    if (!protocol || !host || !Number.isInteger(port) || port < 1 || port > 65535) continue;
    const link = document.createElement("a");
    link.href = protocol + "://" + host + ":" + port + "/";
    link.target = "_blank";
    link.rel = "noopener noreferrer";
    link.title = "在新标签页打开服务 " + link.href;
    link.setAttribute("aria-label", mapping.textContent + "，" + link.title);
    link.textContent = mapping.textContent;
    const arrow = document.createElement("span");
    arrow.textContent = "↗";
    arrow.setAttribute("aria-hidden", "true");
    link.append(arrow);
    mapping.replaceChildren(link);
  }

  const tools = document.querySelector("[data-filter-tools]");
  if (tools) {
    const search = document.getElementById("dk-search");
    const running = document.getElementById("dk-running");
    const empty = document.getElementById("dk-no-match");
    const status = document.getElementById("dk-filter-status");
    const rows = Array.from(document.querySelectorAll("[data-dk-row]"));
    function filter() {
      const words = search.value.toLowerCase().trim().split(/\s+/).filter(Boolean);
      let visible = 0;
      for (const row of rows) {
        const text = row.dataset.search.toLowerCase();
        row.hidden = !words.every(word => text.includes(word)) || (running?.checked && row.dataset.state !== "running");
        if (!row.hidden) visible++;
      }
      if (empty) empty.hidden = visible > 0;
      status.textContent = words.length || running?.checked ? "显示 " + visible + " 项" : "";
    }
    tools.hidden = false;
    tools.addEventListener("input", filter);
    document.getElementById("dk-reset")?.addEventListener("click", () => {
      search.value = "";
      if (running) running.checked = false;
      filter();
      search.focus();
    });
    filter();
  }

  const runDialog = document.getElementById("dk-run-dialog");
  const runForm = document.getElementById("dk-run-form");
  const pullDialog = document.getElementById("dk-pull-dialog");
  const importDialog = document.getElementById("dk-import-dialog");
  const importForm = document.getElementById("dk-import-form");
  const feedback = document.getElementById("dk-import-feedback");
  let importing = false;
  document.addEventListener("click", event => {
    const button = event.target.closest("button");
    if (!button) return;
    if (button.hasAttribute("data-close")) button.closest("dialog").close();
    if (button.hasAttribute("data-open-pull")) pullDialog.showModal();
    if (button.hasAttribute("data-open-import")) {
      importForm.reset();
      feedback.hidden = true;
      importDialog.showModal();
    }
    if (button.hasAttribute("data-run")) {
      runForm.reset();
      runForm.elements.id.value = button.dataset.run;
      document.getElementById("dk-selected-image").textContent = button.dataset.image;
      runDialog.showModal();
      runForm.elements.name.focus();
    }
  });

  if (runForm) {
    const hostPort = runForm.elements.host_port;
    const containerPort = runForm.elements.container_port;
    function checkPorts() {
      hostPort.required = Boolean(containerPort.value);
      containerPort.required = Boolean(hostPort.value);
    }
    runForm.addEventListener("input", checkPorts);
    runForm.addEventListener("reset", () => {
      hostPort.required = containerPort.required = false;
    });
  }

  const confirmDialog = document.getElementById("dk-confirm-dialog");
  if (confirmDialog) {
    let pendingButton;
    let confirmedButton;
    let committing = false;
    const execute = document.getElementById("dk-confirm-execute");
    document.addEventListener("submit", event => {
      const button = event.submitter;
      if (!button?.dataset.confirm || button === confirmedButton) return;
      event.preventDefault();
      const action = button.dataset.confirm;
      const name = event.target.dataset.subject;
      const description = {
        remove: "删除容器将清除其可写层。已挂载的卷会保留。",
        "remove-image": "此镜像的本地标签也会移除。",
        stop: "该容器提供的服务将停止。",
        restart: "该容器提供的服务会短暂中断。",
      };
      document.getElementById("dk-confirm-title").textContent = action;
      document.getElementById("dk-confirm-copy").textContent = "确定" + action + "「" + name + "」？" + (description[button.value] || "");
      execute.textContent = action;
      pendingButton = button;
      confirmDialog.showModal();
    });
    execute.addEventListener("click", () => {
      if (!pendingButton || committing) return;
      const button = pendingButton;
      const form = button.form;
      committing = true;
      confirmedButton = button;
      if (button.value === "remove" || button.value === "remove-image") {
        const confirmField = document.createElement("input");
        confirmField.type = "hidden";
        confirmField.name = "confirm";
        confirmField.value = "1";
        form.append(confirmField);
      }
      confirmDialog.close();
      form.requestSubmit(button);
      confirmedButton = null;
      committing = false;
    });
    confirmDialog.addEventListener("close", () => { pendingButton = null; });
  }

  const pullForm = document.getElementById("dk-pull-form");
  if (pullForm) {
    pullForm.addEventListener("submit", event => {
      if (pullForm.getAttribute("aria-busy") === "true") { event.preventDefault(); return; }
      pullForm.setAttribute("aria-busy", "true");
      const button = pullForm.querySelector("[type=submit]");
      button.disabled = true;
      button.textContent = "正在拉取…";
      const message = pullForm.querySelector("[role=status]");
      message.hidden = false;
      message.textContent = "正在从 Docker Hub 下载，请稍候。";
      for (const close of pullDialog.querySelectorAll("[data-close]")) close.disabled = true;
    });
    pullDialog.addEventListener("cancel", event => {
      if (pullForm.getAttribute("aria-busy") === "true") event.preventDefault();
    });
  }

  if (importForm) {
    importDialog.addEventListener("cancel", event => { if (importing) event.preventDefault(); });
    importForm.addEventListener("submit", async event => {
      event.preventDefault();
      if (importing) return;
      const file = importForm.elements.archive.files[0];
      if (!file) return;
      feedback.hidden = false;
      feedback.classList.remove("dk-import-error");
      if (file.size < 1024 || file.size > 512 * 1024 * 1024) {
        feedback.textContent = "请选择 1 KiB 至 512 MiB 的镜像归档。";
        feedback.classList.add("dk-import-error");
        return;
      }
      importing = true;
      const controls = importDialog.querySelectorAll("button,input");
      for (const control of controls) control.disabled = true;
      importForm.setAttribute("aria-busy", "true");
      feedback.textContent = "正在上传并导入镜像，请稍候。";
      try {
        const response = await fetch("/modules/docker/import", {
          method: "POST", credentials: "same-origin", body: file,
          headers: {"Content-Type": "application/x-tar", "X-JZ02-CSRF": importForm.dataset.csrf},
        });
        if (response.redirected || response.status === 401) throw new Error("登录会话已结束，请重新登录。");
        const data = await response.json().catch(() => ({}));
        if (!response.ok || !data.ok) throw new Error(data.error || "导入失败，请检查镜像格式和设备剩余空间。");
        location.assign("/modules/docker?tab=images&result=load");
      } catch (error) {
        feedback.textContent = error instanceof TypeError ? "与设备的连接中断，请刷新镜像列表确认结果。" : error.message;
        feedback.classList.add("dk-import-error");
        for (const control of controls) control.disabled = false;
        importForm.removeAttribute("aria-busy");
        importing = false;
      }
    });
  }

  let stats = document.querySelector("[data-live-stats]");
  if (!stats) return;
  const statsMessage = document.createElement("p");
  statsMessage.className = "dk-note";
  statsMessage.hidden = true;
  statsMessage.setAttribute("role", "status");
  stats.after(statsMessage);
  let timer;
  let request;
  function schedule() {
    clearTimeout(timer);
    if (!document.hidden) timer = setTimeout(refresh, 10000);
  }
  async function refresh() {
    if (request || document.hidden) return;
    request = new AbortController();
    const timeout = setTimeout(() => request?.abort(), 10000);
    try {
      const response = await fetch(location.href, {cache: "no-store", signal: request.signal});
      if (response.redirected || response.status === 401) throw new Error("登录会话已结束，请重新登录。");
      if (!response.ok) throw new Error("资源采样暂不可用，将自动重试。");
      const doc = new DOMParser().parseFromString(await response.text(), "text/html");
      const fresh = doc.querySelector("[data-live-stats]");
      if (!fresh) throw new Error("资源状态已更改，请刷新容器详情。");
      stats.replaceWith(fresh);
      stats = fresh;
      statsMessage.hidden = true;
    } catch (error) {
      if (!document.hidden) {
        statsMessage.textContent = error instanceof TypeError || error.name === "AbortError" ? "连接超时，保留上次采样。" : error.message;
        statsMessage.hidden = false;
      }
    } finally {
      clearTimeout(timeout);
      request = null;
      schedule();
    }
  }
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) { clearTimeout(timer); request?.abort(); }
    else schedule();
  });
  window.addEventListener("pagehide", () => { clearTimeout(timer); request?.abort(); });
  window.addEventListener("pageshow", schedule);
  schedule();
})();
