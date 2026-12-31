# Receive email on your own domain with MailVault on a VPS

Run a small public MX on Ubuntu 24.04 LTS with a static IPv4 address,
PostgreSQL 16 and the MailVault v0.2.0-rc.2 binaries. At the end you will
receive a real message, decrypt it on your laptop, inspect the sender's
authentication results and check forwarding to an existing mailbox.

**Use a new domain or an unused subdomain first.** This is a release
candidate. Leave an existing production MX in place until the new server
passes the tests below. Substitute your domain for **every** occurrence of
`example.com`, including in configuration files and certificate paths.

Check that nothing sends as the name you pick. A subdomain registered as
a sending domain at an email provider is in use even with no MX of its own,
and the `v=spf1 -all` record of step 7 would break that mail.
On Google Cloud, read the [Compute Engine notes](#google-compute-engine-notes)
before step 2.

## 1. Choose a provider before buying a server

The deciding question is **can another mail server connect to my public IP
on TCP 25?** An outbound spam restriction alone need not prevent receiving
mail. This guide uses an authenticated relay on TCP 587 for forwarding.

| Provider and current policy | Incoming TCP 25 | Outgoing SMTP and what to do |
|---|---|---|
| [Hostinger VPS](https://www.hostinger.com/support/7854530-is-smtp-port-25-blocked-on-hostinger-vps/) | Hostinger explicitly says it does not block port 25. Allow inbound TCP 25 in the VPS firewall and test. | Sending is limited to five emails per minute on all VPS plans. The limit cannot be raised. Confirm how it applies to your external relay on 587 before forwarding. |
| [Vultr Cloud Compute](https://docs.vultr.com/what-ports-are-blocked/) | The published 25 block is outbound. Allow incoming 25 in the firewall and test. | [25 blocked by default, 587 and 465 available for a relay](https://docs.vultr.com/support/products/compute/instances/why-is-smtp-blocked). Worked example below. |
| [Google Compute Engine](https://docs.cloud.google.com/compute/docs/tutorials/sending-mail) | The documented restriction is on egress. Add an ingress rule targeted to the VM. | External 25 usually restricted. 587 and 465 are available subject to your firewall. [Notes below](#google-compute-engine-notes). |
| [Hetzner Cloud](https://docs.hetzner.com/cloud/servers/faq/) | Ask support to confirm inbound 25 for the account. The FAQ discusses sending. | 25 and 465 restricted by default. Use 587. |
| [AWS EC2](https://repost.aws/knowledge-center/ec2-port-25-throttle) | Check the instance, security group and network ACL. AWS flags instance-level restrictions for inbound SMTP. | Outbound 25 restricted by default. Test the relay on 587. |
| [Akamai / Linode](https://techdocs.akamai.com/cloud-computing/docs/send-email) | The cited restriction concerns outbound traffic. Test incoming 25. | Some accounts have 25, 465 and 587 restricted. Request access first. |
| [Scaleway Instances](https://www.scaleway.com/en/docs/instances/how-to/send-emails-from-your-instance/) | Check inbound security group rules and test. | Outbound SMTP ports restricted by default. Check eligibility and enable SMTP in the security group. |
| [DigitalOcean Droplets](https://docs.digitalocean.com/support/why-is-smtp-blocked/) | No inbound exception promised on the cited page. Avoid for this recipe without confirmation. | 25, 465 and 587 listed as blocked. Do not assume a standard relay will work. |
| [Latitude.sh](https://www.latitude.sh/docs/networking/firewall) | Unconfirmed. The documented firewall controls rules on the host. Opening 25 there does not establish upstream reachability. | [Ask support](https://www.latitude.sh/contact) whether your VM or bare metal server in the chosen region can receive on 25 and submit to an external relay on 587, and whether rate limits apply. |

Policies reviewed on 2026-12-31. These are provider statements, not live
tests of each region or account. Ask support about **inbound 25**, **outbound
587** and permission to run an inbound mail server. Test from a second network
that can send on 25. Many residential ISPs also block outbound 25.

### Can I change the port?

- **25 blocked only on outbound traffic.** Keep inbound 25 and submit to
  a relay with STARTTLS on 587. For a relay offering implicit TLS on 465,
  change both `RELAY_ADDRESS` and `RELAY_TLS_MODE=implicit`. A custom
  submission port works only when the provider and relay allow it.
- **25 available publicly but the process cannot bind it.** Use the systemd
  capability below, or map public 25 to local 2525 using destination NAT
  that preserves the sender IP. Verify the original client IP at the receiver.
- **25 blocked inbound by the provider.** An [MX record](https://www.rfc-editor.org/rfc/rfc5321#section-5)
  carries a priority and hostname, no port. Neither 2525, an SRV record nor
  an HTTP tunnel changes where other MTAs connect. Ask for an exception or
  put the SMTP role on a host that permits 25. Keep the API and database
  elsewhere over a private network using [split roles](running.md#roles).
  An SMTP gateway can also accept on 25 and hand off on another port, but
  a new SMTP connection changes the observed peer. SPF, DNSBL and per-IP
  limits will see the gateway. Prefer a direct MX for this guide.

## 2. Provision the VPS and prepare DNS

On Vultr, create a Cloud Compute instance with Ubuntu 24.04 x86-64, a
persistent public IPv4 and your SSH public key. Start with 2 vCPUs and
4 GiB RAM for a modest deployment. Monitor [memory under load](running.md#memory-under-load)
and disk space for PostgreSQL, mail and backups. Reserve the address before
publishing DNS. Enable MFA on the VPS, registrar, DNS and relay accounts.

Use the provider's [firewall group](https://docs.vultr.com/products/network/firewall-groups/management/rules)
and attach it to this instance. Keep the recovery console available.

| Direction | TCP ports | Allowed peers |
|---|---|---|
| In | 22 | Your admin IP or VPN only. Adapt if SSH uses another port. |
| In | 25 | Internet, directly to the VPS |
| In | 80, 443 | Internet, for ACME validation and the MTA-STS policy |
| In | Everything else | Deny, including 3000, 5432, 465 and 587 |
| Out | 587, 443, 80 | Relay, HTTPS services, package and certificate endpoints |
| Out | DNS and time | Also allow TCP and UDP 53 to your resolver and UDP 123 to your time service |

For this IPv4-only setup, leave IPv6 ingress closed and publish no AAAA.
When enabling IPv6, repeat all firewall, listener and external tests on it.
Run the VPS commands in Bash as a sudo-capable user. Confirm a second SSH
session works with your key before restricting access. Keep the first open.

```bash
sudo apt update
sudo apt upgrade
sudo apt install ufw unattended-upgrades ca-certificates curl openssl dnsutils \
  postgresql nginx certbot
# Confirm this session uses port 22 and a stable source IP before continuing.
echo "$SSH_CONNECTION"
sudo ufw default deny incoming
sudo ufw default allow outgoing
sudo ufw allow from "${SSH_CONNECTION%% *}" to any port 22 proto tcp
sudo ufw allow 25/tcp
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw enable
sudo ufw status verbose
sudo ss -lntp
```

Use an SSH session on port 22 for these commands. Check that the source
address in the SSH rule is stable before enabling UFW.
Use the [Ubuntu firewall guide](https://documentation.ubuntu.com/server/how-to/security/firewalls/).
Ubuntu's UFW also adds an IPv6 rule for each `ufw allow 25/tcp`. It matches
nothing while the host has no IPv6 address. To keep IPv6 closed in the host
firewall as well, set `IPV6=no` in `/etc/default/ufw` before `ufw enable`.
If `/var/run/reboot-required` exists after the upgrade, reboot and reconnect
before going on.
Check that no other MTA owns port 25. Keep PostgreSQL on loopback. Schedule
security updates and reboots. Disable SSH password and direct root login
only after testing a separate sudo user and checking `sudo sshd -t`.

At your authoritative DNS provider create these records with a short TTL
such as 300 seconds. Replace 192.0.2.10 with the VPS IPv4. Use DNS-only
records without a CDN proxy. Some DNS panels append the zone name for you.

| Fully qualified name | Type | Value |
|---|---|---|
| mx.example.com. | A | 192.0.2.10 |
| mta-sts.example.com. | A | 192.0.2.10 |

Set reverse DNS at the **VPS provider** for that IP to `mx.example.com`.
Keep the forward and reverse lookups consistent with the SMTP greeting.
The outbound relay controls the PTR of its own sending IP. Use an A record
directly for the MX target, never a CNAME. Do not publish the MX yet.

```bash
dig +short A mx.example.com
dig +short A mta-sts.example.com
dig +short -x 192.0.2.10
dig +short AAAA mx.example.com
```

## 3. Check the relay and install the server

Obtain a relay account that explicitly supports **forwarding third-party
mail**, SMTP AUTH PLAIN inside TLS, your envelope sender and delivery of
messages with an external From header. Transactional services often require
every From domain to be verified. Check their bounce handling, message size
and quotas. The production SMTP role requires a relay address even when
you only plan to use inboxes. Test the actual hostname from the VPS.

- **Forwarding needs a relay that sends other people's mail.** A provider
  that accepts only From domains verified in your account refuses a forwarded
  message with a permanent `5xx`, since its From is the original sender's.
  Most transactional email APIs work this way. Ask before you sign up.
- **Inboxes and HTTP endpoints never contact the relay.** For a server that
  only stores mail, any relay account you hold satisfies the startup check.
  Use its real hostname and credentials and an address it accepts as
  `FORWARD_BOUNCE_ADDRESS`, then create no address with `--to`. Skip the
  bounce domain in step 7 and the forwarding test in step 9.

```bash
openssl s_client -starttls smtp -connect smtp.provider.example:587 \
  -servername smtp.provider.example -verify_hostname smtp.provider.example \
  -verify_return_error -brief </dev/null
```

Expect successful certificate verification. This does not test AUTH or the
provider's forwarding policy. Test actual delivery in step 9.

Use the [published archives](https://github.com/mailvault/mailvault/releases/tag/v0.2.0-rc.2).
The following subshell stops on a download or checksum error. For arm64,
change the architecture in the file name. Install the [CLI](cli.md#installing)
of the same version on your workstation.

```bash
(
  set -eu
  cd "$(mktemp -d)"
  base=https://github.com/mailvault/mailvault/releases/download/v0.2.0-rc.2
  file=mailvaultd_0.2.0-rc.2_linux_amd64.tar.gz
  curl -fsSLO "$base/$file"
  curl -fsSLO "$base/checksums.txt"
  sha256sum --check --ignore-missing checksums.txt
  tar -xzf "$file" mailvaultd
  ./mailvaultd --version
  sudo install -o root -g root -m 0755 mailvaultd /usr/local/bin/mailvaultd
)
```

Create a dedicated Unix user and database once. At the password prompt use
a fresh 64-character hex secret from a password manager. Save it for step 5.
A hex password needs no URL escaping. Keep PostgreSQL's local TCP password
authentication enabled. Do not grant superuser privileges.

```bash
sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin mailvault
sudo install -d -o root -g mailvault -m 0750 /etc/mailvault /etc/mailvault/tls
sudo systemctl enable --now postgresql
sudo -u postgres createuser --login --pwprompt mailvault
sudo -u postgres createdb --owner=mailvault mailvault
psql -h 127.0.0.1 -U mailvault -d mailvault -W -c 'SELECT current_user'
```

When a script or an agent runs this with no terminal to answer the prompt,
replace the last three commands. The secret is generated on the server and
kept in a root-only file. Copy it into `DATABASE_URL` in step 5.

```bash
sudo install -o root -g root -m 0600 /dev/null /etc/mailvault/db_password
openssl rand -hex 32 | sudo tee /etc/mailvault/db_password >/dev/null
sudo -u postgres createuser --login mailvault
printf "ALTER ROLE mailvault PASSWORD '%s';\n" \
  "$(sudo cat /etc/mailvault/db_password)" | sudo -u postgres psql -q
sudo -u postgres createdb --owner=mailvault mailvault
```

## 4. Get a certificate and automate renewal

On this fresh host, serve only the [HTTP-01 challenge](https://letsencrypt.org/docs/allow-port-80/)
on port 80. The same certificate will cover SMTP and the MTA-STS policy.
Use a monitored contact address outside the domain you are setting up.

```bash
sudo install -d -m 0755 /var/www/acme
sudo tee /etc/nginx/sites-available/mailvault >/dev/null <<'NGINX'
server {
    listen 80;
    server_name mx.example.com mta-sts.example.com;
    location ^~ /.well-known/acme-challenge/ { root /var/www/acme; }
    location / { return 404; }
}
NGINX
sudo ln -s /etc/nginx/sites-available/mailvault /etc/nginx/sites-enabled/mailvault
sudo nginx -t && sudo systemctl reload nginx
sudo certbot certonly --webroot -w /var/www/acme --cert-name mailvault \
  -d mx.example.com -d mta-sts.example.com --email admin@example.net
```

Check that Certbot reports `/etc/letsencrypt/live/mailvault/`. If issuance
fails, fix DNS, CAA restrictions or port 80 first. Do not make the Let's
Encrypt private directory readable by the daemon. Install a
[deploy hook](https://eff-certbot.readthedocs.io/en/stable/using.html#renewing-certificates)
that copies only this certificate. The daemon reloads the pair on new
handshakes. Nginx needs a reload. Run the hook once for the initial copy.

```bash
sudo tee /etc/letsencrypt/renewal-hooks/deploy/mailvault >/dev/null <<'HOOK'
#!/bin/sh
set -eu
[ "$RENEWED_LINEAGE" = /etc/letsencrypt/live/mailvault ] || exit 0
dest=/etc/mailvault/tls
for file in fullchain.pem privkey.pem; do
    install -o root -g mailvault -m 0640 "$RENEWED_LINEAGE/$file" "$dest/$file.new"
done
mv "$dest/privkey.pem.new" "$dest/privkey.pem"
mv "$dest/fullchain.pem.new" "$dest/fullchain.pem"
nginx -t && systemctl reload nginx
HOOK
sudo chmod 0750 /etc/letsencrypt/renewal-hooks/deploy/mailvault
sudo env RENEWED_LINEAGE=/etc/letsencrypt/live/mailvault \
  /etc/letsencrypt/renewal-hooks/deploy/mailvault
sudo systemctl enable --now certbot.timer
sudo certbot renew --cert-name mailvault --dry-run --run-deploy-hooks
```

## 5. Configure and start MailVault

Generate the webhook signing seed and registration token once. Do not
regenerate these when upgrading. Save an encrypted backup. The following
creates a root-only systemd environment file and refuses to overwrite one.

```bash
sudo bash <<'SETUP'
set -euC
umask 077
seed=$(openssl rand -base64 32)
token=$(openssl rand -hex 32)
cat >/etc/mailvault/server.env <<ENV
ENVIRONMENT=production
ROLE=all
HTTP_ADDRESS=127.0.0.1:3000
DATABASE_URL=postgres://mailvault:REPLACE_DB_HEX@127.0.0.1:5432/mailvault?sslmode=disable
DATABASE_MIGRATE=true
SMTP_HOSTNAME=mx.example.com
SMTP_ADDRESS=0.0.0.0:25
SMTP_TLS_MODE=starttls
SMTP_TLS_CERT=/etc/mailvault/tls/fullchain.pem
SMTP_TLS_KEY=/etc/mailvault/tls/privkey.pem
SMTP_REQUIRE_TLS=true
SMTP_MAX_CONCURRENT_CONNECTIONS=10
SMTP_MAX_CONNECTIONS_PER_IP=4
SMTP_RATE_PER_MINUTE=60
SMTP_RATE_BURST=20
VERIFY_ENABLE_SPF=true
VERIFY_ENABLE_DKIM=true
VERIFY_ENABLE_DMARC=true
VERIFY_REJECT_ON_POLICY=false
RELAY_ADDRESS=smtp.provider.example:587
RELAY_TLS_MODE=starttls
RELAY_USERNAME='REPLACE_SMTP_USER'
RELAY_PASSWORD='REPLACE_SMTP_PASSWORD'
FORWARD_BOUNCE_ADDRESS=bounces@bounce.example.com
REGISTRATION_TOKEN=$token
WEBHOOK_SIGNING_KEY=$seed
WEBHOOK_SIGNING_KEY_ID=1
MTA_STS_MX=mx.example.com
MTA_STS_MODE=testing
MTA_STS_MAX_AGE=86400
ENV
SETUP
sudoedit /etc/mailvault/server.env
```

Replace all placeholders, including the relay hostname and **the bounce
address authorized by your relay**. Follow systemd environment file quoting
rules for credentials. The database connection disables TLS only because
it stays on this machine. For a remote database use certificate verification.
Keep public registration disabled. The signing seed is required even if
you never use webhooks. It is unrelated to DKIM or inbox decryption.

This setup requires STARTTLS on incoming SMTP. Senders without it cannot
deliver. No inbound client submission or IMAP service is involved.
Keep the [verification defaults](verification.md) while measuring false
positives. A quarantine verdict **still delivers** with a tag. DNSBL needs
authorized zones and a compatible resolver. Rspamd requires a separate,
private service. Neither is active just because DNS works.

```bash
sudo tee /etc/systemd/system/mailvault.service >/dev/null <<'UNIT'
[Unit]
Description=MailVault inbound SMTP and management API
Wants=network-online.target
After=network-online.target postgresql.service

[Service]
User=mailvault
Group=mailvault
WorkingDirectory=/etc/mailvault
EnvironmentFile=/etc/mailvault/server.env
ExecStart=/usr/local/bin/mailvaultd
Restart=on-failure
RestartSec=5s
TimeoutStopSec=120s
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectControlGroups=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
UMask=0077

[Install]
WantedBy=multi-user.target
UNIT
sudo systemd-analyze verify /etc/systemd/system/mailvault.service
sudo systemctl daemon-reload
sudo systemctl enable --now mailvault
sudo journalctl -u mailvault -n 30 --no-pager
curl -fsS http://127.0.0.1:3000/healthz
sudo ss -lntp
```

Expect `{"status":"ok"}`, public SMTP on 25 and only loopback listeners for
the API and database. Liveness alone proves neither DNS nor mail delivery.
Run the next command **from a different network** before publishing any MX.

```bash
openssl s_client -starttls smtp -connect mx.example.com:25 \
  -servername mx.example.com -verify_hostname mx.example.com \
  -verify_return_error -brief </dev/null
```

Expect a verified certificate for the MX. On a timeout check the source
network's outbound policy, the VPS provider, cloud ingress and UFW. A refusal
often means no listener. For a handshake error compare the MX hostname,
chain, expiry and permissions. Never disable verification to pass this test.

## 6. Create a private account and verify the domain

Keep the API on loopback. On a trusted workstation open a tunnel, verify
the SSH host key and leave the terminal running. Replace the user and IP.

```bash
ssh -N -o ExitOnForwardFailure=yes -L 127.0.0.1:13000:127.0.0.1:3000 admin@192.0.2.10
```

Use a second **workstation** Bash terminal with the CLI, curl and jq.
Retrieve `REGISTRATION_TOKEN` privately from the server environment file.
The commands below prompt without echo, pass the token through stdin and
save the one-time key in a separate CLI config. Use a real admin contact,
disable shell tracing and keep this terminal for subsequent CLI commands.

```bash
set +x
umask 077
unset MAILVAULT_API_KEY MAILVAULT_API_URL
export MAILVAULT_CONFIG="$HOME/.config/mailvault-vps/config.json"
mkdir -p "$(dirname "$MAILVAULT_CONFIG")"
(
  set -euo pipefail
  set -C
  test ! -e "$MAILVAULT_CONFIG" || exit 1
  read -rsp 'Registration token: ' token
  printf '\n'
  printf 'X-Registration-Token: %s\n' "$token" |
    curl -qfsS -H @- -H 'Content-Type: application/json' \
      -d '{"email":"admin@example.net"}' http://127.0.0.1:13000/v1/register |
    jq -e '{api_url:"http://127.0.0.1:13000",api_key:.api_key} | select(.api_key != null)' \
      > "$MAILVAULT_CONFIG"
)
mailvault whoami
mailvault domain add example.com
```

If registration fails, stop. Check the config before retrying. If the
account exists but the key was lost, use [account recovery](running.md#recovering-an-account).
Keep the tunnel open only while you administer the server. Reconnect to the
same local port and set `MAILVAULT_CONFIG` again in future sessions.

Publish **only** the TXT value printed for `_mailvault.example.com`. Keep
it published for [ownership rechecks](domains.md). Wait until it resolves
on the VPS. Ignore the suggested MX until step 9.

```bash
dig +short TXT _mailvault.example.com
mailvault domain verify example.com
mailvault inbox add operations
mailvault addr add postmaster@example.com --inbox operations
mailvault addr add tls-reports@example.com --inbox operations
mailvault addr add dmarc-reports@example.com --inbox operations
mailvault addr add hello@example.com --inbox operations
```

Back up the local private key next to this configuration in
`inboxes/operations.key`. Only its public half goes to MailVault. The CLI
needs the private key to open stored messages. Monitor these addresses
regularly. Report emails count against the same inbox quota.

## 7. Configure sender authentication

Two separate checks matter. When **receiving**, MailVault looks up the
sender's DNS. SPF evaluates the connecting IP against the envelope domain,
DKIM verifies signatures against the signer's public key, and DMARC checks
alignment with the visible From domain. An aligned pass from either SPF or
DKIM is enough for DMARC. No private DKIM key is needed to receive mail.

When **publishing your own DNS**, inventory everything that sends as your
domain, including support tools and subdomains. Never replace a live policy
with the examples below. For a new domain that never uses the apex as an
envelope sender, start with these records.

```dns
example.com.        300 IN TXT "v=spf1 -all"
_dmarc.example.com. 300 IN TXT "v=DMARC1; p=none; rua=mailto:dmarc-reports@example.com"
```

- **[SPF](https://www.rfc-editor.org/rfc/rfc7208)** applies per name. If
  anything sends with an example.com return path, authorize those senders
  in a single SPF record instead. Do not add the VPS just because it is an MX.
- **Bounce domain.** Configure bounce.example.com as a custom return path
  with the relay. Publish its exact SPF and bounce MX records or the delegated
  CNAME it specifies. A CNAME cannot coexist with TXT or MX at the same name.
  Confirm bounces reach a monitored destination at the provider. Keep this
  subdomain separate from the inbound routes. MailVault [rewrites non-empty
  envelope senders](smtp.md) to the configured bounce address.
- **[DKIM](https://www.rfc-editor.org/rfc/rfc6376)** signing belongs to
  the sending service. For your own outbound mail, enable signing there,
  select a 2048-bit RSA key if supported and publish the supplied TXT public
  key or CNAME at the specified selector. Verify it in the provider console.
  Never publish the private key. A receive-only domain needs no dummy selector.
- **[DMARC](https://www.rfc-editor.org/rfc/rfc9989.html)** in monitoring
  mode requests reports but does not block impersonation. Review aggregate
  reports over a full sending cycle. Fix alignment for every legitimate source,
  including subdomains, then change the same record to `p=quarantine` and
  finally `p=reject`. Keep the reporting address.

```bash
dig +short TXT example.com
dig +short TXT bounce.example.com
dig +short MX bounce.example.com
dig +short TXT _dmarc.example.com
# Replace selector1 and the signing domain with the relay's actual values.
dig +short TXT selector1._domainkey.example.com
dig +short CNAME selector1._domainkey.example.com
```

A relay signature for example.com cannot authenticate someone else's From
domain. Forwarding changes the sending IP. Preserve the original aligned DKIM
signature by disabling link tracking, footers and other relay modifications.
Some forwarded messages can still fail DMARC. Use an inbox for those routes.

## 8. Serve just the MTA-STS policy

On the VPS give senders HTTPS access to one fixed path. Do not proxy the
rest of the management API. Keep the HTTP challenge site for renewals.

```bash
sudo tee /etc/nginx/sites-available/mailvault-sts >/dev/null <<'NGINX'
server {
    listen 443 ssl;
    server_name mta-sts.example.com;
    ssl_certificate /etc/letsencrypt/live/mailvault/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/mailvault/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;
    location = /.well-known/mta-sts.txt {
        limit_except GET { deny all; }
        proxy_pass http://127.0.0.1:3000/.well-known/mta-sts.txt;
    }
    location / { return 404; }
}
NGINX
sudo ln -s /etc/nginx/sites-available/mailvault-sts /etc/nginx/sites-enabled/mailvault-sts
sudo nginx -t && sudo systemctl reload nginx
```

From the workstation check the policy and the boundary around it.

```bash
curl -fsS https://mta-sts.example.com/.well-known/mta-sts.txt
curl -sS -o /dev/null -w '%{http_code}\n' https://mta-sts.example.com/v1/me
```

Expect STSv1, testing mode, mx.example.com and a max_age of 86400 seconds.
The second request must return 404. Check that ports 3000 and 5432 are
unreachable from outside the server.

## 9. Test before cutover, then deliver real mail

From a network with outbound 25, connect directly before changing the MX.

```bash
openssl s_client -quiet -crlf -starttls smtp -connect mx.example.com:25 \
  -servername mx.example.com -verify_hostname mx.example.com -verify_return_error
```

Type each line after the previous reply. Use an external domain you control
for example.net and leave it unconfigured in MailVault.

```text
EHLO test.example.net
MAIL FROM:<sender@example.net>
RCPT TO:<hello@example.com>
RCPT TO:<other@example.net>
QUIT
```

Expect 250 for the local address and 550 for the unrelated one. No DATA
is needed. Stop if the second recipient is accepted. The same exchange with
no typing, which prints only the server's replies:

```bash
{ sleep 2; for line in 'EHLO test.example.net' \
    'MAIL FROM:<sender@example.net>' 'RCPT TO:<hello@example.com>' \
    'RCPT TO:<other@example.net>' 'QUIT'; do
    printf '%s\r\n' "$line"; sleep 1; done; } |
  openssl s_client -quiet -starttls smtp -connect mx.example.com:25 \
    -servername mx.example.com -verify_hostname mx.example.com \
    -verify_return_error 2>&1 | grep -E '^[0-9]{3}[ -]'
```
 See [SMTP replies](smtp.md)
for failures. For a fresh domain publish the following records now.

```dns
example.com.            300 IN MX  10 mx.example.com.
_mta-sts.example.com.   300 IN TXT "v=STSv1; id=2026123101"
_smtp._tls.example.com. 300 IN TXT "v=TLSRPTv1; rua=mailto:tls-reports@example.com"
```

For a migration, save the old zone first. Lower TTLs at least one old TTL
ahead. Provision every existing address and keep the old service working
through cache expiry. Any existing enforced policy must cover both MX hosts
before switching. Wait out its old max_age. Avoid unrelated fallback MXs.

```bash
dig +short MX example.com
dig +short TXT _mta-sts.example.com
dig +short TXT _smtp._tls.example.com
before=$(mailvault inbox cursor operations)
```

Send a harmless message to hello@example.com from a separate mail provider
with working SPF, DKIM and DMARC. In the same workstation shell, run

```bash
mailvault inbox wait operations --since "$before" --to hello@example.com --wait 2m --output json |
  jq '.authentication | {action,spf:.spf.result,dkim:.dkim.result,dmarc:.dmarc.result}'
```

For that direct delivery look for three passes. A failure here usually
describes the sender, not this server. Use a large mailbox provider for the
first test, then print the domains each check was made against.

```bash
mailvault inbox messages operations
mailvault inbox read operations 1 --output json |
  jq '.authentication | {spf, dkim, dmarc}'
```

Replace 1 with the SEQ of the message. An SPF result of `none` means the
envelope domain publishes no SPF record. A DKIM pass whose `domain` is not
the From domain, such as a mailbox provider's default signing domain, does
not align, so DMARC fails with `aligned: false` although a signature verified.
Check the sending domain's
records, sender IP and original signature if results differ. A timeout
warrants checking the sender's delivery report, public MX and [server
logs](running.md#reading-the-log). Do not paste message contents or secrets
into support tickets.

Test the relay separately with a destination you own outside this domain.

```bash
mailvault addr add forward-test@example.com --to you@example.net
```

Send from a third account. Confirm arrival, inspect the destination's own
Authentication-Results and Return-Path, and compare the original DKIM result.
Check relay logs for AUTH, sender restrictions and bounces. Avoid loops.
If nothing arrives, look for `relay outcome failed` with the relay's status
code in the server log. A permanent code means the relay refused the message
and the sender received a bounce. Remove the test address when you are done.
With no terminal to confirm on, the command needs `--force`.

```bash
mailvault addr rm forward-test@example.com
mailvault addr list
```

To verify your own domain's DKIM signing, send an authorized message from
that domain through its sending service and check for an aligned DKIM pass.

## 10. Enforce and operate

- Review [TLS reports](https://www.rfc-editor.org/rfc/rfc8460) and watch
  certificate expiry on both 25 and 443. Once all MX hosts consistently
  pass, set `MTA_STS_MODE=enforce` in server.env, restart MailVault,
  verify HTTPS, then change the [MTA-STS](https://www.rfc-editor.org/rfc/rfc8461)
  TXT id to a fresh value. Repeat the id change after each policy update.
  Testing mode does not relax the daemon's mandatory STARTTLS.
- For rollback, restore the known working MX and keep both hosts and their
  certificates available through DNS and policy cache expiry. Deleting TXT
  cannot revoke a cached policy immediately.
- Monitor disk, quotas, delivery errors and renewal failures. Test external
  delivery again after [upgrades](running.md#upgrading). Consider enabling
  DNSSEC at the DNS host and registrar, validating the DS chain before relying on it.
- Encrypt [database backups](running.md#backups-and-restoring), keep a
  separate encrypted copy of configuration and client keys, and rehearse
  recovery on an isolated server. A database dump alone cannot decrypt inboxes.

## 11. Read mail and return later

The API stays on loopback, so every later session starts with the tunnel of
step 6 in one terminal and the same `MAILVAULT_CONFIG` in another.

```bash
export MAILVAULT_CONFIG="$HOME/.config/mailvault-vps/config.json"
mailvault inbox list
mailvault inbox messages operations
mailvault inbox read operations 1
mailvault addr list
```

`inbox read` decrypts on the workstation with `inboxes/operations.key`. For
a script or an agent that waits for one message, take the cursor first and
give each consumer an inbox and an address of its own.

```bash
mailvault inbox add signups
mailvault addr add signup-test@example.com --inbox signups
before=$(mailvault inbox cursor signups)
# Cause the message to be sent, then wait for it. Exit code 9 means none came.
mailvault inbox wait signups --since "$before" --to signup-test@example.com \
  --wait 2m --output json | jq -r '.message.subject'
```

- **An API key covers the whole account.** `mailvault keys new` adds a key
  with the same reach, including domains and addresses. Isolate an automated
  reader with a separate account, and give it only its own inbox key.
- **Mail is untrusted input.** Anyone can write to a monitored address. Keep
  the CLI config and inbox key away from an AI agent. Run the wait in a helper
  that checks `.authentication.action`, the recipient and the expected sender,
  and hands over only the value needed, as [agent-login](../examples/agent-login/README.md) does.
  See [inboxes](inbox.md) for retention, quotas and exit codes.

Before calling the installation done, confirm each of these.

- [ ] From outside, 25, 80 and 443 answer and 3000, 5432, 465 and 587 do not.
- [ ] `dig -x` of the IP returns the MX hostname, and that name returns the IP.
- [ ] `certbot renew --dry-run --run-deploy-hooks` succeeded.
- [ ] A message from another provider arrived with three passes.
- [ ] The inbox key, the CLI config and `server.env` have encrypted backups
      kept off the server.
- [ ] No test address with a destination is left behind.

## Google Compute Engine notes

Steps 3 to 11 run unchanged on a Compute Engine VM. These points replace
the Vultr details of step 2. Replace the project, zone and admin address.

```bash
gcloud compute networks create mailvault --subnet-mode=custom
gcloud compute networks subnets create mailvault --network=mailvault \
  --region=us-central1 --range=10.20.0.0/24
gcloud compute firewall-rules create mailvault-mail --network=mailvault \
  --allow=tcp:25,tcp:80,tcp:443 --source-ranges=0.0.0.0/0 --target-tags=mailvault
gcloud compute firewall-rules create mailvault-ssh --network=mailvault \
  --allow=tcp:22 --source-ranges=198.51.100.7/32 --target-tags=mailvault
gcloud compute addresses create mailvault-mx --region=us-central1
gcloud compute instances create mailvault-mx --zone=us-central1-a \
  --machine-type=e2-medium --image-family=ubuntu-2404-lts-amd64 \
  --image-project=ubuntu-os-cloud --boot-disk-size=50GB --tags=mailvault \
  --network-interface=subnet=mailvault,address=mailvault-mx,stack-type=IPV4_ONLY \
  --metadata=enable-oslogin=TRUE --no-service-account --no-scopes \
  --shielded-secure-boot --deletion-protection
```

- **Network.** A new project's `default` network comes with rules that open
  SSH and RDP to the internet. A network of its own, as above, starts with
  no ingress. Otherwise delete `default-allow-ssh` and `default-allow-rdp`.
  The VM needs no service account. Egress is open by default, and Google
  blocks only destination port 25, which this guide does not use.
- **SSH.** `gcloud compute ssh mailvault-mx` signs in with OS Login and a
  sudo-capable user. Without a stable admin address, allow Google's
  [IAP range](https://docs.cloud.google.com/iap/docs/using-tcp-forwarding)
  35.235.240.0/20 on port 22 in both the cloud rule and UFW and connect with
  `--tunnel-through-iap`. The UFW rule built from `SSH_CONNECTION` covers
  only the address of the current session.
- **Reverse DNS.** Set the PTR once the A record of step 2 resolves. Google
  accepts a name only when it points back at the address, and may ask you to
  [verify the domain](https://docs.cloud.google.com/compute/docs/instances/create-ptr-record)
  first.

```bash
gcloud compute instances update-access-config mailvault-mx \
  --zone=us-central1-a --public-ptr --public-ptr-domain=mx.example.com.
dig +short -x 192.0.2.10
```

- **Tunnel.** For step 6, the same command carries the port forward.

```bash
gcloud compute ssh mailvault-mx --zone=us-central1-a -- -N \
  -o ExitOnForwardFailure=yes -L 127.0.0.1:13000:127.0.0.1:3000
```
