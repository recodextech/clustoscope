# Test scenarios

All data is invented, so you can try every scenario without a Google account or a cluster.

- **By hand:** open Clustoscope, choose **Clustoscope → Demo Mode**, then click **Sign in with Google**. Demo sign-in finishes by itself after 2 seconds.
- **Automatically:** `make test`. The scenario tests are in `internal/server/demo_test.go`.

Use project `demo-dev`. Every demo project has the same five clusters, with its own prefix.

## Sign-in

| # | Do this | Expect |
|---|---|---|
| 1 | Click **Sign in with Google** | A waiting message, then 3 projects and 5 clusters |
| 2 | Click it, then **Cancel** at once | Back to the sign-in button |
| 3 | Choose cluster `dev-expired` | The sign-in screen returns, saying the session expired. After signing in, the cluster loads. Happens once per demo run |

## Pods (cluster `dev-apps`)

| # | Do this | Expect |
|---|---|---|
| 4 | Enter label selector `app=storefront` | 3 pods |
| 5 | Choose namespace `kube-system` | "No pods found" |
| 6 | Open a running `storefront` pod | Normal events; logs keep arriving |
| 7 | Open `recommendations` | `CrashLoopBackOff`, 17 restarts; logs end with `MODEL_PATH is not set` and a panic |
| 8 | Open the `image-resizer` pod that is not ready | `OOMKilled`; the last log line shows memory at the limit |
| 9 | Open `checkout` | `ImagePullBackOff`; an event says the image was not found; no logs |
| 10 | Open `search-indexer` | `Init:0/1`; waiting on its init container |
| 11 | Open `debug-shell` | `Pending`; not enough CPU, scale-up triggered |
| 12 | Open `sample-job` | `Completed`; logs end with `job finished` |
| 13 | Find the `storefront` pod with version `v1.3.9` | `Terminating` |

## Logs

| # | Do this | Expect |
|---|---|---|
| 14 | On `recommendations`, tick **Previous**. Then try it on a running `storefront` pod | The crashed container's logs; then an error saying there is no previous container |
| 15 | Keep **Follow** ticked on a running `storefront` pod | New lines about every second |

## Port forwards

| # | Do this | Expect |
|---|---|---|
| 16 | Forward port 8080 of a running `storefront` pod and click **Open** | A demo page in your browser. **Stop** closes the port |
| 17 | Forward a port on `debug-shell`, then on `recommendations` | "needs a Running pod", then "connection refused" |

## Clusters

| # | Do this | Expect |
|---|---|---|
| 18 | Choose `dev-private`, then set **Endpoint** to `dns` | A timeout, then the cluster loads |
| 19 | Choose `dev-restricted`, then type `store` in the namespace box and press Enter | "forbidden", then 6 pods |
| 20 | Choose `dev-batch` | 2 pods |

## Security (automated only)

| # | Check | Expect |
|---|---|---|
| 21 | API calls without the session cookie, from another host name, or without the custom header | Rejected |
