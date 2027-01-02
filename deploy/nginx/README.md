# nginx Reverse Proxy Configuration with HTTP/3 Support

This directory contains nginx configuration templates for deploying dansal behind a reverse proxy with HTTP/3 (QUIC) support.

## Nginx Version Requirements

### HTTP/3 (QUIC) Support

**Minimum version for HTTP/3:** nginx 1.25.0+

- **nginx 1.25.0+** - First stable version with HTTP/3 support
- **Recommended:** nginx 1.25.3+ (latest stable)

**Required compile flags:**
```bash
./configure --with-http_v3_module
```

### HTTP/2 Only (No HTTP/3)

If you don't need HTTP/3, you can use:
- **nginx 1.9.5+** - First version with HTTP/2 support
- **Recommended:** Any recent stable version (1.18+)

### Feature Matrix

| Feature | Minimum nginx Version | Notes |
|---------|----------------------|-------|
| HTTP/3 (QUIC) | 1.25.0+ | Requires `--with-http_v3_module` |
| HTTP/2 | 1.9.5+ | Built into most modern distributions |
| Rate Limiting | 1.1.10+ | Uses `limit_req` module |
| TLS 1.3 | 1.13.0+ | Required for HTTP/3 |
| SNI | 1.7.0+ | Server Name Indication |
| IPv6 | 1.5.0+ | Dual-stack support |

### Checking Your nginx Version

```bash
# Check installed version
nginx -v

# Check compiled modules
nginx -V

# Check for HTTP/3 module specifically
nginx -V 2>&1 | grep -o http_v3_module
```

### Distribution Support

| Distribution | Package | HTTP/3 Support | Notes |
|--------------|---------|----------------|-------|
| **Ubuntu 22.04+** | `nginx` | ❌ No | Use PPA or compile from source |
| **Ubuntu 23.10+** | `nginx` | ✅ Yes | nginx 1.25.3+ |
| **Debian 12+** | `nginx` | ❌ No | Backports available |
| **Debian Testing** | `nginx` | ✅ Yes | nginx 1.25+ |
| **CentOS 7** | `nginx` | ❌ No | Too old, compile manually |
| **CentOS 8+** | `nginx` | ✅ Yes | nginx 1.25+ in EPEL |

### Installation Options

#### Option 1: Official nginx Repository (Recommended)
```bash
# Add official nginx repository
sudo apt install curl gnupg2 ca-certificates lsb-release ubuntu-keyring
curl https://nginx.org/keys/nginx_signing.key | gpg --dearmor \
    | sudo tee /usr/share/keyrings/nginx-archive-keyring.gpg >/dev/null
echo "deb [signed-by=/usr/share/keyrings/nginx-archive-keyring.gpg] \
     http://nginx.org/packages/mainline/ubuntu `lsb_release -cs` nginx" \
    | sudo tee /etc/apt/sources.list.d/nginx.list

# Install nginx
sudo apt update
sudo apt install nginx
```

#### Option 2: Compile from Source
```bash
# Install dependencies
sudo apt build-dep nginx

# Download and compile
wget https://nginx.org/download/nginx-1.25.3.tar.gz
tar -xzvf nginx-1.25.3.tar.gz
cd nginx-1.25.3

# Configure with HTTP/3 module
./configure --with-http_v3_module --with-http_ssl_module \
            --with-http_realip_module --with-http_stub_status_module

# Build and install
make
sudo make install
```

## Features

- **HTTP/3 (QUIC) support** - Modern protocol for faster connections
- **HTTP/2 fallback** - Compatibility with older clients
- **Automatic HTTP → HTTPS redirect** - Security by default
- **Certbot integration** - Works with Let's Encrypt certificates
- **Dual upstream support** - Proxy both API and web frontend
- **Security headers** - HSTS, XSS protection, etc.
- **Rate limiting** - Protect API endpoints from brute force and DDoS attacks

## Requirements

### For HTTP/3 Support

- **nginx 1.25.0+** with `--with-http_v3_module` compiled in
- **OpenSSL 1.1.1+** (for QUIC support)
- **Linux Kernel 5.6+** (recommended for UDP GRO support)

