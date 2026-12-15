# Console proxy static assets

Served by `vm-console-proxy` under `/dev/<namespace>/<name>/console/`. Pages use
relative URLs so the same files work under every environment's URL prefix.

## Vendored libraries

| Directory | Package | Version | License |
|-----------|---------|---------|---------|
| `vendor/novnc/` | [noVNC](https://github.com/novnc/noVNC) | 1.6.0 (`core/` and `vendor/pako/` from the source tag) | MPL-2.0 (see `LICENSE.txt`, `LICENSE.MPL-2.0`; pako: MIT, see `vendor/pako/LICENSE`) |
| `vendor/xterm/` | `@xterm/xterm` (npm) | 5.5.0 (`lib/xterm.js`, `css/xterm.css`) | MIT (see `LICENSE`) |
| `vendor/addon-fit/` | `@xterm/addon-fit` (npm) | 0.10.0 (`lib/addon-fit.js`) | MIT (see `LICENSE`) |

Each library's license and attribution files are kept beside its files.
