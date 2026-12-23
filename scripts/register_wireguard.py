#!/usr/bin/env python3
"""Optional Cloud Run operator helper. Invoked only for a new authority."""
import base64
import json
import os
import re
import ssl
import subprocess
import sys
import time
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


def client():
    token = subprocess.check_output(
        [os.environ.get("MESH_GCLOUD", "gcloud"), "auth", "print-access-token", "--quiet"],
        timeout=30, text=True).strip()
    context = ssl.create_default_context()
    if sys.platform == "darwin" and os.path.exists("/etc/ssl/cert.pem"):
        context.load_verify_locations("/etc/ssl/cert.pem")
    opener = urllib.request.build_opener(NoRedirect(), urllib.request.HTTPSHandler(context=context))

    def call(resource, patch=None):
        if not re.fullmatch(r"projects/[a-z0-9-]+/locations/[a-z0-9-]+/(services|operations)/[A-Za-z0-9_-]+", resource):
            raise ValueError("Unexpected Cloud Run resource")
        url = "https://run.googleapis.com/v2/" + resource
        if patch:
            url += "?updateMask=template.containers"
        request = urllib.request.Request(
            url, json.dumps(patch).encode() if patch else None,
            {"Authorization": "Bearer " + token, "Content-Type": "application/json"},
            method="PATCH" if patch else "GET")
        with opener.open(request, timeout=20) as response:
            return json.load(response)
    return call


def register(call, project, region, origin, key):
    if len(base64.b64decode(key, validate=True)) != 32:
        raise ValueError("Invalid public key")
    root = f"projects/{project}/locations/{region}/services/"
    updates = []
    upstream = None
    for name in ("mesh-wireguard-directory", "mesh-wireguard-grants"):
        resource = root + name
        service = call(resource)
        if service.get("reconciling") or not service.get("etag"):
            raise ValueError("Cloud Run service is busy")
        containers = service["template"]["containers"]
        container, = containers
        env = {item["name"]: item for item in container["env"]}
        if upstream is None:
            upstream = service["uri"]
        elif service["uri"] != origin or env["MESH_DIRECTORY_UPSTREAM"]["value"] != upstream:
            raise ValueError("Directory and gateway do not match the authorized deployment")
        field = env["MESH_DIRECTORY_AUTHORITIES"]
        keys = field["value"].split(",")
        if key not in keys:
            field["value"] = ",".join(sorted(keys + [key]))
            updates.append((resource, {"name": resource, "etag": service["etag"],
                                       "template": {"containers": containers}}))
    # Validate both services before updating either. Retrying a partial update
    # skips previously registered keys. Concurrent administrators get an etag conflict.
    for resource, patch in updates:
        result = call(resource, patch)
        deadline = time.monotonic() + 180
        while not result.get("done"):
            if time.monotonic() >= deadline:
                raise TimeoutError("Cloud Run update still pending")
            time.sleep(2)
            result = call(result["name"])
        if result.get("error"):
            raise RuntimeError("Cloud Run registration failed")


if __name__ == "__main__":
    register(client(), os.environ["MESH_WIREGUARD_GCP_PROJECT"],
             os.environ.get("MESH_WIREGUARD_GCP_REGION", "asia-south1"), *sys.argv[1:])
