"""Model selection and preparation pages for the local setup portal."""

from html import escape
from urllib.parse import urlencode

from model_library import Bundle, available_bundles
from portal_ui import hidden, link


ADD_PATHS = {"/models/add", "/models/add/hugging-face"}


def bundle_card(bundle, running):
    next_step = ""
    if not running:
        query = urlencode({"bundle": str(bundle.path)})
        next_step = link(f"/new?{query}", "Start cluster with this model", style="button secondary")
    return (f'<section><h2>{escape(bundle.path.name)} <span class="pill">'
            f'{escape(bundle.architecture)} · {bundle.stages} stages</span></h2>'
            f'<p class="muted">{escape(bundle.source)}</p>{next_step}'
            f'<details class="details"><summary>Bundle location</summary><code>{escape(str(bundle.path))}</code></details></section>')


def library_view(setup, notice=""):
    job = setup.preparation
    preparing = bool(job and job.process.poll() is None)
    running = bool(setup.run and setup.run.process.poll() is None)
    bundles = available_bundles(setup.library, setup.bundle)
    parts = []
    if notice:
        parts.append(f'<p role="status">{escape(notice)}</p>')
    if job and preparing:
        parts.append(f'<section><h2 role="status">Preparing {escape(job.name)}…</h2>'
                     '<p>Downloading or reading the checkpoint, splitting it into stages, and verifying the files.</p></section>')
    elif job:
        try:
            if job.process.returncode:
                raise ValueError("The partitioner stopped with an error.")
            Bundle.read(job.state)
            parts.append(f'<p role="status">{escape(job.name)} is in your library. Choose it below to use it.</p>')
        except (OSError, ValueError) as err:
            parts.append(f'<section><h2>Could not prepare {escape(job.name)}</h2><p class="error">{escape(str(err))}</p>'
                         f'<details><summary>Preparation log</summary><pre>{escape(job.log_tail())}</pre></details></section>')
    if bundles:
        cards = "".join(bundle_card(bundle, running) for bundle in bundles)
        parts.append(f'<div class="card-grid">{cards}</div>')
    if not bundles and not preparing:
        parts.append('<section><h2>No staged models yet</h2><p>Use <strong>Add model</strong> to prepare a Hugging Face checkpoint.</p></section>')
    parts.append(f'<details><summary>Library folder</summary><code>{escape(str(setup.library))}</code></details>')
    return "".join(parts), preparing


def add_view(setup, fields):
    def value(key, default=""):
        return escape(fields.get(key, default), quote=True)

    advanced_open = " open" if fields else ""
    return f"""
<form class="wide" action="/prepare" method="post">
  {hidden("token", setup.token)}{hidden("mode", "hub")}
  <h2>From Hugging Face</h2>
  <p class="muted">Use an MLX Qwen3 or full-attention Llama Safetensors checkpoint for distributed text chat.</p>
  <label for="source">Model URL or repository ID</label>
  <input id="source" name="source" value="{value('source')}" placeholder="mlx-community/Qwen3-0.6B-4bit" required>
  <details{advanced_open}>
    <summary>Preparation options</summary>
    <label for="bundle-name">Library name (optional)</label>
    <input id="bundle-name" name="name" maxlength="80" value="{value('name')}" placeholder="Use the checkpoint name">
    <label for="revision">Revision (optional)</label>
    <input id="revision" name="revision" value="{value('revision')}" placeholder="main">
    <label for="stage-count">Number of stages</label>
    <input type="number" id="stage-count" name="stages" min="2" max="32" value="{value('stages', '3')}" required>
  </details>
  <button type="submit">Prepare model</button>
</form>"""
