# microServer

A service that buys pay-as-you-go servers through provider APIs, checks whether their IP is reachable from inside Iran, rotates the IP if it is filtered, installs 3x-ui, applies a shared template (inbound/outbound/routing) to every panel, and finally uploads the configs to **vpn-pannel**.

- **Backend:** Go + Fiber + GORM + SQLite (CGO-free), MVC layout:
  - `internal/models` (M)
  - `internal/controllers` (C)
  - `web/` (V, React)
- **Dashboard:** React 19 + antd 6, RTL/Persian, dark/light, responsive, installable as a PWA. The build is embedded in the binary.
- **Telegram bot:** `/servers`, `/status`, `/new`, `/checkall`, `/sync`, with "Rotate IP", "Check", "Sync", "Links", "Upload" and "Delete" buttons.

## Providers

| Provider | How the IP changes | Keep the old IP |
|---|---|---|
| Hetzner Cloud | Primary IP swap (poweroff → unassign → new IP → poweron; the disk and 3x-ui stay) | ✔ |
| DigitalOcean | Reserved IP (no reboot) | ✔ |
| Vultr | Recreate (the old IP is converted to a Reserved IP) | ✔ |
| Linode | Recreate | ✘ |
| OVHcloud | Recreate | ✘ |
| Cherry Servers | Recreate (credentials: API token + numeric project ID) | ✘ |
| AWS EC2 | Stop and start the attached instance (dynamic public IPv4) | ✘ |
| AWS Lightsail | Static IP swap while the instance runs when enabled on the account. Stop/Start is the default for dynamic IPs. | Manually allocated Static IPs |

When a server is recreated, 3x-ui and the template are installed again automatically.

### OVHcloud Public Cloud

