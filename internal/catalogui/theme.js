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
  window.addEventListener("pageshow", event => { if (event.persisted) sync(); });
  window.addEventListener("storage", e => { if (e.key === key) sync(); });
  document.addEventListener("change", e => {
    if (!e.target.matches("[data-theme-picker]")) return;
    apply(e.target.value);
    try { localStorage.setItem(key, e.target.value); } catch {}
  });
  document.addEventListener("click", e => {
    const settings = document.querySelector("[data-device-settings][open]");
    if (settings && !settings.contains(e.target)) settings.open = false;
  });
  document.addEventListener("keydown", e => {
    if (e.key !== "Escape") return;
    const settings = document.querySelector("[data-device-settings][open]");
    if (!settings) return;
    const focusInSettings = settings.contains(document.activeElement);
    settings.open = false;
    if (focusInSettings) settings.querySelector("summary").focus();
  });
  if (location.pathname === "/catalog/status" && location.hash === "#mesh-chat-title") {
    const url = new URL(location.href);
    if (url.searchParams.get("view") !== "chat") {
      url.searchParams.set("view", "chat");
      location.replace(url);
    }
  }
})();


function watchApprovalCount() {
  const bell = document.querySelector("[data-approval-bell]");
  if (!bell) return;
  const badge = bell.querySelector("[data-approval-count]");
  async function refresh() {
    if (document.hidden) return;
    try {
      const response = await fetch("/approvals/count", {cache: "no-store", signal: AbortSignal.timeout(5000)});
      if (!response.ok) return;
      const {count} = await response.json();
      if (!Number.isSafeInteger(count) || count < 0) return;
      badge.textContent = count;
      badge.hidden = count === 0;
      bell.setAttribute("aria-label", count ? `Approvals, ${count} waiting` : "Approvals");
    } catch {
      // Keep the last verified count while the portal reconnects.
    }
  }
  refresh();
  setInterval(refresh, 15000);
  document.addEventListener("visibilitychange", refresh);
}
if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", watchApprovalCount, {once: true});
else watchApprovalCount();
