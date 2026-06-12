# Seeds

The actual `00-observer-role.sql` and `01-workload.sql` live in
[`../docker/seeds/`](../docker/seeds) so the managed-pg image bakes them in
via the `postgres` `docker-entrypoint-initdb.d` convention.

This directory exists for future seeds that should be applied **after** the
stack is up (e.g. extra workload churn, demo customers, audit-log fixtures).
Use `psql` from `scripts/smoke.sh` once those are written.
