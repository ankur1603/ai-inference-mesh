"use strict";
(() => {
  const network = document.getElementById("network");
  if (!network) return;
  const form = network.form;
  const creating = form.hasAttribute("data-create-flow");
  const help = document.getElementById("network-help");
  const directory = form.querySelector("[data-directory-fields]");
  const directoryURL = form.elements.directory_primary;
  const advanced = form.querySelector("[data-advanced-directory]");
  const tunnel = form.querySelector("[data-existing-tunnel]");

  function updateNetwork() {
    const managed = network.value === "managed";
    const existing = network.value === "wireguard";
    help.textContent = network.selectedOptions[0].dataset.hint;
    if (creating) {
      if (directory) directory.hidden = !managed && !existing;
      if (directoryURL) directoryURL.required = managed;
      if (advanced) advanced.hidden = !managed && !existing;
      if (tunnel) tunnel.hidden = !existing;
    }
    if (managed && directory) directory.open = true;
    if (existing && tunnel) tunnel.open = true;
  }
  updateNetwork();
  network.addEventListener("change", updateNetwork);
  form.addEventListener("invalid", event => {
    for (let details = event.target.closest("details"); details; details = details.parentElement.closest("details")) {
      if (!details.hidden) details.open = true;
    }
  }, true);
})();
