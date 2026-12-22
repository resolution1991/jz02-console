(() => {
  "use strict";
  for (const button of document.querySelectorAll("[data-copy-address]")) {
    const group = button.closest(".relay-copy");
    const endpoint = group.querySelector("[data-endpoint]");
    const status = group.querySelector("[data-copy-status]");
    button.hidden = false;
    button.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(endpoint.textContent);
        status.textContent = "地址已复制。";
      } catch {
        const range = document.createRange();
        range.selectNodeContents(endpoint);
        const selection = window.getSelection();
        selection.removeAllRanges();
        selection.addRange(range);
        let copied = false;
        try { copied = document.execCommand("copy"); } catch { /* Manual selection remains available. */ }
        status.textContent = copied ? "地址已复制。" : "已选中地址，请手动复制。";
      }
    });
  }

  // Both native forms change one radio, including submissions via Enter.
  const forms = [...document.querySelectorAll("form.relay-mode")];
  let switching = false;
  for (const form of forms) {
    form.addEventListener("submit", event => {
      if (switching) {
        event.preventDefault();
        return;
      }
      switching = true;
      for (const peer of forms) peer.querySelector("button[type=submit]").disabled = true;
      const progress = form.querySelector("[data-link-progress]");
      progress.hidden = false;
      progress.textContent = "正在切换上联，请等待网络就绪或系统回退。如连接中断，可通过 USB 查看结果。";
    });
  }
  window.addEventListener("pageshow", event => {
    if (!event.persisted) return;
    switching = false;
    for (const form of forms) {
      form.querySelector("button[type=submit]").disabled = false;
      const progress = form.querySelector("[data-link-progress]");
      progress.hidden = true;
      progress.textContent = "";
      const password = form.querySelector("input[type=password]");
      if (password) password.value = "";
    }
  });
})();
