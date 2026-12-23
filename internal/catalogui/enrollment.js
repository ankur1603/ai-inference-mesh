"use strict";
(() => {
  const refresh = document.querySelector("[data-enrollment-refresh]");
  if (!refresh) return;
  let editing = false;
  document.addEventListener("input", event => {
    if (event.target.closest("form")) editing = true;
  });
  setInterval(() => {
    if (!editing && !document.hidden && !document.activeElement?.closest("form, details")) {
      window.location.replace(refresh.href);
    }
  }, 3000);
})();