Add an **OVHcloud Public Cloud** account under **ارائه‌دهنده‌ها**. Select the API endpoint that matches the account (`ovh-eu`, `ovh-ca`, or `ovh-us`), enter the existing Public Cloud Project ID, and supply the Application Key, Application Secret, and Consumer Key. [Create OVHcloud API keys](https://docs.ovhcloud.com/en/guides/manage-and-operate/api/first-steps)

Grant the Consumer Key permissions on the intended project. Replace `PROJECT_ID` in the following paths with that project's ID.

| Method | Path | Purpose |
|---|---|---|
| GET | `/cloud/project/PROJECT_ID` | Test the account |
| GET | `/cloud/project/PROJECT_ID/region`, `/flavor`, `/image`, `/sshkey`, `/instance`, `/instance/*` (same project prefix) | Read the catalog, read SSH keys, and track created instances |
| POST | `/cloud/project/PROJECT_ID/sshkey`, `/cloud/project/PROJECT_ID/instance` | Import the SSH key and create instances |
| DELETE | `/cloud/project/PROJECT_ID/instance/*` | Delete managed instances and replace filtered IPs |
| GET | `/me`, `/cloud/project/PROJECT_ID/usage/current` | Show hourly catalog prices and project spend |

Under **سرور جدید**, choose **دستی (یک لوکیشن)**, select the OVHcloud account, and pick a region, plan, and Linux image. The form selects Ubuntu 24.04 when available and displays the account's hourly catalog rate when OVH publishes a match. If a create response is lost, the job looks up the submitted machine name in the same project and region. The job log includes that name if the outcome still needs to be checked. [OVHcloud instance creation reference](https://docs.ovhcloud.com/en/guides/public-cloud/compute/getting-started)

## Attaching a server with SSH

On the Servers page, open **افزودن سرور با SSH**. Enter the public IPv4 address, SSH port, and username for an Ubuntu or Debian server. Compare the SSH host fingerprint with the one from your server console. Authenticate as root or as a user with passwordless sudo. Use the SSH password, paste a PEM or OpenSSH private key, or select the key file. A private key with a passphrase uses the passphrase field.

Use HTTPS when connecting to microServer from another machine. For TLS terminated at a reverse proxy, set `CONNECTION_PROBE_TRUSTED_PROXIES` to the immediate trusted proxy and configure it to set `X-Forwarded-Proto`. The app encrypts saved SSH credentials and uses them for subsequent management.

**اتصال و نصب تازه** permanently removes any existing standard systemd/SQLite 3x-ui installation and its data before installing a fresh panel. An attachment uses the normal templates, monitoring, links, and publishing settings. Open the server detail to continue a failed setup or change SSH credentials. **حذف از مدیریت** removes the saved credentials and managed publications while leaving the machine and its 3x-ui service in place.

## Attaching AWS instances

Add an **AWS EC2** or **AWS Lightsail** account, then use **اتصال سرور AWS** on the Servers page to choose an existing instance by Region. Select the instance's PEM or OpenSSH private-key file and enter the SSH user. The user needs root or passwordless sudo for automatic setup. EC2 requires an on-demand instance with an EBS root volume and a dynamic public IPv4. Lightsail supports attaching instances with dynamic or static public IPv4.

AWS accounts need read and Stop/Start permissions for the chosen service. EC2 uses `DescribeRegions`, `DescribeInstances`, `StopInstances` and `StartInstances`. Lightsail uses `GetRegions`, `GetInstances`, `GetInstance`, `StopInstance` and `StartInstance`. To retrieve SSH host fingerprints automatically, allow `ec2:GetConsoleOutput` or `lightsail:GetInstanceAccessDetails` for the selected instances. The advanced section accepts a verified host fingerprint manually. Account purge also requires `TerminateInstances` or `DeleteInstance` respectively and deletes only attached instances after the account name is confirmed.

microServer connects to an existing 3x-ui installation or installs it with the configured version and applies the AWS template. Setup runs in the background for a running instance and starts on first power-on for a stopped instance. For older or custom 3x-ui installs, the advanced section accepts a loopback URL and an API token. The server detail shows link and QR data from the live 3x-ui inbounds. To publish automatically to vpn-pannel, enable automatic uploads in Settings and turn on Upload for the matching inbound under the **AWS** selector. An active AWS server gets its first upload after setup, or when the publication flag is enabled. Upload uses live users from enabled 3x-ui inbounds matching the template's name, port and protocol. A traffic limit triggers the account's IP rotation method and resets the panel's local usage when it accepts a verified new IP.

You can attach an instance and upload its SSH key to microServer over HTTP or HTTPS. HTTP sends the private key without transport encryption. Use the **جایگزینی کلید SSH** action under a running server to verify and save a replacement key.

### Lightsail network profile

Open the **شبکه** tab on a connected Lightsail server or **پروفایل شبکه** on its provider account. Enable the account profile and select common TCP ports (such as `8443`) or add a custom TCP/UDP port. Saving an enabled profile queues it for every attached Lightsail instance on that account. Setup and AWS template sync also apply ports for active, matching inbounds. If the panel port is still unknown, the server waits for setup before opening ports.

The network tab shows the live AWS rules and the previous application result. The profile adds missing public IPv4 rules and preserves existing restricted rules. Removing a port from the profile stops future application of that entry. To close an existing rule, use the Lightsail console or API. This controls the Lightsail firewall. The guest firewall and listener still determine whether the application can accept connections.

In addition to the account's existing `lightsail:GetInstance` permission, allow `lightsail:GetInstancePortStates` for the network tab and `lightsail:OpenInstancePublicPorts` to apply the profile. Scope write access to the intended Lightsail instances.

### Create a Lightsail instance

On the Servers page, open **سرور جدید**, choose **دستی (یک لوکیشن)**, and select an enabled AWS Lightsail account. Select a Region, Availability Zone, Linux image and plan. The form reads zones, images, vCPU, RAM, disk, transfer allowance and monthly plan prices from AWS and shows plans compatible with the selected image. The job creates the instance with a public IPv4, verifies its SSH host key through AWS and uses the existing AWS setup flow to install 3x-ui. Enable the account's Lightsail network profile to apply template ports to the AWS firewall.

In addition to the existing Lightsail permissions, allow `lightsail:GetBlueprints`, `lightsail:GetBundles`, `lightsail:CreateInstances`, `lightsail:TagResource` and `lightsail:GetInstanceAccessDetails`. Keep the `microserver:provision` tag while creation is in progress. **ادامهٔ عملیات AWS** can recover an interrupted job using that tag and the instance name.

### Lightsail Static IP rotation

Enable **تعویض با Static IP** when editing a Lightsail account. The option applies to manual rotation, automatic rotation after filtering, and rotation at the traffic limit. The first rotation allocates a Static IP in the instance's region. Each swap needs one free Static IP allocation in that region. The instance stays running during the swap, and existing connections may drop when the public address changes.

Allow `lightsail:GetStaticIps`, `lightsail:GetStaticIp`, `lightsail:GetOperation`, `lightsail:AllocateStaticIp`, `lightsail:AttachStaticIp`, `lightsail:DetachStaticIp`, and `lightsail:ReleaseStaticIp`. The job verifies SSH, 3x-ui and reachability from Iran before publishing the new address. If AWS rejects the initial allocation, the current address stays in service. If publication or cleanup fails, use **ادامه عملیات AWS** to continue from the saved step.

microServer retains manually allocated addresses in AWS and releases its own previous address after publication succeeds. When a swap rolls back, it reattaches the previous Static IP if one existed. AWS can assign a different dynamic address on rollback from the first swap. Review detached addresses in the Lightsail console for ongoing AWS charges, including after deleting an instance.

### AWS IP inventory

Open **IPهای AWS** on a Lightsail or EC2 server to see its current IPv4 and reserved addresses in its Region. **IPهای حساب با سرور نامشخص** lists detached addresses without verified attribution to that instance. Lightsail records the address ARN against the instance ARN during managed allocations and confirmed attachments. Existing rotation records can also establish that history.

Reading the inventory requires `lightsail:GetInstance` and `lightsail:GetStaticIps` for Lightsail, or `ec2:DescribeInstances` and `ec2:DescribeAddresses` for EC2. Lightsail release also requires `lightsail:GetStaticIp`, `lightsail:GetOperation` and `lightsail:ReleaseStaticIp`. Release is available for individual, detached Lightsail addresses. Under **IPهای حساب با سرور نامشخص**, confirm the exact IPv4 for an address with no recorded instance attribution. The panel checks publication and AWS state before asking AWS to reclaim the address. If the response is interrupted, **بررسی نتیجه** checks AWS using the stored request without issuing another release.

## Server creation flow (`provision` job)

1. Create the server with our SSH key (via the provider API and cloud-init).
   - If a kept IP has been out of the filter for long enough, it is reused.
2. Check reachability from Iran, using TCP to port 22 (nothing else is listening yet):
   - Sources: check-host (ir1..ir7) and Globalping (consumer networks such as MCI, TCI and Rightel), plus a control check from outside Iran.
   - Verdicts:
     - `healthy` when at least N Iranian probes across at least M different ASNs connect.
     - `filtered` when Iran fails but the outside check succeeds.
     - `down` when it fails from outside too.
   - If filtered, the IP is rotated and checked again, up to `rotate.max_attempts` times.
3. Over SSH, 3x-ui is installed non-interactively:
   - `XUI_NONINTERACTIVE=1 … install.sh v3.7.0`
   - Then the credentials and API token are read from `/etc/x-ui/install-result.env`.
   - The panel is bound to `127.0.0.1`. All API calls go through an SSH tunnel, so the panel is never exposed on the internet.
4. The shared template is applied:
   - Managed inbounds (`[ms] ` prefix) are created, updated or removed by port.
   - `outbounds`, `routing` and `dns` are replaced in the xray template.
   - xray is restarted.
5. The links are built and uploaded to vpn-pannel:
   - Upload: `POST /admin/v2ray/new` with `mode=link`.
   - On IP rotation: `replace-address` is called instead.
   - On server deletion: `bulk-active=false` is called instead.

Each step is saved in the `jobs` table. If the service restarts, the job resumes from the step it was on. The dashboard shows logs live over SSE.

## Running

```bash
cp .env.sample .env    # set ADMIN_PASSWORD
cd web && npm ci && npm run build && cd ..
go run ./cmd/server    # http://localhost:8090
```

Or with Docker on a server (installs Docker if needed, clones to `/opt/microserver`):

```bash
curl -fsSL https://raw.githubusercontent.com/vefghmhassan/microService/main/install.sh | sudo sh
```

## Updating from the panel

The **آپدیت پنل** page builds any branch or commit from git on the server and switches the panel to it. Older versions stay on the server, so you can go back to one without building it again.

How it works:
- It runs through a second container, `updater`, which has the docker socket and the checkout mounted (see `internal/updater`).
- The panel container itself cannot rebuild or restart itself.

What an update does:
1. `git fetch`.
2. `git archive <commit> | docker build`. This produces the image `microserver:<commit>`. The old panel keeps running while it builds, and the working tree is never touched.
3. Backs up the database into `data/backups/` with `VACUUM INTO`, together with `master.key`. The 10 most recent backups are kept.
4. Points `microserver:current` at the new image and recreates the container. This causes a few seconds of downtime.
5. Waits for `/api/v1/version` to report the new commit, then checks again 10 seconds later.
6. If either check fails, the previous image is put back automatically.

The 5 most recent versions are kept.

Moving to a version that is already on the server needs no build. This works for downgrades as well as upgrades. You can optionally restore a database backup at the same time; the current database is backed up first.

Moving an existing Docker install to the updater (once):

```bash
cd /path/to/checkout && git pull && sudo sh install.sh
```

This sets `HOST_REPO_DIR` in `.env` and starts both containers. After that, do not run `docker compose up -d --build` by hand: it would rebuild `microserver:current` from whatever is checked out. The updater does warn when an update changes `docker-compose.yml` or the updater itself, because it cannot apply those. In that case run:

```bash
git pull && docker compose up -d --build updater
```

The container fixes the ownership of `./data` on every start, so no `chown` is needed on a new server. Back up `data/master.key` together with `data/microserver.db`. Without the key, the stored tokens and passwords cannot be decrypted.

For frontend development, run `npm run dev` inside `web/`. It proxies `/api` to port 8090.

## Connection quality by operator

Open a server and select **کیفیت اتصال اپراتورها**. The report uses the existing stats interval to collect accepted Xray connections and direct TCP quality by ASN. The counts describe the whole inbound. The probe results describe individual routes and cover a separate seven-day history. The report puts CDN traffic under unknown operator when it cannot verify the client's address.

For a pilot, choose one serving server and two Linux devices, each connected directly to the operator you want to measure:

1. Publish the panel's probe API over HTTPS. When TLS ends at a reverse proxy, set `CONNECTION_PROBE_TRUSTED_PROXIES` to the IPs or CIDRs of the trusted proxies as seen by the panel. The proxy must set `X-Forwarded-Proto: https` and append the real incoming peer to `X-Forwarded-For`. The runner needs direct access to this HTTPS address, and the nodes need to reach it through their ordinary outbound routing.
2. In 3x-ui, create or select a dedicated low-quota account for each inbound you want to test. Use the same flow and transport requirements as the published configuration. In the server tab, open **حساب‌های تست** and enter the exact 3x-ui account name for each inbound. Select **خواندن آمار نود** to validate the account at the next collection immediately.
3. In **پروب‌ها**, register each device's ASN and copy its one-time token. Install Xray 26 or later on the probe hosts. Build and copy the runner for each Linux architecture:

   ```bash
   GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o /tmp/connection-probe ./cmd/connection-probe
   ```

   On each device, save its token to a file accessible only to the runner and start it with:

   ```bash
   CONNECTION_PROBE_PANEL=https://panel.example.com \
   CONNECTION_PROBE_TOKEN_FILE=/path/to/probe.token \
   ./connection-probe -xray /usr/local/bin/xray
   ```

4. Once the two probes show as online, use **تست دوباره** for a run or enable **تست دوره‌ای** on the pilot server. Each registered operator receives hourly tests as probe capacity allows. The ASN database must be ready for the panel to verify a probe's source network.

To exercise the runner against local TCP, IPv6, WebSocket, Fragment, Clean IP and Hysteria2 endpoints with a real Xray binary, run `CONNECTION_TEST_XRAY=/path/to/xray go test ./cmd/connection-probe -run TestXrayProbeEndToEnd`.

## Tests

```bash
go test ./...
```

What the tests cover:
- The exact call order of the Hetzner Primary IP swap.
- Parsing check-host and Globalping responses, and the verdict rules.
- Generating vless/vmess/trojan links, with Reality keys that stay stable.
- The vpn-pannel client, including re-login when the session expires.
- The updater: build → swap → health check, automatic rollback when the new version does not come up, no swap after a failed build, one operation at a time, and database backup and restore.
- The full provision → filtered → rotate → install → apply → upload → rotate → replace-address flow, using a fake provider, SSH and panel.

## Settings worth knowing

| Key | Default | Description |
|---|---|---|
| `xui.version` | `v3.7.0` | 3x-ui version for new servers. Per server, it can be changed from the server page. |
| `xray.version` | — | Xray core version. Empty means whatever 3x-ui installs. |
| `check.min_ok` / `check.min_asn` | 2 / 2 | Healthy threshold |
| `check.interval_min` | 30 | Automatic re-check of every server |
| `rotate.auto` | false | Rotate the IP automatically when a server becomes filtered |
| `rotate.keep_filtered_ip` | false | Keep a filtered IP so it can be tried again later (this costs money) |