### Standard Requirements

- Certbot for TLS certificate management
- dansal API service running on `127.0.0.1:8000`
- dansal-web frontend running on `127.0.0.1:8080`

## Installation

### 1. Install nginx with HTTP/3 support

#### On Ubuntu/Debian:
```bash
sudo apt install nginx
# Verify HTTP/3 module is available:
nginx -V 2>&1 | grep -o http_v3_module
```

#### If you need to compile from source:
```bash
sudo apt build-dep nginx
wget https://nginx.org/download/nginx-1.25.3.tar.gz
tar -xzvf nginx-1.25.3.tar.gz
cd nginx-1.25.3
./configure --with-http_v3_module --with-http_ssl_module
make
sudo make install
```

### 2. Install certbot for TLS certificates

#### Install certbot with nginx plugin:
```bash
sudo apt install certbot python3-certbot-nginx
```

#### Recommended: Get certificates before deploying nginx config
```bash
sudo certbot certonly --nginx -d your-domain.com
```

**Important**: Replace `your-domain.com` with your actual domain name. The `deploy-nginx` target will:
1. Extract the domain from `/etc/dansal/web.yaml`
2. Replace ALL occurrences of `events.example.com` in the template with your domain
3. This includes server_name, SSL certificate paths, and comments

This creates certificates in `/etc/letsencrypt/live/your-domain.com/` which our template expects.

#### Verify certificate paths
After running certbot, check that certificates exist:
```bash
ls -la /etc/letsencrypt/live/your-domain.com/
```

You should see:
- `fullchain.pem` (certificate chain)
- `privkey.pem` (private key)
- `cert.pem` (certificate)
- `chain.pem` (intermediate certificates)

### 2. Configure dansal.conf

1. Copy the template:
```bash
sudo cp dansal.conf /etc/nginx/sites-available/dansal
```

2. Edit the file and replace:
   - `events.example.com` with your actual domain
   - Certificate paths if you use a different location than `/etc/letsencrypt/live/`

3. Enable the site:
```bash
sudo ln -s /etc/nginx/sites-available/dansal /etc/nginx/sites-enabled/
```

### 3. Obtain TLS certificates with certbot

```bash
sudo apt install certbot python3-certbot-nginx
sudo certbot certonly --nginx -d events.example.com
```

### 4. Test and reload nginx

```bash
sudo nginx -t  # Test configuration
sudo systemctl reload nginx
```

## Testing HTTP/3

### Using curl (7.66.0+)
```bash
curl --http3-only https://events.example.com
```

### Using Chrome
1. Open `chrome://flags/`
2. Enable "Experimental QUIC protocol"
3. Visit your site and check DevTools → Network → Protocol column

### Using [http3check.net](https://http3check.net/)
```bash
curl https://http3check.net/api/v2/check?host=events.example.com
```

## Testing Rate Limiting

### Test general API rate limiting
```bash
# Send 25 requests quickly (should trigger rate limiting)
for i in {1..25}; do curl -s -o /dev/null -w "%{http_code}\n" https://events.example.com/api/v1/info; done
# Expected: Mostly 200 responses, then some 429 responses
```

### Test authentication rate limiting
```bash
# Send 15 login requests quickly (should trigger auth rate limiting)
for i in {1..15}; do curl -s -o /dev/null -w "%{http_code}\n" -X POST https://events.example.com/api/v1/login -H "Content-Type: application/json" -d '{"username":"test","password":"test"}'; done
# Expected: Mostly 401 responses (invalid creds), then some 429 responses
```

### Check rate limiting headers
```bash
curl -I https://events.example.com/api/v1/info
# Look for RateLimit headers if you've enabled them
```

### Monitor rate limiting in real-time
```bash
# Watch nginx error logs for rate limiting messages
sudo tail -f /var/log/nginx/error.log | grep limit
```

## Feed usage analytics

