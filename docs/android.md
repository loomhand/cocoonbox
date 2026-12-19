# Android box

An Android box is a template of family `cbdroid`: an Ubuntu 24.04 VM that runs Android (redroid) in docker, with silkd (its static build, `image/silkd.sh`), `cocoonbox-agent serve` and toolhost as the desktop box: shuttle runs the toolhost as its service (`cocoonbox-agent toolhost-service`, spec `/etc/cocoonbox/tools.d/cocoonbox.json`), and serve reaches both at `/run/cocoonbox/desk.sock`.

## Recipe

| Piece | Where |
|---|---|
| guest provisioning (docker, adb, scrcpy-rfb, users, units) | `image/android/provision.sh`, `image/android/rootfs/`, the vault and GitHub files of `image/rootfs/` |
| ashmem for the 24.04 kernel, which Android's gralloc needs | `image/android/ashmem/` (GPL-2.0, built in the base) |
| Node and the desk runtime of cbcore, for GUI plans and scripts | `image/android/provision.sh` (`setup_desk`) |
| shuttle, the box's desk: the pinned archive in `/opt/loomhand/shuttle`, its box config `/etc/cocoonbox/shuttle.toml` with an `[android]` section, the `tools.d` plugins and the `cbagent` socket group, and `shuttle.service` as `user` on `/run/cocoonbox/desk.sock` | `image/desk/shuttle.sh`, `image/android/provision.sh` (`setup_desk`), `image/android/rootfs/` |
| cut, from the base and a release's agent | `image/android/cut.sh` |

The base is `ghcr.io/loomhand/cocoonbox/android-base`, built by `.github/workflows/android-base.yml` from `image/android/base/`: `bake.sh` bakes a created container of AOSP redroid 16 (`redroid.Dockerfile`, no Google apps) into docker data, and `Dockerfile` provisions cocoon's Ubuntu 24.04 image with it. A template is the base plus a release's agent:

```bash
cocoon image pull ghcr.io/loomhand/cocoonbox/android-base:<sha>
sudo image/android/cut.sh -a cocoonbox-agent-linux-amd64 ghcr.io/loomhand/cocoonbox/android-base:<sha> vN
```

The redroid image in the docker data decides what the box ships; a public base carries AOSP only. A pull request that touches `image/android/` or a file it takes from `image/rootfs/` or `image/desk/` builds the base without publishing it.

## Boot

The golden holds the Ubuntu VM only; docker stays off. When the api writes `/run/cocoonbox-identity/identity`, `cocoonbox-android.path` starts `android-up`: it starts docker, the DNS and TCP redirect, then `cocoonbox-redroid.service`, which runs the container and restarts it when Android fails; Android cold-boots with a fresh `/data`, so no two boxes share an Android identity. `android-up` then sets Android's global proxy and starts the screen: scrcpy-rfb on 127.0.0.1:5900, 720x1280, no password, which the edge's Screen relay serves as is. The capture orientation is locked (`capture_orientation=@0`): scrcpy-rfb cannot change its size, so a rotated display shows sideways in the same 720x1280 frame instead of freezing the view, and touches still land where they are drawn. The clipboard rides a second, control-only scrcpy session, the unpatched release jar (vanilla 4.1, `scrcpy-server-shell.jar` in the box), whose JVM runs as shell (uid 2000; only its `adb shell` wrapper is root under adb root), since Android does not let the system uid of the screen session read the clipboard: scrcpy-rfb's `--clipboard-port 27184` turns a client's cut text into Android's clipboard and every new Android clipboard into ServerCutText. `remoteview` runs that session in a restart loop, outside the `wait -n` of the screen, so its end does not restart the unit; scrcpy-rfb then reconnects with backoff, 250 ms to 8 s. When the session's socket does not appear within 10 s, `remoteview` logs it and serves the screen without the clipboard. adb listens on 127.0.0.1:5555.

The user's API keys and Connect's injected grants reach the Ubuntu side as on the desktop image: `cocoonbox-vault.path` renders the keys and Link's entry into the shells' env vars and the agent's key list, and `cocoonbox-github-git.path` gives git the github.com header. The image has no `gh`. Android itself gets none of them. The box agent does not pay with Link here, since no tool of this box fills in a card.

## Network

The box has no NIC. Android on the docker bridge (pinned to `172.18.0.1/16`) reaches silkd's proxy through `172.18.0.1:3128` (global HTTP proxy), and DNS through `172.18.0.1:53`, which `dnscrypt-proxy` answers with DNS over HTTPS through the same proxy, so Android validates its network. TCP from apps that ignore the system proxy (Google Play services' FCM on 5228, `nc`) is redirected by iptables to `redsocks` on `172.18.0.1:3129`, which opens it through the same proxy as `CONNECT <ip>:<port>`, so the proxy's port rules and audit cover it; such connections reach the proxy by address only, so hostname-based egress rules and credential injection apply to proxy-aware traffic only. The proxy intercepts TLS to the host of a key or grant, and Android does not trust its CA, so an Android app that uses the proxy cannot reach that host while the box holds the key or grant. UDP and QUIC have no route.

