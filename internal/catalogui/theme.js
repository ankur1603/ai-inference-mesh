(() => {
  const key = "mesh.appearance";
  const choices = ["system", "light", "dark"];
  function apply(value) {
    const theme = choices.includes(value) ? value : "system";
    document.documentElement.dataset.theme = theme;
    const picker = document.querySelector("[data-theme-picker]");
    if (picker) picker.value = theme;
  }
  function sync() {
    let theme = "system";
    try { theme = localStorage.getItem(key); } catch {}
    apply(theme);
  }
  sync();
  document.addEventListener("DOMContentLoaded", sync);
  window.addEventListener("storage", e => { if (e.key === key) sync(); });
  document.addEventListener("change", e => {
    if (!e.target.matches("[data-theme-picker]")) return;
    apply(e.target.value);
    try { localStorage.setItem(key, e.target.value); } catch {}
  });
  if (location.pathname === "/catalog/status" && location.hash === "#mesh-chat-title") {
    const url = new URL(location.href);
    if (url.searchParams.get("view") !== "chat") {
      url.searchParams.set("view", "chat");
      location.replace(url);
    }
  }
})();
