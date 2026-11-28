# Monobank → Firefly III Sync

A lightweight service that receives Monobank transactions via webhooks and imports them into [Firefly III](https://www.firefly-iii.org/).

Transactions are synchronized through two mechanisms:

- **Webhook:** Monobank sends new transactions directly. They usually appear in Firefly III within seconds.
- **Statement polling:** Every hour, the service fetches statements for linked accounts and imports any missed transactions. On first run, it also imports historical data (90 days by default).

Both mechanisms use a persistent disk-based queue with automatic retries and duplicate protection.

```text
monobank ──webhook (HTTPS)──▶ reverse proxy / Cloudflare Tunnel ──▶ service :3000 ─┐
monobank ◀──statement polling────────────────────────────────────── service ──────┤
                                                                  /data/spool ◀───┘──▶ Firefly III API
```

The webhook is optional. Without a public HTTPS endpoint, the service relies on polling, meaning transactions may take up to one hour to appear.

## Requirements

- Firefly III with API access. It can remain accessible only within your local network.
- Docker and Docker Compose.
- For webhooks (optional): a public HTTPS endpoint reachable by Monobank. Cloudflare Tunnel is the recommended option.

## Installation

### 1. Create a Firefly III API token

1. Log in to Firefly III.
2. Go to **Options → Profile → OAuth**.
3. Under **Personal Access Tokens**, select **Create New Token**.
4. Give the token a name and create it.
5. Copy and securely store the token. It will not be displayed again.

### 2. Get a Monobank API token

1. Open <https://api.monobank.ua>.
2. Authenticate by scanning the QR code in the Monobank app.
3. Copy and securely store the generated token.

### 3. Link Monobank accounts to Firefly III

Retrieve your Monobank account IDs:

```sh
curl -s -H "X-Token: <MONOBANK_API_TOKEN>" https://api.monobank.ua/personal/client-info
```

The response contains each account's `id`, `currencyCode`, `iban`, and `maskedPan`.

For every account you want to synchronize, add the following line to the **notes** field of its corresponding Firefly III asset account:

```text
fbs.monobank:<MONOBANK_ACCOUNT_ID>
```

Important:

- The identifier must be on a separate line.
- Each Monobank account must be linked to exactly one Firefly III account. Ambiguous mappings are skipped.
- Account currencies must match.
- Add the account's **IBAN** in Firefly III to enable transfer detection.

Polling only processes linked accounts. New mappings are detected automatically without restarting the service. The first poll imports the account's historical transactions.

Unlinked or ambiguously linked events are retried like other failed deliveries. After all attempts are exhausted, they are moved to `/data/spool/failed/`. Adding the correct mapping within approximately 1.5 hours allows automatic delivery.

### 4. Configure and start the service

```sh
cp .env.example .env && chmod 600 .env
openssl rand -hex 32   # Generate WEBHOOK_SECRET
nano .env              # Configure the variables (no quotes)
docker compose build && docker compose up -d
docker compose logs -f
```

Check the logs for:

- `Firefly III connection verified`
- `Listening`
- `Monobank statement polling started`

On first startup, each linked account should show `Importing statement history`, followed by `Statement items queued`.

Monobank allows one statement request per minute, so importing 90 days of history takes approximately 3–4 minutes per account.

The service listens on `127.0.0.1:3000` and is accessible only from the host. Use a reverse proxy or tunnel to expose the webhook endpoint.

Health checks:

```sh
curl -s http://127.0.0.1:3000/healthz
curl -s -o /dev/null -w '%{http_code}\n' \
  http://127.0.0.1:3000/webhook/<WEBHOOK_SECRET>
```

Both should return HTTP 200.

### 5. Configure a public HTTPS endpoint

This step is required only for webhooks. Skip it if hourly synchronization is sufficient.

Monobank must be able to reach:

```text
https://<FBS_HOST>/webhook/<WEBHOOK_SECRET>
```

Only this service needs to be publicly accessible. Do not expose Firefly III to the internet.

#### Option A: Cloudflare Tunnel (recommended)

No public IP address or port forwarding is required. Your domain must be managed by Cloudflare.

1. Go to **Cloudflare Zero Trust → Networks → Tunnels → Create a tunnel → Cloudflared**. Name it, for example, `mono-sync`.
2. Select **Docker** and copy the token after `--token` in the installation command. It starts with `eyJ`. Do not confuse it with the Tunnel ID (UUID).
3. Open the tunnel and select **Routes → Add route → Published application**:
   - **Subdomain:** e.g. `mono-sync`
   - **Domain:** your domain
   - **Path:** leave empty
   - **Service:** `http://127.0.0.1:3000`
4. Run `cloudflared` alongside the service, for example in `../cloudflared/`.

Create `.env` and secure it:

```sh
chmod 600 .env
```

```env
TUNNEL_TOKEN=eyJ...
```

Create `docker-compose.yml`:

```yaml
services:
  cloudflared:
    container_name: cloudflared-mono-sync
    image: cloudflare/cloudflared:latest
    command: tunnel --no-autoupdate run
    env_file: .env
    network_mode: host
    restart: unless-stopped
    read_only: true
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
```

Start the tunnel:

```sh
docker compose up -d
docker logs cloudflared-mono-sync
```

The logs should show four `Registered tunnel connection` messages.

Verify external access:

```sh
curl -s -o /dev/null -w '%{http_code}\n' https://mono-sync.example.com/webhook/<WEBHOOK_SECRET>
curl -s -o /dev/null -w '%{http_code}\n' https://mono-sync.example.com/
```

The webhook endpoint should return 200, while the root URL should return 404.

#### Option B: Reverse proxy

Use Nginx, Caddy, or Traefik with a valid TLS certificate to proxy requests to `http://127.0.0.1:3000`. You can expose only the `/webhook/` path.

### 6. Register the Monobank webhook

Webhook registration is a one-time operation:

1. Set `FBS_HOST=https://<your-domain>` and `MONO_REGISTER_WEBHOOK=true` in `.env`.
2. Recreate the container:

```sh
docker compose up -d --force-recreate
```

3. Wait for `Monobank webhook registered` in the logs.
4. Set `MONO_REGISTER_WEBHOOK=false` and recreate the container again.

> **Warning:** Registering a webhook replaces the existing webhook configured for this Monobank token.

You can verify the current webhook URL using the `webHookUrl` field in the `/personal/client-info` response.

To test the complete flow, make a small card payment. The transaction should appear in Firefly III within seconds.

## How it works

### Statement polling

Every `MONO_POLL_INTERVAL` (one hour by default), the service fetches statements for linked accounts, covering the previous `MONO_POLL_LOOKBACK` period (72 hours by default).

On the first run, it imports `MONO_BACKFILL_DAYS` of history (90 days by default), in chunks of up to 31 days.

Polling progress and queued transaction IDs are stored in:

```text
/data/spool/statement-poller.json
```

After a restart, polling resumes from the saved state. To re-import history, stop the service and delete this file.

Transactions already received through webhooks are not duplicated because the service checks `external_id`.

### Webhook processing

Monobank verifies the endpoint with a GET request, which receives HTTP 200. Transaction events arrive through POST requests.

Monobank expects a response within 5 seconds and retries failed requests after 60 and 600 seconds. After three unsuccessful attempts, it disables the webhook.

To prevent data loss, the service writes incoming events to disk using `fsync` and immediately acknowledges them. A separate worker handles delivery to Firefly III.

### Retry mechanism

Failed deliveries are retried with exponential backoff, from 5 seconds up to 15 minutes.

The maximum number of attempts is controlled by `SPOOL_MAX_ATTEMPTS` (12 by default, approximately 1.5 hours).

Events with permanent errors or exhausted retries are moved to:

```text
/data/spool/failed/*.json
```

Each file contains the last error. To retry an event, move its file to `/data/spool/pending/` and restart the service.

### Queue protection

If the combined number of pending and failed events exceeds `SPOOL_MAX_EVENTS`, the webhook returns HTTP 503. Monobank can then retry the request.

### Duplicate protection

Each transaction receives an `external_id` in this format:

```text
<account_id>:<transaction_id>
```

Before creating a transaction, the service checks for an existing `external_id`. It also uses Firefly III's `error_if_duplicate_hash` protection.

A response such as `Duplicate of transaction #N` is treated as a successful delivery.

### Transaction mapping

| Monobank transaction | Firefly III transaction |
|---|---|
| Negative amount | Expense (withdrawal) |
| Positive amount | Income (deposit) |
| Zero amount | Ignored |
| Matching `counterIban` | Transfer |
| Foreign currency | Includes `foreign_amount` and `foreign_currency_code` |

For expenses, the payee is taken from the counterparty name or transaction description. If neither is available, the Firefly III cash account is used.

Transfers are detected when `counterIban` matches the IBAN of another linked asset account in the same currency. The outgoing transaction becomes a transfer, and the corresponding incoming transaction is skipped.

## Security

- Monobank's personal API does not sign webhooks. The long, secret webhook URL is the primary protection. Treat `WEBHOOK_SECRET` like a password.
- If the webhook secret is compromised, generate a new one and register the webhook again. The service never logs the secret.
- All paths except `/webhook/<WEBHOOK_SECRET>` and `/healthz` return 404.
- The main `.env` contains the Firefly III PAT and Monobank token. The Cloudflare Tunnel `.env` contains the tunnel token. Never commit these files; they are included in `.gitignore`.
- Set `.env` permissions to `600`.
- If a token is exposed, rotate it:
  - **Firefly III:** create a new PAT and revoke the old one.
  - **Monobank:** obtain a new API token.
  - **Cloudflare:** use **Refresh token** in the tunnel settings.
- The container runs as an unprivileged user with a read-only filesystem, no Linux capabilities, and `no-new-privileges`.

## Limitations

- Transfers between personal Monobank cards are not detected as transfers because Monobank provides `counterIban` only for FOP accounts. They appear as an expense and an income.
- Transactions with `hold: true` are imported using their authorized amount. Subsequent changes during final settlement are not tracked.
- Refunds are imported as separate income transactions.
- Firefly III's hash-based duplicate detection also considers deleted transactions.
- Historical imports are limited to 365 days (`MONO_BACKFILL_DAYS`).
- If the service or tunnel is unavailable for more than approximately 11 minutes, Monobank disables the webhook. Polling can recover missed transactions, but the webhook must be registered again to restore real-time delivery.
- Polling may miss transactions that appear in the statement later than `MONO_POLL_LOOKBACK` after their transaction date.

You can check whether the webhook is active using the `webHookUrl` field in `/personal/client-info`.

## Maintenance

```sh
docker compose logs -f firefly-iii-bank-sync
docker compose ps
docker compose build && docker compose up -d
docker compose exec firefly-iii-bank-sync ls /data/spool/failed
```

The spool is stored in the `fbs-spool` volume, so queued events survive container restarts and image rebuilds.

## Environment variables

| Variable | Description | Default |
|---|---|---|
| `FFI_URL` | Firefly III base URL (`http[s]://host[:port]`), without `/api/v1` | Required |
| `FFI_TOKEN` | Firefly III Personal Access Token | Required |
| `WEBHOOK_SECRET` | Secret webhook URL segment, at least 32 characters (`[A-Za-z0-9_-]`) | Required |
| `MONO_REGISTER_WEBHOOK` | Register webhook on startup | `false` |
| `FBS_HOST` | Public HTTPS service URL (for webhook registration) | — |
| `MONOBANK_API_TOKEN` | Monobank API token | — |
| `MONO_POLL_INTERVAL` | Statement polling interval; minimum `5m`. Set to `0` to disable | `1h` |
| `MONO_BACKFILL_DAYS` | Historical import period on first poll (0–365 days) | `90` |
| `MONO_POLL_LOOKBACK` | Lookback period from the previous poll (`1h`–`744h`) | `72h` |
| `LOG_LEVEL` | `trace`, `debug`, `info`, `warn`, `error` | `info` |
| `LISTEN_ADDRESS` | Listening address. Docker health check expects `:3000` | `:3000` |
| `SPOOL_DIR` | Spool directory | `/data/spool` |
| `SPOOL_MAX_ATTEMPTS` | Maximum delivery attempts per event | `12` |
| `SPOOL_MAX_EVENTS` | Maximum combined number of pending and failed events before returning HTTP 503 | `10000` |

Optional Docker Compose variables (read from the environment or `.env`):

| Variable | Description | Default |
|---|---|---|
| `FBS_IMAGE` | Docker image name | `monobank-firefly-sync:test` |
| `FBS_BIND_ADDRESS` | Host IP address to bind the port to | `127.0.0.1` |
| `FBS_PORT` | Host port | `3000` |

## Development

```sh
make test     # go test
make vet      # go vet
make fmt      # gofmt
make docker   # build Docker image
```

Docker image builds also run `go vet` and the test suite.