## Agent

`/opt/android/AGENTS.md` makes the agent's automation `Android`: the MCP instructions and prompts describe the phone, there are no browser tools, `tools.d` plugins are not offered, a read share does not read the saved flows in `/workspace/flows`, and `Session.Hello` reports `AUTOMATION_ANDROID` with the image's nominal 720x1280 boot size, not a later `wm size` override (desktop boxes report `AUTOMATION_DESK` and 1280x800, a box without a guide leaves it unspecified), which clients use to tell a phone from a desktop.

serve sends `screenshot` to the toolhost as `computer_screenshot`, and the toolhost sends that as `desk_look` and `computer_*` as `desk_computer_*` to shuttle at `SHUTTLE_SOCKET`, which runs `shuttle serve` on its adb backend ([platforms](https://github.com/loomhand/shuttle/blob/main/docs/platforms.md)), each within the desk deadline; serve sends `desk` calls to shuttle itself as `desk_<op>`. `script_run` and `gui_plan` run on shuttle's runner, and their screenshots come from `desk_look` too. The toolhost runs no adb: shuttle owns the device's UI server and its paste session, and without `SHUTTLE_SOCKET` the toolhost answers none of these tools. The image pins shuttle v0.1.69, which serves `desk_computer_end` and whose UI server is the archive's `android/shuttle-ui.jar`.

| Tool | On Android |
|---|---|
| `screenshot` | `adb exec-out screencap -p`, 720x1280 PNG |
| `computer_state` | the UI server's tree as the desk's elements `[index]`: role, name, centre, states |
| `computer_act` | `adb shell input` taps, swipes and keys; `type` pastes through a control-only scrcpy session as uid 1000, since key injection drops text outside Latin-1; `launch_app` by package |
| `gui_plan`, `script_run` | the pinned shuttle runtime (`desk.mts`, `gui_plan.mts`) on shuttle's runner, as on cbcore; shuttle serves `desk_<op>` from Android and the `model_*` calls |

On the desk wire a window is an app's activity or dialog titled `<title> - <package>`, and an element id is `package:path:role:name`, since a list reuses its rows as it scrolls and an app recreates its window on a theme change. A press scrolls an off-screen row into view. Only one accessibility client runs at a time, so `uiautomator dump` fails while the UI server runs.

## State

Android's `/data` is a btrfs subvolume in a sparse loop image (`android-mount`). A quiesced save (Rebase, Delete, SaveState, park) runs `session-save`, which takes a read-only snapshot while Android runs and writes it as a plain tar, sorted by name with numeric owners and without `dalvik-cache` and `cache`, to `/home/user/.android/data.tar` with its sha256, both by rename; the `home` root then carries it. A failed save fails the quiesced save, so a snapshot never carries a stale tar. Live saves every 15 minutes and idle hibernation do not refresh it, so after a restore `/data` is as of the last quiesced save.

Restore stops and starts `cocoonbox-session.service`, which runs `android-apply`: a tar whose sha256 does not match, or that was applied before or that this machine saved itself, is left alone; otherwise Android shuts down, the tar extracts into a new subvolume, and only a whole extract replaces `/data`. On a failure before the swap is done Android boots on its old `/data`, or stays stopped when that cannot be put back; if systemd cannot start Android after it, the new `/data` stays. The journal says why, and both fail the restore, so a Rebase keeps the old machine, and a box that has no machine stays closed until the next Ensure tries again. A Rebase from an Android image without this unit fails at the restore and the api keeps the box on its old image.

## Gate

Box checks for a new template, from an RFB client in the box (Settings search focused) and the toolhost's `computer_state`:

| Check | Pass |
|---|---|
| Clipboard session user | `adb shell ps -A -o USER,ARGS \| grep '^[a-z]* *app_process.*scid=4a264fb1'` shows the clipboard JVM as `shell` (uid 2000), not `root` or `system`; its `sh -c` wrapper is root |
| Clipboard session restart | `adb shell pkill -f scid=4a264fb1`; the unit stays active and its journal shows "scrcpy clipboard session ended; reconnecting in …"; after that, a client's cut text pasted with Shift+Insert reads back in the field, and Ctrl+A, Ctrl+C in the field arrives at the client as ServerCutText |

## Pool

`cbsbx-conf` gives a `cbdroid` pool a warmup that waits for the agent and the toolhost only (`ANDROID_FAMILIES`): shuttle and its toolhost service socket on a template with the service spec, the `cocoonbox-toolhost` unit on an older one.
