# Static assets

Everything here is embedded in the `node-health-dash` binary, so the dashboard
needs no internet access at runtime.

| File | Source |
| --- | --- |
| `htmx.min.js` | htmx 2.0.4, downloaded unmodified from <https://unpkg.com/htmx.org@2.0.4/dist/htmx.min.js> (0BSD licence). SHA-256 `e209dda5c8235479f3166defc7750e1dbcd5a5c1808b7792fc2e6733768fb447`. |
| `app.js` | Ours: htmx settings and a few lines of glue. |
| `style.css` | Ours. |

To upgrade htmx, replace the file and update the version and checksum above.
