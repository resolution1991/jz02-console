(() => {
  "use strict";

  // Navigating to an identical URL with a fragment is a same-document jump.
  // Explicit refresh must request the page again, preserving the device view.
  for (const link of document.querySelectorAll(".page-header .refresh, [data-refresh]")) {
    link.addEventListener("click", event => {
      const target = new URL(link.href);
      if (event.button || event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return;
      if (target.pathname === location.pathname && target.search === location.search) {
        event.preventDefault();
        location.reload();
      }
    });
  }

  // A browser may reach the loopback listener through an arbitrary ADB port.
  const current = document.getElementById("current-entry");
  if (current) {
    current.querySelector(".dv-copy-source").textContent = location.origin + "/";
    current.hidden = false;
  }

  for (const button of document.querySelectorAll("[data-copy]")) {
    button.hidden = false;
    button.addEventListener("click", async () => {
      const source = button.parentElement.querySelector(".dv-copy-source");
      const notice = document.getElementById(button.closest("dialog") ? "unit-copy-notice" : "network-copy-notice");
      const content = source.textContent.trim();
      try {
        await navigator.clipboard.writeText(content);
        notice.textContent = "已复制" + (button.closest("dialog") ? "命令。" : "管理地址。");
      } catch {
        const range = document.createRange();
        range.selectNodeContents(source);
        const selection = window.getSelection();
        selection.removeAllRanges();
        selection.addRange(range);
        notice.textContent = "浏览器未允许直接复制，内容已选中，可手动复制。";
      }
    });
  }
})();
