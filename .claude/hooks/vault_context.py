#!/usr/bin/env python3
"""Keep the Strata vault as Claude's memory. Claude Code hook, one script, three events:

  start   (SessionStart)      print the Now block + last Session Log entry -> added to Claude's context
  prompt  (UserPromptSubmit)  if work changed since the vault was last updated, print a /wrap-up reminder
  end     (SessionEnd)        if the session ends with unrecorded work, prepend an auto entry to the Session Log

Vault = $STRATA_VAULT, else the project dir (vault mode). Standard library only; never blocks Claude.
"""
import json, os, subprocess, sys, tempfile, time
from datetime import datetime

SKIP_DIRS = {".git", "node_modules", ".venv", "venv", "__pycache__", ".next", "dist", "build", ".turbo",
             ".obsidian", ".trash", ".claude", "_archive", ".pytest_cache", ".mypy_cache", ".ruff_cache",
             "coverage", ".cache"}
RECORD_FILES = {"Session Log.md", "Home.md"}  # updating these is "recording", not "work"
# Generated one-way exports of vault notes (`make export-docs`): evidence an export ran, never of
# unrecorded work, and check-docs guards them against hand edits. Belt and braces since the check
# went to git (see unrecorded); only these two directories, never all of docs/.
GENERATED_DIRS = ("docs/specs/", "docs/adr/")
# How many recent commits to read. Only commits newer than the Session Log matter, and they sit at
# the top of the date-ordered log; 200 is far more than one session makes.
RECENT_COMMITS = 200
LOG_MARK = "%% entries below, newest first — hooks insert here %%"
AI_MARK = "%% ai-log entries below, newest first — hooks insert here %%"


def read_input():
    try:
        return json.load(sys.stdin)
    except Exception:
        return {}


def paths(data):
    project = os.environ.get("CLAUDE_PROJECT_DIR") or data.get("cwd") or os.getcwd()
    vault = os.environ.get("STRATA_VAULT") or project
    sid = data.get("session_id") or "unknown"
    marker = os.path.join(tempfile.gettempdir(), "strata-claude", f"{sid}.start")
    return project, vault, marker


def section(text, heading, stop_prefix="## "):
    lines, out, on = text.splitlines(), [], False
    for ln in lines:
        if ln.strip() == heading:
            on = True
            continue
        if on and ln.startswith(stop_prefix):
            break
        if on:
            out.append(ln)
    return "\n".join(out).strip()


def log_body(log_text):
    if LOG_MARK in log_text:
        return log_text.split(LOG_MARK, 1)[1]
    if log_text.startswith("---\n"):  # skip frontmatter
        log_text = log_text.split("\n---\n", 1)[-1]
    return log_text.split("\n---\n", 1)[-1]


def last_log_entry(log_text):
    body = log_body(log_text)
    out, on = [], False
    for ln in body.splitlines():
        if ln.startswith("### "):
            if on:
                break
            on = True
        if on:
            out.append(ln)
    return "\n".join(out).strip()


def changed_since(root, since):
    """Work files modified after `since` (excluding record files and generated exports).

    Returns [(mtime, relpath)] newest first."""
    hits = []
    for d, dirs, files in os.walk(root):
        dirs[:] = [x for x in dirs if x not in SKIP_DIRS]
        for f in files:
            if f in RECORD_FILES or f == ".DS_Store":
                continue
            p = os.path.join(d, f)
            rel = os.path.relpath(p, root)
            if rel.replace(os.sep, "/").startswith(GENERATED_DIRS):
                continue
            try:
                m = os.path.getmtime(p)
            except OSError:
                continue
            if m > since:
                hits.append((m, rel))
    return sorted(hits, reverse=True)


def read_text(p):
    with open(p, encoding="utf-8") as fh:
        return fh.read()


def mtime(p):
    try:
        return os.path.getmtime(p)
    except OSError:
        return 0.0


def unrecorded(project, vault, marker):
    """Work done since the vault was last updated: [(time, relpath)], newest first.

    "Since" is the later of the session's start and the Session Log's last update. In a git repo
    the answer comes from git, not from modification times: an mtime is a filesystem artefact
    that `git switch` refreshes on unchanged files and that every export trips, so it flagged
    work that wasn't there. Two checks instead (Ivan, 2026-12-31):
      - uncommitted changes (`git status`), which is exact and catches work in progress;
      - files in a local commit whose committer time is later than "since": work committed
        without a wrap-up. /wrap-up amends its Session Log entry with its commit hashes after
        committing, so the log is touched last and its own commits are never newer than it.
    Outside a git repo (vault mode) it falls back to the mtime walk.
    """
    start = mtime(marker)
    if not start:
        return []
    log_m = mtime(os.path.join(vault, "Workflow", "Session Log.md"))
    since = max(start, log_m)
    hits = git_changed_since(project, since)
    if hits is None:
        return changed_since(project, since)
    return hits


