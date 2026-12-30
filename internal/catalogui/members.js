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
    const query = new URL(refreshButton.href).search;
    const response = await fetch("/members/devices" + query, { cache: "no-store", signal: request.signal });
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

document.querySelector("#copy-requester-link")?.addEventListener("click", async () => {
  const link = document.querySelector("#requester-join-link");
  const status = document.querySelector("#requester-copy-status");
  try {
    await navigator.clipboard.writeText(link.value);
    status.textContent = "Join link copied.";
  } catch {
    link.focus();
    link.select();
    status.textContent = "The link is selected. Copy it using your browser.";
  }
});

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

const networkReport = document.querySelector("#network-report");
if (networkReport) {
  const notice = document.querySelector("#network-refresh");
  async function refreshNetwork() {
    try {
      if (document.hidden || networkReport.contains(document.activeElement)) return;
      const response = await fetch(location.href, { cache: "no-store", redirect: "error", signal: AbortSignal.timeout(10000) });
      if (!response.ok) throw new Error("Network refresh failed");
      const doc = new DOMParser().parseFromString(await response.text(), "text/html");
      const next = doc.querySelector("#network-report");
      if (!next) throw new Error("Missing network report");
      networkReport.replaceChildren(...next.childNodes);
      notice.textContent = "";
    } catch {
      notice.textContent = "Could not update network health. Showing the previous check.";
    } finally {
      setTimeout(refreshNetwork, 30000);
    }
  }
  setTimeout(refreshNetwork, 30000);
}
