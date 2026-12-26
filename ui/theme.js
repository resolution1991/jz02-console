(() => {
  "use strict";
  const key = "jz02.theme";
  const root = document.documentElement;
  const color = document.querySelector('meta[name="theme-color"]');
  const icon = document.querySelector('link[rel="icon"]');
  const darkIcon = icon.href;
  let mode = "dark";
  let timer;
  let picker;

  function apply() {
    clearTimeout(timer);
    let theme = mode;
    if (mode === "auto") {
      const now = new Date();
      const hour = now.getHours();
      theme = hour >= 6 && hour < 18 ? "light" : "dark";
      const next = new Date(now);
      if (hour >= 18) next.setDate(next.getDate() + 1);
      next.setHours(theme === "light" ? 18 : 6, 0, 0, 0);
      timer = setTimeout(apply, next - now);
    }
    if (root.dataset.theme !== theme) {
      root.dataset.theme = theme;
      color.content = theme === "light" ? "#ffffff" : "#0e0c0e";
      icon.href = theme === "light" ? "/assets/icon-light.svg?v=1" : darkIcon;
    }
    if (!picker) return;
    const toggle = picker.querySelector(".theme-toggle");
    for (const option of picker.querySelectorAll("[data-mode]")) {
      const selected = option.dataset.mode === mode;
      option.setAttribute("aria-pressed", String(selected));
      if (selected) {
        toggle.replaceChildren(option.firstElementChild.cloneNode(true));
        toggle.setAttribute("aria-label", "切换主题，当前为" + option.querySelector("span:not([aria-hidden])").textContent);
      }
    }
  }

  function restore() {
    try {
      const saved = localStorage.getItem(key);
      mode = saved === "light" || saved === "auto" ? saved : "dark";
    } catch { /* Browser storage may be disabled. */ }
    apply();
  }

  // Run in the head so the first paint already uses the saved palette.
  restore();
  window.addEventListener("storage", event => {
    if (event.key === key || event.key === null) restore();
  });
  window.addEventListener("pageshow", event => {
    if (event.persisted) restore();
  });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden && mode === "auto") apply();
  });

  document.addEventListener("DOMContentLoaded", () => {
    picker = document.querySelector(".theme-picker");
    if (!picker) return;
    const toggle = picker.querySelector(".theme-toggle");
    const options = picker.querySelector("#theme-options");
    function show(open) {
      options.hidden = !open;
      toggle.setAttribute("aria-expanded", String(open));
    }
    apply();
    picker.hidden = false;

    picker.addEventListener("pointerenter", event => {
      if (event.pointerType === "mouse") show(true);
    });
    picker.addEventListener("pointerleave", event => {
      if (event.pointerType === "mouse" && !options.contains(document.activeElement)) show(false);
    });
    toggle.addEventListener("click", event => {
      // A mouse click may follow the hover that already opened the picker.
      show(options.hidden || event.pointerType === "mouse");
    });
    options.addEventListener("click", event => {
      const option = event.target.closest("[data-mode]");
      if (!option) return;
      mode = option.dataset.mode;
      try { localStorage.setItem(key, mode); } catch { /* Keep the choice for this page. */ }
      apply();
      show(false);
      toggle.focus({ preventScroll: true });
    });
    document.addEventListener("pointerdown", event => {
      if (!picker.contains(event.target)) show(false);
    });
    picker.addEventListener("focusout", event => {
      if (!picker.contains(event.relatedTarget)) show(false);
    });
    document.addEventListener("keydown", event => {
      if (event.key === "Escape" && !options.hidden) {
        show(false);
        if (picker.contains(document.activeElement)) toggle.focus();
      }
    });
  });
})();