def is_work(rel):
    """The same filters as the mtime walk, for a repo-relative path from git."""
    parts = rel.split("/")
    return not (set(parts[:-1]) & SKIP_DIRS or parts[-1] in RECORD_FILES or parts[-1] == ".DS_Store"
                or rel.startswith(GENERATED_DIRS))


def git(project, *args):
    """stdout of a git command in `project`, or None if git can't answer (not a repo, no git)."""
    try:
        r = subprocess.run(["git", "-C", project, *args], capture_output=True, text=True, timeout=10)
    except (OSError, subprocess.SubprocessError):
        return None
    return r.stdout if r.returncode == 0 else None


def git_changed_since(project, since):
    """Uncommitted changes plus files in local commits newer than `since`; None if not a git repo."""
    status = git(project, "status", "--porcelain=v1", "-z", "--untracked-files=all")
    if status is None:
        return None
    hits = {}
    # -z entries are "XY path"; a rename or copy is followed by its old path as its own entry.
    entries = status.split("\0")
    i = 0
    while i < len(entries):
        e = entries[i]
        i += 1
        if len(e) < 4:
            continue
        if e[0] in "RC":
            i += 1  # skip the old path
        rel = e[3:]
        if is_work(rel):
            hits[rel] = mtime(os.path.join(project, rel)) or time.time()
    # Recent commits on local branches, each "\x01<committer time ISO 8601>" then its files. The
    # time is compared here, explicitly, rather than filtered by `git log --since`, so it is plain
    # how the check decides. Merge commits list no files (no diff by default): a merged PR is the
    # merge, not new work. Local branches, not --all: commits fetched from origin aren't this
    # session's.
    log = git(project, "log", "--branches", f"--max-count={RECENT_COMMITS}", "--name-only",
              "--format=%x01%cI")
    for block in (log or "").split("\x01")[1:]:
        lines = block.strip("\n").split("\n")
        # The hooks run on macOS's system Python (3.9), whose fromisoformat rejects git's "Z"
        # for UTC. A time that still can't be read counts as new: a guard that can't decide
        # flags the commit rather than skipping it.
        try:
            at = datetime.fromisoformat(lines[0].replace("Z", "+00:00")).timestamp()
        except ValueError:
            at = float("inf")
        if at <= since:
            continue
        for rel in lines[1:]:
            if rel and is_work(rel):
                hits[rel] = max(hits.get(rel, 0), min(at, time.time()))
    return sorted(((t, rel) for rel, t in hits.items()), reverse=True)


def cmd_start(data):
    project, vault, marker = paths(data)
    os.makedirs(os.path.dirname(marker), exist_ok=True)
    if not os.path.exists(marker) or data.get("source") in ("startup", "clear"):
        with open(marker, "w") as fh:
            fh.write(str(time.time()))
    home = os.path.join(vault, "Home.md")
    log = os.path.join(vault, "Workflow", "Session Log.md")
    try:
        now = section(read_text(home), "## Now")
    except OSError:
        print(f"[strata] Vault not found at {vault}. Set STRATA_VAULT in .claude/settings.local.json.")
        return
    try:
        last = last_log_entry(read_text(log))
    except OSError:
        last = "(no Session Log yet)"
    print("## Strata vault context (auto-loaded at session start)\n")
    print(f"Vault: {vault}\n")
    print("### Now (from Home.md)\n" + now + "\n")
    print("### Last Session Log entry\n" + last + "\n")
    print("Rules: follow Workflow/Step Loop.md. Check Workflow/Reuse Registry.md before writing code. "
          "Finish every step with /wrap-up so the vault stays current.")


def cmd_prompt(data):
    project, vault, marker = paths(data)
    if not os.path.exists(marker):
        os.makedirs(os.path.dirname(marker), exist_ok=True)
        with open(marker, "w") as fh:
            fh.write(str(time.time()))
        return
    hits = unrecorded(project, vault, marker)
    if not hits:
        return
    names = ", ".join(h[1] for h in hits[:5]) + (f" (+{len(hits) - 5} more)" if len(hits) > 5 else "")
    print(f"[strata] {len(hits)} file(s) changed since the vault was last updated: {names}. "
          "When this step is done, run /wrap-up (spec ☑, Now, Reuse Registry, Session Log) before starting the next one.")


