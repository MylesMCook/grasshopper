# Grasshopper status

Current release: [2.15.0](https://github.com/MylesMCook/grasshopper/releases/tag/v2.15.0),
deployed on the macOS server November 30, on the marketplace and
usegrasshopper.com. Earlier release records are in Git history and
[GitHub releases](https://github.com/MylesMCook/grasshopper/releases).

## Active

2.16.0 is pending its pull request and deploy: the review grant that lets an
owner-approved review client, such as pub, use the owner's memory API with its
own paired token. No plugin update is needed. Its package, upgrade, rollback
and restore rehearsal passed on synthetic data; the live server has not been
upgraded.

In progress as 2.16.1: a burst guard, so one client's burst of requests cannot
stop the server answering the others.

Pending: move the server to a private Tailscale Service address. List the old
and new addresses in `--allowed-proxy-host`, move each client, then drop the
old address ([steps](docs/operations.md#move-to-a-new-private-address)).

Grasshopper becomes the owner's memory for everything they do with AI, used
from T3 Code on every machine. The model is in [GLOSSARY.md](GLOSSARY.md) and
[docs/adr](docs/adr). Remaining from that plan: a reviewed cleanup of the
existing store and a check on real machines.

Carried over, not rechecked: the one-time plugin updates for Claude Code and
Cursor on the Windows machines, and Cursor's plugin on the Mac (its active
version is unverified). Not done: release signing (needs a new dependency) and
a per-address pairing cap (ineffective behind the private proxy).

## Decisions

- Small UI and copy polish ships in one batch at most weekly (see AGENTS.md).
- The memory view uses kept memories versus agent suggestions instead of kinds
  and confirmation, keeps only the latest handoff per project, and labels
  memories by where they apply. Project archive and rename are deferred.
- Public files never name the owner's machines or employer devices.
- Paper Mono (SIL OFL 1.1) is the mono face on the site and memory view; Geist
  Mono stays as its fallback. Tokens follow the design system's names (`--fs-*`).
- Cursor users who also run Claude Code rely on Cursor importing the Claude Code
  plugin; the client answers imported hooks in both formats.

## Next

Deferred: project archive and rename.
