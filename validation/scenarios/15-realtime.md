# Scenario 15 — SSE + webhooks + SMTP

**Epics**: BE-11 · **Automation**: smoke

## Goal
The console emits real-time events via SSE; outbound webhooks land in the
sink with a valid HMAC; SMTP notifications land in MailHog.

## Pre-conditions
- Scenarios 01–04 pass.
- Webhook sink and MailHog containers are up.

## Steps
```bash
# 1. Attach to the SSE stream while triggering a backup.
( curl -N -sf -b ./cookie http://localhost/api/v1/events?topics=backups & )
# in the UI: Cluster A → Backups → Run now
```

In the UI:
2. Settings → Notifications → New webhook → URL `http://webhook-sink:8080/`
   (in-network) → secret `validation-secret`.
3. Click `Send test`. Open <http://localhost:8081> and confirm a request
   arrived with header `X-PgBC-Signature: sha256=…`.
4. Settings → Notifications → SMTP → host `mailhog` port `1025`,
   sender `noreply@pgbelaycrew.local`. Click `Send test`. Open
   <http://localhost:8025> — message should be visible.

## Expected
- SSE stream emits `event: backup.progress` every few seconds during the
  run, then `event: backup.completed`.
- Webhook payload validates against the documented HMAC scheme.
- MailHog has a templated HTML + text email visible in the inbox.

## On failure
- If the SSE stream disconnects every 30 s without events, your reverse
  proxy or browser is buffering — bypass the UI and curl directly.
- `docker logs pgbc-console | grep webhook_delivery` — failed deliveries
  go through retry with backoff (BE-11-06).
