# Scenario 14 — Compliance bundle (SOC2 + ISO27001)

**Epics**: BE-10 · **Automation**: smoke

## Goal
SOC2 + ISO27001 controls evaluate against current state, gaps and waivers
are tracked, a signed bundle is generated, and a one-shot share token lets
an external party fetch it within a 24h TTL.

## Pre-conditions
- A cluster, agent, backup policy, attestation, and audit log all exist
  (scenarios 02 + 04 + 07 + 13).

## Steps (UI)
1. Compliance → Frameworks → `SOC2`. Click `Re-evaluate`.
2. Open `ISO27001` → `Re-evaluate`.
3. Pick any non-passing control → `Add waiver`. Justification, expiry, save.
4. Generate bundle → wait for the ZIP to be ready.
5. `Share` → copy the one-shot token URL.
6. From a *different* terminal session, fetch the URL once → succeeds. Fetch
   again → `410 Gone` (one-shot consumed).

## Expected
- Each framework shows a fraction `passed/total`.
- The bundle ZIP contains: `manifest.json` (cosign-signed), `controls.csv`,
  `evaluations.csv`, `attestations/*.json`, `audit-log.csv`, `waivers.csv`.
- TTL: token row in `share_tokens` has `expires_at = now() + 24h`.

## On failure
- `docker logs pgbc-console | grep compliance` — the worker logs every
  evaluator's verdict.
