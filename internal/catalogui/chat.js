"use strict";

const panel = document.querySelector(".mesh-chat");
const form = panel.querySelector("[data-chat]");
const button = form.querySelector('button[type="submit"]');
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

const timing = panel.querySelector("[data-timing]");
const modelInput = form.elements.model;
const openCode = panel.querySelector("#connect-opencode");
const openCodeConfig = openCode.querySelector("[data-opencode-config]");
const openCodeStatus = openCode.querySelector("[data-opencode-status]");
if (window.location.hash === "#connect-opencode") openCode.open = true;
function updateExample() {
  panel.querySelector("[data-example]").textContent = JSON.stringify({
    model:modelInput.value, messages:[{role:"user",content:"Hello"}]
  }, null, 2);
  panel.querySelector("[data-copy-status]").textContent = "";
  const model = modelInput.value;
  openCode.querySelector("[data-opencode-model]").textContent = "mesh/" + model;
  openCodeConfig.textContent = JSON.stringify({
    provider: {
      mesh: {
        npm: "@ai-sdk/openai-compatible",
        name: "Mesh",
        options: {baseURL: window.location.origin + "/v1", apiKey: "local-mesh"},
        models: {[model]: {name: model}}
      }
    }
  }, null, 2);
  openCodeStatus.textContent = "";
}
modelInput.addEventListener("change", updateExample);
updateExample();
panel.querySelector("[data-sample]").addEventListener("click", () => {
  const prompt = form.elements.prompt;
  if (!prompt.value.trim()) prompt.value = "What are three practical uses for a local AI mesh?";
  prompt.focus();
});
panel.querySelector("[data-copy-opencode]").addEventListener("click", async () => {
  try {
    await navigator.clipboard.writeText(openCodeConfig.textContent);
    openCodeStatus.textContent = "Copied";
  } catch {
    openCodeStatus.textContent = "Select and copy the settings above.";
  }
});
panel.querySelector("[data-copy]").addEventListener("click", async () => {
  const result = panel.querySelector("[data-copy-status]");
  try { await navigator.clipboard.writeText(modelInput.value); result.textContent = " Copied"; }
  catch { result.textContent = " Model ID: " + modelInput.value; }
});
function metric(label,value) {
  const item = document.createElement("div");
  const title = document.createElement("dt");
  const number = document.createElement("dd");
  title.textContent = label;
  number.textContent = value;
  item.append(title,number);
  timing.append(item);
  timing.hidden = false;
}
async function readChat(response, started) {
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let firstText = false;
  let tokens;
  try {
    for (;;) {
      const {value, done} = await reader.read();
      buffer += decoder.decode(value, {stream: !done});
      const lines = buffer.split("\n");
      buffer = lines.pop();
      for (const line of lines) {
        if (!line.startsWith("data: ")) continue;
        const event = line.slice(6).trim();
        if (event === "[DONE]") {
          const seconds = (performance.now() - started) / 1000;
          metric("Total time", seconds.toFixed(2) + " s");
          if (tokens > 0 && seconds > 0) metric("Overall output rate", (tokens / seconds).toFixed(1) + " tokens/s");
          return;
        }
        const data = JSON.parse(event);
        if (data.error) throw new Error(data.error.message);
        if (data.usage) tokens = data.usage.completion_tokens;
        for (const choice of data.choices || []) {
          if (choice.delta.content && !firstText) {
            firstText = true;
            metric("First visible text", ((performance.now() - started) / 1000).toFixed(2) + " s");
          }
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
  timing.replaceChildren();
  timing.hidden = true;
  const started = performance.now();
  let traceID = "";
  try {
    const response = await fetch("/v1/chat/completions", {
      method: "POST",
      headers: {"Content-Type": "application/json"},
      body: JSON.stringify({
        model: values.get("model"), messages: [{role: "user", content: prompt}],
        max_completion_tokens: 128, stream: true, stream_options: {include_usage:true}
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
    await readChat(response, started);
    status.textContent = "Complete";
  } catch (error) {
    status.textContent = error.message + " ";
    const link = document.createElement("a");
    const target = new URL(location.href);
    target.searchParams.delete("view");
    target.hash = "model-" + values.get("model");
    link.href = target.href;
    link.textContent = "Check model readiness";
    status.append(link);
  } finally {
    if (panel.dataset.grafana && /^[a-f0-9]{32}$/.test(traceID)) {
      traceLink.href = traceURL(panel.dataset.grafana, traceID);
      traceLink.hidden = false;
    }
    button.disabled = false;
  }
});
