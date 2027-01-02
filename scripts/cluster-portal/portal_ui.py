"""Shared layout and controls for the setup portal's server-rendered views."""

from html import escape
from pathlib import Path

ASSETS = Path(__file__).resolve().parents[2] / "internal/catalogui"
STYLESHEET = ASSETS / "app.css"
THEME_SCRIPT = ASSETS / "theme.js"

PAGE = """<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  {refresh}
  <title>{title} · AI Inference Mesh</title>
  <script src="/assets/theme.js"></script>
  <link rel="stylesheet" href="/assets/app.css">
</head>
<body>
  <a class="skip-link" href="#main">Skip to content</a>
  <header class="app-shell">
    <div class="shell-inner">
      <a class="brand" href="/"><span class="brand-mark" aria-hidden="true">M</span>AI Inference Mesh</a>
      <nav class="app-nav" aria-label="Main navigation">{links}</nav>
    </div>
  </header>
  <main id="main">
    {breadcrumbs}
    <div class="heading"><div><h1>{title}</h1></div>{button}</div>
    {error}
    <div class="stack">{content}</div>
  </main>
</body>
</html>
"""


def link(path, label, *, style="", current=False):
    classes = f' class="{style}"' if style else ""
    active = ' aria-current="page"' if current else ""
    return f'<a href="{escape(path, quote=True)}"{classes}{active}>{escape(label)}</a>'


def hidden(name, value):
    return f'<input type="hidden" name="{name}" value="{escape(str(value), quote=True)}">'


def action(path, label, token, **fields):
    data = hidden("token", token) + "".join(hidden(key, value) for key, value in fields.items())
    return (f'<form class="inline" action="{escape(path, quote=True)}" method="post">{data}'
            f'<button class="secondary">{escape(label)}</button></form>')


def page_shell(page, title, content, button, error, refresh):
    library = page in ("models", "add")
    links = link("/", "Clusters", current=not library) + link("/models", "Model library", current=library)
    breadcrumbs = ""
    if page not in ("clusters", "models"):
        parent = link("/models", "Model library") if library else link("/", "Clusters")
        breadcrumbs = (f'<nav class="breadcrumbs" aria-label="Breadcrumb">{parent}'
                       f'<span aria-hidden="true">/</span><span aria-current="page">{escape(title)}</span></nav>')
    alert = f'<p class="error" role="alert">{escape(error)}</p>' if error else ""
    return PAGE.format(title=escape(title), links=links, breadcrumbs=breadcrumbs, button=button, error=alert,
                       content=content, refresh='<meta http-equiv="refresh" content="3">' if refresh and not error else "")
