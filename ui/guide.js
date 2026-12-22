(() => {
  const button = document.getElementById("copy-example");
  if (!button) return;
  const code = document.getElementById("module-example");
  const result = document.getElementById("copy-result");
  button.hidden = false;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(code.textContent);
      result.textContent = "代码已复制。";
    } catch {
      const range = document.createRange();
      range.selectNodeContents(code);
      const selection = window.getSelection();
      selection.removeAllRanges();
      selection.addRange(range);
      result.textContent = "已选中代码，可使用系统复制。";
    }
  });
})();
