# Scenario 12 — Second-person approval, cluster delete

**Epics**: BE-02, BE-03 · **Automation**: manual

## Goal
A destructive admin operation (deleting a cluster) requires exactly one
approval, and the requester can never approve their own request — so a
granted approval always represents two distinct humans (the requester who
opened it and the one other admin who approved it). This is the same uniform
path every gated operation follows.

## Pre-conditions
- Scenarios 01–02 pass.
- Two admin users: `admin@pgbelaycrew.local` and a second admin you create
  via the UI (Team → Invite).

## Steps
1. As `admin@pgbelaycrew.local`: Cluster A → Settings → `Request deletion`.
2. Try to approve the request from the same session — the UI refuses
   (self-approval blocked).
3. Open an incognito window, log in as the second admin.
4. Approve the deletion. The cluster transitions to `deleting`, then
   `deleted`. Audit log captures the request and the approval.

## Expected
- The `approval_requests` row for `resource_type = 'cluster.delete'` has
  `required_count = 1`, `status = 'granted'`, and `requested_by` =
  `admin@pgbelaycrew.local`'s user ID.
- The `approvals` table holds exactly one `approve` row for that request,
  and its `approver_id` differs from the request's `requested_by`.
- `cluster.deleted` audit row links to the approval ID.

## On failure
- `docker logs pgbc-console | grep approval`.
- If the second admin's invite never arrives via mail, check MailHog at
  <http://localhost:8025>.
