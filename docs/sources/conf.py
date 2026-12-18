# Configuration file for the Sphinx documentation builder.

# -- Project information -----------------------------------------------------

project = "cloud-vinyl"
copyright = "2026, Klein & Partner KG"  # noqa: A001
author = "BlueDynamics Alliance"
release = "0.1.0"
html_title = "cloud-vinyl"

# -- General configuration ---------------------------------------------------

extensions = [
    "myst_parser",
    "sphinxcontrib.mermaid",
    "sphinx_design",
    "sphinx_copybutton",
    "sphinx_reredirects",
]

myst_enable_extensions = [
    "deflist",
    "colon_fence",
    "fieldlist",
]

myst_fence_as_directive = ["mermaid"]

templates_path = ["_templates"]
exclude_patterns = []

# Old page names keep working after a rename. Targets are relative to the
# redirecting page.
redirects = {
    "reference/varnish-versions": "versions.html",
    "how-to/per-backend-directors": "route-requests.html",
}

# mermaid options
mermaid_output_format = "raw"
mermaid_use_local = "mermaid/mermaid.esm.min.mjs"

# -- Options for HTML output -------------------------------------------------

html_theme = "shibuya"
html_baseurl = "https://cloud-vinyl.cloudbrine.org/"

html_theme_options = {
    "logo_target": "/",
    "show_ai_links": False,
    "accent_color": "teal",
    "color_mode": "dark",
    "dark_code": True,
    "nav_links": [
        {"title": "Cloudbrine", "url": "https://cloudbrine.org/"},
        {
            "title": "GitHub",
            "url": "https://github.com/bluedynamics/cloud-vinyl",
        },
    ],
}

html_static_path = ["_static"]
