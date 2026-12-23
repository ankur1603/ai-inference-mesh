const devices = document.querySelector("#member-device-rows");
const refreshButton = document.querySelector("#refresh-devices");
const refreshStatus = document.querySelector("#device-refresh-status");
let refreshing = false;

async function refreshDevices() {
  if (refreshing) return;
  refreshing = true;
  const request = new AbortController();
  const timeout = setTimeout(() => request.abort(), 8000);
  try {
    const response = await fetch("/members/devices", { cache: "no-store", signal: request.signal });
    if (!response.ok) throw new Error("Device refresh failed");
    const doc = new DOMParser().parseFromString("<table><tbody>" + await response.text() + "</tbody></table>", "text/html");
    devices.replaceChildren(...doc.querySelector("tbody").childNodes);
    refreshStatus.textContent = "";
  } catch {
    refreshStatus.textContent = "Could not refresh devices. Showing the previous check.";
  } finally {
    clearTimeout(timeout);
    refreshing = false;
  }
}

refreshButton?.addEventListener("click", (event) => {
  event.preventDefault();
  refreshDevices();
});
setInterval(() => {
  if (devices && refreshStatus && !document.hidden) refreshDevices();
}, 15000);

const tunnelRows = document.querySelector("#tunnel-rows");
if (tunnelRows) {
  const status = document.querySelector("#tunnel-refresh");
  async function refreshTunnels() {
    try {
      if (document.hidden) return;
      const response = await fetch("/members/tunnels", { cache: "no-store", redirect: "error", signal: AbortSignal.timeout(8000) });
      if (!response.ok) throw new Error("Refresh failed");
      const doc = new DOMParser().parseFromString(await response.text(), "text/html");
      if (doc.body.innerHTML !== tunnelRows.innerHTML) {
        tunnelRows.replaceChildren(...doc.body.childNodes);
      }
      status.textContent = "Last checked " + new Date().toLocaleTimeString();
    } catch {
      status.textContent = "Could not check WireGuard requests. Retrying…";
    } finally {
      setTimeout(refreshTunnels, 10000);
    }
  }
  refreshTunnels();
}