`/feed/*` (iCal/RSS/JSON subscriptions) is logged to its own file, using a
format that omits the client IP — just enough to gauge how often feeds are
actually polled before deciding whether it's worth raising their event cap
past what the index page loads (see issues #650/#651):

```bash
sudo tail -f /var/log/nginx/events.example.com-feed.log
# "$time_local "$request" $status $body_bytes_sent "$http_user_agent""

# Requests per day, most recent log file
awk '{print $1}' /var/log/nginx/events.example.com-feed.log | sort | uniq -c
```

This file isn't covered by nginx's default logrotate config unless your
distro's `/etc/logrotate.d/nginx` already globs `/var/log/nginx/*.log` (most
do); otherwise add a logrotate stanza for it explicitly.

## Configuration Details

### Dual Server Setup

The configuration uses two server blocks:

1. **HTTP/3 server** (`listen 443 quic`):
   - Handles modern clients that support HTTP/3
   - Requires TLS 1.3
   - Plain `listen 443 quic`: the `reuseport` that HTTP/3 needs is in the
     host-wide `00-quic.conf` (see "HTTP/3 host setup" below)
   - Advertises HTTP/3 via `Alt-Svc` header

2. **HTTP/2 server** (`listen 443 ssl http2`):
   - Fallback for older clients
   - Supports TLS 1.2 and 1.3
   - Same functionality as HTTP/3 server

### Certbot Integration Best Practices

Our nginx template is designed to work seamlessly with certbot. Here are best practices for integration:

#### Certificate Paths
The template uses standard Let's Encrypt paths:
```nginx
ssl_certificate     /etc/letsencrypt/live/events.example.com/fullchain.pem;
ssl_certificate_key /etc/letsencrypt/live/events.example.com/privkey.pem;
```

#### Recommended Workflow

**Option 1: Certbot First (Recommended)**
```bash
# 1. Get certificate before deploying nginx config
sudo certbot certonly --nginx -d your-domain.com

# 2. Deploy dansal-web
sudo make install-web

# 3. Deploy nginx configuration (replaces domain automatically)
sudo make deploy-nginx

# 4. Test and reload
sudo nginx -t && sudo systemctl reload nginx
```

**Option 2: Certbot After Deployment**
```bash
# 1. Deploy nginx config (uses dummy certs initially)
sudo make deploy-nginx

# 2. Get certificate - certbot will modify the config
sudo certbot --nginx -d your-domain.com

# 3. Test
sudo nginx -t && sudo systemctl reload nginx
```

#### Certificate Renewal

Certbot automatically sets up renewal. Test it with:
```bash
# Dry run (test renewal without making changes)
sudo certbot renew --dry-run

# Check renewal timer
sudo systemctl list-timers | grep certbot
```

#### Multi-Domain Setup

If you need multiple domains, edit the deployed config:
```bash
sudo nano /etc/nginx/sites-available/dansal
```

Add additional server names:
```nginx
server_name your-domain.com www.your-domain.com;
```

Then update certificates:
```bash
sudo certbot --expand -d your-domain.com,www.your-domain.com
```

#### Troubleshooting Certbot Issues

1. **Certificate not found**:
   ```bash
   # Check certbot certificates
   sudo certbot certificates
   
   # Verify paths match in nginx config
   ls -la /etc/letsencrypt/live/your-domain.com/
   ```

2. **Permission issues**:
   ```bash
   sudo chown -R root:root /etc/letsencrypt/
   sudo chmod -R 755 /etc/letsencrypt/
   sudo systemctl restart nginx
   ```

3. **Certbot renewal failures**:
   ```bash
   # Check renewal logs
   sudo journalctl -u certbot -f
   
   # Manual renewal test
   sudo certbot renew --force-renewal --dry-run
   ```

#### Advanced: Custom Certificate Paths

If you use custom certificate paths, modify the template before deployment:
```bash
sed -i 's|/etc/letsencrypt/live/events.example.com|/your/custom/path|g' deploy/nginx/dansal.conf
```

Then deploy normally:
```bash
sudo make deploy-nginx
```

### Rate Limiting

The configuration includes two rate limiting zones:

1. **General API rate limiting** (`api_limit`):
   - 10 requests/second per IP address
   - Burst capacity: 20 requests
   - Applies to all `/api/` endpoints

