# Perfuncted benchmark qualification

Frozen executable SHA-256 `0b5f545aad8638d56b1a735d32d50a8ae9ecd5d4a73f0fc644b5ce9b138dee42`. Original baseline `d75f10842c2868bb871c74b142ea0a647862143ae0400d46c7e4041df2b9d9db`. KWin competitor `9be0b3f3f7b724d976c50e4580dc8dbe845deb4aa8b75fbf42b1b117ffe3625f`.

Each paired result uses at least 31 seeded randomized trials after warm-up. A pair requires independent operation verification and at most 10 percentage points of pretrial CPU PSI difference. The raw files also retain memory and I/O PSI.

Times are P50 / P95 in milliseconds. Child CPU measures the command and waited-for descendants. Compositor, persistent owner and verifier CPU are outside that metric. Verified elapsed includes the fixture check. Metric rows share the same attempts and count once per operation and fixture. The material-regression test uses a 5% margin and Holm correction across available paired metrics. Gain labels use the unadjusted sign test with zero gain floor.

## Outcomes across 182 workloads

- 8 no established material regression
- 2 original operation failed independent verification
- 3 unsupported by both builds on X11 (no authoritative pointer coordinate mapping)
- 7 unsupported by original CLI (input-only flag rejected on every trial)
- 5 unsupported by original CLI (required script command rejected on every trial)
- 157 verified completion faster (pointwise)

Verified completion medians with an eligible peer were lower for the candidate in 31 workloads and lower for the peer in 70, with 0 ties.

## Build and verification

The original baseline is commit `b647339c1027c94f3b9f6f1434bdbc8e3ce5fbd8`. Both Perfuncted executables were built with Go 1.27.4 on Linux amd64 using `GOWORK=off CGO_ENABLED=0 go build -buildvcs=false -ldflags='-s -w' -o <output> ./cmd/pf`. The frozen executable was reproduced byte for byte after the qualification fixture and test changes. The original executable, frozen executable, build metadata, competitor versions and raw attempts were retained with the qualification records.

Validation covered the full Go suite, the short race suite, backend integration, release-binary and named-session checks, workflow control, input observation, strict accessibility, both installer modes, and the Go and desktop regression benchmarks. The headless and nested X11 and Wayland suites each ran their integration and release checks.

## Session-stop investigation

The matched-owner session teardown benchmark starts the session owner and stop client from the same build. During the investigation a retiring clipboard helper kept its process group alive past the first check. The next check was on a 10 ms interval. An early 1 ms recheck preserved the regular polling and escalation fallback while reducing verified stop latency by 46.23% against the pre-fix candidate across 31 pairs.

The dedicated 63-pair comparison against the original shows 6.96% less child CPU work, 8.02% higher verified elapsed and 10.49% higher command elapsed by paired median. The elapsed point estimates remain slower. The one-sided test for an increase greater than 5% gave p = 0.225 for both elapsed metrics. These data establish neither a material increase nor non-inferiority on elapsed time. The equal-owner client-only measurement appears separately under `session-control`.

## Comparison limits

The catalog keeps distinct scales, fixture boundaries and verified operations as separate workloads. The scorecard counts each workload once. The optional kernel uinput replay measures an exclusively grabbed ydotool device by itself. The comparable desktop workloads measure application-observable windows, events and state. A peer must complete every required attempt and meet the applicable fixture, operation and host-pressure criteria to rank. A dash in the paired-change column denotes an unavailable estimate.

The X11 lifecycle peer was wmctrl 1.07 with SHA-256 `1c71079ec7f9a8de5e84c23098f1fcaaa40591817c2bf02e1c1e982f23e5e34b`.

## Workload results

### focused · batch:1 moves single process

