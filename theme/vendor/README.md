# Vendored third-party libraries

The DOCX libraries power the **DOCX export** in the shared view (`shared-view.html`)
and the file viewer. They are committed here and embedded into the peekm binary
(`//go:embed theme/*`), then served same-origin under `/s/{token}/_vendor/…` and
`/assets/vendor/…` and lazy-loaded only when a viewer clicks export. Mermaid
loads from `/assets/vendor/` the first time an app page has a diagram. The shared
view loads the same bytes from jsdelivr with an SRI pin
(`TestVendoredMermaidMatchesSharedViewPin` keeps the two equal), because its
viewers are online and the CDN spares the sharer's uplink and the relay. Self-hosting keeps the feature working on every access path
(relay, LAN, tailscale, localhost) with no third-party CDN and no Subresource
Integrity to drift.

| File | Package | Source |
|------|---------|--------|
| `html-docx.min.js` | `html-docx-js@0.3.1` | `https://cdn.jsdelivr.net/npm/html-docx-js@0.3.1/dist/html-docx.min.js` |
| `html-to-image.min.js` | `html-to-image@1.11.13` | `https://cdn.jsdelivr.net/npm/html-to-image@1.11.13/dist/html-to-image.min.js` |
| `mermaid.min.js` | `mermaid@10.9.8` | `https://cdn.jsdelivr.net/npm/mermaid@10.9.8/dist/mermaid.min.js` |

> Note: `html-docx-js@0.3.1` does not ship a minified file in its npm tarball;
> jsdelivr synthesizes it on the fly (which is why its CDN SHA-384 drifted and
> broke our old SRI — the original reason for vendoring). The copy here is frozen.

## Re-verify

```sh
curl -fsSL "https://cdn.jsdelivr.net/npm/html-to-image@1.11.13/dist/html-to-image.min.js" \
  | openssl dgst -sha384 -binary | openssl base64 -A
# sha384-wNc5eWDV2JUK6HVVRPhI8Bfc08Br5nd66LmdO7jDYWK0fd5uNvfqKKS9QXEOLwfO
curl -fsSL "https://cdn.jsdelivr.net/npm/mermaid@10.9.8/dist/mermaid.min.js" \
  | openssl dgst -sha384 -binary | openssl base64 -A
# sha384-N3QqR/7q+xm3BGX+CBbNI8AUmRRqcsDzToy+0z1NLDI0QmTKW8zvwLvqulJgk3dP
```

(`html-docx.min.js` matches `sha384-2n96D42bsIL8DZhdHuMXFjXl/9kWZ9dm7auvMAdBFL7Em+Bnkmj+C+QLTSs/+weU`
against the current jsdelivr build, but that value is not stable upstream — trust
the committed bytes, not the CDN.)
