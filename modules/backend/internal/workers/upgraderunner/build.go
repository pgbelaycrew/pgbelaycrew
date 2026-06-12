// SPDX-License-Identifier: AGPL-3.0-or-later
// Package upgraderunner ships the in-process build context for the
// pg_upgrade runner image and the small helpers that turn it into a
// docker /build tar stream. The Dockerfile + script live next to this
// file and are baked into the console binary via go:embed so the
// validation harness needs no compose-time pre-build, and production
// deployments inherit a fresh build per run by default.
package upgraderunner

import (
	"archive/tar"
	"bytes"
	"embed"
	"fmt"
	"io"
	"time"
)

//go:embed Dockerfile upgrade-runner.sh
var assets embed.FS

// BuildContext returns a tar archive containing the Dockerfile and the
// upgrade-runner.sh script. The tar layout is intentionally flat (both
// files at the root) because /build expects `dockerfile=Dockerfile` to
// resolve relative to the context root.
//
// Caller passes the result as the request body to
// dockerapi.Client.BuildImage. The buffer is small (~8 KiB) so we
// materialise the whole archive in memory rather than streaming.
func BuildContext() (io.Reader, error) {
	df, err := assets.ReadFile("Dockerfile")
	if err != nil {
		return nil, fmt.Errorf("read embedded Dockerfile: %w", err)
	}
	sh, err := assets.ReadFile("upgrade-runner.sh")
	if err != nil {
		return nil, fmt.Errorf("read embedded upgrade-runner.sh: %w", err)
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	add := func(name string, body []byte, mode int64) error {
		hdr := &tar.Header{
			Name:    name,
			Mode:    mode,
			Size:    int64(len(body)),
			ModTime: now,
			// Force ustar so older Docker daemons handle the entries
			// without quirks; size is well under the format's 8GB cap.
			Format: tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		_, err := tw.Write(body)
		return err
	}
	if err := add("Dockerfile", df, 0o644); err != nil {
		return nil, err
	}
	if err := add("upgrade-runner.sh", sh, 0o755); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}
