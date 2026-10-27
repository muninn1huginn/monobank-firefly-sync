# Firefly-III Bank Sync

This small piece of code is intended to sync monobank (particular ukrainian bank)
by getting transactions via monobank API and putting them to firefly.

As the AI categorizer is present there seems to be it fork to categorize transaction
from this app

## Installation

### 1. Get a Firefly Personal Access Token

1. Log in to your Firefly III instance.
2. Navigate to "Options" > "Profile" > "OAuth."
3. Look for the section labeled "Personal Access Tokens."
4. To generate a new Personal Access Token, click on the "Create New Token" option.
5. Assign a meaningful name to the token for easy identification, and then click
"Create."
6. Keep in mind that the Personal Access Token will be quite lengthy.

![Step 1](docs/img/ffi-pat1.png)
![Step 2](docs/img/ffi-pat2.png)
![Step 3](docs/img/ffi-pat3.png)

### 2. Get monobank token

1. Navigate to the official [monobank api website](https://apimonobank.ua)
2. Authorize with qr code scanner within an app or by pressing the qr (from phone)
3. Get the API token generated for you and store it in a safe place

### 3. Map Monobank accounts to Firefly III

Add a line to the **notes** of the Firefly III *asset* account:

```
fbs.monobank:<MONOBANK_ACCOUNT_ID>
```

The line must stand on its own. One mapping per Firefly account; a Monobank
account mapped by several Firefly accounts is reported as ambiguous and its
events are not delivered. Account ids come from `GET /personal/client-info`.
The Firefly account currency must match the Monobank account currency.
Set the Firefly account IBAN to enable transfer recognition (see below).

### 4. Deploy app

1. `cp .env.example .env && chmod 600 .env`, fill in the values
   (no quotes around values)
2. `docker compose build && docker compose up -d`
3. Expose `http://127.0.0.1:3000/webhook/<WEBHOOK_SECRET>` via an HTTPS reverse
   proxy at `FBS_HOST`
4. Register the webhook once: set `MONO_REGISTER_WEBHOOK=true`, restart, check
   the log for `Monobank webhook registered`, set it back to `false`.
   Registration replaces any webhook already set for the token.

## How it works

- Monobank validates the URL with a GET (answered 200) and POSTs events. It
  waits 5 s, retries after 60 s and 600 s, and disables the webhook after the
  third failure. Events are therefore fsync'ed to a spool (`/data/spool`) and
  acknowledged at once; a single worker delivers them to Firefly III.
- Failed deliveries are retried with exponential backoff (5 s … 15 min,
  `SPOOL_MAX_ATTEMPTS`, default 12 ≈ 1.5 h). Permanent failures and exhausted
  events go to `/data/spool/failed/*.json` with the last error. To retry them,
  move the files to `/data/spool/pending/` and restart.
- Idempotency: `external_id` is `<account id>:<transaction id>`. Before creating,
  the service searches `external_id_is:"…"`; the create request also sets
  `error_if_duplicate_hash`, and a `Duplicate of transaction #N` reply is
  treated as success. This covers redeliveries and lost responses.
- Semantics: negative amount → withdrawal (destination = counter name or
  merchant description, else Firefly cash account); positive → deposit.
  If `counterIban` equals the IBAN of another mapped asset account in the same
  currency, the outgoing leg becomes a transfer and the incoming leg is skipped.
  Zero amounts are skipped. Foreign currency operations set
  `foreign_amount`/`foreign_currency_code`.

## Security notes

- Monobank does not sign personal webhooks; the long secret path is the only
  authentication. Treat `WEBHOOK_SECRET` like a password and rotate it if it
  leaks (re-register the webhook afterwards). The secret is never logged.
- Do not commit `.env`; it holds the Firefly PAT and Monobank token.

## Limitations

- Card-to-card transfers between own accounts are not recognised as transfers
  (Monobank only reports `counterIban` for FOP accounts); they appear as a
  withdrawal and a deposit.
- Holds (`hold: true`) are booked with the authorised amount; later settlement
  changes are not tracked. Reversals arrive as separate deposits.
- Firefly III duplicate-hash detection also matches deleted transactions.
- If the webhook is disabled by Monobank or the service is down for > 11 min,
  events are lost upstream; there is no statement backfill yet.

## Variables reference

- FFI_URL - Firefly III base URL, `http[s]://host[:port]`
- FFI_TOKEN - Firefly III Personal Access Token from step 1
- WEBHOOK_SECRET - secret webhook path segment, >= 32 chars `[A-Za-z0-9_-]`
- MONO_REGISTER_WEBHOOK - register the webhook at startup (default `false`)
- FBS_HOST - public https URL of this service (needed for registration)
- MONOBANK_API_TOKEN - Monobank token from step 2 (needed for registration)
- LOG_LEVEL - trace, debug, info (default), warn, error
- LISTEN_ADDRESS - default `:3000`; the Docker health check assumes it
- SPOOL_DIR - default `/data/spool`
- SPOOL_MAX_ATTEMPTS - default 12
- SPOOL_MAX_EVENTS - pending + failed cap, default 10000; beyond it the
  webhook answers 503 so Monobank retries
