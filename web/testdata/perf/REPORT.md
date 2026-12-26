# Frontend performance measurement

Generated: 2026-12-26T13:20:14.864Z

- Dataset: 40 targets × 180 one-minute rounds.
- Runs: 5 (median for numeric fields).
- Browser: Chromium headless, 1280×900, zh-CN, UTC.
- CPU variants: 4× via CDP Emulation.setCPUThrottlingRate.

| Scenario | runs | first chart ms | targets start ms | graph req | graph payload B | TBT ms | canvas added |
|---|---:|---:|---:|---:|---:|---:|---:|
| overview_cold | 5 | 324.40000009536743 | 21.199999809265137 | 2 | 1162986 | 20 | 18 |
| overview_warm | 5 | 330 | 16.800000190734863 | 2 | 1162986 | 13 | 18 |
| overview_switch | 5 | 194 | 21.199999809265137 | 4 | — | 0 | 0 |
| overview_cold_cpu4 | 5 | 919.6999998092651 | 45.40000009536743 | 2 | 1162986 | 185 | 18 |
| detail_stack | 5 | 240.69999980926514 | — | 4 | 116965 | 0 | 4 |
| detail_stack_cpu4 | 5 | 635.8000001907349 | — | 4 | 116965 | 103 | 4 |
| detail_quick | 5 | 169 | — | 6 | — | 0 | 0 |
| compare | 5 | 175.40000009536743 | 14 | 1 | 40672 | 0 | 1 |
| compare_cpu4 | 5 | 648.2999997138977 | 51.40000009536743 | 1 | 40672 | 49 | 1 |

Raw per-run samples are stored in `latest.json`.

## API payload probes

- Compare 24 series / 24h: decoded 607032 B, gzip-9 36256 B.
- Detail stack 4 ranges: decoded 99608 B.