2. **Authentication rate limiting** (`auth_limit`):
   - 5 requests/second per IP address  
   - Burst capacity: 10 requests
   - Applies to sensitive endpoints: `/api/v1/login`, `/api/v1/register`, `/api/v1/verify`, `/api/v1/invites`

**Implementation Details:**

The template uses **separate location blocks** for different rate limits:

```nginx
# Main API endpoint with general rate limiting
location /api/ {
    limit_req zone=api_limit burst=20 nodelay;
    # ... proxy settings
}

# Auth endpoints with stricter rate limiting
location ~* /api/v1/(login|register|verify|invites) {
    limit_req zone=auth_limit burst=10 nodelay;
    # ... proxy settings
}
```

**Why separate location blocks?**
- nginx `if` directives create new contexts where many directives (including `limit_req`) are not allowed
- Using regex location blocks (`~*`) is the proper way to apply different rate limits to specific endpoints
- This approach is compatible with all nginx versions that support rate limiting

**How it works:**
- Uses nginx's `limit_req` module with shared memory zones
- Tracks requests by client IP address (`$binary_remote_addr`)
- Returns HTTP 429 (Too Many Requests) when limit exceeded
- `nodelay` flag ensures immediate rate limiting without delays

**Adjusting limits:**
Edit these lines in `dansal.conf`:
```nginx
limit_req_zone $binary_remote_addr zone=api_limit:10m rate=10r/s;
limit_req_zone $binary_remote_addr zone=auth_limit:10m rate=5r/s;
```

Change `10r/s` and `5r/s` to your desired rates, and adjust burst values in the `location` blocks.

### Connection Limiting and Timeouts

In addition to `limit_req` (request rate), the templates set:

