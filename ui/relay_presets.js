(() => {
  "use strict";
  for (const editor of document.querySelectorAll("[data-route-editor]")) {
    const form = editor.closest("form");
    const fields = form.elements;
    const preset = editor.querySelector("[data-route-preset]");
    const apply = editor.querySelector("[data-apply-preset]");
    const preview = editor.querySelector("[data-preset-preview]");
    const feedback = editor.querySelector("[data-entry-feedback]");
    const local = editor.querySelector("[data-use-local]");
    const peer = editor.querySelector("[data-use-peer]");
    const generated = new Map();
    const ownPort = fields.namedItem("original_port")?.value;
    const taken = new Set();
    for (const entry of document.querySelectorAll('input[name="original_port"], [data-saved-port]')) {
      const port = Number(entry.dataset.savedPort ?? entry.value);
      if (port && port !== Number(ownPort)) taken.add(port);
    }
    const protectedLAN = editor.closest("[data-lan-protected]")?.dataset.lanProtected === "true";
    const lanIP = editor.closest("[data-relay-local-ip]")?.dataset.relayLocalIp;
    const name = fields.namedItem("name");
    const inputPort = fields.namedItem("public_port");
    const target = fields.namedItem("target_ip");
    const targetPort = fields.namedItem("target_port");
    const management = new Set([22, 8443, 17443]);
    let notice = "";

    function validate() {
      const ip = target.value.trim();
      const parts = ip.split(".");
      const validIPv4 = parts.length === 4 && parts.every(n => /^(0|[1-9][0-9]{0,2})$/.test(n) && Number(n) <= 255);
      const privateIPv4 = validIPv4 && (parts[0] === "127" || parts[0] === "10" ||
        (parts[0] === "192" && parts[1] === "168") || (parts[0] === "172" && +parts[1] >= 16 && +parts[1] <= 31));
      const onDevice = validIPv4 && (parts[0] === "127" || ip === "192.168.68.1" || ip === lanIP);
      const protectedPort = management.has(Number(targetPort.value));
      local.disabled = protectedPort;
      local.title = protectedPort ? "本机 SSH 或管理端口请通过设备管理入口访问。" : "";
      const duplicate = taken.has(Number(inputPort.value));
      const targetError = ip && !privateIPv4 ? "请填写内网或环回 IPv4 地址。" : "";
      const portError = protectedLAN && onDevice && protectedPort ? "局域网直连不允许转发 JZ02 自身的 SSH 或管理端口，请改用其他设备或服务端口。" : "";
      inputPort.setCustomValidity(duplicate ? "已有映射使用这个访客端口，请换一个端口。" : "");
      target.setCustomValidity(targetError);
      targetPort.setCustomValidity(portError);
      // Checking the target always offers the operator a way to correct a manual entry.
      const message = (duplicate && inputPort.validationMessage) || targetError || portError;
      const advice = onDevice && protectedPort ? "开启局域网直连前，需移除此本机管理端口映射。" : "";
      feedback.textContent = message || advice || notice;
      feedback.toggleAttribute("data-error", Boolean(message));
    }
    function nextUnused(start) {
      let port = start;
      while (taken.has(port)) port++;
      return port;
    }
    function selected() {
      return preset.selectedOptions[0];
    }
    function showPreview() {
      const option = selected();
      const active = Boolean(option?.value);
      apply.disabled = !active;
      preview.textContent = active ? `建议访客端口 ${nextUnused(+option.dataset.entry)}，目标端口 ${option.dataset.target}。` : "";
    }
    function suggest(field, value) {
      if (field.value && field.value !== generated.get(field)) return;
      field.value = String(value);
      generated.set(field, field.value);
    }

    preset.addEventListener("change", showPreview);
    apply.addEventListener("click", () => {
      const option = selected();
      if (!option?.value) return;
      suggest(name, option.dataset.name);
      suggest(inputPort, nextUnused(+option.dataset.entry));
      suggest(targetPort, option.dataset.target);
      notice = target.value ? "预设已套用，保留已手动填写的值。" : "请输入运行该服务的设备 IPv4，或选择本机地址。";
      if (option.value === "ssh" && !target.value) notice = "请填写提供 SSH 服务的另一台内网设备的 IPv4。";
      validate();
      if (!target.value) target.focus();
    });
    local.addEventListener("click", () => {
      target.value = "127.0.0.1";
      notice = "目标已设为 JZ02 本机。";
      validate();
    });
    peer.addEventListener("click", () => {
      target.focus();
      target.select();
      notice = "请输入另一台设备的实际内网 IPv4。";
      validate();
    });
    for (const field of [name, inputPort, target, targetPort]) {
      field.addEventListener("input", () => {
        generated.delete(field);
        notice = "";
        validate();
      });
    }
    for (const tools of editor.querySelectorAll("[data-preset-tools]")) tools.hidden = false;
    form.addEventListener("reset", () => setTimeout(() => {
      generated.clear();
      notice = "";
      showPreview();
      validate();
    }));
    showPreview();
    validate();
  }
})();
