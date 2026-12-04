# Logo sources

`dog.svg` and `doghead.svg` are the source marks. `dog-inline.svg` and
`doghead-inline.svg` are the same artwork with the exported CSS classes folded
into `fill` attributes, so the SVGs render everywhere — including places that
strip `<style>` elements.

The generated brand assets are:

- `icon.svg`, `logo.svg` — just the dog head, cropped tight
- `favicon.svg` — the same head at favicon size
- `banner.svg` — the full dog with the wordmark and a small sync line
- `lockup.svg`, `lockup-dark.svg` — horizontal lockups
- `lockup-auth.svg`, `lockup-auth-dark.svg` — centred vertical lockups for the
  login page
- `desynkro.png` — the DeSynkro author mark used at the bottom of the README

Rebuild everything after editing the source art:

```sh
python3 logos/build.py
./logos/sync.sh
```

The app serves the copies in `internal/web/static/brand/`; `sync.sh` keeps them
in step with this folder.
