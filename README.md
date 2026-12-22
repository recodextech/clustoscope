<img src="docs/icon.png" width="128" alt="Clustoscope K3s app icon: an amber hexagon with k3s written inside">

# Clustoscope K3s

This is a fork of [Clustoscope](https://github.com/HADLakmal/clustoscope) that adds k3s. It has its own name, amber icon and settings, so both apps can be installed side by side.

A Mac app for looking inside Google Kubernetes Engine (GKE) clusters, and k3s clusters on Compute Engine VMs: browse pods, read logs live and forward ports, without the command line.

It uses your existing `gcloud` sign-in. You don't need `kubectl` or `gke-gcloud-auth-plugin`.

## Install

You need:

- macOS 13 or later
- The [Google Cloud SDK](https://cloud.google.com/sdk/docs/install) (`gcloud`)
- To build the app: [Go](https://go.dev/dl/) 1.22 or later, and Apple's command line tools (`xcode-select --install`)

Then:

```bash
git clone https://github.com/recodextech/clustoscope.git
cd clustoscope
make install
```

This builds the app and puts it in `/Applications`, replacing any earlier version. Open **Clustoscope K3s** from Spotlight, Launchpad or Finder. To keep it handy, right-click its Dock icon and choose **Options → Keep in Dock**.

To update after changing the code, quit the app and run `make install` again.

## Use

1. **Sign in.** If your Google session is missing or expired, click **Sign in with Google** and finish in your browser. The app continues by itself.
2. **Pick a project and a cluster** in the top bar. If a private cluster doesn't connect, change **Endpoint** to `dns`, or to `private` when you are on the VPC or VPN.
3. **Pick a namespace** on the left. If you aren't allowed to list namespaces, type the name and press Enter.
4. **Find a pod** by searching, by clicking a label, or with a label selector such as `app=storefront,team!=infra`. **Live** refreshes the list every 5 seconds.
5. **Click a pod** to open its details:

| Tab | What you can do |
|---|---|
| Overview | See status, containers, conditions, events, labels and annotations |
| Logs | Follow live, choose a container, see the previous container's logs, filter by text or `/regex/`, and download |
| Port forward | Click a container port, or enter your own, then **Open** it in your browser |

**Port forwards** in the top bar lists every active forward.

Closing the window leaves the app running, so port forwards stay up. Click the Dock icon to bring the window back. Quitting closes all forwards, and the app asks first if any are active.

### Shortcuts

| Keys | Action |
|---|---|
| `/` | Search pods |
| `R` | Refresh pods |
| `Esc` | Close the pod details |
| `⌘R` | Reload the window |
| `⌘+` `⌘-` `⌘0` | Zoom |
| `⌘,` | Settings |
| `⌘W` / `⌘Q` | Close the window / quit |

### Settings

- **Project IDs**: show only these projects. Useful if you have access to many, or can't list projects.
- **VMs that run k3s**: show k3s clusters too. See [k3s on a VM](#k3s-on-a-vm).
- **Path to gcloud**: only needed if the app can't find `gcloud` itself.

### k3s on a VM

Clustoscope reaches k3s through an SSH tunnel made with `gcloud compute ssh`, so the Kubernetes port can stay closed to the internet. You need SSH access to the VM and `sudo` without a password there.

1. On the VM, create the account Clustoscope uses, from [`k3s/readonly-account.yaml`](k3s/readonly-account.yaml):

   ```bash
   sudo k3s kubectl apply -f readonly-account.yaml
   ```

2. In **Settings → VMs that run k3s**, enter `project/zone/vm`. Separate several with commas.
3. Pick the VM's project. The VM is in the cluster list, marked **(k3s)**. The first connection takes a few seconds.

The account can list namespaces, pods and events and read logs. It can't read Secrets, change anything or forward ports. Logs can contain personal data, so treat what you see there with care.

Clustoscope asks the VM for a token that lasts one hour, keeps it in memory only, and renews it by itself. If the connection drops, it reconnects on the next refresh.

### Demo mode

**Clustoscope K3s → Demo Mode** switches to made-up sample data, with no Google account needed. Choose it again to go back. It includes healthy, crashing and pending pods, an unreachable cluster and more: see [the test scenarios](docs/TEST_SCENARIOS.md).

## If something goes wrong

| Problem | Try |
|---|---|
| "gcloud CLI was not found" | Run `which gcloud` in Terminal and paste the result into Settings |
| Sign-in keeps failing | Run `gcloud auth login` in Terminal and check that it works there |
| The cluster times out | Change **Endpoint**, or connect to your VPN |
| "Cannot connect to … over SSH" | Run `gcloud compute ssh` to that VM in Terminal. The first time, it may need to create your SSH key |
| "Forbidden" | Ask for the permissions below |
| macOS blocks the app on another Mac | The app isn't notarized by Apple. Build it on that Mac with `make install` |
| Anything else | **Help → Show Log** (`~/Library/Logs/Clustoscope-K3s.log`) |

### Permissions you need

| Action | IAM / RBAC |
|---|---|
| List clusters | `roles/container.clusterViewer` (or `container.viewer`) |
| Pods, events, logs | `roles/container.viewer`, or RBAC `get/list` on `pods`, `events`, `pods/log` |
| Port forward | `roles/container.developer`, or RBAC `create` on `pods/portforward` |

## Uninstall

Quit the app and move it from Applications to the Trash. Your `gcloud` sign-in is not affected.

## Run it in a browser instead

The same tool runs without the Mac app, including on Linux and Windows:

```bash
go run .
```

| Flag | Default | Meaning |
|---|---|---|
| `-port` | `7420` | UI port (uses a free port if busy) |
| `-endpoint` | `auto` | Default endpoint: `auto`, `public`, `private` or `dns` |
| `-projects` | — | Comma-separated project IDs; skips project discovery |
| `-k3s` | — | Comma-separated k3s VMs, each as `project/zone/vm` |
| `-gcloud` | found automatically | Path to `gcloud` |
| `-update-adc` | false | Also refresh Application Default Credentials on sign-in |
| `-no-browser` | false | Don't open the browser |
| `-demo` | false | Sample data |

## Development

| Command | Result |
|---|---|
| `make app` | `dist/Clustoscope K3s.app` |
| `make dmg` | A disk image in `dist/` |
| `make test` | Vet and tests |
| `make dist` | Command-line builds for macOS, Linux and Windows |

```
macapp/             Mac window, menus, settings and icon (Swift)
main.go             flags and server start; -app is used by the Mac app
appenv_darwin.go    reads PATH, proxy and CLOUDSDK_* settings from your shell
internal/auth       gcloud tokens and sign-in
internal/gcp        projects, clusters and endpoint selection
internal/k3s        SSH tunnel and tokens for k3s on a VM
internal/kube       small Kubernetes client, WebSocket and port forwards
internal/server     JSON API, session check and demo data
k3s/                the read-only account for k3s clusters
web/                the interface (embedded in the binary)
```

The Mac app starts the Go server inside its bundle and shows it in a native window. The server:

- listens on `127.0.0.1` only, and rejects other `Host` headers
- requires a session cookie, plus a custom header for any change
- keeps access tokens in memory only; your credentials stay with `gcloud`
- stops when the app quits or crashes

`auto` picks the public IP, then the DNS endpoint, then the private IP.
