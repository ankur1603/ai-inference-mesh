"use strict";
(() => {
  document.addEventListener("submit", event => {
    if (event.submitter?.value !== "full-context-preview") return;
    const progress = event.target.querySelector("[data-fit-progress]");
    if (progress) progress.hidden = false;
  });
  const fitForm = document.querySelector("[data-model-fit-form]");
  const approval = document.querySelector("[data-fit-approval]");
  if (fitForm && approval) {
    fitForm.addEventListener("input", () => {
      approval.disabled = true;
      document.querySelector("[data-fit-stale]").hidden = false;
    });
  }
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
      failed:s.reason === "cache_conflict" ? "Cache conflict" : "Stage setup failed", transfer_incomplete:"Download interrupted · waiting to retry", cached:"Cached", draining:"Unloading",
      evicted:"Cache reclaimed"};
    if (!Object.hasOwn(labels, s.action)) return null;
    const age = Date.now() - Date.parse(entry.time);
    if (!Number.isFinite(age) || age > 300000 || age < -60000) return null;
    const stale = age > 30000;
    const title = (stale ? "Last report · " : "") + labels[s.action] + " on " + worker;
    const bytes = s.transfer_bytes || 0, total = s.expected_bytes || 0, reused = s.reused_bytes || 0;
    const downloading = s.action === "downloading";
    const known = downloading && total > 0 && bytes <= total;
    const detail = [];
    if (known) detail.push(size(bytes + reused) + " of ~" + size(total + reused) + " · " +
      Math.floor(100 * (bytes + reused) / (total + reused)) + "%");
    else if (bytes || reused) detail.push(size(bytes + reused) + " downloaded");
    if (known) detail.push(size(total - bytes) + " remaining");
    if (reused) detail.push(size(reused) + " reused from verified cache");
    if (stale) detail.push(Math.floor(age / 1000) + "s ago");
    if (s.reason === "cache_conflict") {
      if (s.conflict_stage !== undefined) detail.push("Conflicting cached stage " + s.conflict_stage);
    } else if (s.action === "failed" && s.reason) detail.push(s.reason.replaceAll("_", " "));
    const line = element("div", "", "transfer-line");
    line.append(element("strong", title));
    if (detail.length) line.append(element("p", detail.join(" · "), "hint"));
    if (downloading && !stale) {
      const bar = element("progress");
      bar.setAttribute("aria-label", worker + " stage " + s.rank + " download");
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
            if (line) {
              node.querySelector("[data-transfer]").append(line);
              if (["claimed", "preparing", "downloading", "prepared", "transfer_incomplete"].includes(entry.stage.action) &&
                  Date.now() - Date.parse(entry.time) <= 30000 && node.dataset.state === "No providers found") {
                node.querySelector("[data-stage-label]").hidden = true;
                const reason = node.querySelector("[data-stage-reason]");
                if (reason) reason.hidden = true;
              }
            }
          }
        }
      } catch {
        for (const node of pending) node.querySelector("[data-transfer]").textContent = "Download diagnostics unavailable";
      }
    }
    const modelState = model.querySelector('[data-model-state="Missing coverage"]');
    if (modelState && pending.some(node => node.querySelector("[data-stage-label][hidden]"))) {
      modelState.textContent = "Preparing model";
    }
    const focused = box.contains(document.activeElement);
    if (summary) {
      const link = element("a", "Stage details");
      link.href = "/catalog/status?page=" + box.dataset.page + "#model-" + encodeURIComponent(name);
      const rows = stages.map(stage => {
        const state = stage.dataset.state;
        const row = element("div", "", "stage-line");
        const providers = stage.querySelector(".stage-devices summary")?.textContent;
        row.append(element("strong", "Stage " + stage.dataset.rank));
        const transfer = stage.querySelector("[data-transfer]");
        const reason = stage.querySelector("[data-stage-reason]:not([hidden])");
        const label = stage.querySelector("[data-stage-label]:not([hidden])")?.textContent;
        if (reason || transfer?.textContent) {
          const detail = element("div");
          if (label) detail.append(element("span", label, "muted"));
          if (reason) detail.append(reason);
          if (transfer?.textContent) detail.append(transfer);
          row.append(detail);
        }
        else row.append(element("span", [label || state, providers].filter(Boolean).join(" · "), state === "Ready" ? "ready" : "muted"));
        return row;
      });
      const warning = model.querySelector(".stage-warning");
      const readyActions = model.querySelector("[data-ready-actions]");
      if (!focused) {
        box.replaceChildren(...rows, ...(warning ? [warning] : []), ...(readyActions ? [readyActions] : []), link);
      }
    } else if (!focused) {
      const expanded = [...box.querySelectorAll("details")].map(node => node.open);
      model.querySelectorAll("details").forEach((node, i) => { node.open = !!expanded[i]; });
      box.replaceChildren(...model.childNodes);
    }
    return {
      pending: focused || pending.length > 0,
      active: pending.some(node => node.querySelector("progress, [data-stage-label][hidden]"))
    };
  }

  async function poll() {
    let active = false;
    let pending = false;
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
        for (const box of group) {
          const result = await refresh(box, snapshot);
          active ||= result.active;
          pending ||= result.pending;
        }
        const checked = document.querySelector("[data-checked]");
        if (checked && snapshot.querySelector("[data-checked]")) {
          checked.replaceChildren(...snapshot.querySelector("[data-checked]").childNodes);
        }
      } catch {
        pending = true;
        for (const box of group) {
          if (!box.querySelector(".stage-stale")) box.prepend(element("p", "Current status is unknown. The graph shows the last successful check.", "stage-stale"));
        }
      }
    }
    // A provider may begin downloading after a successful check with no activity.
    // Keep checking pending cards and cards that have not yet scrolled into view.
    if (pending || visible.length < boxes.length || document.hidden) {
      setTimeout(poll, active ? 8000 : 15000);
    }
  }
  function updateTimes() {
    for (const time of document.querySelectorAll("[data-probe-time]")) {
      const age = Math.max(0, Math.floor((Date.now() - Date.parse(time.dateTime)) / 1000));
      if (!Number.isFinite(age)) continue;
      time.textContent = age > 60 ? "Last checked " + Math.floor(age / 60) + " min ago" : "Checked " + age + "s ago";
      time.title = time.dateTime;
    }
  }
  updateTimes();
  setInterval(updateTimes, 1000);
  document.addEventListener("click", event => {
    const link = event.target.closest("[data-stage-link]");
    if (!link) return;
    const stage = document.getElementById(link.hash.slice(1)) ||
      document.getElementById(decodeURIComponent(link.hash.slice(1)));
    const details = stage?.querySelector(".stage-devices");
    if (details) details.open = true;
  });
  if (boxes.some(box => box.hasAttribute("data-summary") ||
      box.querySelector('[data-transfer]') && box.querySelector('[data-rank]:not([data-state="Ready"]):not([data-state="Busy"])'))) poll();
})();
