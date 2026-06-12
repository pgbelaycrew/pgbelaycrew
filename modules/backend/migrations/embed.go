// SPDX-License-Identifier: AGPL-3.0-or-later
// Package migrations embeds the goose SQL migration files into the console
// binary so the console can bring its own state DB up to schema at startup,
// instead of relying on a separate one-shot `console-migrate` container.
package migrations

import "embed"

// FS holds every goose migration in this directory (0001_init.sql, …).
// Consumed by internal/migrate via goose.SetBaseFS.
//
//go:embed *.sql
var FS embed.FS
