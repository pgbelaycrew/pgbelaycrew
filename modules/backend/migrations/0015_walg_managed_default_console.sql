-- SPDX-License-Identifier: AGPL-3.0-or-later
-- +goose Up
-- +goose StatementBegin

-- Make console-managed walg.json the default for newly created clusters.
-- The renderer + dispatcher + agent overwrite path are all in place from
-- 0014; the only reason `operator` was the initial default was to keep
-- existing deployments quiet during rollout. New installs should land in
-- the modern mode immediately.
--
-- Existing rows are NOT touched: an operator who explicitly relies on
-- their on-disk walg.json (sed scripts, ansible-managed file, ...) keeps
-- working unchanged. They can flip to `console` per-cluster via the UI
-- when they're ready.

ALTER TABLE clusters
    ALTER COLUMN walg_managed_by SET DEFAULT 'console';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE clusters
    ALTER COLUMN walg_managed_by SET DEFAULT 'operator';

-- +goose StatementEnd
