// SPDX-License-Identifier: AGPL-3.0-or-later
// Package agentconfig implements the console-driven management of the
// agent's own agent.toml: the console pushes the full file content over the
// control plane ("agent-config-apply"); the agent validates it, installs it
// atomically with a rolling .bak, and hot-reloads — the same code path a
// SIGHUP takes. A validation or reload failure rolls the previous file back
// and acks as failed, so a bad push can never strand the agent on a config
// it can't load.
package agentconfig

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/pgbelaycrew/agent/internal/config"
	"github.com/pgbelaycrew/agent/internal/controlplane"
	"github.com/pgbelaycrew/agent/internal/runtime"
)

// maxTomlBytes bounds a pushed agent.toml. The real file is ~4KB; anything
// near the cap is either a mistake or an attempt to fill the disk.
const maxTomlBytes = 256 * 1024

// Manager owns the agent-config-apply handler.
type Manager struct{ deps *runtime.Deps }

func New(d *runtime.Deps) *Manager { return &Manager{deps: d} }

// HandleApply is the registered handler for `agent-config-apply`.
func (m *Manager) HandleApply(ctx context.Context, cmd controlplane.Command) error {
	var body struct {
		Toml []byte `json:"toml"`
	}
	if err := json.Unmarshal(cmd.Payload, &body); err != nil {
		return fmt.Errorf("decode agent-config-apply: %w", err)
	}
	if len(body.Toml) == 0 {
		return errors.New("agent-config-apply: empty toml")
	}
	if len(body.Toml) > maxTomlBytes {
		return fmt.Errorf("agent-config-apply: toml exceeds %d bytes", maxTomlBytes)
	}
	path := m.deps.Config.Path()
	if path == "" {
		return errors.New("agent-config-apply: agent runs without a config file (defaults/env only); set PGBC_CONFIG_PATH")
	}

	// 1. Validate the proposed content BEFORE touching the live file: load
	// it through the exact same merge pipeline (TOML + env + sidecar) the
	// real Reload uses, then run the startup invariants.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent.toml.proposed-*")
	if err != nil {
		return fmt.Errorf("agent-config-apply: temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) //nolint:errcheck
	if _, err := tmp.Write(body.Toml); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("agent-config-apply: write temp: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	trial, err := config.NewManager(tmpName)
	if err != nil {
		return fmt.Errorf("agent-config-apply: proposed config does not parse: %w", err)
	}
	if err := trial.Get().Validate(); err != nil {
		return fmt.Errorf("agent-config-apply: proposed config invalid: %w", err)
	}

	// 2. Keep a rolling backup of the current file for rollback (and for
	// the operator: `agent.toml.bak` next to the live file).
	bak := path + ".bak"
	hadPrevious := false
	if prev, rerr := os.ReadFile(path); rerr == nil { // #nosec G304 -- agent's own config path
		hadPrevious = true
		if werr := os.WriteFile(bak, prev, 0o640); werr != nil { //nolint:gosec // bak derives from the agent's own config path; 0640 mirrors packaging postinst.sh (agent user owns, service group reads)
			return fmt.Errorf("agent-config-apply: backup current config: %w", werr)
		}
	}

	// 3. Install atomically: chmod the temp to the final mode then rename
	// over the live file (same filesystem — CreateTemp used the same dir).
	if err := os.Chmod(tmpName, 0o640); err != nil { // #nosec G302 -- 0640 mirrors packaging postinst.sh (agent user owns, service group reads)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("agent-config-apply: install: %w", err)
	}

	// 4. Hot-reload. Validation above makes failure here unlikely, but if
	// the merged result still refuses to load, restore the backup so the
	// process (and its next restart) stays on the last good config.
	if err := m.deps.Config.Reload(); err != nil {
		if hadPrevious {
			if prev, rerr := os.ReadFile(bak); rerr == nil { // #nosec G304
				_ = os.WriteFile(path, prev, 0o640) //nolint:gosec // restoring the live config at its packaged 0640 mode
				_ = m.deps.Config.Reload()
			}
		}
		return fmt.Errorf("agent-config-apply: reload failed, previous config restored: %w", err)
	}
	m.deps.Logger.Info("agent.toml updated from console", "path", path, "bytes", len(body.Toml))
	return nil
}
