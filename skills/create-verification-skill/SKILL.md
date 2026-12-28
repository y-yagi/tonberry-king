---
name: create-verification-skill
description: Generate a project-local skill (.claude/skills/verify-<app>) that starts the real app, drives it the way a user does and captures evidence. Use when asked to create a verification skill, or when a repository has no documented way to prove how its UI, CLI or service behaves.
argument-hint: "[app or surface to verify (optional)]"
---

<!-- Adapted from create-verification-skill in pstack (https://github.com/cursor/plugins/tree/main/pstack), Copyright (c) 2026 Lauren Tan, MIT License; see LICENSE next to this file or in that repository. -->

# Create a verification skill

The result is a skill in the repository that tells an agent how to start the real app, use a feature as a user would, and prove what happened. Its reader is an agent in the middle of another task that has never seen the app, so everything in it must be exact and must have been run.

If `.claude/skills/verify-*/` already covers this app, correct and extend that skill instead of adding a second one.

## 1. Find out from the repository

Ask the user only what you cannot observe. If nobody is there to answer, decide, and say so in your report.

- **Surface**: what does a user touch: web UI, CLI or TUI, desktop app, API, library? Pick the main one and note the others.
- **Run**: the documented way to start it, with ports, environment variables, seed data and logins.
- **Drive**: how an agent can operate it. Prefer what the repository already has (Playwright or Cypress, expect scripts, HTTP endpoints). Otherwise use a browser tool for web, tmux or a PTY for CLI and TUI, curl for services. Rely only on tools that are installed or that the repository installs.
- **Observe**: screenshots, terminal output, response bodies, logs, exit codes, stored data.
- **Isolate**: can several instances run at once, with their own port, data directory and profile? Agents often work in parallel worktrees next to an instance the user is running. If it cannot be isolated, the skill must say so and tell the reader to stop instead of touching an instance they did not start.

If the app does not build or start, find out why first. Fix it if that is within your task; otherwise report it and stop. Do not write a skill against a broken base.

## 2. Write the skill

Create `.claude/skills/verify-<app>/SKILL.md`. The frontmatter has `name: verify-<app>` and a `description` that names the app, its surface and when to use the skill. Do not set `disable-model-invocation`: agents have to find it by themselves. Check with `git check-ignore -v` that the files are not ignored; if they are, report it rather than changing the ignore rules.

Use paths relative to the repository root, never the path of your own checkout. Leave no placeholders. Sections:

- **Launch**: the exact commands from a fresh checkout and an empty data directory to a usable app, including dependencies, migrations and seed data, and the sign that it is usable, not merely that a process answers. Choose a free port and a temporary data directory for each run. For a short-lived CLI, build once and start each drive in its own directory or session. If starting or building needs a lot of memory or time, say how much.
- **Doctor**: one read-only check that this instance is worth driving: it runs, it is the build of this checkout, the port and data directory are ours, the login works. Run it before the first drive and after any surprise.
- **Drive**: the commands and selectors that work in this repository. Prefer stable handles (roles and labels, data attributes, routes, prompt texts) to coordinates and tab order. Wait for a visible state, not for a fixed time.
- **Evidence**: what to capture and where. Use the path a real user takes, not internal setters or test-only endpoints. Capture the action and the state after it, and check side effects (files, rows, messages) through a second view. Mock only external systems. If you rely on a dry-run or test mode, observe what it really skips. Keep evidence outside the checkout, so that it is not committed by accident.
- **Cleanup**: stop what this run started, by its process ID or session name and never by program name, and remove its temporary data. The evidence stays.
- **Helpers**: scripts the skill ships, if any, executable and with their invocation shown. Add one only if it saves the reader real work.

Never write secrets, tokens or personal data into the skill.

## 3. Start the feature map

Create `.claude/skills/verify-<app>/features/README.md` and one file for each of the three to five most important user-facing features, taken from routes, commands, menus or documentation. The README states the preconditions all recipes share and lists the features with one line each. SKILL.md links to it.

A feature file has a title, one paragraph on what the user gets, and these sections:

```markdown
# Search notes

Search finds notes by title or body and tells "no match" apart from an error.

## Sub-features
- `search-match` returns matching notes and changes nothing.
- `search-empty` shows that there are no matches.

## How to get to it
- `Search` in the toolbar
- `notes search <query>` in a terminal

## Driving it
Preconditions: the seeded note `Quarterly plan` exists.

- **Match.** Run `notes search quarterly --format json`. Exit code 0, one object titled `Quarterly plan`.
- **No match.** Run `notes search volcano --format json`. Exit code 0, output `[]`.
- **Proof.** Save both commands with their output and exit codes to `$EVIDENCE/search.txt`.

## Gotchas
- Archived notes are left out unless `--archived` is given.
```

Each step pairs one action with an exact command and a result that can be observed. List every way a user gets to the feature: proof through one of them does not cover the others. Describe what users see, not how the code works. If a recipe fails, because of a defect or a missing precondition, record that and report it; never weaken the recipe until it passes.

## 4. Prove it

Follow your own instructions literally, from a fresh state: launch, doctor, drive at least one feature, capture evidence, clean up. Then check that the evidence is still there and that no process, port or temporary data is left. Fix what fails and start again, cleaning up after every attempt. Mark every recipe you did not run as not yet verified, in its own file.

Report where the skill is, which recipes you ran with what result, where the evidence is, and what is unverified or could not be isolated. The map gets out of date when the app changes: whoever changes what users see should update its feature file in the same change.
