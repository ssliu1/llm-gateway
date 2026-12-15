# Console screenshots

Place the console screenshots here. The main README references these file names; add the images with exactly these names
(1440x900 browser window, light theme, with the demo data from `SEED_DEV=true` plus some traffic).

| File | Page | What it should show |
| --- | --- | --- |
| `overview.png` | Overview (`/`) | The four stat cards and the request / latency / spend charts after sending some requests |
| `keys.png` | Organizations & Keys (`/tenants`) | The API keys table with limits and the enable switch |
| `providers.png` | Providers & Models (`/providers`) | Provider health (probe latency and breaker state) |
| `routes.png` | Providers & Models, "Edit routes" dialog | Priority groups and weights of one model alias |
| `usage.png` | Usage (`/usage`) | Summary grouped by day or model, with the Export CSV button |
| `audit.png` | Audit Log (`/audit`) | An expanded entry showing the before / after JSON |
| `trace.png` | Jaeger (`http://localhost:16686`) | One `gateway.request` trace with its child spans |

Take them from a real running stack; do not mock them up.