unsupported by original CLI (required script command rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 6.996 / 7.559 (31/31, errors 0, missing 0) | xdotool --sync chain (fastest eligible) 6.184 / 6.884 (31/31, errors 0, missing 0)<br>xdotool chain 6.308 / 7.296 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 3.926 / 4.445 (31/31, errors 0, missing 0) | xdotool --sync chain (fastest eligible) 2.204 / 2.539 (31/31, errors 0, missing 0)<br>xdotool chain 2.225 / 2.513 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 3.578 / 4.062 (31/31, errors 0, missing 0) | xdotool --sync chain (fastest eligible) 2.961 / 3.416 (31/31, errors 0, missing 0)<br>xdotool chain 2.994 / 3.368 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |

### focused · batch:1 pointer queries single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.322 / 5.955 (31/31, errors 0, missing 0) | 3.055 / 3.331 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 2.438 / 2.824 (31/31, errors 0, missing 0) | -42.79% (1) | paired |
| cpu | 6.510 / 7.035 (31/31, errors 0, missing 0) | 3.455 / 3.786 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 1.894 / 2.205 (31/31, errors 0, missing 0) | -46.95% (1) | paired |
| command | 5.306 / 5.937 (31/31, errors 0, missing 0) | 3.039 / 3.313 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 2.418 / 2.798 (31/31, errors 0, missing 0) | -42.88% (1) | paired |

### focused · batch:1 window inventory single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 6.621 / 7.627 (31/31, errors 0, missing 0) | 4.413 / 5.088 (31/31, errors 0, missing 0) | no peer attempts recorded | -31.68% (1) | paired |
| cpu | 7.826 / 8.655 (31/31, errors 0, missing 0) | 5.456 / 6.687 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.51% (1) | paired |
| command | 6.596 / 7.603 (31/31, errors 0, missing 0) | 4.391 / 5.064 (31/31, errors 0, missing 0) | no peer attempts recorded | -31.81% (1) | paired |

### focused · batch:100 moves and pointer queries single process

unsupported by original CLI (required script command rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 17.226 / 31.453 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 41.651 / 55.463 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 8.577 / 9.679 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 21.255 / 23.819 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 12.350 / 16.707 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 37.700 / 45.776 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |

### focused · batch:100 moves single process

unsupported by original CLI (required script command rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 27.800 / 29.743 (31/31, errors 0, missing 0) | xdotool --sync chain (fastest eligible) 16.227 / 30.206 (31/31, errors 0, missing 0)<br>xdotool chain 27.106 / 30.986 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 6.019 / 7.224 (31/31, errors 0, missing 0) | xdotool --sync chain 6.965 / 8.329 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 5.669 / 6.822 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 8.437 / 9.996 (31/31, errors 0, missing 0) | xdotool --sync chain 12.538 / 14.324 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 10.285 / 11.779 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |

### focused · batch:100 pointer queries single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 11.691 / 12.891 (31/31, errors 0, missing 0) | 6.291 / 6.694 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 5.958 / 6.435 (31/31, errors 0, missing 0) | -47.24% (1) | paired |
| cpu | 15.194 / 16.081 (31/31, errors 0, missing 0) | 5.964 / 6.288 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 3.780 / 4.124 (31/31, errors 0, missing 0) | -60.97% (1) | paired |
| command | 11.659 / 12.848 (31/31, errors 0, missing 0) | 6.247 / 6.657 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 5.767 / 6.311 (31/31, errors 0, missing 0) | -47.37% (1) | paired |

### focused · batch:100 window inventories single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 96.861 / 119.686 (31/31, errors 0, missing 0) | 30.225 / 37.166 (31/31, errors 0, missing 0) | no peer attempts recorded | -68.71% (1) | paired |
| cpu | 127.219 / 134.460 (31/31, errors 0, missing 0) | 40.302 / 42.480 (31/31, errors 0, missing 0) | no peer attempts recorded | -68.35% (1) | paired |
| command | 96.764 / 119.510 (31/31, errors 0, missing 0) | 30.076 / 36.980 (31/31, errors 0, missing 0) | no peer attempts recorded | -68.83% (1) | paired |

### focused · batch:100 window lists single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 73.638 / 99.417 (31/31, errors 0, missing 0) | 23.101 / 30.385 (31/31, errors 0, missing 0) | xdotool search/title (fastest eligible) 762.117 / 918.093 (31/31, errors 0, missing 0) | -68.67% (1) | paired |
| cpu | 101.573 / 126.202 (31/31, errors 0, missing 0) | 33.377 / 39.872 (31/31, errors 0, missing 0) | xdotool search/title (fastest eligible) 515.311 / 597.412 (31/31, errors 0, missing 0) | -67.12% (1) | paired |
| command | 73.571 / 99.337 (31/31, errors 0, missing 0) | 23.033 / 30.335 (31/31, errors 0, missing 0) | xdotool search/title (fastest eligible) 762.082 / 918.046 (31/31, errors 0, missing 0) | -68.72% (1) | paired |

### focused · batch:1000 moves single process

unsupported by original CLI (required script command rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 91.596 / 112.212 (31/31, errors 0, missing 0) | xdotool --sync chain 109.033 / 138.921 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 99.014 / 120.030 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 26.353 / 32.845 (31/31, errors 0, missing 0) | xdotool --sync chain 53.388 / 61.122 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 34.926 / 44.002 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 53.318 / 61.313 (31/31, errors 0, missing 0) | xdotool --sync chain 100.864 / 123.468 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 74.677 / 106.853 (31/31, errors 0, missing 0) | — | unsupported by original CLI (required script command rejected on every trial) |

### focused · batch:1000 pointer queries single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 64.750 / 73.863 (31/31, errors 0, missing 0) | 30.601 / 41.702 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 33.121 / 41.566 (31/31, errors 0, missing 0) | -53.67% (1) | paired |
| cpu | 89.995 / 101.973 (31/31, errors 0, missing 0) | 22.272 / 27.790 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 19.993 / 23.490 (31/31, errors 0, missing 0) | -74.97% (1) | paired |
| command | 64.626 / 73.758 (31/31, errors 0, missing 0) | 30.412 / 41.584 (31/31, errors 0, missing 0) | xdotool chain (fastest eligible) 31.948 / 39.630 (31/31, errors 0, missing 0) | -53.72% (1) | paired |

### focused · batch:1000 window inventories single process

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 732.538 / 1434.825 (31/31, errors 0, missing 0) | 197.421 / 347.108 (31/31, errors 0, missing 0) | no peer attempts recorded | -71.47% (1) | paired |
| cpu | 997.159 / 1197.186 (31/31, errors 0, missing 0) | 291.015 / 351.405 (31/31, errors 0, missing 0) | no peer attempts recorded | -70.11% (1) | paired |
| command | 731.793 / 1433.484 (31/31, errors 0, missing 0) | 196.501 / 345.864 (31/31, errors 0, missing 0) | no peer attempts recorded | -71.55% (1) | paired |

### focused · batch:clipboard read

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 6.971 / 7.578 (31/31, errors 0, missing 0) | 3.111 / 3.892 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.102 / 3.772 (31/31, errors 0, missing 0) | -54.98% (1) | paired |
| cpu | 7.646 / 8.177 (31/31, errors 0, missing 0) | 3.195 / 3.614 (31/31, errors 0, missing 0) | xclip (fastest eligible) 2.436 / 2.956 (31/31, errors 0, missing 0) | -58.22% (1) | paired |
| command | 6.960 / 7.567 (31/31, errors 0, missing 0) | 3.102 / 3.881 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.093 / 3.761 (31/31, errors 0, missing 0) | -55.04% (1) | paired |

### focused · batch:clipboard read large

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 17.522 / 18.634 (31/31, errors 0, missing 0) | 7.373 / 8.295 (31/31, errors 0, missing 0) | xclip (fastest eligible) 8.699 / 9.238 (31/31, errors 0, missing 0) | -57.43% (1) | paired |
| cpu | 19.125 / 20.278 (31/31, errors 0, missing 0) | 5.738 / 6.433 (31/31, errors 0, missing 0) | xclip (fastest eligible) 5.612 / 5.970 (31/31, errors 0, missing 0) | -69.87% (1) | paired |
| command | 17.340 / 18.485 (31/31, errors 0, missing 0) | 7.201 / 8.119 (31/31, errors 0, missing 0) | xclip (fastest eligible) 8.494 / 9.091 (31/31, errors 0, missing 0) | -58.13% (1) | paired |

### focused · batch:clipboard read primary

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 7.020 / 7.634 (31/31, errors 0, missing 0) | 3.147 / 3.455 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.102 / 3.457 (31/31, errors 0, missing 0) | -55.45% (1) | paired |
| cpu | 7.782 / 8.442 (31/31, errors 0, missing 0) | 3.243 / 3.549 (31/31, errors 0, missing 0) | xclip (fastest eligible) 2.414 / 2.700 (31/31, errors 0, missing 0) | -57.86% (1) | paired |
| command | 7.009 / 7.623 (31/31, errors 0, missing 0) | 3.136 / 3.443 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.095 / 3.450 (31/31, errors 0, missing 0) | -55.52% (1) | paired |

### focused · batch:full PNG 1920x1080

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 179.482 / 189.374 (31/31, errors 0, missing 0) | 141.248 / 153.530 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 334.570 / 366.017 (31/31, errors 0, missing 0) | -20.89% (1) | paired |
| cpu | 106.794 / 118.657 (31/31, errors 0, missing 0) | 66.113 / 73.408 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 297.375 / 336.134 (31/31, errors 0, missing 0) | -38.96% (1) | paired |
| command | 98.568 / 110.015 (31/31, errors 0, missing 0) | 62.815 / 70.487 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 250.296 / 275.801 (31/31, errors 0, missing 0) | -37.13% (1) | paired |

### focused · batch:full PNG 3840x2160

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 700.348 / 854.917 (31/31, errors 0, missing 0) | 529.870 / 689.402 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 1247.060 / 1551.977 (31/31, errors 0, missing 0) | -20.43% (1) | paired |
| cpu | 420.859 / 502.116 (31/31, errors 0, missing 0) | 256.457 / 352.972 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 1037.760 / 1281.342 (31/31, errors 0, missing 0) | -38.36% (1) | paired |
| command | 422.973 / 509.644 (31/31, errors 0, missing 0) | 259.606 / 379.715 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 936.971 / 1185.922 (31/31, errors 0, missing 0) | -34.77% (1) | paired |

### focused · batch:raw RGBA 1920x1080

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 73.760 / 97.005 (31/31, errors 0, missing 0) | 61.573 / 75.041 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 191.626 / 215.716 (31/31, errors 0, missing 0) | -17.30% (1) | paired |
| cpu | 44.754 / 52.659 (31/31, errors 0, missing 0) | 23.229 / 26.235 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 226.649 / 245.557 (31/31, errors 0, missing 0) | -50.37% (1) | paired |
| command | 39.068 / 53.571 (31/31, errors 0, missing 0) | 23.422 / 33.167 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 158.277 / 174.100 (31/31, errors 0, missing 0) | -39.86% (1) | paired |

### focused · batch:raw RGBA 3840x2160

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 277.304 / 359.462 (31/31, errors 0, missing 0) | 221.499 / 323.406 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 674.842 / 817.150 (31/31, errors 0, missing 0) | -20.01% (1) | paired |
| cpu | 161.196 / 183.546 (31/31, errors 0, missing 0) | 66.644 / 78.528 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 663.891 / 778.330 (31/31, errors 0, missing 0) | -59.64% (1) | paired |
| command | 153.078 / 219.084 (31/31, errors 0, missing 0) | 81.195 / 194.463 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 537.104 / 677.272 (31/31, errors 0, missing 0) | -42.30% (1) | paired |

### focused · batch:window geometry

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.249 / 6.246 (31/31, errors 0, missing 0) | 3.248 / 3.837 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.871 / 3.340 (31/31, errors 0, missing 0) | -39.49% (1) | paired |
| cpu | 6.276 / 7.116 (31/31, errors 0, missing 0) | 3.425 / 3.775 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.206 / 2.462 (31/31, errors 0, missing 0) | -46.68% (1) | paired |
| command | 5.232 / 6.223 (31/31, errors 0, missing 0) | 3.232 / 3.815 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.844 / 3.311 (31/31, errors 0, missing 0) | -39.57% (1) | paired |

### focused · batch:window geometry 25 clients

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 11.221 / 12.449 (31/31, errors 0, missing 0) | 3.263 / 3.720 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.805 / 3.616 (31/31, errors 0, missing 0) | -71.20% (1) | paired |
| cpu | 14.379 / 15.709 (31/31, errors 0, missing 0) | 3.462 / 3.713 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.141 / 2.545 (31/31, errors 0, missing 0) | -75.99% (1) | paired |
| command | 11.203 / 12.431 (31/31, errors 0, missing 0) | 3.246 / 3.705 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.781 / 3.590 (31/31, errors 0, missing 0) | -71.27% (1) | paired |

### focused · batch:window list 25 clients

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 19.127 / 21.618 (31/31, errors 0, missing 0) | 4.290 / 4.740 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 7.959 / 10.077 (31/31, errors 0, missing 0) | -77.26% (1) | paired |
| cpu | 24.773 / 28.511 (31/31, errors 0, missing 0) | 5.116 / 5.386 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 5.349 / 6.470 (31/31, errors 0, missing 0) | -79.98% (1) | paired |
| command | 19.066 / 21.562 (31/31, errors 0, missing 0) | 4.244 / 4.665 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 7.914 / 10.030 (31/31, errors 0, missing 0) | -77.43% (1) | paired |

### focused · batch:window move

original operation failed independent verification.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 19.170 / 19.505 (31/31, errors 0, missing 0) | wmctrl 18.001 / 18.702 (31/31, errors 0, missing 0)<br>xdotool (fastest eligible) 17.935 / 18.442 (31/31, errors 0, missing 0) | — | original operation failed independent verification |
| cpu | 0/31 (errors 32, missing 0) | 4.725 / 5.067 (31/31, errors 0, missing 0) | wmctrl 2.415 / 2.829 (31/31, errors 0, missing 0)<br>xdotool (fastest eligible) 2.056 / 2.414 (31/31, errors 0, missing 0) | — | original operation failed independent verification |
| command | 0/31 (errors 32, missing 0) | 3.995 / 4.271 (31/31, errors 0, missing 0) | wmctrl 2.908 / 3.417 (31/31, errors 0, missing 0)<br>xdotool (fastest eligible) 2.679 / 3.139 (31/31, errors 0, missing 0) | — | original operation failed independent verification |

### focused · sway:active window title

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.249 / 6.062 (31/31, errors 0, missing 0) | 3.400 / 4.422 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.837 / 2.038 (31/31, errors 0, missing 0) | -36.34% (1) | paired |
| cpu | 5.783 / 6.716 (31/31, errors 0, missing 0) | 3.474 / 4.392 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.206 / 1.334 (31/31, errors 0, missing 0) | -39.62% (1) | paired |
| command | 5.235 / 6.047 (31/31, errors 0, missing 0) | 3.389 / 4.407 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.727 / 1.899 (31/31, errors 0, missing 0) | -36.43% (1) | paired |

### focused · sway:active window title 25 clients

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 7.286 / 8.044 (31/31, errors 0, missing 0) | 4.429 / 5.006 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.976 / 4.652 (31/31, errors 0, missing 0) | -39.66% (1) | paired |
| cpu | 6.626 / 7.230 (31/31, errors 0, missing 0) | 3.842 / 4.128 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 2.207 / 2.386 (31/31, errors 0, missing 0) | -43.57% (1) | paired |
| command | 7.271 / 8.030 (31/31, errors 0, missing 0) | 4.414 / 4.990 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.413 / 3.826 (31/31, errors 0, missing 0) | -39.75% (1) | paired |

### focused · sway:clipboard read

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 10.953 / 11.690 (31/31, errors 0, missing 0) | 7.563 / 8.121 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 6.466 / 7.057 (31/31, errors 0, missing 0) | -31.28% (1) | paired |
| cpu | 11.683 / 12.513 (31/31, errors 0, missing 0) | 3.500 / 3.848 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 5.476 / 5.937 (31/31, errors 0, missing 0) | -70.45% (1) | paired |
| command | 10.940 / 11.680 (31/31, errors 0, missing 0) | 7.552 / 8.110 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 6.455 / 7.046 (31/31, errors 0, missing 0) | -31.33% (1) | paired |

### focused · sway:clipboard read large

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 27.122 / 29.713 (31/31, errors 0, missing 0) | 12.852 / 13.619 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 8.682 / 9.075 (31/31, errors 0, missing 0) | -52.30% (1) | paired |
| cpu | 37.787 / 41.174 (31/31, errors 0, missing 0) | 7.941 / 8.685 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 6.134 / 6.534 (31/31, errors 0, missing 0) | -79.02% (1) | paired |
| command | 27.106 / 29.699 (31/31, errors 0, missing 0) | 12.837 / 13.601 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 8.666 / 9.060 (31/31, errors 0, missing 0) | -52.32% (1) | paired |

### focused · sway:clipboard read primary

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 10.937 / 11.336 (31/31, errors 0, missing 0) | 7.555 / 8.145 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 6.422 / 7.105 (31/31, errors 0, missing 0) | -31.23% (1) | paired |
| cpu | 11.657 / 12.260 (31/31, errors 0, missing 0) | 3.420 / 3.731 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 5.410 / 5.901 (31/31, errors 0, missing 0) | -70.88% (1) | paired |
| command | 10.927 / 11.322 (31/31, errors 0, missing 0) | 7.544 / 8.132 (31/31, errors 0, missing 0) | wl-paste (fastest eligible) 6.410 / 7.092 (31/31, errors 0, missing 0) | -31.27% (1) | paired |

### focused · sway:clipboard set

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 198.179 / 202.266 (31/31, errors 0, missing 0) | 18.128 / 20.327 (31/31, errors 0, missing 0) | wl-copy (fastest eligible) 15.636 / 16.494 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin 20.716 / 27.189 (31/31, errors 0, missing 0)<br>wl-copy from stdin 177.345 / 178.447 (31/31, errors 0, missing 0) | -90.88% (1) | paired |
| cpu | 21.600 / 24.240 (31/31, errors 0, missing 0) | 4.433 / 4.891 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 1.225 / 1.676 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 5.626 / 5.975 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 141.323 / 149.475 (31/31, errors 0, missing 0) | -79.38% (1) | paired |
| command | 185.475 / 189.309 (31/31, errors 0, missing 0) | 5.908 / 6.324 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 3.674 / 3.878 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 7.864 / 9.151 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 164.324 / 164.479 (31/31, errors 0, missing 0) | -96.82% (1) | paired |

### focused · sway:clipboard set empty

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 201.709 / 508.759 (31/31, errors 0, missing 0) | 18.509 / 70.304 (31/31, errors 0, missing 0) | wl-copy (fastest eligible) 16.222 / 52.814 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin 21.255 / 82.780 (31/31, errors 0, missing 0)<br>wl-copy from stdin (ineligible) 127.862 / 445.008 (31/31, errors 0, missing 0) | -90.79% (1) | paired |
| cpu | 22.552 / 47.291 (31/31, errors 0, missing 0) | 4.892 / 7.131 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 1.260 / 1.857 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 5.643 / 9.357 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 104.145 / 174.587 (31/31, errors 0, missing 0) | -79.00% (1) | paired |
| command | 187.949 / 462.105 (31/31, errors 0, missing 0) | 6.321 / 25.083 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 3.745 / 10.498 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 7.929 / 36.057 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 114.284 / 421.073 (31/31, errors 0, missing 0) | -96.69% (1) | paired |

### focused · sway:clipboard set large

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 200.170 / 202.759 (31/31, errors 0, missing 0) | 19.609 / 21.023 (31/31, errors 0, missing 0) | wl-copy (fastest eligible) 16.407 / 17.907 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin 19.701 / 22.455 (31/31, errors 0, missing 0)<br>wl-copy from stdin 182.437 / 185.030 (31/31, errors 0, missing 0) | -90.17% (1) | paired |
| cpu | 22.518 / 24.184 (31/31, errors 0, missing 0) | 5.015 / 5.535 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 1.347 / 1.441 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 5.777 / 6.302 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 144.860 / 158.207 (31/31, errors 0, missing 0) | -77.52% (1) | paired |
| command | 187.292 / 188.765 (31/31, errors 0, missing 0) | 7.064 / 7.838 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 3.996 / 4.210 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 6.522 / 8.456 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 169.136 / 169.890 (31/31, errors 0, missing 0) | -96.23% (1) | paired |

### focused · sway:clipboard set large and replace during paste

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 256.885 / 542.098 (31/31, errors 0, missing 0) | 62.934 / 147.844 (31/31, errors 0, missing 0) | wl-copy (fastest eligible) 59.351 / 135.372 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin 63.683 / 144.026 (31/31, errors 0, missing 0)<br>wl-copy from stdin 227.424 / 476.126 (31/31, errors 0, missing 0) | -75.26% (1) | paired |
| cpu | 25.207 / 37.879 (31/31, errors 0, missing 0) | 5.253 / 7.526 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 1.402 / 1.893 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 6.256 / 9.253 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 158.116 / 216.412 (31/31, errors 0, missing 0) | -78.70% (1) | paired |
| command | 198.382 / 428.079 (31/31, errors 0, missing 0) | 7.346 / 25.140 (31/31, errors 0, missing 0) | wl-copy (different operation boundary) 4.178 / 10.018 (31/31, errors 0, missing 0)<br>wl-copy explicit MIME from stdin (different operation boundary) 7.093 / 28.867 (31/31, errors 0, missing 0)<br>wl-copy from stdin (different operation boundary) 169.789 / 390.439 (31/31, errors 0, missing 0) | -96.27% (1) | paired |

### focused · sway:full PNG 1280x720

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 135.183 / 389.361 (31/31, errors 0, missing 0) | 134.150 / 331.091 (31/31, errors 0, missing 0) | grim (fastest eligible) 163.850 / 440.877 (31/31, errors 0, missing 0) | -9.66% (0.9996) | paired |
| cpu | 48.490 / 54.695 (31/31, errors 0, missing 0) | 32.400 / 37.473 (31/31, errors 0, missing 0) | grim (fastest eligible) 65.933 / 69.037 (31/31, errors 0, missing 0) | -34.44% (1) | paired |
| command | 50.172 / 141.127 (31/31, errors 0, missing 0) | 38.297 / 100.636 (31/31, errors 0, missing 0) | grim (fastest eligible) 75.224 / 187.835 (31/31, errors 0, missing 0) | -29.62% (1) | paired |

### focused · sway:full PNG 3840x2160

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 647.454 / 1221.074 (31/31, errors 0, missing 0) | 568.178 / 825.332 (31/31, errors 0, missing 0) | grim (ineligible) 844.266 / 1104.352 (31/31, errors 0, missing 0) | -11.28% (1) | paired |
| cpu | 206.513 / 308.304 (31/31, errors 0, missing 0) | 133.305 / 196.098 (31/31, errors 0, missing 0) | grim (ineligible) 371.901 / 489.571 (31/31, errors 0, missing 0) | -36.07% (1) | paired |
| command | 228.210 / 416.208 (31/31, errors 0, missing 0) | 159.042 / 268.045 (31/31, errors 0, missing 0) | grim (ineligible) 395.109 / 527.050 (31/31, errors 0, missing 0) | -32.43% (1) | paired |

### focused · sway:literal text 35 chars

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 755.548 / 766.771 (31/31, errors 0, missing 0) | 44.590 / 63.583 (31/31, errors 0, missing 0) | wtype (ineligible) 168.266 / 196.581 (11/31, errors 21, missing 0)<br>wtype -s 5 before input (fastest eligible) 175.409 / 193.566 (31/31, errors 0, missing 0) | -94.08% (1) | paired |
| observed | 721.579 / 726.812 (31/31, errors 0, missing 0) | 14.257 / 18.308 (31/31, errors 0, missing 0) | wtype (ineligible) 154.250 / 160.817 (11/31, errors 21, missing 0)<br>wtype -s 5 before input (fastest eligible) 159.173 / 161.453 (31/31, errors 0, missing 0) | -98.02% (1) | paired |
| cpu | 15.710 / 23.501 (31/31, errors 0, missing 0) | 4.036 / 5.436 (31/31, errors 0, missing 0) | wtype (ineligible) 4.174 / 7.025 (11/31, errors 21, missing 0)<br>wtype -s 5 before input (fastest eligible) 4.134 / 5.130 (31/31, errors 0, missing 0) | -74.70% (1) | paired |
| command | 742.631 / 747.348 (31/31, errors 0, missing 0) | 6.266 / 7.453 (31/31, errors 0, missing 0) | wtype (ineligible) 158.654 / 165.250 (11/31, errors 21, missing 0)<br>wtype -s 5 before input (fastest eligible) 163.433 / 165.855 (31/31, errors 0, missing 0) | -99.16% (1) | paired |

### focused · sway:move + click

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 50.474 / 53.314 (31/31, errors 0, missing 0) | 21.713 / 26.804 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 19.100 / 24.596 (31/31, errors 0, missing 0) | -58.60% (1) | paired |
| cpu | 7.651 / 8.428 (31/31, errors 0, missing 0) | 4.004 / 4.397 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.078 / 1.146 (31/31, errors 0, missing 0) | -47.63% (1) | paired |
| command | 48.650 / 49.244 (31/31, errors 0, missing 0) | 3.671 / 4.037 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.590 / 1.745 (31/31, errors 0, missing 0) | -92.48% (1) | paired |

### focused · sway:move pointer

original operation failed independent verification.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 9.483 / 12.000 (24/31, errors 7, missing 0) | 5.081 / 7.222 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.058 / 5.042 (31/31, errors 0, missing 0) | — | original operation failed independent verification |
| cpu | 7.604 / 8.806 (24/31, errors 7, missing 0) | 4.184 / 4.820 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.077 / 1.441 (31/31, errors 0, missing 0) | — | original operation failed independent verification |
| command | 8.564 / 9.414 (24/31, errors 7, missing 0) | 3.782 / 4.395 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.631 / 2.100 (31/31, errors 0, missing 0) | — | original operation failed independent verification |

### focused · sway:output list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 6.107 / 7.609 (31/31, errors 0, missing 0) | 3.981 / 4.633 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.944 / 3.112 (31/31, errors 0, missing 0) | -36.32% (1) | paired |
| cpu | 7.284 / 8.710 (31/31, errors 0, missing 0) | 4.047 / 4.706 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.229 / 1.785 (31/31, errors 0, missing 0) | -44.64% (1) | paired |
| command | 6.029 / 7.524 (31/31, errors 0, missing 0) | 3.918 / 4.562 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.845 / 2.996 (31/31, errors 0, missing 0) | -36.62% (1) | paired |

### focused · sway:output list 2 Xwayland displays

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.846 / 5.732 (31/31, errors 0, missing 0) | 3.364 / 3.859 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.703 / 3.071 (31/31, errors 0, missing 0) | -31.30% (1) | paired |
| cpu | 5.731 / 6.665 (31/31, errors 0, missing 0) | 3.404 / 4.020 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 1.963 / 2.176 (31/31, errors 0, missing 0) | -40.58% (1) | paired |
| command | 4.780 / 5.663 (31/31, errors 0, missing 0) | 3.302 / 3.766 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.638 / 3.009 (31/31, errors 0, missing 0) | -31.65% (1) | paired |

### focused · sway:output list 2 fractional displays

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.524 / 6.645 (31/31, errors 0, missing 0) | 3.260 / 4.430 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.640 / 2.347 (31/31, errors 0, missing 0) | -41.15% (1) | paired |
| cpu | 6.621 / 7.828 (31/31, errors 0, missing 0) | 3.405 / 4.338 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.085 / 1.462 (31/31, errors 0, missing 0) | -48.54% (1) | paired |
| command | 5.439 / 6.516 (31/31, errors 0, missing 0) | 3.186 / 4.304 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.567 / 2.191 (31/31, errors 0, missing 0) | -41.74% (1) | paired |

### focused · sway:output list 2 scaled displays

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.327 / 6.540 (31/31, errors 0, missing 0) | 3.274 / 4.230 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.731 / 2.076 (31/31, errors 0, missing 0) | -37.20% (1) | paired |
| cpu | 6.412 / 7.059 (31/31, errors 0, missing 0) | 3.453 / 4.121 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.127 / 1.373 (31/31, errors 0, missing 0) | -45.87% (1) | paired |
| command | 5.237 / 6.462 (31/31, errors 0, missing 0) | 3.177 / 4.138 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.634 / 1.946 (31/31, errors 0, missing 0) | -38.47% (1) | paired |

### focused · sway:screen resolution 2 Xwayland displays

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.881 / 5.740 (31/31, errors 0, missing 0) | 3.280 / 3.785 (31/31, errors 0, missing 0) | xwininfo (fastest eligible) 1.584 / 1.856 (31/31, errors 0, missing 0) | -33.60% (1) | paired |
| cpu | 5.819 / 6.539 (31/31, errors 0, missing 0) | 3.474 / 4.002 (31/31, errors 0, missing 0) | xwininfo (fastest eligible) 1.236 / 1.354 (31/31, errors 0, missing 0) | -41.38% (1) | paired |
| command | 4.872 / 5.728 (31/31, errors 0, missing 0) | 3.267 / 3.770 (31/31, errors 0, missing 0) | xwininfo (fastest eligible) 1.559 / 1.833 (31/31, errors 0, missing 0) | -33.67% (1) | paired |

### focused · sway:single key

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 53.142 / 79.764 (31/31, errors 0, missing 0) | 30.516 / 47.521 (31/31, errors 0, missing 0) | wtype (ineligible) 35.598 / 54.374 (7/31, errors 25, missing 0)<br>wtype -s 5 before input (fastest eligible) 37.593 / 56.818 (31/31, errors 0, missing 0) | -43.22% (1) | paired |
| observed | 8.814 / 11.430 (31/31, errors 0, missing 0) | 6.207 / 7.715 (31/31, errors 0, missing 0) | wtype (ineligible) 5.060 / 5.833 (7/31, errors 25, missing 0)<br>wtype -s 5 before input (fastest eligible) 9.581 / 15.968 (31/31, errors 0, missing 0) | -29.58% (1) | paired |
| cpu | 8.024 / 9.732 (31/31, errors 0, missing 0) | 4.055 / 5.375 (31/31, errors 0, missing 0) | wtype (ineligible) 1.746 / 2.100 (7/31, errors 25, missing 0)<br>wtype -s 5 before input (fastest eligible) 1.764 / 2.431 (31/31, errors 0, missing 0) | -50.08% (1) | paired |
| command | 29.199 / 35.478 (31/31, errors 0, missing 0) | 6.195 / 8.710 (31/31, errors 0, missing 0) | wtype (ineligible) 8.778 / 10.666 (7/31, errors 25, missing 0)<br>wtype -s 5 before input (fastest eligible) 13.810 / 19.151 (31/31, errors 0, missing 0) | -79.07% (1) | paired |

### focused · sway:window activate-id

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 9.557 / 12.454 (31/31, errors 0, missing 0) | 6.493 / 8.363 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.773 / 4.599 (31/31, errors 0, missing 0) | -29.84% (1) | paired |
| observed | 6.269 / 8.227 (31/31, errors 0, missing 0) | 3.740 / 4.891 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.359 / 1.846 (31/31, errors 0, missing 0) | -42.03% (1) | paired |
| cpu | 7.129 / 8.794 (31/31, errors 0, missing 0) | 3.886 / 5.208 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 0.987 / 1.424 (31/31, errors 0, missing 0) | -44.09% (1) | paired |
| command | 7.128 / 9.159 (31/31, errors 0, missing 0) | 4.263 / 5.962 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 1.633 / 2.148 (31/31, errors 0, missing 0) | -42.38% (1) | paired |

### focused · sway:window activate-id 25 clients

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 15.967 / 18.416 (31/31, errors 0, missing 0) | 9.819 / 11.689 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 5.977 / 7.118 (31/31, errors 0, missing 0) | -38.41% (1) | paired |
| observed | 9.685 / 11.192 (31/31, errors 0, missing 0) | 4.957 / 5.847 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.467 / 1.770 (31/31, errors 0, missing 0) | -48.99% (1) | paired |
| cpu | 8.493 / 10.145 (31/31, errors 0, missing 0) | 4.227 / 4.940 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 0.985 / 1.138 (31/31, errors 0, missing 0) | -50.67% (1) | paired |
| command | 11.560 / 13.350 (31/31, errors 0, missing 0) | 5.330 / 6.706 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 1.726 / 2.304 (31/31, errors 0, missing 0) | -53.10% (1) | paired |

### focused · sway:window activate-id already focused

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.912 / 12.222 (31/31, errors 0, missing 0) | 6.009 / 7.772 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.179 / 4.799 (31/31, errors 0, missing 0) | -34.26% (1) | paired |
| observed | 0/31 (errors 0, missing 31) | 0/31 (errors 0, missing 31) | swaymsg 0/31 (errors 0, missing 31) | — | candidate measurement incomplete |
| cpu | 6.731 / 8.981 (31/31, errors 0, missing 0) | 3.878 / 4.740 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 0.805 / 1.214 (31/31, errors 0, missing 0) | -44.13% (1) | paired |
| command | 6.684 / 9.104 (31/31, errors 0, missing 0) | 3.857 / 4.984 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 1.263 / 1.883 (31/31, errors 0, missing 0) | -42.75% (1) | paired |

### focused · sway:window close-id

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 60.323 / 62.689 (31/31, errors 0, missing 0) | 38.610 / 73.864 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 34.886 / 66.791 (31/31, errors 0, missing 0) | -35.14% (1) | paired |
| observed | 6.630 / 8.172 (31/31, errors 0, missing 0) | 3.570 / 4.771 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 1.084 / 1.712 (31/31, errors 0, missing 0) | -44.99% (1) | paired |
| cpu | 8.202 / 10.344 (31/31, errors 0, missing 0) | 3.989 / 4.887 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 0.844 / 1.239 (31/31, errors 0, missing 0) | -49.90% (1) | paired |
| command | 58.307 / 59.622 (31/31, errors 0, missing 0) | 4.832 / 6.446 (31/31, errors 0, missing 0) | swaymsg (different operation boundary) 1.198 / 1.904 (31/31, errors 0, missing 0) | -90.22% (1) | paired |

### focused · sway:window geometry 25 clients

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.494 / 10.736 (31/31, errors 0, missing 0) | 5.916 / 7.147 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.936 / 4.863 (31/31, errors 0, missing 0) | -31.04% (1) | paired |
| cpu | 6.941 / 8.202 (31/31, errors 0, missing 0) | 4.297 / 5.003 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 2.205 / 2.476 (31/31, errors 0, missing 0) | -38.53% (1) | paired |
| command | 8.449 / 10.693 (31/31, errors 0, missing 0) | 5.876 / 7.080 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.401 / 4.365 (31/31, errors 0, missing 0) | -31.14% (1) | paired |

### focused · sway:window list 25 clients

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 38.142 / 50.518 (31/31, errors 0, missing 0) | 5.902 / 7.238 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.876 / 4.361 (31/31, errors 0, missing 0) | -84.57% (1) | paired |
| cpu | 18.739 / 24.638 (31/31, errors 0, missing 0) | 4.408 / 5.267 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 2.200 / 2.345 (31/31, errors 0, missing 0) | -76.67% (1) | paired |
| command | 37.974 / 50.353 (31/31, errors 0, missing 0) | 5.744 / 7.055 (31/31, errors 0, missing 0) | swaymsg (fastest eligible) 3.373 / 3.867 (31/31, errors 0, missing 0) | -84.92% (1) | paired |

### commands · command:version

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 3.438 / 4.623 (31/31, errors 0, missing 0) | 2.588 / 3.466 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.26% (1) | paired |
| cpu | 3.756 / 4.198 (31/31, errors 0, missing 0) | 2.636 / 3.044 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.07% (1) | paired |
| command | 3.393 / 4.586 (31/31, errors 0, missing 0) | 2.549 / 3.431 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.34% (1) | paired |

### commands · command:docs#write complete Markdown tree

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 25.354 / 94.378 (31/31, errors 0, missing 0) | 22.774 / 70.918 (31/31, errors 0, missing 0) | no peer attempts recorded | -10.06% (1) | paired |
| cpu | 19.526 / 31.022 (31/31, errors 0, missing 0) | 17.581 / 25.973 (31/31, errors 0, missing 0) | no peer attempts recorded | -10.44% (1) | paired |
| command | 19.730 / 76.962 (31/31, errors 0, missing 0) | 17.426 / 50.223 (31/31, errors 0, missing 0) | no peer attempts recorded | -13.86% (0.9999) | paired |

### commands · command:info

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.958 / 7.186 (31/31, errors 0, missing 0) | 4.921 / 5.479 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.12% (1) | paired |
| cpu | 7.108 / 8.115 (31/31, errors 0, missing 0) | 6.087 / 6.815 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.34% (1) | paired |
| command | 5.915 / 7.150 (31/31, errors 0, missing 0) | 4.884 / 5.431 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.17% (1) | paired |

### commands · command:session type

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 3.575 / 4.595 (31/31, errors 0, missing 0) | 2.614 / 3.256 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.99% (1) | paired |
| cpu | 3.985 / 4.734 (31/31, errors 0, missing 0) | 3.016 / 3.397 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.14% (1) | paired |
| command | 3.547 / 4.559 (31/31, errors 0, missing 0) | 2.588 / 3.212 (31/31, errors 0, missing 0) | no peer attempts recorded | -28.04% (1) | paired |

### session-control · command:session start#named headless readiness and verified stop

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 332.226 / 337.319 (31/31, errors 0, missing 0) | 100.504 / 110.927 (31/31, errors 0, missing 0) | no peer attempts recorded | -69.86% (1) | paired |
| observed | 317.780 / 323.449 (31/31, errors 0, missing 0) | 55.967 / 58.167 (31/31, errors 0, missing 0) | no peer attempts recorded | -82.43% (1) | paired |
| cpu | 103.924 / 117.327 (31/31, errors 0, missing 0) | 96.277 / 107.080 (31/31, errors 0, missing 0) | no peer attempts recorded | -7.88% (1) | paired |
| command | 332.204 / 337.296 (31/31, errors 0, missing 0) | 100.482 / 110.904 (31/31, errors 0, missing 0) | no peer attempts recorded | -69.86% (1) | paired |

### session-control · command:session inspect

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.006 / 4.888 (31/31, errors 0, missing 0) | 3.453 / 4.005 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.37% (1) | paired |
| cpu | 4.394 / 4.920 (31/31, errors 0, missing 0) | 3.462 / 4.112 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.89% (1) | paired |
| command | 3.960 / 4.801 (31/31, errors 0, missing 0) | 3.407 / 3.929 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.41% (1) | paired |

### session-control · command:session attach

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.043 / 4.572 (31/31, errors 0, missing 0) | 3.414 / 3.730 (31/31, errors 0, missing 0) | no peer attempts recorded | -15.85% (1) | paired |
| cpu | 4.455 / 4.987 (31/31, errors 0, missing 0) | 3.520 / 3.912 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.90% (1) | paired |
| command | 3.993 / 4.521 (31/31, errors 0, missing 0) | 3.346 / 3.671 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.17% (1) | paired |

### session-control · command:session stop

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.003 / 8.848 (31/31, errors 0, missing 0) | 7.353 / 8.268 (31/31, errors 0, missing 0) | no peer attempts recorded | -6.84% (1) | paired |
| cpu | 4.591 / 5.349 (31/31, errors 0, missing 0) | 4.006 / 4.414 (31/31, errors 0, missing 0) | no peer attempts recorded | -11.76% (1) | paired |
| command | 6.843 / 7.901 (31/31, errors 0, missing 0) | 6.154 / 7.273 (31/31, errors 0, missing 0) | no peer attempts recorded | -8.41% (1) | paired |

### session-control · command:session recover#published stale reservation

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 3.831 / 4.530 (31/31, errors 0, missing 0) | 3.161 / 3.482 (31/31, errors 0, missing 0) | no peer attempts recorded | -18.18% (1) | paired |
| cpu | 4.234 / 4.806 (31/31, errors 0, missing 0) | 3.366 / 3.656 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.46% (1) | paired |
| command | 3.744 / 4.419 (31/31, errors 0, missing 0) | 3.067 / 3.392 (31/31, errors 0, missing 0) | no peer attempts recorded | -18.44% (1) | paired |

### commands · command:output list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.553 / 4.911 (31/31, errors 0, missing 0) | 3.039 / 3.554 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.327 / 2.663 (31/31, errors 0, missing 0) | -33.38% (1) | paired |
| cpu | 5.243 / 5.600 (31/31, errors 0, missing 0) | 3.176 / 3.755 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 1.826 / 2.069 (31/31, errors 0, missing 0) | -38.34% (1) | paired |
| command | 4.458 / 4.834 (31/31, errors 0, missing 0) | 2.973 / 3.460 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.286 / 2.600 (31/31, errors 0, missing 0) | -33.66% (1) | paired |

### commands · command:window list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.217 / 5.823 (31/31, errors 0, missing 0) | 3.657 / 4.183 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.83% (1) | paired |
| cpu | 6.164 / 7.032 (31/31, errors 0, missing 0) | 4.268 / 4.868 (31/31, errors 0, missing 0) | no peer attempts recorded | -30.42% (1) | paired |
| command | 5.179 / 5.786 (31/31, errors 0, missing 0) | 3.624 / 4.153 (31/31, errors 0, missing 0) | no peer attempts recorded | -30.00% (1) | paired |

### commands · command:window active

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.041 / 12.743 (31/31, errors 0, missing 0) | 3.119 / 6.530 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 3.079 / 5.240 (31/31, errors 0, missing 0) | -38.47% (1) | paired |
| cpu | 5.797 / 7.433 (31/31, errors 0, missing 0) | 3.281 / 4.326 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.389 / 3.215 (31/31, errors 0, missing 0) | -43.20% (1) | paired |
| command | 5.002 / 12.706 (31/31, errors 0, missing 0) | 3.083 / 6.496 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 3.045 / 5.202 (31/31, errors 0, missing 0) | -38.56% (1) | paired |

### commands · command:window active-info

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.749 / 24.378 (31/31, errors 0, missing 0) | 4.131 / 23.452 (31/31, errors 0, missing 0) | no peer attempts recorded | -28.46% (1) | paired |
| cpu | 6.697 / 9.514 (31/31, errors 0, missing 0) | 4.926 / 6.860 (31/31, errors 0, missing 0) | no peer attempts recorded | -28.17% (1) | paired |
| command | 5.701 / 24.331 (31/31, errors 0, missing 0) | 4.084 / 23.400 (31/31, errors 0, missing 0) | no peer attempts recorded | -28.63% (1) | paired |

### commands · command:window find

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.629 / 7.973 (31/31, errors 0, missing 0) | 4.119 / 5.435 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.62% (1) | paired |
| cpu | 6.674 / 7.758 (31/31, errors 0, missing 0) | 4.893 / 6.264 (31/31, errors 0, missing 0) | no peer attempts recorded | -26.84% (1) | paired |
| command | 5.593 / 7.936 (31/31, errors 0, missing 0) | 4.084 / 5.390 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.90% (1) | paired |

### commands · command:window find-by-title

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.364 / 6.189 (31/31, errors 0, missing 0) | 3.947 / 4.488 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.06% (1) | paired |
| cpu | 6.398 / 7.003 (31/31, errors 0, missing 0) | 4.727 / 5.104 (31/31, errors 0, missing 0) | no peer attempts recorded | -28.13% (1) | paired |
| command | 5.325 / 6.145 (31/31, errors 0, missing 0) | 3.915 / 4.447 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.43% (1) | paired |

### commands · command:window get-geometry#X11 verified frame

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.713 / 11.245 (31/31, errors 0, missing 0) | 3.488 / 6.873 (31/31, errors 0, missing 0) | no peer attempts recorded | -40.49% (1) | paired |
| cpu | 6.587 / 8.047 (31/31, errors 0, missing 0) | 3.505 / 4.885 (31/31, errors 0, missing 0) | no peer attempts recorded | -47.38% (1) | paired |
| command | 5.644 / 11.172 (31/31, errors 0, missing 0) | 3.428 / 6.794 (31/31, errors 0, missing 0) | no peer attempts recorded | -41.01% (1) | paired |

### commands · command:window is-visible

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.966 / 6.192 (31/31, errors 0, missing 0) | 3.755 / 4.882 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.34% (1) | paired |
| cpu | 5.740 / 6.762 (31/31, errors 0, missing 0) | 4.286 / 5.352 (31/31, errors 0, missing 0) | no peer attempts recorded | -24.75% (1) | paired |
| command | 4.938 / 6.164 (31/31, errors 0, missing 0) | 3.731 / 4.849 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.43% (1) | paired |

### commands · command:window wait-for

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.580 / 6.385 (31/31, errors 0, missing 0) | 4.016 / 4.782 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.27% (1) | paired |
| cpu | 6.570 / 7.238 (31/31, errors 0, missing 0) | 4.815 / 5.339 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.86% (1) | paired |
| command | 5.541 / 6.349 (31/31, errors 0, missing 0) | 3.966 / 4.739 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.40% (1) | paired |

### commands · command:window activate

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 60.517 / 70.397 (31/31, errors 0, missing 0) | 17.881 / 19.549 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 81.213 / 95.036 (31/31, errors 0, missing 0) | -70.78% (1) | paired |
| cpu | 9.094 / 11.736 (31/31, errors 0, missing 0) | 5.776 / 6.568 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 12.762 / 17.492 (31/31, errors 0, missing 0) | -36.44% (1) | paired |
| command | 57.649 / 65.786 (31/31, errors 0, missing 0) | 14.813 / 15.868 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 78.313 / 91.401 (31/31, errors 0, missing 0) | -74.38% (1) | paired |

### commands · command:window activate-id

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 61.483 / 127.212 (31/31, errors 0, missing 0) | 17.257 / 82.303 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 67.124 / 127.580 (31/31, errors 0, missing 0) | -71.76% (1) | paired |
| cpu | 9.866 / 12.968 (31/31, errors 0, missing 0) | 4.401 / 7.220 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 3.092 / 4.619 (31/31, errors 0, missing 0) | -52.20% (1) | paired |
| command | 58.469 / 101.604 (31/31, errors 0, missing 0) | 14.423 / 60.702 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 63.813 / 106.200 (31/31, errors 0, missing 0) | -75.32% (1) | paired |

### commands · command:window resize

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 26.646 / 29.596 (31/31, errors 0, missing 0) | 25.970 / 31.995 (31/31, errors 0, missing 0) | no peer attempts recorded | -3.17% (0.9999) | paired |
| cpu | 7.241 / 8.348 (31/31, errors 0, missing 0) | 4.788 / 6.228 (31/31, errors 0, missing 0) | no peer attempts recorded | -33.42% (1) | paired |
| command | 6.025 / 7.913 (31/31, errors 0, missing 0) | 4.025 / 6.288 (31/31, errors 0, missing 0) | no peer attempts recorded | -31.22% (1) | paired |

### commands · command:window minimize#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.674 / 10.305 (31/31, errors 0, missing 0) | 6.264 / 7.713 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 17.599 / 19.807 (31/31, errors 0, missing 0) | -27.92% (1) | paired |
| cpu | 7.397 / 8.746 (31/31, errors 0, missing 0) | 4.572 / 5.183 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 10.734 / 13.098 (31/31, errors 0, missing 0) | -37.51% (1) | paired |
| command | 6.320 / 7.707 (31/31, errors 0, missing 0) | 4.001 / 5.369 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 15.399 / 17.332 (31/31, errors 0, missing 0) | -39.22% (1) | paired |

### commands · command:window maximize#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 11.066 / 13.131 (31/31, errors 0, missing 0) | 9.599 / 12.383 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 9.876 / 11.795 (31/31, errors 0, missing 0) | -13.13% (1) | paired |
| cpu | 7.688 / 9.410 (31/31, errors 0, missing 0) | 5.445 / 6.583 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.977 / 3.539 (31/31, errors 0, missing 0) | -25.22% (1) | paired |
| command | 6.226 / 8.058 (31/31, errors 0, missing 0) | 4.638 / 6.284 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 3.740 / 4.143 (31/31, errors 0, missing 0) | -26.51% (1) | paired |

### commands · command:window fullscreen#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 7.638 / 8.633 (31/31, errors 0, missing 0) | 5.994 / 6.966 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 5.164 / 6.637 (31/31, errors 0, missing 0) | -22.46% (1) | paired |
| cpu | 6.130 / 7.465 (31/31, errors 0, missing 0) | 4.317 / 4.855 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.361 / 2.620 (31/31, errors 0, missing 0) | -30.29% (1) | paired |
| command | 5.124 / 6.210 (31/31, errors 0, missing 0) | 3.569 / 4.549 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.782 / 3.062 (31/31, errors 0, missing 0) | -30.05% (1) | paired |

### commands · command:window unfullscreen#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 7.587 / 8.323 (31/31, errors 0, missing 0) | 5.854 / 7.649 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 4.955 / 6.219 (31/31, errors 0, missing 0) | -24.07% (1) | paired |
| cpu | 6.512 / 7.574 (31/31, errors 0, missing 0) | 4.416 / 5.102 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.396 / 3.189 (31/31, errors 0, missing 0) | -30.59% (1) | paired |
| command | 5.358 / 6.200 (31/31, errors 0, missing 0) | 3.629 / 4.941 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.907 / 3.774 (31/31, errors 0, missing 0) | -30.31% (1) | paired |

### commands · command:window close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 49.603 / 54.059 (31/31, errors 0, missing 0) | 48.881 / 51.142 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 49.266 / 51.883 (31/31, errors 0, missing 0) | -4.42% (1) | paired |
| cpu | 7.256 / 8.688 (31/31, errors 0, missing 0) | 5.124 / 6.005 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.849 / 3.514 (31/31, errors 0, missing 0) | -33.21% (1) | paired |
| command | 5.797 / 6.781 (31/31, errors 0, missing 0) | 4.119 / 4.790 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 3.344 / 4.180 (31/31, errors 0, missing 0) | -31.52% (1) | paired |

### commands · command:window close-id#X11 verified graceful close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 72.304 / 76.959 (31/31, errors 0, missing 0) | 51.456 / 53.445 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 48.863 / 53.717 (31/31, errors 0, missing 0) | -30.26% (1) | paired |
| cpu | 9.531 / 10.914 (31/31, errors 0, missing 0) | 4.389 / 5.324 (31/31, errors 0, missing 0) | wmctrl (different operation boundary) 2.589 / 2.960 (31/31, errors 0, missing 0) | -53.95% (1) | paired |
| command | 57.796 / 58.775 (31/31, errors 0, missing 0) | 6.180 / 7.076 (31/31, errors 0, missing 0) | wmctrl (different operation boundary) 2.966 / 3.498 (31/31, errors 0, missing 0) | -89.46% (1) | paired |

### commands · command:window wait-close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 117.073 / 121.184 (31/31, errors 0, missing 0) | 115.638 / 118.161 (31/31, errors 0, missing 0) | no peer attempts recorded | -0.81% (1) | paired |
| cpu | 19.336 / 21.676 (31/31, errors 0, missing 0) | 13.709 / 14.670 (31/31, errors 0, missing 0) | no peer attempts recorded | -30.61% (1) | paired |
| command | 106.573 / 108.496 (31/31, errors 0, missing 0) | 104.917 / 106.086 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.62% (1) | paired |

### commands · command:launch

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 625.960 / 715.329 (31/31, errors 0, missing 0) | 462.530 / 689.277 (31/31, errors 0, missing 0) | no peer attempts recorded | -22.78% (1) | paired |
| cpu | 18.392 / 20.671 (31/31, errors 0, missing 0) | 12.006 / 14.480 (31/31, errors 0, missing 0) | no peer attempts recorded | -33.83% (1) | paired |
| command | 608.271 / 636.697 (31/31, errors 0, missing 0) | 435.801 / 544.627 (31/31, errors 0, missing 0) | no peer attempts recorded | -26.33% (1) | paired |

### commands · command:input move

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 9.687 / 30.482 (31/31, errors 0, missing 0) | 7.201 / 29.964 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 7.353 / 40.591 (31/31, errors 0, missing 0) | -16.14% (0.9996) | paired |
| cpu | 5.912 / 7.949 (31/31, errors 0, missing 0) | 3.520 / 5.190 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.575 / 3.713 (31/31, errors 0, missing 0) | -37.61% (1) | paired |
| command | 5.669 / 14.998 (31/31, errors 0, missing 0) | 3.397 / 13.859 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 3.626 / 14.620 (31/31, errors 0, missing 0) | -32.50% (1) | paired |

### commands · command:input move-relative

unsupported by both builds on X11 (no authoritative pointer coordinate mapping).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |
| cpu | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |
| command | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |

### commands · command:input location

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.332 / 8.041 (31/31, errors 0, missing 0) | 3.155 / 6.756 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 3.155 / 5.097 (31/31, errors 0, missing 0) | -29.20% (1) | paired |
| cpu | 5.132 / 7.100 (31/31, errors 0, missing 0) | 3.483 / 4.741 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.268 / 3.406 (31/31, errors 0, missing 0) | -32.87% (1) | paired |
| command | 4.299 / 8.004 (31/31, errors 0, missing 0) | 3.120 / 6.719 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 3.101 / 5.036 (31/31, errors 0, missing 0) | -29.38% (1) | paired |

### commands · command:input click

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 59.571 / 71.807 (31/31, errors 0, missing 0) | 17.096 / 24.209 (31/31, errors 0, missing 0) | no peer attempts recorded | -70.69% (1) | paired |
| cpu | 7.021 / 8.375 (31/31, errors 0, missing 0) | 5.077 / 6.099 (31/31, errors 0, missing 0) | no peer attempts recorded | -31.16% (1) | paired |
| command | 56.847 / 62.736 (31/31, errors 0, missing 0) | 4.591 / 14.601 (31/31, errors 0, missing 0) | no peer attempts recorded | -91.72% (1) | paired |

### commands · command:input click-center

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 57.788 / 59.312 (31/31, errors 0, missing 0) | 18.145 / 21.099 (31/31, errors 0, missing 0) | no peer attempts recorded | -68.81% (1) | paired |
| cpu | 6.077 / 7.076 (31/31, errors 0, missing 0) | 4.371 / 5.081 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.11% (1) | paired |
| command | 55.438 / 56.525 (31/31, errors 0, missing 0) | 3.721 / 4.728 (31/31, errors 0, missing 0) | no peer attempts recorded | -93.30% (1) | paired |

### commands · command:input click-screen

unsupported by both builds on X11 (no authoritative pointer coordinate mapping).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |
| cpu | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |
| command | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |

### commands · command:input click-window

unsupported by both builds on X11 (no authoritative pointer coordinate mapping).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |
| cpu | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |
| command | 0/31 (errors 32, missing 0) | 0/31 (errors 32, missing 0) | no peer attempts recorded | — | unsupported by both builds on X11 (no authoritative pointer coordinate mapping) |

### commands · command:input double-click

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 29.525 / 42.390 (31/31, errors 0, missing 0) | 29.685 / 42.119 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.96% (0.9252) | paired |
| cpu | 6.197 / 7.461 (31/31, errors 0, missing 0) | 4.871 / 5.781 (31/31, errors 0, missing 0) | no peer attempts recorded | -22.52% (1) | paired |
| command | 25.651 / 26.816 (31/31, errors 0, missing 0) | 24.507 / 25.253 (31/31, errors 0, missing 0) | no peer attempts recorded | -4.45% (1) | paired |

### commands · command:input drag-and-drop

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.284 / 36.446 (31/31, errors 0, missing 0) | 22.148 / 27.999 (31/31, errors 0, missing 0) | no peer attempts recorded | -3.60% (0.9996) | paired |
| cpu | 5.687 / 7.129 (31/31, errors 0, missing 0) | 4.585 / 5.995 (31/31, errors 0, missing 0) | no peer attempts recorded | -19.13% (1) | paired |
| command | 5.004 / 12.613 (31/31, errors 0, missing 0) | 4.043 / 10.715 (31/31, errors 0, missing 0) | no peer attempts recorded | -18.95% (1) | paired |

### commands · command:input sendkeys

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 470.479 / 479.612 (31/31, errors 0, missing 0) | 36.825 / 47.265 (31/31, errors 0, missing 0) | no peer attempts recorded | -92.16% (1) | paired |
| cpu | 9.913 / 11.021 (31/31, errors 0, missing 0) | 6.147 / 7.198 (31/31, errors 0, missing 0) | no peer attempts recorded | -36.99% (1) | paired |
| command | 459.886 / 462.942 (31/31, errors 0, missing 0) | 5.752 / 8.194 (31/31, errors 0, missing 0) | no peer attempts recorded | -98.76% (1) | paired |

### commands · command:input type

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 466.954 / 474.102 (31/31, errors 0, missing 0) | 30.682 / 41.972 (31/31, errors 0, missing 0) | no peer attempts recorded | -93.46% (1) | paired |
| cpu | 9.748 / 11.285 (31/31, errors 0, missing 0) | 6.210 / 6.851 (31/31, errors 0, missing 0) | no peer attempts recorded | -37.12% (1) | paired |
| command | 459.761 / 464.074 (31/31, errors 0, missing 0) | 5.495 / 7.137 (31/31, errors 0, missing 0) | no peer attempts recorded | -98.81% (1) | paired |

### commands · command:input scroll down

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 16.836 / 25.761 (31/31, errors 0, missing 0) | 15.698 / 23.677 (31/31, errors 0, missing 0) | no peer attempts recorded | -7.14% (0.9999) | paired |
| cpu | 5.580 / 6.164 (31/31, errors 0, missing 0) | 4.546 / 5.062 (31/31, errors 0, missing 0) | no peer attempts recorded | -18.87% (1) | paired |
| command | 5.136 / 6.267 (31/31, errors 0, missing 0) | 4.194 / 5.347 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.56% (1) | paired |

### commands · command:input scroll left

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 16.973 / 24.679 (31/31, errors 0, missing 0) | 16.485 / 24.464 (31/31, errors 0, missing 0) | no peer attempts recorded | -3.03% (0.9983) | paired |
| cpu | 5.570 / 6.290 (31/31, errors 0, missing 0) | 4.713 / 5.203 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.83% (1) | paired |
| command | 4.975 / 6.059 (31/31, errors 0, missing 0) | 4.103 / 5.183 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.57% (1) | paired |

### commands · command:input scroll right

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 19.083 / 27.123 (31/31, errors 0, missing 0) | 16.689 / 26.573 (31/31, errors 0, missing 0) | no peer attempts recorded | -9.48% (0.9999) | paired |
| cpu | 5.545 / 6.481 (31/31, errors 0, missing 0) | 4.582 / 5.131 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.83% (1) | paired |
| command | 5.248 / 6.972 (31/31, errors 0, missing 0) | 4.201 / 5.084 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.83% (1) | paired |

### commands · command:input scroll up

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 16.528 / 24.613 (31/31, errors 0, missing 0) | 16.614 / 25.614 (31/31, errors 0, missing 0) | no peer attempts recorded | +2.88% (0.7634) | paired |
| cpu | 5.534 / 6.309 (31/31, errors 0, missing 0) | 4.537 / 5.525 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.87% (1) | paired |
| command | 4.993 / 5.953 (31/31, errors 0, missing 0) | 4.168 / 5.430 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.18% (1) | paired |

### commands · command:input hotkey listen#observed X11 shortcut

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 118.996 / 125.381 (31/31, errors 0, missing 0) | 117.789 / 123.681 (31/31, errors 0, missing 0) | no peer attempts recorded | -0.18% (1) | paired |
| cpu | 29.365 / 35.040 (31/31, errors 0, missing 0) | 26.628 / 32.293 (31/31, errors 0, missing 0) | no peer attempts recorded | -8.13% (1) | paired |
| command | 118.923 / 125.308 (31/31, errors 0, missing 0) | 117.701 / 123.605 (31/31, errors 0, missing 0) | no peer attempts recorded | -0.17% (1) | paired |

### commands · command:input select-file#verified GTK file and restored clipboard

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 970.639 / 1070.348 (31/31, errors 0, missing 0) | 905.999 / 912.612 (31/31, errors 0, missing 0) | no peer attempts recorded | -13.21% (1) | paired |
| cpu | 32.810 / 39.776 (31/31, errors 0, missing 0) | 20.101 / 22.493 (31/31, errors 0, missing 0) | no peer attempts recorded | -38.56% (1) | paired |
| command | 955.414 / 1041.030 (31/31, errors 0, missing 0) | 891.712 / 894.314 (31/31, errors 0, missing 0) | no peer attempts recorded | -13.34% (1) | paired |

### commands · command:input sync

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.682 / 11.621 (31/31, errors 0, missing 0) | 7.193 / 10.637 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.87% (1) | paired |
| cpu | 5.575 / 6.737 (31/31, errors 0, missing 0) | 4.366 / 5.523 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.39% (1) | paired |
| command | 4.925 / 6.013 (31/31, errors 0, missing 0) | 3.842 / 5.524 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.90% (1) | paired |

### commands · command:screen resolution

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.749 / 5.539 (31/31, errors 0, missing 0) | 3.058 / 3.660 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.845 / 3.126 (31/31, errors 0, missing 0) | -36.28% (1) | paired |
| cpu | 5.591 / 6.175 (31/31, errors 0, missing 0) | 3.290 / 3.823 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.237 / 2.438 (31/31, errors 0, missing 0) | -41.53% (1) | paired |
| command | 4.718 / 5.499 (31/31, errors 0, missing 0) | 3.031 / 3.619 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.817 / 3.101 (31/31, errors 0, missing 0) | -36.42% (1) | paired |

### commands · command:screen pixel

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.512 / 7.003 (31/31, errors 0, missing 0) | 4.090 / 5.253 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 44.037 / 52.908 (31/31, errors 0, missing 0) | -23.78% (1) | paired |
| cpu | 5.648 / 6.604 (31/31, errors 0, missing 0) | 4.502 / 5.087 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 42.975 / 50.617 (31/31, errors 0, missing 0) | -21.24% (1) | paired |
| command | 5.470 / 6.969 (31/31, errors 0, missing 0) | 4.054 / 5.219 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 43.998 / 52.874 (31/31, errors 0, missing 0) | -23.93% (1) | paired |

### commands · command:screen get-multiple-pixels

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.486 / 6.821 (31/31, errors 0, missing 0) | 4.337 / 6.036 (31/31, errors 0, missing 0) | no peer attempts recorded | -19.27% (1) | paired |
| cpu | 5.789 / 6.748 (31/31, errors 0, missing 0) | 4.589 / 5.084 (31/31, errors 0, missing 0) | no peer attempts recorded | -18.63% (1) | paired |
| command | 5.447 / 6.780 (31/31, errors 0, missing 0) | 4.298 / 5.999 (31/31, errors 0, missing 0) | no peer attempts recorded | -19.57% (1) | paired |

### commands · command:screen get-all-pixels

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 37.619 / 45.372 (31/31, errors 0, missing 0) | 29.439 / 37.343 (31/31, errors 0, missing 0) | no peer attempts recorded | -19.72% (1) | paired |
| cpu | 26.350 / 30.546 (31/31, errors 0, missing 0) | 15.264 / 16.827 (31/31, errors 0, missing 0) | no peer attempts recorded | -42.71% (1) | paired |
| command | 22.783 / 25.648 (31/31, errors 0, missing 0) | 15.070 / 18.793 (31/31, errors 0, missing 0) | no peer attempts recorded | -34.56% (1) | paired |

### commands · command:screen grab#X11 pixel parity

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 47.124 / 59.279 (31/31, errors 0, missing 0) | 29.980 / 41.245 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 136.361 / 155.924 (31/31, errors 0, missing 0) | -35.81% (1) | paired |
| cpu | 44.537 / 56.935 (31/31, errors 0, missing 0) | 21.984 / 30.280 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 177.643 / 205.202 (31/31, errors 0, missing 0) | -50.63% (1) | paired |
| command | 37.907 / 51.182 (31/31, errors 0, missing 0) | 20.253 / 29.463 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 127.961 / 146.993 (31/31, errors 0, missing 0) | -46.09% (1) | paired |

### commands · command:screen grab-region#X11 pixel parity

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 6.432 / 10.518 (31/31, errors 0, missing 0) | 5.243 / 7.806 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 59.153 / 74.178 (31/31, errors 0, missing 0) | -17.88% (1) | paired |
| cpu | 5.782 / 6.937 (31/31, errors 0, missing 0) | 3.987 / 4.598 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 56.568 / 70.134 (31/31, errors 0, missing 0) | -30.42% (1) | paired |
| command | 4.966 / 7.318 (31/31, errors 0, missing 0) | 3.722 / 5.097 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 57.635 / 71.800 (31/31, errors 0, missing 0) | -23.21% (1) | paired |

### commands · command:screen grab-full-hash

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 18.662 / 22.427 (31/31, errors 0, missing 0) | 11.077 / 13.855 (31/31, errors 0, missing 0) | no peer attempts recorded | -39.78% (1) | paired |
| cpu | 24.426 / 29.204 (31/31, errors 0, missing 0) | 12.945 / 15.654 (31/31, errors 0, missing 0) | no peer attempts recorded | -45.47% (1) | paired |
| command | 18.617 / 22.385 (31/31, errors 0, missing 0) | 11.031 / 13.801 (31/31, errors 0, missing 0) | no peer attempts recorded | -39.88% (1) | paired |

### commands · command:screen hash

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.861 / 6.073 (31/31, errors 0, missing 0) | 3.919 / 4.950 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.93% (1) | paired |
| cpu | 5.380 / 6.145 (31/31, errors 0, missing 0) | 4.274 / 4.967 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.54% (1) | paired |
| command | 4.826 / 6.031 (31/31, errors 0, missing 0) | 3.886 / 4.907 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.11% (1) | paired |

### commands · command:screen wait-for-fn

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.357 / 7.859 (31/31, errors 0, missing 0) | 4.395 / 6.521 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.47% (1) | paired |
| cpu | 5.726 / 6.724 (31/31, errors 0, missing 0) | 4.574 / 5.235 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.66% (1) | paired |
| command | 5.317 / 7.805 (31/31, errors 0, missing 0) | 4.354 / 6.471 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.49% (1) | paired |

### commands · command:screen wait-for-no-change

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 15.902 / 17.924 (31/31, errors 0, missing 0) | 14.778 / 16.273 (31/31, errors 0, missing 0) | no peer attempts recorded | -7.07% (1) | paired |
| cpu | 6.215 / 7.573 (31/31, errors 0, missing 0) | 5.020 / 5.702 (31/31, errors 0, missing 0) | no peer attempts recorded | -22.22% (1) | paired |
| command | 15.862 / 17.880 (31/31, errors 0, missing 0) | 14.743 / 16.230 (31/31, errors 0, missing 0) | no peer attempts recorded | -7.09% (1) | paired |

### commands · command:screen wait-for-no-change-from

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.780 / 5.944 (31/31, errors 0, missing 0) | 3.863 / 5.575 (31/31, errors 0, missing 0) | no peer attempts recorded | -20.67% (1) | paired |
| cpu | 5.480 / 6.417 (31/31, errors 0, missing 0) | 4.414 / 5.046 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.83% (1) | paired |
| command | 4.747 / 5.911 (31/31, errors 0, missing 0) | 3.825 / 5.533 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.17% (1) | paired |

### commands · command:screen wait-for-settle

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 106.812 / 108.887 (31/31, errors 0, missing 0) | 104.927 / 106.193 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.61% (1) | paired |
| cpu | 10.418 / 11.860 (31/31, errors 0, missing 0) | 6.975 / 7.663 (31/31, errors 0, missing 0) | no peer attempts recorded | -34.06% (1) | paired |
| command | 106.776 / 108.842 (31/31, errors 0, missing 0) | 104.894 / 106.159 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.60% (1) | paired |

### commands · command:screen watch#unchanged hash stream

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 105.452 / 107.031 (31/31, errors 0, missing 0) | 104.219 / 105.304 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.25% (1) | paired |
| cpu | 10.351 / 11.382 (31/31, errors 0, missing 0) | 8.628 / 9.301 (31/31, errors 0, missing 0) | no peer attempts recorded | -15.06% (1) | paired |
| command | 105.414 / 106.994 (31/31, errors 0, missing 0) | 104.183 / 105.260 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.27% (1) | paired |

### commands · command:screen watch#pixel stream

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 187.577 / 189.190 (31/31, errors 0, missing 0) | 186.235 / 187.769 (31/31, errors 0, missing 0) | no peer attempts recorded | -0.71% (1) | paired |
| observed | 0/31 (errors 0, missing 31) | 0/31 (errors 0, missing 31) | no peer attempts recorded | — | candidate measurement incomplete |
| cpu | 15.478 / 16.697 (31/31, errors 0, missing 0) | 10.974 / 14.381 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.00% (1) | paired |
| command | 185.358 / 186.156 (31/31, errors 0, missing 0) | 183.963 / 184.677 (31/31, errors 0, missing 0) | no peer attempts recorded | -0.68% (1) | paired |

### commands · command:find color

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.420 / 4.981 (31/31, errors 0, missing 0) | 3.141 / 4.219 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.48% (1) | paired |
| cpu | 5.145 / 5.568 (31/31, errors 0, missing 0) | 3.246 / 3.770 (31/31, errors 0, missing 0) | no peer attempts recorded | -35.91% (1) | paired |
| command | 4.389 / 4.945 (31/31, errors 0, missing 0) | 3.115 / 4.191 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.57% (1) | paired |

### commands · command:find image

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.531 / 5.015 (31/31, errors 0, missing 0) | 3.639 / 3.993 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.56% (1) | paired |
| cpu | 5.278 / 5.796 (31/31, errors 0, missing 0) | 4.219 / 4.688 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.14% (1) | paired |
| command | 4.500 / 4.981 (31/31, errors 0, missing 0) | 3.610 / 3.962 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.66% (1) | paired |

### ocr-sparse · command:find text#sparse OCR

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 200.795 / 210.936 (31/31, errors 0, missing 0) | 185.283 / 203.458 (31/31, errors 0, missing 0) | ImageMagick + Tesseract (fastest eligible) 254.042 / 263.324 (31/31, errors 0, missing 0) | -7.51% (1) | paired |
| cpu | 232.689 / 243.962 (31/31, errors 0, missing 0) | 213.723 / 227.823 (31/31, errors 0, missing 0) | ImageMagick + Tesseract (fastest eligible) 320.020 / 330.987 (31/31, errors 0, missing 0) | -8.09% (1) | paired |
| command | 200.714 / 210.863 (31/31, errors 0, missing 0) | 185.192 / 203.386 (31/31, errors 0, missing 0) | ImageMagick + Tesseract (fastest eligible) 253.923 / 263.192 (31/31, errors 0, missing 0) | -7.51% (1) | paired |

### ocr-dense · command:find text#dense OCR

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 515.652 / 556.942 (31/31, errors 0, missing 0) | 495.658 / 515.921 (31/31, errors 0, missing 0) | ImageMagick + Tesseract (fastest eligible) 573.630 / 593.162 (31/31, errors 0, missing 0) | -3.30% (1) | paired |
| cpu | 1150.860 / 1202.730 (31/31, errors 0, missing 0) | 1125.660 / 1164.283 (31/31, errors 0, missing 0) | ImageMagick + Tesseract (fastest eligible) 1240.804 / 1269.053 (31/31, errors 0, missing 0) | -1.48% (0.9999) | paired |
| command | 515.580 / 556.853 (31/31, errors 0, missing 0) | 495.585 / 515.825 (31/31, errors 0, missing 0) | ImageMagick + Tesseract (fastest eligible) 573.291 / 592.509 (31/31, errors 0, missing 0) | -3.30% (1) | paired |

### commands · command:find scan-for

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 5.377 / 7.914 (31/31, errors 0, missing 0) | 4.503 / 6.135 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.58% (1) | paired |
| cpu | 6.087 / 7.095 (31/31, errors 0, missing 0) | 4.811 / 5.413 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.72% (1) | paired |
| command | 5.334 / 7.868 (31/31, errors 0, missing 0) | 4.467 / 6.080 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.61% (1) | paired |

### commands · command:find wait-for

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.884 / 7.166 (31/31, errors 0, missing 0) | 3.982 / 5.677 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.38% (1) | paired |
| cpu | 5.525 / 6.964 (31/31, errors 0, missing 0) | 4.457 / 5.319 (31/31, errors 0, missing 0) | no peer attempts recorded | -19.77% (1) | paired |
| command | 4.851 / 7.131 (31/31, errors 0, missing 0) | 3.942 / 5.643 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.49% (1) | paired |

### commands · command:find wait-for-change

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 106.437 / 108.632 (31/31, errors 0, missing 0) | 105.310 / 106.776 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.18% (1) | paired |
| observed | 0/31 (errors 0, missing 31) | 0/31 (errors 0, missing 31) | no peer attempts recorded | — | candidate measurement incomplete |
| cpu | 9.908 / 11.493 (31/31, errors 0, missing 0) | 6.943 / 7.592 (31/31, errors 0, missing 0) | no peer attempts recorded | -32.37% (1) | paired |
| command | 106.401 / 108.599 (31/31, errors 0, missing 0) | 105.273 / 106.738 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.17% (1) | paired |

### commands · command:find wait-for-no-change

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 15.596 / 17.303 (31/31, errors 0, missing 0) | 14.842 / 17.112 (31/31, errors 0, missing 0) | no peer attempts recorded | -3.79% (1) | paired |
| cpu | 6.080 / 7.120 (31/31, errors 0, missing 0) | 4.956 / 5.952 (31/31, errors 0, missing 0) | no peer attempts recorded | -19.83% (1) | paired |
| command | 15.559 / 17.268 (31/31, errors 0, missing 0) | 14.808 / 17.075 (31/31, errors 0, missing 0) | no peer attempts recorded | -3.77% (1) | paired |

### commands · command:clipboard get#clipboard

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 7.302 / 8.080 (31/31, errors 0, missing 0) | 3.178 / 3.980 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.182 / 3.485 (31/31, errors 0, missing 0) | -55.39% (1) | paired |
| cpu | 7.942 / 8.711 (31/31, errors 0, missing 0) | 3.304 / 3.879 (31/31, errors 0, missing 0) | xclip (fastest eligible) 2.568 / 2.790 (31/31, errors 0, missing 0) | -58.12% (1) | paired |
| command | 7.270 / 8.046 (31/31, errors 0, missing 0) | 3.142 / 3.937 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.153 / 3.456 (31/31, errors 0, missing 0) | -55.64% (1) | paired |

### commands · command:clipboard get#primary

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 7.223 / 7.816 (31/31, errors 0, missing 0) | 3.267 / 4.095 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.089 / 3.574 (31/31, errors 0, missing 0) | -54.45% (1) | paired |
| cpu | 7.888 / 8.694 (31/31, errors 0, missing 0) | 3.442 / 3.794 (31/31, errors 0, missing 0) | xclip (fastest eligible) 2.486 / 2.850 (31/31, errors 0, missing 0) | -57.06% (1) | paired |
| command | 7.186 / 7.784 (31/31, errors 0, missing 0) | 3.237 / 4.066 (31/31, errors 0, missing 0) | xclip (fastest eligible) 3.064 / 3.542 (31/31, errors 0, missing 0) | -54.67% (1) | paired |

### commands · command:clipboard set

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 10.515 / 12.058 (31/31, errors 0, missing 0) | 9.464 / 11.331 (31/31, errors 0, missing 0) | no peer attempts recorded | -9.74% (1) | paired |
| cpu | 7.955 / 8.812 (31/31, errors 0, missing 0) | 6.872 / 8.238 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.57% (1) | paired |
| command | 7.220 / 8.115 (31/31, errors 0, missing 0) | 6.128 / 7.329 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.13% (1) | paired |

### commands · command:run

unsupported by original CLI (required script command rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 3.983 / 4.691 (31/31, errors 0, missing 0) | no peer attempts recorded | — | unsupported by original CLI (required script command rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 4.288 / 4.697 (31/31, errors 0, missing 0) | no peer attempts recorded | — | unsupported by original CLI (required script command rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 3.946 / 4.650 (31/31, errors 0, missing 0) | no peer attempts recorded | — | unsupported by original CLI (required script command rejected on every trial) |

### workflow · command:workflow status

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.017 / 4.453 (31/31, errors 0, missing 0) | 3.353 / 3.811 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.71% (1) | paired |
| cpu | 4.424 / 4.910 (31/31, errors 0, missing 0) | 3.443 / 3.979 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.74% (1) | paired |
| command | 3.942 / 4.339 (31/31, errors 0, missing 0) | 3.290 / 3.720 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.98% (1) | paired |

### workflow · command:workflow pause

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 93.087 / 95.594 (31/31, errors 0, missing 0) | 92.340 / 96.550 (31/31, errors 0, missing 0) | no peer attempts recorded | -0.59% (1) | paired |
| cpu | 4.393 / 5.192 (31/31, errors 0, missing 0) | 3.865 / 4.676 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.29% (1) | paired |
| command | 3.931 / 4.605 (31/31, errors 0, missing 0) | 3.430 / 4.010 (31/31, errors 0, missing 0) | no peer attempts recorded | -13.46% (1) | paired |

### workflow · command:workflow resume

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.562 / 25.006 (31/31, errors 0, missing 0) | 23.221 / 38.900 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.78% (1) | paired |
| cpu | 4.515 / 5.049 (31/31, errors 0, missing 0) | 3.983 / 4.455 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.40% (1) | paired |
| command | 4.180 / 5.403 (31/31, errors 0, missing 0) | 3.655 / 4.603 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.86% (1) | paired |

### workflow · command:workflow stop

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.478 / 39.736 (31/31, errors 0, missing 0) | 23.150 / 38.826 (31/31, errors 0, missing 0) | no peer attempts recorded | -1.32% (1) | paired |
| cpu | 4.520 / 5.075 (31/31, errors 0, missing 0) | 3.910 / 4.424 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.08% (1) | paired |
| command | 4.125 / 5.193 (31/31, errors 0, missing 0) | 3.674 / 4.022 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.06% (1) | paired |

### a11y · command:a11y apps

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 9.327 / 10.355 (31/31, errors 0, missing 0) | 8.719 / 10.164 (31/31, errors 0, missing 0) | no peer attempts recorded | -8.17% (1) | paired |
| cpu | 9.145 / 9.717 (31/31, errors 0, missing 0) | 8.229 / 9.067 (31/31, errors 0, missing 0) | no peer attempts recorded | -9.72% (1) | paired |
| command | 9.255 / 10.285 (31/31, errors 0, missing 0) | 8.607 / 10.070 (31/31, errors 0, missing 0) | no peer attempts recorded | -8.15% (1) | paired |

### a11y · command:a11y tree

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.082 / 26.556 (31/31, errors 0, missing 0) | 21.561 / 23.297 (31/31, errors 0, missing 0) | no peer attempts recorded | -6.57% (1) | paired |
| cpu | 18.941 / 20.280 (31/31, errors 0, missing 0) | 17.852 / 18.736 (31/31, errors 0, missing 0) | no peer attempts recorded | -6.09% (1) | paired |
| command | 23.030 / 26.482 (31/31, errors 0, missing 0) | 21.493 / 23.205 (31/31, errors 0, missing 0) | no peer attempts recorded | -6.69% (1) | paired |

### a11y · command:a11y find#editor plus 0 extra controls in one of 1 AT-SPI providers

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 22.832 / 25.155 (31/31, errors 0, missing 0) | 16.666 / 22.227 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.72% (1) | paired |
| cpu | 18.511 / 19.342 (31/31, errors 0, missing 0) | 15.279 / 16.348 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.13% (1) | paired |
| command | 22.684 / 25.008 (31/31, errors 0, missing 0) | 16.531 / 22.062 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.75% (1) | paired |

### a11y · command:a11y wait

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.710 / 27.927 (31/31, errors 0, missing 0) | 17.627 / 20.445 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.68% (1) | paired |
| cpu | 19.958 / 21.390 (31/31, errors 0, missing 0) | 16.432 / 18.892 (31/31, errors 0, missing 0) | no peer attempts recorded | -16.07% (1) | paired |
| command | 23.664 / 27.874 (31/31, errors 0, missing 0) | 17.584 / 20.395 (31/31, errors 0, missing 0) | no peer attempts recorded | -27.80% (1) | paired |

### a11y · command:a11y text

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 20.396 / 23.957 (31/31, errors 0, missing 0) | 14.164 / 18.101 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.71% (1) | paired |
| cpu | 16.340 / 18.713 (31/31, errors 0, missing 0) | 13.742 / 15.885 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.31% (1) | paired |
| command | 20.137 / 23.660 (31/31, errors 0, missing 0) | 13.914 / 17.803 (31/31, errors 0, missing 0) | no peer attempts recorded | -30.08% (1) | paired |

### a11y · command:a11y action

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 22.376 / 30.411 (31/31, errors 0, missing 0) | 15.574 / 23.437 (31/31, errors 0, missing 0) | no peer attempts recorded | -29.71% (1) | paired |
| cpu | 17.817 / 19.881 (31/31, errors 0, missing 0) | 14.622 / 17.750 (31/31, errors 0, missing 0) | no peer attempts recorded | -17.55% (1) | paired |
| command | 22.130 / 30.158 (31/31, errors 0, missing 0) | 15.331 / 20.617 (31/31, errors 0, missing 0) | no peer attempts recorded | -30.06% (1) | paired |

### session-owner · command:session stop

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.055 / 10.021 (63/63, errors 0, missing 0) | 8.665 / 10.727 (63/63, errors 0, missing 0) | no peer attempts recorded | +8.02% (0.225) | paired |
| cpu | 4.676 / 6.123 (63/63, errors 0, missing 0) | 4.425 / 5.167 (63/63, errors 0, missing 0) | no peer attempts recorded | -6.96% (1) | paired |
| command | 7.003 / 9.074 (63/63, errors 0, missing 0) | 7.541 / 10.392 (63/63, errors 0, missing 0) | no peer attempts recorded | +10.49% (0.225) | paired |

### legacy-title · command:window active

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.309 / 5.163 (31/31, errors 0, missing 0) | 2.820 / 3.168 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.686 / 3.110 (31/31, errors 0, missing 0) | -34.80% (1) | paired |
| cpu | 5.077 / 5.800 (31/31, errors 0, missing 0) | 2.979 / 3.269 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.136 / 2.280 (31/31, errors 0, missing 0) | -41.51% (1) | paired |
| command | 4.282 / 5.130 (31/31, errors 0, missing 0) | 2.798 / 3.136 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 2.669 / 3.088 (31/31, errors 0, missing 0) | -34.92% (1) | paired |

### startup-cold · command:output list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 50.684 / 55.038 (31/31, errors 0, missing 0) | 45.260 / 56.742 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 3.274 / 4.962 (31/31, errors 0, missing 0) | -10.51% (1) | paired |
| cpu | 13.988 / 15.277 (31/31, errors 0, missing 0) | 10.779 / 13.212 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.068 / 2.612 (31/31, errors 0, missing 0) | -21.61% (1) | paired |
| command | 50.587 / 54.934 (31/31, errors 0, missing 0) | 45.153 / 56.652 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 3.179 / 4.902 (31/31, errors 0, missing 0) | -10.54% (1) | paired |

### startup-warm · command:output list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 4.298 / 4.976 (31/31, errors 0, missing 0) | 3.022 / 3.634 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.284 / 2.502 (31/31, errors 0, missing 0) | -29.15% (1) | paired |
| cpu | 4.982 / 5.565 (31/31, errors 0, missing 0) | 3.199 / 3.516 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 1.763 / 1.952 (31/31, errors 0, missing 0) | -37.70% (1) | paired |
| command | 4.229 / 4.878 (31/31, errors 0, missing 0) | 2.958 / 3.538 (31/31, errors 0, missing 0) | xrandr (fastest eligible) 2.228 / 2.424 (31/31, errors 0, missing 0) | -29.67% (1) | paired |

### lifecycle-24 · command:window resize

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 232.604 / 320.037 (31/31, errors 0, missing 0) | 220.068 / 289.959 (31/31, errors 0, missing 0) | no peer attempts recorded | -7.36% (0.9947) | paired |
| cpu | 18.468 / 22.591 (31/31, errors 0, missing 0) | 6.075 / 7.255 (31/31, errors 0, missing 0) | no peer attempts recorded | -66.24% (1) | paired |
| command | 21.237 / 29.128 (31/31, errors 0, missing 0) | 6.272 / 9.022 (31/31, errors 0, missing 0) | no peer attempts recorded | -70.04% (1) | paired |

### lifecycle-24 · command:window minimize#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 19.768 / 37.394 (31/31, errors 0, missing 0) | 8.563 / 13.772 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 169.330 / 265.822 (31/31, errors 0, missing 0) | -56.39% (1) | paired |
| cpu | 17.401 / 22.419 (31/31, errors 0, missing 0) | 5.936 / 8.465 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 107.177 / 136.634 (31/31, errors 0, missing 0) | -66.12% (1) | paired |
| command | 16.360 / 33.834 (31/31, errors 0, missing 0) | 5.717 / 8.730 (31/31, errors 0, missing 0) | xdotool (fastest eligible) 166.065 / 262.783 (31/31, errors 0, missing 0) | -68.85% (1) | paired |

### lifecycle-24 · command:window maximize#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 17.360 / 19.715 (31/31, errors 0, missing 0) | 10.421 / 12.148 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 13.302 / 14.560 (31/31, errors 0, missing 0) | -42.15% (1) | paired |
| cpu | 15.239 / 18.282 (31/31, errors 0, missing 0) | 5.927 / 7.229 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 4.229 / 4.828 (31/31, errors 0, missing 0) | -60.79% (1) | paired |
| command | 11.824 / 13.548 (31/31, errors 0, missing 0) | 4.662 / 5.450 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 5.517 / 6.277 (31/31, errors 0, missing 0) | -60.39% (1) | paired |

### lifecycle-24 · command:window fullscreen#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 13.397 / 14.780 (31/31, errors 0, missing 0) | 6.659 / 7.150 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 6.630 / 7.628 (31/31, errors 0, missing 0) | -51.19% (1) | paired |
| cpu | 13.317 / 14.666 (31/31, errors 0, missing 0) | 4.748 / 5.228 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.956 / 3.435 (31/31, errors 0, missing 0) | -64.65% (1) | paired |
| command | 10.432 / 12.461 (31/31, errors 0, missing 0) | 3.816 / 4.474 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 3.838 / 4.316 (31/31, errors 0, missing 0) | -64.17% (1) | paired |

### lifecycle-24 · command:window unfullscreen#X11 window state

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 15.085 / 17.076 (31/31, errors 0, missing 0) | 8.051 / 9.844 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 8.035 / 9.021 (31/31, errors 0, missing 0) | -46.15% (1) | paired |
| cpu | 13.960 / 16.063 (31/31, errors 0, missing 0) | 5.044 / 6.256 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 2.981 / 3.484 (31/31, errors 0, missing 0) | -65.09% (1) | paired |
| command | 10.838 / 12.382 (31/31, errors 0, missing 0) | 4.013 / 4.931 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 3.927 / 4.421 (31/31, errors 0, missing 0) | -63.60% (1) | paired |

### lifecycle-24 · command:window close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 180.640 / 255.220 (31/31, errors 0, missing 0) | 170.467 / 237.118 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 202.203 / 241.366 (31/31, errors 0, missing 0) | -3.74% (0.9996) | paired |
| cpu | 15.150 / 17.516 (31/31, errors 0, missing 0) | 5.596 / 7.340 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 3.536 / 4.138 (31/31, errors 0, missing 0) | -64.33% (1) | paired |
| command | 11.727 / 13.238 (31/31, errors 0, missing 0) | 4.348 / 5.509 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 4.628 / 5.343 (31/31, errors 0, missing 0) | -62.55% (1) | paired |

### lifecycle-24 · command:window close-id#X11 verified graceful close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 232.392 / 278.115 (31/31, errors 0, missing 0) | 206.307 / 234.100 (31/31, errors 0, missing 0) | wmctrl (fastest eligible) 201.007 / 220.579 (31/31, errors 0, missing 0) | -12.25% (1) | paired |
| cpu | 17.110 / 20.892 (31/31, errors 0, missing 0) | 4.786 / 5.412 (31/31, errors 0, missing 0) | wmctrl (different operation boundary) 2.893 / 3.201 (31/31, errors 0, missing 0) | -71.85% (1) | paired |
| command | 63.687 / 65.347 (31/31, errors 0, missing 0) | 6.533 / 7.103 (31/31, errors 0, missing 0) | wmctrl (different operation boundary) 3.293 / 3.641 (31/31, errors 0, missing 0) | -89.66% (1) | paired |

### lifecycle-24 · command:window wait-close

no established material regression.

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 220.369 / 235.549 (31/31, errors 0, missing 0) | 224.086 / 239.948 (31/31, errors 0, missing 0) | no peer attempts recorded | +1.50% (0.9996) | paired |
| cpu | 96.112 / 99.607 (31/31, errors 0, missing 0) | 57.074 / 60.218 (31/31, errors 0, missing 0) | no peer attempts recorded | -39.72% (1) | paired |
| command | 104.052 / 105.427 (31/31, errors 0, missing 0) | 106.994 / 107.581 (31/31, errors 0, missing 0) | no peer attempts recorded | +2.84% (1) | paired |

### lifecycle-24 · command:launch

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 652.594 / 752.143 (31/31, errors 0, missing 0) | 568.147 / 595.272 (31/31, errors 0, missing 0) | no peer attempts recorded | -13.49% (1) | paired |
| cpu | 71.694 / 81.134 (31/31, errors 0, missing 0) | 41.196 / 43.682 (31/31, errors 0, missing 0) | no peer attempts recorded | -43.01% (1) | paired |
| command | 520.012 / 620.527 (31/31, errors 0, missing 0) | 442.479 / 444.122 (31/31, errors 0, missing 0) | no peer attempts recorded | -14.89% (1) | paired |

### a11y-background · command:a11y apps

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 78.402 / 160.554 (31/31, errors 0, missing 0) | 37.731 / 116.477 (31/31, errors 0, missing 0) | no peer attempts recorded | -53.83% (1) | paired |
| cpu | 56.655 / 67.030 (31/31, errors 0, missing 0) | 42.168 / 45.295 (31/31, errors 0, missing 0) | no peer attempts recorded | -25.73% (1) | paired |
| command | 77.657 / 159.996 (31/31, errors 0, missing 0) | 37.281 / 115.669 (31/31, errors 0, missing 0) | no peer attempts recorded | -54.34% (1) | paired |

### a11y-background · command:a11y tree

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 119.946 / 262.675 (31/31, errors 0, missing 0) | 30.820 / 57.449 (31/31, errors 0, missing 0) | no peer attempts recorded | -73.98% (1) | paired |
| cpu | 67.063 / 75.174 (31/31, errors 0, missing 0) | 20.333 / 22.246 (31/31, errors 0, missing 0) | no peer attempts recorded | -69.85% (1) | paired |
| command | 119.695 / 262.425 (31/31, errors 0, missing 0) | 30.561 / 57.212 (31/31, errors 0, missing 0) | no peer attempts recorded | -74.17% (1) | paired |

### a11y-background · command:a11y find#editor plus 0 extra controls in one of 25 AT-SPI providers

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 138.443 / 715.941 (31/31, errors 0, missing 0) | 27.346 / 155.555 (31/31, errors 0, missing 0) | no peer attempts recorded | -79.89% (1) | paired |
| cpu | 67.258 / 99.844 (31/31, errors 0, missing 0) | 18.430 / 22.998 (31/31, errors 0, missing 0) | no peer attempts recorded | -73.02% (1) | paired |
| command | 138.257 / 715.722 (31/31, errors 0, missing 0) | 27.144 / 155.363 (31/31, errors 0, missing 0) | no peer attempts recorded | -80.05% (1) | paired |

### a11y-background-controls · command:a11y tree

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 153.713 / 203.787 (31/31, errors 0, missing 0) | 89.328 / 113.436 (31/31, errors 0, missing 0) | no peer attempts recorded | -45.84% (1) | paired |
| cpu | 104.849 / 120.570 (31/31, errors 0, missing 0) | 60.254 / 69.523 (31/31, errors 0, missing 0) | no peer attempts recorded | -42.53% (1) | paired |
| command | 153.214 / 203.174 (31/31, errors 0, missing 0) | 88.511 / 112.565 (31/31, errors 0, missing 0) | no peer attempts recorded | -45.98% (1) | paired |

### a11y-background-controls · command:a11y find#editor plus 24 extra controls in one of 25 AT-SPI providers

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 221.852 / 334.768 (31/31, errors 0, missing 0) | 71.651 / 117.278 (31/31, errors 0, missing 0) | no peer attempts recorded | -67.54% (1) | paired |
| cpu | 118.566 / 129.716 (31/31, errors 0, missing 0) | 55.816 / 61.314 (31/31, errors 0, missing 0) | no peer attempts recorded | -53.33% (1) | paired |
| command | 221.666 / 334.575 (31/31, errors 0, missing 0) | 71.434 / 117.085 (31/31, errors 0, missing 0) | no peer attempts recorded | -67.59% (1) | paired |

### capture-1080 · command:screen grab-region#X11 pixel parity

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 10.002 / 24.108 (31/31, errors 0, missing 0) | 7.471 / 11.818 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 121.640 / 167.220 (31/31, errors 0, missing 0) | -25.16% (1) | paired |
| cpu | 7.081 / 8.117 (31/31, errors 0, missing 0) | 4.875 / 5.739 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 114.941 / 133.447 (31/31, errors 0, missing 0) | -34.42% (1) | paired |
| command | 7.457 / 17.413 (31/31, errors 0, missing 0) | 5.299 / 8.130 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 118.560 / 165.091 (31/31, errors 0, missing 0) | -32.87% (1) | paired |

### capture-2160 · command:screen grab-region#X11 pixel parity

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 8.152 / 11.421 (31/31, errors 0, missing 0) | 5.949 / 9.292 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 371.429 / 417.078 (31/31, errors 0, missing 0) | -24.28% (1) | paired |
| cpu | 6.584 / 7.695 (31/31, errors 0, missing 0) | 4.240 / 5.412 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 364.049 / 406.075 (31/31, errors 0, missing 0) | -33.28% (1) | paired |
| command | 5.902 / 8.890 (31/31, errors 0, missing 0) | 4.278 / 6.871 (31/31, errors 0, missing 0) | ImageMagick (fastest eligible) 369.137 / 415.317 (31/31, errors 0, missing 0) | -25.31% (1) | paired |

### input-only · batch:1 moves single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 6.117 / 6.969 (31/31, errors 0, missing 0) | xdotool --sync chain 5.418 / 21.246 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 5.411 / 6.339 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 3.206 / 3.585 (31/31, errors 0, missing 0) | xdotool --sync chain 1.954 / 2.162 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 1.946 / 2.289 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 2.992 / 3.400 (31/31, errors 0, missing 0) | xdotool --sync chain (fastest eligible) 2.569 / 2.903 (31/31, errors 0, missing 0)<br>xdotool chain 2.571 / 3.124 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### input-only · batch:100 moves single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 27.255 / 30.101 (31/31, errors 0, missing 0) | xdotool --sync chain 16.296 / 32.479 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 15.187 / 30.970 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 5.452 / 7.048 (31/31, errors 0, missing 0) | xdotool --sync chain 6.164 / 8.580 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 5.181 / 6.976 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 8.000 / 10.288 (31/31, errors 0, missing 0) | xdotool --sync chain 12.405 / 14.150 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 9.583 / 11.677 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### input-only · batch:1000 moves single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 100.702 / 262.857 (31/31, errors 0, missing 0) | xdotool --sync chain 121.479 / 520.879 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 101.896 / 416.224 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 27.814 / 49.242 (31/31, errors 0, missing 0) | xdotool --sync chain 56.001 / 77.487 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 40.791 / 58.178 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 55.052 / 236.586 (31/31, errors 0, missing 0) | xdotool --sync chain 113.721 / 504.200 (31/31, errors 0, missing 0)<br>xdotool chain (fastest eligible) 81.278 / 330.082 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### input-only · batch:1 pointer queries single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 3.004 / 3.358 (31/31, errors 0, missing 0) | xdotool chain 2.418 / 2.852 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 3.273 / 3.609 (31/31, errors 0, missing 0) | xdotool chain 1.897 / 2.237 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 2.989 / 3.336 (31/31, errors 0, missing 0) | xdotool chain 2.398 / 2.828 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### input-only · batch:100 pointer queries single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 5.588 / 6.248 (31/31, errors 0, missing 0) | xdotool chain 5.237 / 6.024 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 5.111 / 5.658 (31/31, errors 0, missing 0) | xdotool chain 3.382 / 4.245 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 5.560 / 6.219 (31/31, errors 0, missing 0) | xdotool chain 5.105 / 5.917 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### input-only · batch:1000 pointer queries single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 27.571 / 33.860 (31/31, errors 0, missing 0) | xdotool chain 28.951 / 34.254 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 19.961 / 24.789 (31/31, errors 0, missing 0) | xdotool chain 16.462 / 21.826 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 27.463 / 33.737 (31/31, errors 0, missing 0) | xdotool chain 28.071 / 33.402 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### input-only · batch:100 moves and pointer queries single process

unsupported by original CLI (input-only flag rejected on every trial).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 0/31 (errors 32, missing 0) | 17.798 / 32.863 (31/31, errors 0, missing 0) | xdotool chain 39.559 / 55.913 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| cpu | 0/31 (errors 32, missing 0) | 7.397 / 10.337 (31/31, errors 0, missing 0) | xdotool chain 19.652 / 25.349 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |
| command | 0/31 (errors 32, missing 0) | 11.330 / 13.566 (31/31, errors 0, missing 0) | xdotool chain 35.357 / 43.080 (31/31, errors 0, missing 0) | — | unsupported by original CLI (input-only flag rejected on every trial) |

### kwin-desktops · kwin:desktop-inventory

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 11.085 / 13.738 (31/31, errors 0, missing 0) | 5.701 / 6.396 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.443 / 3.984 (31/31, errors 0, missing 0) | -48.50% (1) | paired |
| cpu | 7.611 / 8.760 (31/31, errors 0, missing 0) | 4.093 / 4.526 (31/31, errors 0, missing 0) | busctl (fastest eligible) 2.766 / 3.154 (31/31, errors 0, missing 0) | -46.64% (1) | paired |
| command | 11.060 / 13.713 (31/31, errors 0, missing 0) | 5.677 / 6.358 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.395 / 3.908 (31/31, errors 0, missing 0) | -48.57% (1) | paired |

### kwin-desktops · kwin:desktop-switch

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 18.691 / 20.434 (31/31, errors 0, missing 0) | 9.585 / 11.378 (31/31, errors 0, missing 0) | busctl (fastest eligible) 6.955 / 8.740 (31/31, errors 0, missing 0) | -47.82% (1) | paired |
| cpu | 9.238 / 11.016 (31/31, errors 0, missing 0) | 4.213 / 5.215 (31/31, errors 0, missing 0) | busctl (different operation boundary) 2.595 / 3.553 (31/31, errors 0, missing 0) | -53.63% (1) | paired |
| command | 14.466 / 15.772 (31/31, errors 0, missing 0) | 5.825 / 6.833 (31/31, errors 0, missing 0) | busctl (different operation boundary) 3.424 / 4.933 (31/31, errors 0, missing 0) | -59.18% (1) | paired |

### kwin-portal · kwin:portal-cancel

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 17.348 / 36.728 (31/31, errors 0, missing 0) | 15.225 / 20.255 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.28% (1) | paired |
| received | 0/31 (errors 0, missing 31) | 14.750 / 19.351 (31/31, errors 0, missing 0) | no peer attempts recorded | — | unsupported by original baseline (no explicit Request.Close) |
| cpu | 10.542 / 12.468 (31/31, errors 0, missing 0) | 7.912 / 10.136 (31/31, errors 0, missing 0) | no peer attempts recorded | -21.32% (1) | paired |
| command | 17.329 / 36.702 (31/31, errors 0, missing 0) | 15.185 / 20.189 (31/31, errors 0, missing 0) | no peer attempts recorded | -12.36% (1) | paired |

### kwin-0 · kwin:active-title

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 10.783 / 12.066 (31/31, errors 0, missing 0) | 7.779 / 8.961 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.024 / 6.818 (31/31, errors 0, missing 0) | -27.86% (1) | paired |
| cpu | 7.639 / 8.670 (31/31, errors 0, missing 0) | 4.695 / 5.288 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.064 / 3.594 (31/31, errors 0, missing 0) | -39.46% (1) | paired |
| command | 10.782 / 12.064 (31/31, errors 0, missing 0) | 7.777 / 8.959 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.023 / 6.817 (31/31, errors 0, missing 0) | -27.86% (1) | paired |

### kwin-0 · kwin:active-window

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 14.604 / 17.479 (31/31, errors 0, missing 0) | 8.289 / 13.525 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.374 / 7.367 (31/31, errors 0, missing 0) | -43.02% (1) | paired |
| cpu | 9.324 / 11.192 (31/31, errors 0, missing 0) | 4.867 / 5.694 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 2.980 / 3.463 (31/31, errors 0, missing 0) | -47.69% (1) | paired |
| command | 14.580 / 17.444 (31/31, errors 0, missing 0) | 8.261 / 13.497 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.348 / 7.345 (31/31, errors 0, missing 0) | -43.08% (1) | paired |

### kwin-0 · kwin:window-bounds

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 14.877 / 17.311 (31/31, errors 0, missing 0) | 5.930 / 7.650 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.778 / 4.822 (31/31, errors 0, missing 0)<br>kdotool 6.143 / 9.607 (31/31, errors 0, missing 0) | -60.31% (1) | paired |
| cpu | 9.415 / 11.321 (31/31, errors 0, missing 0) | 4.258 / 5.338 (31/31, errors 0, missing 0) | busctl (fastest eligible) 2.920 / 3.750 (31/31, errors 0, missing 0)<br>kdotool 3.093 / 4.428 (31/31, errors 0, missing 0) | -54.64% (1) | paired |
| command | 14.876 / 17.310 (31/31, errors 0, missing 0) | 5.929 / 7.649 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.691 / 4.701 (31/31, errors 0, missing 0)<br>kdotool 6.136 / 9.599 (31/31, errors 0, missing 0) | -60.32% (1) | paired |

### kwin-0 · kwin:window-geometry

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 16.784 / 20.123 (31/31, errors 0, missing 0) | 6.322 / 7.640 (31/31, errors 0, missing 0) | busctl (fastest eligible) 4.075 / 4.803 (31/31, errors 0, missing 0) | -62.37% (1) | paired |
| cpu | 10.464 / 11.469 (31/31, errors 0, missing 0) | 4.462 / 5.165 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.097 / 3.970 (31/31, errors 0, missing 0) | -57.42% (1) | paired |
| command | 16.763 / 20.105 (31/31, errors 0, missing 0) | 6.302 / 7.619 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.989 / 4.702 (31/31, errors 0, missing 0) | -62.43% (1) | paired |

### kwin-0 · kwin:window-list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 14.692 / 16.524 (31/31, errors 0, missing 0) | 8.390 / 9.015 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.285 / 7.329 (31/31, errors 0, missing 0) | -43.90% (1) | paired |
| cpu | 9.245 / 10.729 (31/31, errors 0, missing 0) | 4.809 / 5.258 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 2.965 / 3.383 (31/31, errors 0, missing 0) | -48.61% (1) | paired |
| command | 14.664 / 16.492 (31/31, errors 0, missing 0) | 8.364 / 8.958 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.259 / 7.296 (31/31, errors 0, missing 0) | -44.08% (1) | paired |

### kwin-2 · kwin:active-title

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 11.951 / 14.981 (31/31, errors 0, missing 0) | 8.607 / 10.398 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.732 / 8.532 (31/31, errors 0, missing 0) | -30.58% (1) | paired |
| cpu | 8.639 / 10.525 (31/31, errors 0, missing 0) | 4.891 / 6.181 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.442 / 3.933 (31/31, errors 0, missing 0) | -42.46% (1) | paired |
| command | 11.949 / 14.980 (31/31, errors 0, missing 0) | 8.605 / 10.396 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.730 / 8.530 (31/31, errors 0, missing 0) | -30.58% (1) | paired |

### kwin-2 · kwin:active-window

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 16.195 / 20.863 (31/31, errors 0, missing 0) | 8.810 / 9.979 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.699 / 7.606 (31/31, errors 0, missing 0) | -45.42% (1) | paired |
| cpu | 9.959 / 11.765 (31/31, errors 0, missing 0) | 4.960 / 5.829 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.208 / 3.679 (31/31, errors 0, missing 0) | -49.46% (1) | paired |
| command | 16.164 / 20.837 (31/31, errors 0, missing 0) | 8.787 / 9.948 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.676 / 7.574 (31/31, errors 0, missing 0) | -45.48% (1) | paired |

### kwin-2 · kwin:window-bounds

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 18.896 / 22.474 (31/31, errors 0, missing 0) | 7.018 / 8.332 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.905 / 4.899 (31/31, errors 0, missing 0)<br>kdotool 6.953 / 7.767 (31/31, errors 0, missing 0) | -62.84% (1) | paired |
| cpu | 9.956 / 11.745 (31/31, errors 0, missing 0) | 4.310 / 5.081 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.010 / 4.051 (31/31, errors 0, missing 0)<br>kdotool 3.226 / 4.098 (31/31, errors 0, missing 0) | -57.36% (1) | paired |
| command | 18.896 / 22.473 (31/31, errors 0, missing 0) | 7.017 / 8.331 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.797 / 4.788 (31/31, errors 0, missing 0)<br>kdotool 6.947 / 7.746 (31/31, errors 0, missing 0) | -62.84% (1) | paired |

### kwin-2 · kwin:window-geometry

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 16.094 / 26.079 (31/31, errors 0, missing 0) | 6.091 / 9.559 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.837 / 5.330 (31/31, errors 0, missing 0) | -62.51% (1) | paired |
| cpu | 10.556 / 14.251 (31/31, errors 0, missing 0) | 4.399 / 5.792 (31/31, errors 0, missing 0) | busctl (fastest eligible) 2.976 / 4.182 (31/31, errors 0, missing 0) | -59.25% (1) | paired |
| command | 16.076 / 26.054 (31/31, errors 0, missing 0) | 6.070 / 9.532 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.734 / 5.254 (31/31, errors 0, missing 0) | -62.57% (1) | paired |

### kwin-2 · kwin:window-list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.592 / 31.420 (31/31, errors 0, missing 0) | 8.858 / 11.751 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.660 / 7.808 (31/31, errors 0, missing 0) | -62.61% (1) | paired |
| cpu | 13.248 / 14.938 (31/31, errors 0, missing 0) | 5.045 / 6.244 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.096 / 3.439 (31/31, errors 0, missing 0) | -61.52% (1) | paired |
| command | 23.540 / 31.383 (31/31, errors 0, missing 0) | 8.798 / 11.687 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.623 / 7.763 (31/31, errors 0, missing 0) | -62.67% (1) | paired |

### kwin-24 · kwin:active-title

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 11.126 / 13.347 (31/31, errors 0, missing 0) | 8.004 / 10.147 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.165 / 7.174 (31/31, errors 0, missing 0) | -26.61% (1) | paired |
| cpu | 7.893 / 8.879 (31/31, errors 0, missing 0) | 4.756 / 5.238 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.128 / 3.763 (31/31, errors 0, missing 0) | -40.23% (1) | paired |
| command | 11.125 / 13.345 (31/31, errors 0, missing 0) | 8.002 / 10.146 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.164 / 7.173 (31/31, errors 0, missing 0) | -26.62% (1) | paired |

### kwin-24 · kwin:active-window

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 19.439 / 26.022 (31/31, errors 0, missing 0) | 8.894 / 12.570 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.794 / 8.012 (31/31, errors 0, missing 0) | -53.73% (1) | paired |
| cpu | 11.802 / 13.695 (31/31, errors 0, missing 0) | 5.225 / 5.897 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.115 / 3.954 (31/31, errors 0, missing 0) | -55.75% (1) | paired |
| command | 19.408 / 25.995 (31/31, errors 0, missing 0) | 8.869 / 12.546 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.769 / 7.956 (31/31, errors 0, missing 0) | -53.77% (1) | paired |

### kwin-24 · kwin:window-bounds

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 20.519 / 25.680 (31/31, errors 0, missing 0) | 6.111 / 7.918 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.874 / 5.018 (31/31, errors 0, missing 0)<br>kdotool 6.547 / 7.893 (31/31, errors 0, missing 0) | -68.94% (1) | paired |
| cpu | 11.488 / 13.759 (31/31, errors 0, missing 0) | 4.338 / 4.981 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.013 / 4.026 (31/31, errors 0, missing 0)<br>kdotool 3.161 / 4.044 (31/31, errors 0, missing 0) | -61.97% (1) | paired |
| command | 20.518 / 25.679 (31/31, errors 0, missing 0) | 6.110 / 7.917 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.763 / 4.897 (31/31, errors 0, missing 0)<br>kdotool 6.540 / 7.887 (31/31, errors 0, missing 0) | -68.94% (1) | paired |

### kwin-24 · kwin:window-geometry

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 19.404 / 24.026 (31/31, errors 0, missing 0) | 5.831 / 7.084 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.818 / 5.060 (31/31, errors 0, missing 0) | -69.57% (1) | paired |
| cpu | 11.375 / 13.048 (31/31, errors 0, missing 0) | 4.090 / 5.137 (31/31, errors 0, missing 0) | busctl (fastest eligible) 2.962 / 3.927 (31/31, errors 0, missing 0) | -63.70% (1) | paired |
| command | 19.382 / 24.005 (31/31, errors 0, missing 0) | 5.813 / 7.064 (31/31, errors 0, missing 0) | busctl (fastest eligible) 3.711 / 4.952 (31/31, errors 0, missing 0) | -69.64% (1) | paired |

### kwin-24 · kwin:window-list

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 145.986 / 191.138 (31/31, errors 0, missing 0) | 10.439 / 12.322 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 8.083 / 10.029 (31/31, errors 0, missing 0) | -92.91% (1) | paired |
| cpu | 67.776 / 87.628 (31/31, errors 0, missing 0) | 5.641 / 6.620 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.271 / 4.589 (31/31, errors 0, missing 0) | -91.45% (1) | paired |
| command | 145.750 / 190.987 (31/31, errors 0, missing 0) | 10.266 / 12.117 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 7.825 / 9.684 (31/31, errors 0, missing 0) | -93.00% (1) | paired |

### kwin-2 · kwin:window-focus

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 23.057 / 30.835 (31/31, errors 0, missing 0) | 9.442 / 14.002 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.418 / 10.020 (31/31, errors 0, missing 0) | -59.20% (1) | paired |
| cpu | 12.297 / 13.558 (31/31, errors 0, missing 0) | 4.707 / 5.332 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.036 / 3.562 (31/31, errors 0, missing 0) | -61.72% (1) | paired |
| command | 23.057 / 30.835 (31/31, errors 0, missing 0) | 9.440 / 14.002 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.418 / 10.020 (31/31, errors 0, missing 0) | -59.20% (1) | paired |

### kwin-24 · kwin:window-focus

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 35.890 / 64.900 (31/31, errors 0, missing 0) | 11.328 / 17.140 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 8.936 / 18.428 (31/31, errors 0, missing 0) | -67.88% (1) | paired |
| cpu | 17.210 / 18.497 (31/31, errors 0, missing 0) | 5.506 / 6.485 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.534 / 4.221 (31/31, errors 0, missing 0) | -67.90% (1) | paired |
| command | 35.890 / 64.900 (31/31, errors 0, missing 0) | 11.328 / 17.140 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 8.775 / 18.428 (31/31, errors 0, missing 0) | -67.93% (1) | paired |

### kwin-0 · kwin:window-close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 54.426 / 63.126 (31/31, errors 0, missing 0) | 40.820 / 46.495 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 38.160 / 44.048 (31/31, errors 0, missing 0) | -24.31% (1) | paired |
| received | 21.316 / 26.817 (31/31, errors 0, missing 0) | 9.595 / 12.460 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.081 / 9.041 (31/31, errors 0, missing 0) | -52.92% (1) | paired |
| cpu | 13.293 / 14.632 (31/31, errors 0, missing 0) | 5.512 / 6.882 (31/31, errors 0, missing 0) | kdotool (different operation boundary) 3.337 / 4.220 (31/31, errors 0, missing 0) | -57.87% (1) | paired |
| command | 26.785 / 34.464 (31/31, errors 0, missing 0) | 12.515 / 16.187 (31/31, errors 0, missing 0) | kdotool (different operation boundary) 6.939 / 9.521 (31/31, errors 0, missing 0) | -53.31% (1) | paired |

### kwin-0 · kwin:window-close-dispatch

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 53.159 / 65.413 (31/31, errors 0, missing 0) | 41.504 / 46.703 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 40.384 / 46.217 (31/31, errors 0, missing 0) | -19.69% (1) | paired |
| received | 19.881 / 28.460 (31/31, errors 0, missing 0) | 9.228 / 11.861 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.819 / 10.140 (31/31, errors 0, missing 0) | -54.34% (1) | paired |
| cpu | 12.063 / 14.049 (31/31, errors 0, missing 0) | 5.770 / 6.380 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 3.819 / 4.546 (31/31, errors 0, missing 0) | -52.74% (1) | paired |
| command | 21.269 / 29.486 (31/31, errors 0, missing 0) | 10.453 / 12.687 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 7.619 / 10.240 (31/31, errors 0, missing 0) | -52.55% (1) | paired |

### kwin-24 · kwin:window-close

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 71.012 / 94.863 (31/31, errors 0, missing 0) | 45.328 / 61.151 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 41.705 / 60.195 (31/31, errors 0, missing 0) | -35.25% (1) | paired |
| received | 32.601 / 44.228 (31/31, errors 0, missing 0) | 13.158 / 18.724 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 6.696 / 14.578 (31/31, errors 0, missing 0) | -60.29% (1) | paired |
| cpu | 15.853 / 18.262 (31/31, errors 0, missing 0) | 5.512 / 7.428 (31/31, errors 0, missing 0) | kdotool (different operation boundary) 3.078 / 4.092 (31/31, errors 0, missing 0) | -63.93% (1) | paired |
| command | 44.235 / 60.202 (31/31, errors 0, missing 0) | 16.308 / 25.097 (31/31, errors 0, missing 0) | kdotool (different operation boundary) 8.391 / 15.276 (31/31, errors 0, missing 0) | -63.17% (1) | paired |

### kwin-24 · kwin:window-close-dispatch

verified completion faster (pointwise).

| Metric | Original baseline | Frozen candidate | Competitors (fastest eligible marked) | Paired change (regression p) | Evidence status |
| --- | ---: | ---: | --- | ---: | --- |
| verified | 63.382 / 79.658 (31/31, errors 0, missing 0) | 44.418 / 52.551 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 38.472 / 48.417 (31/31, errors 0, missing 0) | -29.66% (1) | paired |
| received | 30.299 / 44.073 (31/31, errors 0, missing 0) | 12.005 / 13.595 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 5.880 / 10.834 (31/31, errors 0, missing 0) | -63.62% (1) | paired |
| cpu | 12.766 / 14.739 (31/31, errors 0, missing 0) | 4.932 / 5.498 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 2.977 / 4.075 (31/31, errors 0, missing 0) | -62.24% (1) | paired |
| command | 32.113 / 47.892 (31/31, errors 0, missing 0) | 12.751 / 14.460 (31/31, errors 0, missing 0) | kdotool (fastest eligible) 7.252 / 11.048 (31/31, errors 0, missing 0) | -63.42% (1) | paired |
