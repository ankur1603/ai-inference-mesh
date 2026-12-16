"use strict";

const panel = document.querySelector(".mesh-chat");
const form = panel.querySelector("[data-chat]");
const button = form.querySelector("button");
const reply = panel.querySelector("[data-reply]");
const status = panel.querySelector("[data-result]");
const requestLabel = panel.querySelector("[data-request]");
const traceLink = panel.querySelector("[data-trace]");

function traceURL(base, traceID) {
  const url = new URL(base);
  url.pathname = url.pathname.replace(/\/$/, "") + "/explore";
  url.search = new URLSearchParams({
    schemaVersion: "1",
    orgId: "1",
    panes: JSON.stringify({trace: {
      datasource: "mesh-tempo",
      queries: [{refId: "A", datasource: {type: "tempo", uid: "mesh-tempo"}, queryType: "traceql", query: traceID}],
      range: {from: "now-1h", to: "now"}
    }})
  });
  return url.href;
}

async function readChat(response) {
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  try {
    for (;;) {
      const {value, done} = await reader.read();
      buffer += decoder.decode(value, {stream: !done});
      const lines = buffer.split("\n");
      buffer = lines.pop();
      for (const line of lines) {
        if (!line.startsWith("data: ")) continue;
        const event = line.slice(6).trim();
        if (event === "[DONE]") return;
        const data = JSON.parse(event);
        if (data.error) throw new Error(data.error.message);
        for (const choice of data.choices || []) {
          reply.textContent += choice.delta.content || "";
        }
      }
      if (done) throw new Error("The stream closed before completion.");
    }
  } finally {
    reader.releaseLock();
  }
}

form.addEventListener("submit", async (event) => {
  event.preventDefault();
  const values = new FormData(form);
  const prompt = values.get("prompt").trim();
  if (!prompt) return;
  button.disabled = true;
  reply.textContent = "";
  status.textContent = "Waiting for the cluster…";
  requestLabel.hidden = true;
  traceLink.hidden = true;
  let traceID = "";
  try {
    const response = await fetch("/v1/chat/completions", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({
        model: values.get("model"), messages: [{role: "user", content: prompt}],
        max_completion_tokens: 128, stream: true
      })
    });
    const id = response.headers.get("X-Request-ID");
    traceID = response.headers.get("X-Trace-ID") || "";
    if (id) {
      requestLabel.textContent = "Request " + id + (traceID ? " · trace " + traceID : "");
      requestLabel.hidden = false;
    }
    if (!response.ok) {
      const data = await response.json();
      throw new Error(data.error?.message || "The requester declined the call.");
    }
    status.textContent = "Receiving reply…";
    await readChat(response);
    status.textContent = "Complete";
  } catch (error) {
    status.textContent = error.message;
  } finally {
    if (panel.dataset.grafana && /^[a-f0-9]{32}$/.test(traceID)) {
      traceLink.href = traceURL(panel.dataset.grafana, traceID);
      traceLink.hidden = false;
    }
    button.disabled = false;
  }
});
