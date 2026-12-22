(() => {
  "use strict";
  const byID = id => document.getElementById(id);
  const form = byID("led-editor");
  if (!form) return;

  // Recheck once at expiry. Do not reload the form or discard ongoing edits.
  function paintStatus(panel) {
    panel.querySelectorAll("[data-color]").forEach(dot => { dot.style.color = dot.dataset.color; });
    const remaining = Number(panel.dataset.remaining);
    if (remaining <= 0) return;
    const expiry = panel.querySelector(".led-expiry");
    const end = Date.now() + remaining;
    function countdown() {
      const left = end - Date.now();
      if (left <= 0) {
        expiry.textContent = "正在更新…";
        refresh();
      } else {
        expiry.textContent = "剩余 " + Math.ceil(left / 1000) + " 秒";
        setTimeout(countdown, Math.min(left, 1000));
      }
    }
    async function refresh() {
      try {
        const response = await fetch("/modules/led?part=live", { redirect: "error", signal: AbortSignal.timeout(5000) });
        if (!response.ok) throw Error();
        const doc = new DOMParser().parseFromString(await response.text(), "text/html");
        const next = doc.getElementById("led-live");
        if (!next) throw Error();
        panel.replaceWith(next);
        paintStatus(next);
      } catch {
        panel.textContent = "显示时限已到，请刷新状态确认当前灯效。";
      }
    }
    countdown();
  }
  paintStatus(byID("led-live"));
  document.querySelectorAll(".led-guide [data-color]").forEach(dot => { dot.style.color = dot.dataset.color; });

  const controls = byID("led-controls");
  const colors = byID("led-colors");
  const swatches = [...byID("led-swatches").children];
  const brightness = byID("led-brightness");
  const period = byID("led-period");
  const speed = byID("led-speed");
  const add = byID("led-add");
  const isGradient = () => form.elements.effect.value === "gradient";
  const points = () => [...colors.querySelectorAll(".led-hex")].map(input => input.value);
  const defaults = swatches.map(button => button.dataset.color);
  let palette = colors.dataset.initial.trim().split(" ");
  if (form.elements.effect.value === "off") palette = [defaults[0]];
  let selected = 0;
  const periods = new Map([[form.elements.effect.value, period.value]]);

  function update() {
    const list = points();
    const active = list[selected]?.toUpperCase();
    swatches.forEach(button => button.setAttribute("aria-pressed", String(button.dataset.color === active)));
    [...colors.children].forEach((row, i) => row.classList.toggle("selected", selected === i));
    add.disabled = list.length >= 8;
    byID("led-level").value = brightness.value + "%";
    const distinct = new Set(list.map(c => c.toUpperCase()));
    const basic = distinct.size === 1 && defaults.includes(active) && brightness.value === "100";
    const dim = list.some(c => {
      if (!/^#[0-9a-f]{6}$/i.test(c)) return false;
      const peak = Math.max(...c.slice(1).match(/../g).map(v => parseInt(v, 16)));
      return peak > 0 && peak * Number(brightness.value) < 255 * 12;
    });
    let hint = "当前设置需要软件调光。长期使用时，选择 100% 亮度的快捷色常亮或闪烁更省资源。";
    if (basic && form.elements.effect.value !== "breathe") hint = "当前设置无需软件调光。";
    if (dim) hint = "低亮度保护已启用。过暗的颜色会自动提亮，实际效果请以主机预览为准。";
    if (distinct.size === 1 && active === "#000000") hint = "全部颜色为黑色，指示灯将保持熄灭。";
    byID("led-cost").textContent = hint;
    const strip = byID("led-strip");
    strip.style.background = isGradient() && list.every(c => /^#[0-9a-f]{6}$/i.test(c))
      ? "linear-gradient(90deg, " + [...list, list[0]].join(", ") + ")" : "";
  }

  function drawRows() {
    colors.replaceChildren();
    const count = isGradient() ? palette.length : 1;
    for (let i = 0; i < count; i++) {
      const row = byID("led-row").content.firstElementChild.cloneNode(true);
      const order = row.querySelector(".led-order");
      const picker = row.querySelector(".led-picker");
      const hex = row.querySelector(".led-hex");
      const remove = row.querySelector(".led-remove");
      const label = isGradient() ? "第 " + (i + 1) + " 种颜色" : "自定义颜色";
      order.textContent = String(i + 1).padStart(2, "0");
      order.hidden = !isGradient();
      picker.setAttribute("aria-label", label);
      hex.setAttribute("aria-label", label + "十六进制值");
      remove.setAttribute("aria-label", "移除" + label);
      remove.hidden = count <= 2;
      hex.value = palette[i];
      picker.value = palette[i];
      row.addEventListener("focusin", () => { selected = i; update(); });
      picker.addEventListener("input", () => {
        selected = i;
        hex.value = palette[i] = picker.value.toUpperCase();
        update();
      });
      hex.addEventListener("input", () => {
        if (hex.validity.valid) picker.value = palette[i] = hex.value.toUpperCase();
        update();
      });
      remove.addEventListener("click", () => {
        palette.splice(i, 1);
        selected = Math.min(i, palette.length - 1);
        drawRows();
        colors.children[selected].querySelector(".led-hex").focus();
      });
      colors.append(row);
    }
    update();
  }
  swatches.forEach(button => {
    button.style.color = button.dataset.color;
    button.addEventListener("click", () => {
      const picker = colors.children[selected].querySelector(".led-picker");
      picker.value = button.dataset.color;
      picker.dispatchEvent(new Event("input"));
    });
  });
  add.addEventListener("click", () => {
    if (palette.length >= 8) return;
    selected = palette.length;
    palette.push(defaults[selected % defaults.length]);
    drawRows();
    colors.children[selected].querySelector(".led-hex").focus();
  });

  function changeMode() {
    const mode = form.querySelector("input[name=effect]:checked");
    const { min, max, default: initial } = mode.dataset;
    const off = mode.value === "off";
    controls.disabled = controls.hidden = off;
    byID("led-off").hidden = !off;
    byID("led-gradient").hidden = !isGradient();
    byID("led-color-title").textContent = isGradient() ? "渐变顺序" : "颜色";
    if (isGradient() && palette.length === 1) {
      palette.push("#00FF00", "#0000FF");
    }
    byID("led-rate").hidden = max === "0";
    for (const input of [period, speed]) {
      input.min = min;
      input.max = max;
      input.value = periods.get(mode.value) || initial;
    }
    byID("led-time-hint").textContent = "每轮 " + min + "～" + max + " 毫秒，数值越小越快。";
    selected = 0;
    drawRows();
  }
  form.querySelectorAll("[name=effect]").forEach(input => input.addEventListener("change", changeMode));
  speed.addEventListener("input", () => {
    period.value = speed.value;
    periods.set(form.elements.effect.value, period.value);
  });
  period.addEventListener("input", () => {
    if (period.validity.valid) {
      speed.value = period.value;
      periods.set(form.elements.effect.value, period.value);
    }
  });
  brightness.addEventListener("input", update);
  changeMode();
  form.hidden = false;

  const review = byID("led-review");
  function confirmChange(event) {
    const button = event.submitter;
    if (button?.value === "preview") return;
    const target = event.currentTarget;
    if (target.elements.confirm?.value === "1") return;
    event.preventDefault();
    if (!button) return;
    const reset = button.value === "reset";
    byID("led-prompt").textContent = reset ? "恢复默认灯效？" : "应用此灯效？";
    const summary = form.querySelector("input[name=effect]:checked + span").textContent;
    review.querySelector("p").textContent = reset
      ? "将清除手动设置并结束预览，恢复自动指示。"
      : summary + (controls.hidden ? "" : " · " + brightness.value + "%" +
        (period.value === "0" ? "" : " · " + period.value + " 毫秒") + "\n" + points().join(" → ")) +
        "\n应用后结束预览。操作、事件和告警可暂时覆盖此设置，设备或灯控服务重启后恢复默认。";
    review.returnValue = "cancel";
    review.onclose = () => {
      if (review.returnValue !== "accept") return;
      const approved = document.createElement("input");
      approved.type = "hidden";
      approved.name = "confirm";
      approved.value = "1";
      target.append(approved);
      target.requestSubmit(button);
      approved.remove();
    };
    review.showModal();
  }
  form.addEventListener("submit", confirmChange);
  byID("led-reset").addEventListener("submit", confirmChange);
})();
