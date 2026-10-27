# TODO

## This file describes what should be done to improve app

- Optional verification of webhook events against the Monobank statement API
  (rate limited to 1 request per 60s) to protect against a leaked secret
- Periodic statement backfill to recover events lost while the webhook was
  disabled by Monobank
- Transfer recognition for card-to-card transfers (Monobank reports
  counterIban only for FOP accounts)
- Add additional sources support
