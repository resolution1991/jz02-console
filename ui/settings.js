(() => {
  "use strict";
  const review = document.querySelector("#config-review");
  const encoder = new TextEncoder();
  const webPasswordHint = "请输入单行密码，至少 8 个字符，最多 128 个 UTF-8 字节。";
  let reviewForm;
  let approvedForm;

  const loginForm = document.querySelector('form[action="/login"]');
  if (loginForm && location.hash) {
    const action = new URL(loginForm.action);
    action.hash = location.hash;
    loginForm.action = action.href;
  }

  // Expand a linked configuration without a second request to the device.
  function openLinkedSection() {
    if (!["#wifi", "#ssh", "#admin"].includes(location.hash)) return;
    const section = document.getElementById(location.hash.slice(1));
    if (section) section.open = true;
  }
  openLinkedSection();
  window.addEventListener("hashchange", openLinkedSection);

  document.querySelectorAll("input[data-reveal]").forEach((input) => {
    const wrap = document.createElement("div");
    wrap.className = "config-password-wrap";
    input.before(wrap);
    const toggle = document.createElement("button");
    toggle.type = "button";
    toggle.setAttribute("aria-controls", input.id);
    const label = input.labels[0].textContent.replace("可选", "").trim();
    // Keep the accessible name constant for an aria-pressed toggle.
    toggle.setAttribute("aria-label", "显示" + label);
    toggle.setAttribute("aria-pressed", "false");
    toggle.textContent = "显示";
    toggle.addEventListener("click", () => {
      const show = input.type === "password";
      input.type = show ? "text" : "password";
      toggle.textContent = show ? "隐藏" : "显示";
      toggle.setAttribute("aria-pressed", String(show));
    });
    wrap.append(input, toggle);
  });

  const setupToken = document.querySelector("#setup-token");
  if (setupToken) {
    const identity = document.querySelector("#setup-identity");
    const account = document.querySelector("#setup-account");
    const next = document.querySelector("#setup-next");
    const back = document.querySelector("#setup-back");
    function showStep(first) {
      identity.hidden = !first;
      account.hidden = first;
      account.disabled = first;
      next.hidden = false;
      back.hidden = false;
    }
    next.addEventListener("click", () => {
      validate(setupToken.form);
      if (!setupToken.reportValidity()) return;
      showStep(false);
      document.querySelector("#setup-username").focus();
    });
    setupToken.addEventListener("keydown", (event) => {
      if (event.key === "Enter") { event.preventDefault(); next.click(); }
    });
    back.addEventListener("click", () => { showStep(true); setupToken.focus(); });
    showStep(true);
  }

  const sshAction = document.querySelector("#ssh-action");
  if (sshAction) {
    const username = document.querySelector("#ssh-username");
    const old = username.dataset.current;
    let newName = username.value !== old && username.value !== "root" ? username.value : "";
    sshAction.value = username.value === "root" ? "root" : username.value === old ? "current" : "new";
    sshAction.closest(".config-picker").hidden = false;
    function chooseSSH() {
      const mode = sshAction.value;
      if (!username.readOnly && username.value !== "root" && username.value !== old) newName = username.value;
      username.value = mode === "root" ? "root" : mode === "current" ? old : newName;
      username.readOnly = mode !== "new";
      username.closest(".config-field").hidden = username.readOnly;
      document.querySelector("#ssh-effect").textContent = mode === "root" ? "这会更新 Linux 超级用户 root 的 SSH 密码。"
        : mode === "current" ? "专用账户 " + old + " 的下次登录将使用新密码。"
        : old && old !== "root" ? "保存后，原专用账户 " + old + " 将被锁定，家目录保留。" : "新建的专用账户没有 sudo 权限。";
      username.setCustomValidity("");
    }
    sshAction.addEventListener("change", chooseSSH);
    chooseSSH();
  }
  const adminAction = document.querySelector("#admin-action");
  if (adminAction) {
    const username = document.querySelector("#admin-username");
    const password = document.querySelector("#admin-password");
    const confirm = document.querySelector("#admin-confirm");
    let draftName = username.value;
    // On a failed save the server returns the selected operation, never secrets.
    adminAction.value = adminAction.dataset.mode || "username";
    adminAction.closest(".config-picker").hidden = false;
    password.closest(".config-field").querySelector("label span").hidden = true;
    document.querySelector("#admin-password-hint").textContent = webPasswordHint;
    function chooseAdmin() {
      const editName = adminAction.value !== "password";
      const editPassword = adminAction.value !== "username";
      if (!username.readOnly) draftName = username.value;
      username.value = editName ? draftName : username.dataset.current;
      username.readOnly = !editName;
      username.closest(".config-field").hidden = !editName;
      for (const field of [password, confirm]) {
        field.closest(".config-field").hidden = !editPassword;
        field.disabled = !editPassword;
        field.required = editPassword;
        if (!editPassword) field.value = "";
      }
      validate(username.form);
    }
    adminAction.addEventListener("change", chooseAdmin);
    chooseAdmin();
  }

  function gatewayError(value) {
    const parts = value.split(".");
    if (parts.length !== 4 || !parts.every((part) => /^(0|[1-9]\d{0,2})$/.test(part) && Number(part) <= 255))
      return "请输入有效的 IPv4 地址。";
    const [a, b, c, d] = parts.map(Number);
    const privateIP = a === 10 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168);
    if (!privateIP || d === 0 || d === 255) return "请使用私有 /24 网段中的可用主机地址。";
    if (a === 192 && b === 168 && c === 68) return "该网段已用于 USB 管理，请选择其他网段。";
    return "";
  }

  function validate(form) {
    for (const field of form.querySelectorAll("input:not([type='hidden'])")) {
      let error = "";
      const value = field.value;
      if (value) {
        const size = encoder.encode(value).byteLength;
        if (field.id === "setup-token" && !/^[A-Za-z0-9_-]{43}$/.test(value)) {
          error = "请输入部署人员提供的 43 位初始化令牌。";
        } else if (field.id === "ssh-username" && sshAction?.value === "new" && (value === "root" || value === field.dataset.current)) {
          error = "请输入新的专用 SSH 账户名。";
        } else if (field.dataset.password === "web" && (size > 128 || Array.from(value).length < 8 || /[\0\r\n]/.test(value))) {
          error = webPasswordHint;
        } else if (field.dataset.password === "ssh" && (size < 12 || size > 128 || /[:\p{C}]/u.test(value))) {
          error = "请输入 12–128 个 UTF-8 字节的密码，并去掉冒号和控制字符。";
        } else if (field.dataset.password === "wifi" && !/^(?:[\x20-\x7e]{8,63}|[0-9a-fA-F]{64})$/.test(value)) {
          error = "热点密码须为 8–63 个可打印 ASCII 字符或 64 位十六进制密钥。";
        } else if (field.id === "wifi-ssid" && (!value.trim() || size > 32 || /\p{C}/u.test(value))) {
          error = "请填写 1–32 个 UTF-8 字节的热点名称，并去掉控制字符。";
        } else if (field.id === "wifi-gateway") {
          error = gatewayError(value);
        }
      }
      if (field.dataset.match) {
        const first = document.getElementById(field.dataset.match);
        field.required = first.required || Boolean(first.value);
        if (value && value !== first.value) error = "两次输入的密码不一致。";
      }
      field.setCustomValidity(error);
      if (field.getAttribute("aria-invalid") === "true") fieldError(field);

    }
  }

  function fieldError(field) {
    if (!field.id || !field.closest(".config-field")) return;
    const id = field.id + "-error";
    let note = document.getElementById(id);
    if (!note) {
      note = document.createElement("p");
      note.id = id;
      note.className = "input-error";
      field.closest(".config-field").append(note);
      field.setAttribute("aria-describedby", [field.getAttribute("aria-describedby"), id].filter(Boolean).join(" "));
    }
    field.setAttribute("aria-invalid", String(!field.validity.valid));
    note.hidden = field.validity.valid;
    note.textContent = field.validity.valid ? "" : field.validationMessage;
  }

  function reviewText(form) {
    const fields = form.elements;
    switch (form.dataset.review) {
      case "wifi":
        return "热点名称　" + fields.ssid.value + "\n管理地址　https://" + fields.gateway.value + ":8443/\n热点密码　" +
          (fields.password.value ? "使用新密码" : "沿用现有密码") + "\n\n应用后，请重新连接热点并通过上述地址访问管理台。";
      case "ssh": {
        const user = fields.username.value;
        const old = fields.username.dataset.current;
        if (user === "root") return "将更新 root 的 SSH 密码。下次 SSH 登录时请使用新密码。";
        if (user === old) return "将更新 SSH 账户 " + user + " 的密码。";
        return "将创建专用 SSH 账户 " + user + "。" +
          (old && old !== "root" ? "旧专用账户 " + old + " 将被锁定，家目录保留。" : "该账户没有 sudo 权限。");
      }
      case "admin":
        return "管理用户名　" + fields.username.value + "\n管理密码　" + (fields.password.value ? "使用新密码" : "沿用现有密码") +
          "\n\n其他设备上的管理台会话将失效。";
    }
  }

  const reconnect = document.querySelector("#wifi-reconnect");
  const recoveryKey = "jz02-pending-hotspot";
  function rememberGateway(gateway) {
    try {
      if (gateway) sessionStorage.setItem(recoveryKey, JSON.stringify({gateway, at: Date.now()}));
      else sessionStorage.removeItem(recoveryKey);
    } catch { /* Still show the recovery instructions when storage is unavailable. */ }
  }
  function showReconnect(title, detail, gateway, confirmed = false) {
    reconnect.hidden = false;
    document.querySelector("#wifi-progress").textContent = title;
    document.querySelector("#wifi-reconnect-instructions").textContent = detail;
    document.querySelector("#wifi-address-label").textContent = confirmed ? "已保存的管理地址" : "拟用管理地址";
    const target = document.querySelector("#wifi-target");
    target.href = "https://" + gateway + ":8443/";
    target.textContent = target.href;
  }
  if (reconnect) {
    try {
      const pending = JSON.parse(sessionStorage.getItem(recoveryKey));
      if (pending && Date.now() - pending.at < 600000 && typeof pending.gateway === "string" && !gatewayError(pending.gateway)) {
        showReconnect("上次热点变更的结果待核实", "通过新热点或 USB 打开管理台，检查当前热点名称和网关。", pending.gateway);
      } else rememberGateway("");
    } catch { rememberGateway(""); }
    const readAgain = document.querySelector("#wifi-read-again");
    readAgain.addEventListener("click", (event) => {
      if (location.href === readAgain.href) {
        event.preventDefault();
        location.reload();
      }
    });
    document.querySelector("#wifi-dismiss").addEventListener("click", () => {
      rememberGateway("");
      reconnect.hidden = true;
      document.querySelector("#wifi summary").focus();
    });
  }

  // A hotspot change can interrupt the very connection carrying the reply.
  // Keep this GET document on screen until the operator follows a reconnect link.
  async function applyHotspot(form) {
    const fields = form.elements;
    const gateway = fields.gateway.value;
    const ssid = fields.ssid.value;
    const body = new URLSearchParams(new FormData(form));
    const fieldset = form.querySelector("fieldset");
    fieldset.disabled = true;
    fields.password.value = "";
    fields.current_password.value = "";
    const oldError = form.querySelector("[role=alert]");
    if (oldError) oldError.hidden = true;
    const dismiss = document.querySelector("#wifi-dismiss");
    dismiss.disabled = true;
    rememberGateway(gateway);
    showReconnect("正在应用热点配置", "设备可能短暂断开。请连接热点 " + ssid + " 后，通过下方地址核对结果。", gateway);
    reconnect.focus();
    const controller = new AbortController();
    const timeout = window.setTimeout(() => controller.abort(), 35000);
    try {
      const response = await fetch(form.action, {
        method: "POST", body, credentials: "same-origin", redirect: "manual",
        headers: {Accept: "application/json"}, signal: controller.signal
      });
      if (response.type === "opaqueredirect") {
        rememberGateway("");
        location.assign("/login?next=%2Fsettings");
        return;
      }
      const result = await response.json();
      if (!response.ok || result.ok !== true) {
        if (response.status === 503 || response.status >= 500) throw new Error("unconfirmed");
        rememberGateway("");
        reconnect.hidden = true;
        let error = oldError;
        if (!error) { error = document.createElement("p"); error.className = "form-state form-error"; error.setAttribute("role", "alert"); form.prepend(error); }
        error.hidden = false;
        error.tabIndex = -1;
        error.textContent = result.error || "热点配置未保存。请核对后重试。";
        error.focus();
        return;
      }
      rememberGateway("");
      fields.ssid.dataset.current = ssid;
      fields.gateway.dataset.current = gateway;
      fields.ssid.defaultValue = ssid;
      fields.gateway.defaultValue = gateway;
      document.querySelector("#wifi-saved-summary").textContent = ssid + " / " + gateway;
      let savedGateway = "";
      if (result.reconnect) {
        const address = new URL(result.reconnect);
        if (address.href === "https://" + address.hostname + ":8443/" && !gatewayError(address.hostname)) savedGateway = address.hostname;
      }
      showReconnect("热点配置已保存", "请重新连接热点 " + ssid + "。", savedGateway || gateway, Boolean(savedGateway));
      document.querySelector("#wifi").open = false;
    } catch {
      showReconnect("连接中断，保存结果待核实", "请先重新连接热点 " + ssid + "，然后打开拟用地址核对。若无法打开，可通过 USB 检查设备。", gateway);
    } finally {
      window.clearTimeout(timeout);
      fieldset.disabled = false;
      dismiss.disabled = false;
    }
  }

  const forms = document.querySelectorAll(".config-form");
  forms.forEach((form) => {
    const submit = form.querySelector("button[type=submit]");
    const label = submit.textContent;
    form.addEventListener("invalid", (event) => fieldError(event.target), true);
    form.addEventListener("focusout", (event) => {
      if (event.target instanceof HTMLInputElement && event.target.value) fieldError(event.target);
    });
    form.addEventListener("input", () => validate(form));
    form.addEventListener("change", () => validate(form));
    form.addEventListener("submit", (event) => {
      validate(form);
      if (!form.reportValidity()) {
        event.preventDefault();
        return;
      }
      if (form.dataset.review === "wifi" && form.elements.ssid.value === form.elements.ssid.dataset.current &&
          form.elements.gateway.value === form.elements.gateway.dataset.current && !form.elements.password.value) {
        event.preventDefault();
        form.elements.ssid.setCustomValidity("请修改热点名称、网关或密码后再保存。");
        form.elements.ssid.reportValidity();
        return;
      }
      if (form.dataset.review === "admin" && form.elements.username.value === form.elements.username.dataset.current && !form.elements.password.value) {
        event.preventDefault();
        form.elements.username.setCustomValidity("请修改用户名或填写新密码。");
        form.elements.username.reportValidity();
        return;
      }
      if (form.dataset.review && approvedForm !== form) {
        const message = reviewText(form);
        if (review && typeof review.showModal === "function") {
          event.preventDefault();
          reviewForm = form;
          review.querySelector("#review-title").textContent = "核对" + ({wifi:"热点配置", ssh:"SSH 配置", admin:"管理账户"})[form.dataset.review];
          review.querySelector("#review-body").textContent = message;
          review.returnValue = "";
          review.showModal();
          return;
        }
        if (!window.confirm(message)) {
          event.preventDefault();
          return;
        }
      }
      approvedForm = undefined;
      if (form.dataset.review === "wifi" && window.fetch && window.AbortController) {
        event.preventDefault();
        applyHotspot(form);
        return;
      }
      submit.disabled = true;
      submit.textContent = form.dataset.busy;
    });
    window.addEventListener("pageshow", (event) => {
      if (event.persisted) {
        approvedForm = undefined;
        submit.disabled = false;
        submit.textContent = label;
      }
    });
  });
  if (review) review.addEventListener("close", () => {
    const form = reviewForm;
    reviewForm = undefined;
    if (review.returnValue === "save" && form) {
      approvedForm = form;
      form.requestSubmit();
      approvedForm = undefined;
    }
  });
})();
