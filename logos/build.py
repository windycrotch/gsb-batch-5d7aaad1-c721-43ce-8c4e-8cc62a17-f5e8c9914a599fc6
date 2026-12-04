#!/usr/bin/env python3
"""Build the RepoHerder brand assets from the source dog SVGs."""
from pathlib import Path
import re

ROOT = Path(__file__).resolve().parent
NAVY = "#172a46"
BLUE = "#2f7fd3"
MUTED = "#4c6585"
CREAM = "#fffaf0"
LIGHT_BLUE = "#4a9eea"
LIGHT_MUTED = "#a9bfd8"


def inner(name: str) -> str:
    text = (ROOT / name).read_text()
    match = re.search(r"<svg[^>]*>(.*)</svg>", text, re.S)
    body = re.sub(r"<title>.*?</title>", "", match.group(1), flags=re.S)
    return body.strip()


HEAD = inner("doghead-inline.svg")
DOG = inner("dog-inline.svg")

FONT = "Manrope, ui-sans-serif, system-ui, -apple-system, 'Segoe UI', sans-serif"
MONO = "'OpenMono', ui-monospace, monospace"


def icon() -> str:
    return f"""<svg xmlns="http://www.w3.org/2000/svg" width="512" height="512" viewBox="500 150 2900 2900" role="img" aria-label="RepoHerder">
  {HEAD}
</svg>
"""


def favicon() -> str:
    return f"""<svg xmlns="http://www.w3.org/2000/svg" width="64" height="64" viewBox="500 150 2900 2900" role="img" aria-label="RepoHerder">
  {HEAD}
</svg>
"""


def banner() -> str:
    return f"""<svg xmlns="http://www.w3.org/2000/svg" width="1280" height="320" viewBox="0 0 1280 320" role="img" aria-label="RepoHerder — Automated Local Repository Sync">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0" stop-color="#1a3352"/>
      <stop offset="0.55" stop-color="#122640"/>
      <stop offset="1" stop-color="#0b1422"/>
    </linearGradient>
    <linearGradient id="word" x1="0" y1="0" x2="0" y2="1">
      <stop offset="0" stop-color="{CREAM}"/>
      <stop offset="1" stop-color="#e9f1fb"/>
    </linearGradient>
    <filter id="dogShadow" x="-25%" y="-25%" width="150%" height="160%">
      <feDropShadow dx="0" dy="12" stdDeviation="16" flood-color="#000000" flood-opacity="0.5"/>
    </filter>
  </defs>
  <rect width="1280" height="320" rx="28" fill="url(#bg)"/>
  <g filter="url(#dogShadow)">
    <svg x="40" y="34" width="300" height="251" viewBox="0 0 3880 3240" overflow="visible">
      {DOG}
    </svg>
  </g>
  <text x="430" y="165" fill="url(#word)" font-family="{FONT}" font-size="120" font-weight="700" letter-spacing="-4.2">Repo<tspan fill="{LIGHT_BLUE}">Herder</tspan></text>
  <text x="434" y="222" fill="{LIGHT_MUTED}" font-family="{FONT}" font-size="33" font-weight="500" letter-spacing="0.2">Automated Local Repository Sync</text>
  <rect x="434" y="246" width="68" height="3" rx="1.5" fill="#e3a33b"/>
  <text x="1240" y="285" text-anchor="end" fill="#6f8fb5" font-family="{MONO}" font-size="13" letter-spacing="1.5">LOCAL REPOS  ·  ALWAYS CURRENT</text>
</svg>
"""


def horizontal_lockup(dark: bool) -> str:
    ink = CREAM if dark else NAVY
    accent = LIGHT_BLUE if dark else BLUE
    muted = LIGHT_MUTED if dark else MUTED
    return f"""<svg xmlns="http://www.w3.org/2000/svg" width="800" height="280" viewBox="0 0 800 280" role="img" aria-label="RepoHerder logo lockup">
  <svg x="20" y="28" width="240" height="200" viewBox="0 0 3880 3240" overflow="visible">
    {HEAD}
  </svg>
  <text x="300" y="150" fill="{ink}" font-family="{FONT}" font-size="82" font-weight="700" letter-spacing="-2.8">Repo<tspan fill="{accent}">Herder</tspan></text>
  <text x="304" y="202" fill="{muted}" font-family="{FONT}" font-size="26" font-weight="500" letter-spacing="0.2">Automated Local Repository Sync</text>
</svg>
"""


def auth_lockup(dark: bool) -> str:
    ink = CREAM if dark else NAVY
    accent = LIGHT_BLUE if dark else BLUE
    muted = LIGHT_MUTED if dark else MUTED
    return f"""<svg xmlns="http://www.w3.org/2000/svg" width="640" height="360" viewBox="0 0 640 360" role="img" aria-label="RepoHerder">
  <svg x="210" y="10" width="220" height="184" viewBox="0 0 3880 3240" overflow="visible">
    {HEAD}
  </svg>
  <text x="320" y="270" text-anchor="middle" fill="{ink}" font-family="{FONT}" font-size="64" font-weight="700" letter-spacing="-2.2">Repo<tspan fill="{accent}">Herder</tspan></text>
  <text x="320" y="310" text-anchor="middle" fill="{muted}" font-family="{FONT}" font-size="22" font-weight="500" letter-spacing="0.2">Automated Local Repository Sync</text>
  <rect x="300" y="330" width="40" height="3" rx="1.5" fill="#e3a33b"/>
</svg>
"""


def main() -> None:
    outputs = {
        "icon.svg": icon(),
        "logo.svg": icon(),
        "favicon.svg": favicon(),
        "banner.svg": banner(),
        "lockup.svg": horizontal_lockup(False),
        "lockup-dark.svg": horizontal_lockup(True),
        "lockup-auth.svg": auth_lockup(False),
        "lockup-auth-dark.svg": auth_lockup(True),
    }
    for name, data in outputs.items():
        (ROOT / name).write_text(data)
        print("wrote", name)


if __name__ == "__main__":
    main()
