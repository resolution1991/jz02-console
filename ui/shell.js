(() => {
  "use strict";
  const menu = document.querySelector(".mobile-nav");
  if (!menu) return;
  function closeMenu() {
    if (menu.open) menu.open = false;
  }
  document.addEventListener("pointerdown", event => {
    if (!menu.contains(event.target)) closeMenu();
  });
  document.addEventListener("focusin", event => {
    if (!menu.contains(event.target)) closeMenu();
  });
  document.addEventListener("keydown", event => {
    if (event.key === "Escape" && menu.open) {
      closeMenu();
      menu.querySelector("summary").focus();
    }
  });
  window.matchMedia("(min-width: 761px)").addEventListener("change", closeMenu);
  window.addEventListener("pageshow", closeMenu);
})();
