# Deploy Hopper

Caddy listens on ports 80 and 443, gets the HTTPS certificate, and sends requests to Hopper at `127.0.0.1:8080`. Keep port 8080 private. Hopper relays the file through memory and uses outbound bandwidth for every download.

## 1. Create an Oracle Always Free VM

In the Oracle Cloud Console, switch to your home region and open **Compute → Instances → Create instance**.

1. Name it `hopper`. Choose **Canonical Ubuntu** for Arm and **VM.Standard.A1.Flex** (Ampere) under the Always Free shapes. Start with 1 OCPU and 2 GB of RAM. Check the Always Free label and your tenancy's remaining allowance.
2. Select a public subnet and assign a public IPv4 address. If you need a new network, use the VCN wizard for a network with internet connectivity. The public subnet needs a route for `0.0.0.0/0` through an internet gateway.
3. Add your SSH public key. If you need a key, run `ssh-keygen -t ed25519` in PowerShell and paste the contents of the resulting `.pub` file. Keep the private key on your computer.
4. Once the instance is running, copy its public IPv4 address. If OCI reports that it is out of Ampere capacity, try another availability domain in your home region or use [Hetzner](#hetzner-fallback).

Always Free includes 10 TB of outbound traffic per month. Oracle may reclaim idle free VMs. [Always Free limits and idle policy](https://docs.oracle.com/en-us/iaas/Content/FreeTier/freetier_topic-Always_Free_Resources.htm), [public subnet setup](https://docs.oracle.com/en-us/iaas/Content/Compute/Tasks/quick-action-internet-gateway.htm).

## 2. Open TCP ports 80 and 443 in both firewalls

In the Oracle Console, open the instance's subnet and find its **Security Lists**. Add two **stateful ingress** rules with source `0.0.0.0/0`, protocol TCP, any source port, and destination ports `80` and `443` respectively. Keep TCP 22 open for SSH from your own public IP. [OCI security lists](https://docs.oracle.com/en-us/iaas/Content/Security/Reference/configuration_tasks.htm).

In Windows PowerShell, connect using your actual public IP in place of the example:

```powershell
$ServerIP = '203.0.113.10'
$Target = "ubuntu@$ServerIP"
ssh $Target
```

On the VM, Oracle's Ubuntu image has its own `iptables` rules. Insert an allow rule before its reject rule, then save it across reboots. Keep the SSH session open while changing the firewall. [OCI image firewall rules](https://docs.oracle.com/en-us/iaas/tools/oci-cli/latest/oci_cli_docs/cmdref/network/security-list.html).

```sh
sudo iptables -C INPUT -p tcp -m conntrack --ctstate NEW -m multiport --dports 80,443 -j ACCEPT ||
  sudo iptables -I INPUT 1 -p tcp -m conntrack --ctstate NEW -m multiport --dports 80,443 -j ACCEPT
sudo iptables -L INPUT -n --line-numbers
sudo netfilter-persistent save
```

If `netfilter-persistent` is missing, install it with `sudo apt update` and `sudo apt install iptables-persistent`, then run the save command again. If the VM already uses UFW, manage its rules with `sudo ufw allow 80/tcp` and `sudo ufw allow 443/tcp` and check that they take effect with `sudo ufw status`. Keep Oracle's existing rules in place, including the ones for the VM's disk and metadata services.

## 3. Point a name at the VM

- For a domain you own, create an **A** record such as `hopper.example.com` with the VM's public IPv4 address. Add an AAAA record only if you set up public IPv6 and opened both web ports for IPv6 too.
- For a free subdomain, sign in to DuckDNS, add a name such as `my-hopper`, and set its IPv4 field to the VM's public IPv4. Use `my-hopper.duckdns.org` in the Caddyfile. Update the record if the VM's public IP changes. [DuckDNS setup](https://www.duckdns.org/install.jsp).

Back in PowerShell, run `Resolve-DnsName hopper.example.com -Type A` with your real name and check that the answer matches the VM's IP. DNS changes can take time to appear.

If you use Cloudflare for DNS, set the record to **DNS only** (gray cloud). Cloudflare's proxy on the Free plan caps each upload at 100 MB, which would cut off larger files. [Cloudflare upload limits](https://developers.cloudflare.com/support/troubleshooting/http-status-codes/4xx-client-error/error-413/).

## 4. Install Caddy on the VM

In the VM's SSH session, add Caddy's official stable apt repository and install the package. [Official Caddy install instructions](https://caddyserver.com/docs/install#debian-ubuntu-raspbian).

```sh
sudo apt update
sudo apt install debian-keyring debian-archive-keyring apt-transport-https curl gnupg
curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/gpg.key |
  sudo gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
curl -fsSL https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt |
  sudo tee /etc/apt/sources.list.d/caddy-stable.list
sudo chmod o+r /usr/share/keyrings/caddy-stable-archive-keyring.gpg /etc/apt/sources.list.d/caddy-stable.list
sudo apt update
sudo apt install caddy
```

## 5. Build on Windows and copy the files

On the VM, run `uname -m`. An Ampere VM prints `aarch64`, which Go calls `arm64`. In Windows PowerShell, from your Hopper checkout, build for that architecture. The pages and scripts are already inside the binary.

```powershell
$env:GOOS = 'linux'
$env:GOARCH = 'arm64'
$env:CGO_ENABLED = '0'
go build -o .\hopper-linux-arm64 .
Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED
```

Check that the build succeeded, then copy the binary, unit, and Caddyfile. If you opened another terminal, set `$Target` again.

```powershell
scp .\hopper-linux-arm64 .\deploy\hopper.service .\deploy\Caddyfile "${Target}:"
ssh $Target
```

## 6. Start Hopper and Caddy

On the VM, create the service account and install the two files as root-owned. The service account can run Hopper but cannot replace the binary.

```sh
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin hopper
sudo install -o root -g root -m 0755 ~/hopper-linux-arm64 /usr/local/bin/hopper
sudo install -o root -g root -m 0644 ~/hopper.service /etc/systemd/system/hopper.service
sudo systemctl daemon-reload
sudo systemctl enable --now hopper
curl --fail http://127.0.0.1:8080/healthz
```

The health check should print `ok`. Edit the uploaded `~/Caddyfile` (for example, with `nano ~/Caddyfile`) and replace `hopper.example.com` with the name you set up. Install it, validate it, and reload Caddy.

```sh
sudo install -o root -g root -m 0644 ~/Caddyfile /etc/caddy/Caddyfile
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
curl --fail https://hopper.example.com/healthz
```

Use your real hostname in the last command. Caddy obtains and renews the certificate. If the check fails, confirm DNS, both firewalls, and the service logs. [Caddy's automatic HTTPS](https://caddyserver.com/docs/automatic-https).

```sh
sudo systemctl status hopper caddy --no-pager
sudo journalctl -u hopper -u caddy -n 50 --no-pager
sudo journalctl -u hopper -f
```

Each accepted transfer gets one Hopper log line with a short tag, a byte count, an elapsed time, and an outcome. Caddy's per-request logs can contain the secret link, so keep them disabled with this configuration.

## Check after deploy

1. **Transfer 1 GB.** Send a file from one network and download it from another, such as home Wi-Fi and mobile data. Compare SHA-256 hashes with `Get-FileHash` on Windows or `sha256sum` on Linux.
2. **Check the waiting heartbeat.** Generate an ID with `openssl rand -hex 16` on Linux or `[guid]::NewGuid().ToString('N')` in PowerShell. Substitute that ID for `TEST_ID` in `curl -v --http1.1 -T sample.bin "https://hopper.example.com/send/TEST_ID"`. Wait about 10 seconds before starting the download at `/d/TEST_ID`. The upload trace should show `HTTP/1.1 102` before the receiver connects. Use `curl.exe` on Windows.
3. **Stall a transfer.** In a Linux shell, run `(printf start; sleep 150) | curl -v --http1.1 -T - "https://hopper.example.com/send/TEST_ID"` with a fresh ID. Start the download from another network while that upload is still open. With the default `-idle 2m`, the download should fail, the upload should stop with an error, and `/status/TEST_ID` should report `failed`. Hopper logs `upload stalled`.
4. **Check the quota.** From one IP, make 601 quick requests to `/status/missing` in the same clock minute. The last one should return `429` with `Retry-After`. While that quota is exhausted, check that `/` and `/healthz` still answer `200`. After the delay, `/status/missing` should return its usual `404`. Use a quiet instance because people sharing one public IP share the quota.
5. **Send an encrypted file through the page.** Send 1 GB from the web page on one network and receive it in Chrome on another. The receive page should show the real file name, and the download should appear in the browser's downloads with that name while it runs. Then send one from a phone, and receive one on a phone. Compare hashes. Check `journalctl -u hopper` shows only the tag and byte count, never a file name or the part of the link after `#`.

## Update to a new version

Wait for current transfers to finish. Build again for the same architecture and use `scp` to copy the new binary into your SSH user's home directory. On the VM, stage it alongside the running binary, then rename it into place and restart:

```sh
sudo install -o root -g root -m 0755 ~/hopper-linux-arm64 /usr/local/bin/hopper.new
sudo mv /usr/local/bin/hopper.new /usr/local/bin/hopper
sudo systemctl restart hopper
curl --fail http://127.0.0.1:8080/healthz
sudo journalctl -u hopper -n 20 --no-pager
```

If you changed the unit, copy it again and run `sudo systemctl daemon-reload` before the restart. If you edited the Caddyfile, validate and reload Caddy as above. Rate counters reset on restart.

The service starts Hopper with `-internet`, which turns on encryption in the browser and the limits per client; without it Hopper would run in home network mode. It uses systemd's `StateDirectory` to make `/var/lib/hopper/used-links` writable by Hopper, which keeps the hashes and outcomes of used IDs across restarts for the remainder of their one-hour lifetime.

## Hetzner fallback

1. In Hetzner Cloud, create an **x86-64** server with an Ubuntu image, a Primary IPv4 address, and your SSH key. The stock image normally uses the `root` SSH user at first, so use `$Target = "root@$ServerIP"` for that image. [Creating a Hetzner server](https://docs.hetzner.com/cloud/servers/getting-started/creating-a-server/).
2. Attach a Hetzner Cloud Firewall with inbound TCP 80 and 443 open to the internet and TCP 22 limited to your public IP. If you use UFW on the VM, allow those same services there and allow SSH before enabling UFW. The Oracle-specific `iptables` step is for the OCI image. [Creating a Hetzner firewall](https://docs.hetzner.com/cloud/firewalls/getting-started/creating-a-firewall/).
3. Run `uname -m`. For `x86_64`, use `$env:GOARCH = 'amd64'` in the build step and name the output `hopper-linux-amd64`. Use that filename in the copy, install, and update commands. Follow the DNS, Caddy, and systemd steps above.
