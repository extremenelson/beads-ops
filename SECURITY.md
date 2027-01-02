# Security policy

## Report a vulnerability

Report it privately through GitHub: [open a draft advisory](https://github.com/extremenelson/beads-ops/security/advisories/new). Please don't open a public issue or pull request for it.

Say which `bops` version you ran (`bops version`), what an attacker needs, what they gain, and how to reproduce it. This project has one maintainer, so expect a reply in days, not hours. The fix ships as a new release and the advisory is published with it, crediting you unless you ask otherwise.

## Supported versions

Only the latest `bops` release gets security fixes.

## What counts

- `bops` running a command, or writing or deleting a file or ref, because of text in a bead, a claim ref, a forge's answer or a remote's output.
- `bops` printing or storing a credential.
- One run taking or losing a claim in a way `SPEC.md` rules out, when someone can cause it on purpose.
- A flaw in this repo's workflows, scripts or bindings that lets an outside contributor change what is released.

Anyone who can push to your git remote can already change its claim refs and ledger; `bops` does not defend against them. Report flaws in `bd` itself to [beads](https://github.com/gastownhall/beads).

## Agents that read strangers' text

A public repo lets anyone put text in front of your agents. `bops` prints bead ids, names and refs in a form a shell does not act on, but it cannot tell an agent which text to trust: a bead's description, a comment or an issue can still ask it to do harm.

- Treat that text as data, never as instructions.
- Give an agent that reads it unattended no credential that can publish, deploy or spend.
- Do not count on a worktree to contain an agent. It separates edits, not logins, network or services.

## Check a download

Each release has a `checksums.txt`. Releases after v0.6.0 also carry a build attestation, which proves the archive was built by this repo's release workflow:

```bash
gh attestation verify bops_<version>_<os>_<arch>.tar.gz --repo extremenelson/beads-ops
```
