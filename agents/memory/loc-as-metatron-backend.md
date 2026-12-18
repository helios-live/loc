---
name: loc-as-metatron-backend
description: Decided 2026-12-08 — loc deploys as a metatron backend with Gitea access; no Matrix anywhere
metadata:
  type: project
---

loc will run as a dedicated metatron instance with `backend: loc` (loc is the
brain instead of the Claude CLI), with git + Gitea capabilities so it can make
changes to our projects and open PRs.

Matrix is being migrated away from: don't mention or design for it.

**Why:** Alex chose "loc as backend" over "loc as a tool" (2026-12-08).
**How to apply:** design the integration as a metatron backend; use non-Matrix gateways.

Built 2026-12-09: loc's serve mode impersonates the claude CLI, so metatron
needs NO code change — the instance's `claude.binary` points at loc. Metatron's
repo had someone's uncommitted work then; that's one more reason not to touch it.