def declared(table, today):
    """True if the AI Use Log already has a real (filled-in) row dated today.

    Why: /wrap-up writes the Session Log and then this log, so its own edit is newer
    than the Session Log and the end hook saw it as unrecorded work, adding a
    placeholder after every wrap-up (three had to be reconciled by hand, 2026-10-25).
    A row counts when its date cell is today or a range ending today
    ("2026-10-19 → 2026-10-21") and its category is not the placeholder. Category is
    read from the end of the row, so a pipe inside a description can't shift it.
    Trade-off (Ivan, 2026-10-25): a second session on the same day that skips
    /wrap-up gets no placeholder here; its ⚠ Session Log entry below still flags it.
    """
    for line in table.splitlines():
        cells = [c.strip() for c in line.split("|")]
        if len(cells) < 7 or not cells[1][:4].isdigit():
            continue  # not a data row (header, separator, prose)
        date, category = cells[1], cells[-3]
        if (date == today or date.endswith("→ " + today)) and category != "_set at /wrap-up_":
            return True
    return False


def append_ai_log(vault, project, hits, reason):
    """Declare this session in the AI Use Log (COMP6013 requires every use to be declared)."""
    path = os.path.join(vault, "Dissertation", "AI Use Log.md")
    try:
        text = read_text(path)
    except OSError:
        return
    if AI_MARK not in text:
        return
    today = datetime.now().strftime('%Y-%m-%d')
    if declared(text.split(AI_MARK, 1)[1], today):
        return  # /wrap-up already wrote today's real row; its own edits must not add a placeholder
    names = ", ".join(f"`{h[1]}`" for h in hits[:6]) + (f" (+{len(hits) - 6} more)" if len(hits) > 6 else "")
    where = os.path.basename(project.rstrip("/"))
    row = (f"| {today} | Claude Code | Working session in `{where}`"
           f" ({reason}): {names} | _set at /wrap-up_ | {where} |\n")
    head, tail = text.split(AI_MARK, 1)
    tail = tail.lstrip("\n")
    # keep the table header at the top of the table, insert the row under it
    lines = tail.split("\n")
    if len(lines) > 2 and lines[0].startswith("|") and lines[1].startswith("|"):
        tail = "\n".join([lines[0], lines[1], row.rstrip("\n")] + lines[2:])
    else:
        tail = row + tail
    with open(path, "w", encoding="utf-8") as fh:
        fh.write(head + AI_MARK + "\n\n" + tail)


def cmd_end(data):
    project, vault, marker = paths(data)
    hits = unrecorded(project, vault, marker)
    try:
        os.remove(marker)
    except OSError:
        pass
    if not hits:
        return
    append_ai_log(vault, project, hits, data.get("reason", "exit"))
    log = os.path.join(vault, "Workflow", "Session Log.md")
    try:
        text = read_text(log)
    except OSError:
        return
    names = ", ".join(f"`{h[1]}`" for h in hits[:8]) + (f" (+{len(hits) - 8} more)" if len(hits) > 8 else "")
    stamp = datetime.now().strftime("%Y-%m-%d %H:%M")
    where = os.path.basename(project.rstrip("/"))
    entry = (f"### {stamp} — ⚠ unrecorded session (auto)\n"
             f"- Session in `{where}` ended without /wrap-up ({data.get('reason', 'exit')}).\n"
             f"- Changed: {names}\n"
             f"- Next: run `/next-step`, check the spec checkboxes against these files, then `/wrap-up`.\n\n")
    if LOG_MARK in text:
        head, tail = text.split(LOG_MARK, 1)
        text = head + LOG_MARK + "\n\n" + entry + tail.lstrip("\n")
    else:
        text = text.rstrip("\n") + "\n\n" + entry
    with open(log, "w", encoding="utf-8") as fh:
        fh.write(text)


if __name__ == "__main__":
    data = read_input()
    try:
        {"start": cmd_start, "prompt": cmd_prompt, "end": cmd_end}[sys.argv[1]](data)
    except Exception as exc:  # a hook must never break the session
        print(f"[strata] context hook error: {exc}", file=sys.stderr)
    sys.exit(0)
