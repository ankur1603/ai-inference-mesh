"use strict";
(() => {
  const boxes = [...document.querySelectorAll("[data-summary], [data-live-model]")];
  if (!boxes.length) return;
  const element = (tag, text, cls) => {
    const node = document.createElement(tag);
    if (cls) node.className = cls;
    if (text) node.textContent = text;
    return node;
  };
  const size = n => n >= 2 ** 30 ? (n / 2 ** 30).toFixed(2) + " GiB" :
    n >= 2 ** 20 ? (n / 2 ** 20).toFixed(1) + " MiB" : Math.ceil(n / 1024) + " KiB";

  function activity(worker, entry) {
    const s = entry.stage;
    const labels = {claimed:"Assigned", preparing:"Checking cache", downloading:"Downloading",
      prepared:s.reason === "verified_cache" ? "Cached · loading" : "Downloaded · loading",
      failed:"Failed", transfer_incomplete:"Download interrupted", cached:"Cached", draining:"Unloading",
      evicted:"Cache reclaimed"};
    if (!Object.hasOwn(labels, s.action)) return null;
    const age = Date.now() - Date.parse(entry.time);
    if (!Number.isFinite(age) || age > 300000 || age < -60000) return null;
    const stale = age > 30000;
    let text = worker + " · " + (stale ? "Last report · " : "") + labels[s.action];
    if (s.action === "failed" && s.reason) text += " · " + s.reason.replaceAll("_", " ");
    const bytes = s.transfer_bytes || 0, total = s.expected_bytes || 0, reused = s.reused_bytes || 0;
    const downloading = s.action === "downloading";
    const known = downloading && total > 0 && bytes <= total;
    if (bytes || reused) text += " · " + size(bytes + reused);
    if (known) text += " of ~" + size(total + reused) + " · " + Math.min(99, Math.floor(100 * (bytes + reused) / (total + reused))) + "%";
    if (reused) text += " · " + size(reused) + " verified from previous download";
    if (stale) text += " · " + Math.floor(age / 1000) + "s ago";
    const line = element("div", text, "transfer-line");
    if (downloading && !stale) {
      const bar = element("progress");
      bar.setAttribute("aria-label", worker + " stage download");
      if (known) { bar.max = total + reused; bar.value = bytes + reused; }
      line.append(bar);
    }
    return line;
  }

  async function request(url) {
    const response = await fetch(url, {cache:"no-store", signal:AbortSignal.timeout(16000)});
    if (!response.ok || response.redirected) throw Error("Status unavailable");
    return response;
  }

  async function refresh(box, snapshot) {
    const summary = box.hasAttribute("data-summary");
    const name = box.dataset.summary || box.dataset.liveModel;
    const model = [...snapshot.querySelectorAll("[data-live-model]")].find(node =>
      node.dataset.liveModel === name && node.dataset.bundle === box.dataset.bundle);
    if (!model) throw Error("Catalog changed");
    const stages = [...model.querySelectorAll("[data-rank]")];
    const pending = stages.filter(node => node.querySelector("[data-transfer]") &&
      !["Ready","Busy"].includes(node.dataset.state));
    if (pending.length) {
      const query = new URLSearchParams({model:name, bundle:box.dataset.bundle, rank:"0", format:"progress"});
      try {
        const {workers} = await (await request("/debug/stage-history?" + query)).json();
        for (const node of pending) {
          for (const worker of workers) {
            const entry = worker.entries.find(e => e.stage.rank === Number(node.dataset.rank));
            if (!entry) continue;
            const line = activity(worker.worker, entry);
            if (line) node.querySelector("[data-transfer]").append(line);
          }
        }
      } catch {
        for (const node of pending) node.querySelector("[data-transfer]").textContent = "Download diagnostics unavailable";
      }
    }
    if (summary) {
      const link = element("a", "Stage details");
      link.href = "/catalog/status?page=" + box.dataset.page;
      const rows = stages.map(stage => {
        const state = stage.dataset.state;
        const row = element("div", "", "stage-line");
        const peers = [...stage.querySelectorAll(".quic-peer-heading strong")].map(n => n.textContent);
        row.append(element("strong", "Stage " + stage.dataset.rank));
        const transfer = stage.querySelector("[data-transfer]");
        const reason = stage.querySelector("[data-stage-reason]");
        if (reason || transfer?.textContent) {
          const detail = element("div");
          detail.append(element("span", state, "muted"));
          if (reason) detail.append(reason);
          if (transfer?.textContent) detail.append(transfer);
          row.append(detail);
        }
        else row.append(element("span", [state, ...peers].join(" · "), state === "Ready" ? "ready" : "muted"));
        return row;
      });
      const warning = model.querySelector(".stage-warning");
      box.replaceChildren(...rows, ...(warning ? [warning] : []), link);
    } else if (!box.contains(document.activeElement)) {
      const expanded = [...box.querySelectorAll("details")].map(node => node.open);
      model.querySelectorAll("details").forEach((node, i) => { node.open = !!expanded[i]; });
      box.replaceChildren(...model.childNodes);
    }
    return pending.length > 0;
  }

  async function poll() {
    let active = false;
    const visible = boxes.filter(box => {
      const rect = box.getBoundingClientRect();
      return rect.top < innerHeight + 300 && rect.bottom > -300;
    });
    for (const page of new Set(visible.map(box => box.dataset.page))) {
      if (document.hidden) break;
      const group = visible.filter(box => box.dataset.page === page);
      try {
        const response = await request("/catalog/status?page=" + page);
        const snapshot = new DOMParser().parseFromString(await response.text(), "text/html");
        for (const box of group) active = (await refresh(box, snapshot)) || active;
        const checked = document.querySelector("[data-checked]");
        if (checked) checked.textContent = snapshot.querySelector("[data-checked]").textContent;
      } catch {
        for (const box of group) {
          if (!box.querySelector(".stage-stale")) box.prepend(element("p", "Live status unavailable. Refresh to retry.", "stage-stale"));
        }
      }
    }
    setTimeout(poll, active || !visible.length ? 4000 : 15000);
  }
  poll();
})();