- **`limit_conn_zone`/`limit_conn`**: caps each client IP to 20 concurrent
  connections per proxied `location` block. This mitigates slow-loris-style
  attacks, which use many slow/idle connections rather than a high request
  rate (and so aren't caught by `limit_req`).
- **Timeouts**: `client_body_timeout`, `client_header_timeout`,
  `keepalive_timeout`, and `send_timeout` are all set to 10–30s, much
  tighter than nginx's defaults (60s+), further narrowing the slow-loris
  window.

`deploy-nginx`/`deploy-nginx-webmin` namespace the `conn_limit` shared-memory
zone per instance, same as `api_limit`/`auth_limit`.

### server_tokens

`deploy-nginx` warns if `server_tokens off;` is not present in
`/etc/nginx/nginx.conf`'s `http {}` block. This is a global nginx setting
(not part of the per-instance templates) that hides the nginx version from
the `Server` response header and default error pages, reducing
fingerprinting. Add it manually:

```nginx
http {
    server_tokens off;
    ...
}
```

then `sudo nginx -t && sudo systemctl reload nginx`.

### Security

- **HSTS**: Enforced with 2-year max-age
- **TLS**: TLS 1.2+ (TLS 1.3 required for HTTP/3), explicit AEAD-only cipher
  list for the TLS 1.2 fallback, session tickets disabled. No OCSP stapling:
  Let's Encrypt certificates carry no OCSP URL any more (#2444)
- **Headers**: XSS protection, frame options, referrer policy
- **Proxy headers**: Proper forwarding of client IP and protocol

### Proxy Configuration

- **API endpoint**: `/api/` → `http://dansal_api` (127.0.0.1:8000)
- **Web frontend**: `/` → `http://dansal_web` (127.0.0.1:8080)
- **Client max body size**: 10MB for file uploads
- **Keepalive**: 16 connections per upstream

### Default Catch-All Server (one-time, global)

Without a `default_server`, nginx serves requests with an unrecognized
`Host` header (or direct-IP requests) using the first configured `server`
block — useful for scanners doing vhost enumeration or cert fingerprinting.

`deploy/nginx/00-default-catchall.conf` adds a global `default_server` for
ports 80/443 that closes the connection (`444`) for any unrecognized
Host/SNI. Install it once, independent of `INSTANCE`:

```bash
sudo make deploy-nginx-default
```

This is separate from `deploy-nginx INSTANCE=<name>` because every instance
regenerates its own config file — only one `default_server` per
listen address/port is allowed, so it can't live in the per-instance
template. Run it once on the host, before or after deploying instances.

The QUIC default server is not in this file; it is in `00-quic.conf`
(next section).

### HTTP/3 host setup (one-time, global, #2444)

`reuseport` is **required** for HTTP/3 with more than one nginx worker, not
just a performance hint: without it all workers share one UDP socket and a
QUIC connection's packets reach the wrong worker. Measured with 4 workers:
about half of the `curl --http3-only` requests failed without it, all
succeeded with it after a full restart.

nginx accepts `reuseport` only once per address:port, so it cannot go into
the per-instance templates. `deploy/nginx/00-quic.conf` holds it, on a
`default_server` that refuses unknown SNI (`ssl_reject_handshake on`), plus
`quic_host_key` (without a fixed key, address validation tokens become
invalid on every reload):

```bash
sudo make deploy-nginx-quic      # creates /etc/nginx/quic_host.key if missing, nginx -t, no restart
sudo systemctl restart nginx     # required: a reload does not rebind the sockets (short interruption of all sites)
for i in $(seq 20); do curl -s -o /dev/null -w '%{http_code}\n' --http3-only https://your-domain/; done | sort | uniq -c
```

Then check from outside, e.g. http3check.net. The target replaces an
installed `00-default-catchall.conf` whose QUIC block was uncommented (it
would be a second QUIC default server) and keeps the old file as
`.bak-quic`. Optional: `quic_gso on;` in busy server blocks (kernel UDP GSO).

## Troubleshooting

### HTTP/3 not working

1. Check nginx version:
```bash
nginx -v
```

2. Verify HTTP/3 module:
```bash
nginx -V 2>&1 | grep http_v3_module
```

3. Check for errors:
```bash
sudo journalctl -u nginx -f
```

4. Test UDP connectivity:
```bash
sudo tcpdump -i any udp port 443 -n
```

5. Works only sometimes (e.g. 12 of 20 `curl --http3-only` succeed): the
   listen socket lacks `reuseport`, or nginx was only reloaded after adding
   it. Check `ss -ulpn 'sport = :443'`: with `reuseport` there is one socket
   per worker. Fix: `sudo make deploy-nginx-quic`, then
   `sudo systemctl restart nginx` (#2444).

### Version Compatibility Issues

1. **HTTP/3 not working**:
   ```bash
   # Check nginx version
   nginx -v
   
   # Check for HTTP/3 module
   nginx -V 2>&1 | grep http_v3_module
   
   # If missing, you need nginx 1.25.0+
   ```

2. **Rate limiting errors**:
   ```bash
   # Check if limit_req module is available
   nginx -V 2>&1 | grep limit_req
   
   # If missing, reinstall nginx with the module
   ```

3. **TLS 1.3 required for HTTP/3**:
   ```bash
   # Check OpenSSL version
   openssl version
   
   # HTTP/3 requires OpenSSL 1.1.1+ or OpenSSL 3.0+
   ```

### Rate limiting issues

1. **Rate limiting too aggressive**:
   - Increase the rate limits in `limit_req_zone` directives
   - Increase burst values in `location` blocks
   - Example: Change `rate=10r/s` to `rate=20r/s`

2. **Rate limiting not working**:
   - Check that `limit_req` directives are inside `location` blocks
   - Verify nginx was compiled with `--with-http_limit_req_module`
   - Check shared memory allocation (10m should be sufficient for most sites)

3. **Check rate limiting statistics**:
```bash
# Install nginx module for monitoring (if available)
sudo apt install nginx-module-vts
# Then check: http://localhost/nginx-status
```

4. **Temporarily disable rate limiting** (for testing):
```nginx
# Comment out these lines in the location block:
# limit_req zone=api_limit burst=20 nodelay;
# limit_req_status 429;
```

### Certificate issues

1. Check certbot renewal:
```bash
sudo certbot renew --dry-run
```

2. Verify certificate paths in config match actual paths:
```bash
ls -la /etc/letsencrypt/live/events.example.com/
```

## Alternative: Split-Domain Setup

If you prefer separate hostnames for API and web frontend, see the commented section at the bottom of `dansal.conf`.

Example:
- `https://api.example.com` → REST API only
- `https://events.example.com` → Web frontend only

## Using Makefile with Certbot

The `deploy-nginx` Makefile target is designed to work seamlessly with certbot:

### Complete Deployment Workflow

```bash
# 1. Install dansal and dansal-web
sudo make install
sudo make install-web

# 2. Get TLS certificate with certbot
sudo certbot certonly --nginx -d your-domain.com

# 3. Deploy nginx configuration (auto-replaces domain)
sudo make deploy-nginx

# 4. Verify everything works
sudo nginx -t
sudo systemctl reload nginx
sudo certbot renew --dry-run
```

### Domain Replacement

The `deploy-nginx` target automatically:
1. Reads `domain:` from `/etc/dansal/web.yaml`
2. Replaces `events.example.com` with your actual domain
3. Deploys to `/etc/nginx/sites-available/dansal`

Example `/etc/dansal/web.yaml`:
```yaml
domain: "your-domain.com"
```

### Certbot Renewal Hooks

To ensure nginx reloads after certificate renewal, create a renewal hook:

```bash
sudo mkdir -p /etc/letsencrypt/renewal-hooks/deploy/
sudo nano /etc/letsencrypt/renewal-hooks/deploy/dansal-reload.sh
```

Add this content:
```bash
#!/bin/bash
systemctl reload nginx
```

Make it executable:
```bash
sudo chmod +x /etc/letsencrypt/renewal-hooks/deploy/dansal-reload.sh
```

### Verifying Certbot Integration

Check that certbot recognizes your nginx configuration:

```bash
# List certbot certificates
sudo certbot certificates

# Check renewal configuration
sudo certbot show-renewal

# Test renewal process
sudo certbot renew --dry-run
```

## Upgrading from HTTP/2-only

If you're upgrading from a previous HTTP/2-only configuration:

1. Backup your current config:
```bash
sudo cp /etc/nginx/sites-available/dansal /etc/nginx/sites-available/dansal.backup
```

2. Replace with the new template and customize

3. Reload nginx:
```bash
sudo systemctl reload nginx
```

4. Monitor for any issues:
```bash
sudo tail -f /var/log/nginx/error.log
```

## Performance Tuning

For high-traffic sites, consider adding these to your nginx config:

```nginx
# In main context (outside server blocks)
worker_processes auto;
worker_rlimit_nofile 100000;

# In http context
types_hash_max_size 4096;
server_names_hash_bucket_size 128;

# For HTTP/3 UDP performance
quic_host_key /etc/nginx/quic_key;
quic_gso on;
```

Create QUIC host key:
```bash
sudo openssl rand -hex 32 | sudo tee /etc/nginx/quic_key
sudo chmod 600 /etc/nginx/quic_key
```
## Brotli (optional)

nginx.org's nginx ships without a brotli module, and a dynamic module only loads into the exact nginx version it was built against. `sudo make install-nginx-brotli` (`scripts/install-nginx-brotli`) builds `ngx_brotli` for the installed nginx and keeps it working across upgrades (#1342):

- `/usr/local/sbin/nginx-brotli-ensure` rebuilds the module when the nginx version no longer matches the stamp in `/usr/lib/nginx/modules/.ngx_brotli-built-for`. An apt `Post-Invoke` hook runs it after upgrades (restarting nginx only if it rebuilt); a systemd `ExecStartPre` drop-in runs its `check` mode so a restart can never fail on a stale module.
- Brotli is enabled through glob includes (`/etc/nginx/brotli/{load.d,http.d}/*.conf`). If a rebuild fails (e.g. no network), the generated files are removed and nginx serves gzip only; `nginx -t` gates every enable.
- Settings (level, min length, types) live in `nginx-brotli-ensure`'s `enable()`; the ngx_brotli commit is pinned via `NGX_BROTLI_REF`.
