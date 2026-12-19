# Updating Mesh workers

The release model uses a platform-specific installer for each worker. The
cluster does not send executables or remote shell commands to peers.

| Platform | Available today | Planned update path |
| --- | --- | --- |
| Apple silicon | Mesh.app source, optional login item, Sparkle integration | Signed releases through the shared Homebrew tap, with in-app checks and an installation prompt |
| Windows x64 | Portable ZIP with SHA-256 checksum | Versioned signed installer with a stable application path and a WinGet manifest |
| Linux | Source installer and container builds | Signed packages for APT and RPM repositories, or pinned image updates for container deployments |

## Windows and Linux today

Stop the old worker before replacing its binaries. Preserve the data directory,
including enrollment, peer identity and model files. On Windows verify the ZIP
using Get-FileHash and compare it with the release checksum before extracting
to a fresh directory. Keep the previous version until the new one passes the
checks below. Update any startup task that references a versioned path.
On Linux keep application files separate from the user's XDG data directory.
For containers preserve the data volume and previous image digest.

## Proposed rollout

Keep one update owner per installation. Windows can use WinGet with a signed
installer and a per-user Task Scheduler job for login. Linux can use APT or
DNF with a systemd user service for login. A future system-wide service would
need its own scoped identity and explicit data migration. Schedule package
checks separately from worker restarts.

Before each upgrade verify that peers can cover every required stage during
the restart. If a worker is the only peer for one stage, arrange downtime or
start a replacement first. Stop new requests and wait for active sessions
to complete. Back up state before any format migration. Upgrade one worker,
rejoin with its saved identity, check stage readiness from another machine,
and run a known-answer inference test before moving on. If the worker fails,
stop the rollout and restore the prior compatible package and state.
Cluster-wide scheduling, automated draining and rollback are future work.
