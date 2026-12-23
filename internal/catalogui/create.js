"use strict";
(() => {
  const network = document.getElementById("network");
  if (!network) return;
  const directory = document.querySelector("[data-directory-fields]");
  const tunnel = document.querySelector("[data-existing-tunnel]");
  network.addEventListener("change", () => {
    if (directory) directory.open = network.value === "managed";
    if (tunnel) tunnel.open = network.value === "wireguard";
  });
})();
