"use strict";
(() => {
  const network = document.getElementById("network");
  if (!network) return;
  const form = network.form;
  const help = document.getElementById("network-help");
  const modeFields = form.querySelectorAll("[data-network-mode]");
  const directoryURL = form.elements.directory_primary;

  function updateNetwork() {
    const mode = network.value;
    help.textContent = network.selectedOptions[0].dataset.hint;
    for (const fields of modeFields) {
      fields.hidden = !fields.dataset.networkMode.split(" ").includes(mode);
    }
    if (directoryURL) {
      directoryURL.disabled = mode === "lan";
      directoryURL.required = mode === "managed";
    }
    const backup = form.elements.directory_backup;
    if (backup) backup.disabled = mode === "lan";
    const authority = form.elements.directory_authority;
    if (authority) authority.disabled = mode !== "wireguard";
  }
  updateNetwork();
  network.addEventListener("change", updateNetwork);
  form.addEventListener("invalid", event => {
    for (let details = event.target.closest("details"); details; details = details.parentElement.closest("details")) {
      if (!details.hidden) details.open = true;
    }
  }, true);
})();
