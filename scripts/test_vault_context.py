"""Tests for the session-end hook's "unrecorded work" check (.claude/hooks/vault_context.py).

The hook must flag work done since the Session Log was last updated, and nothing else. The case
that matters most is test_source_committed_after_log_update_is_unrecorded: a session that
committed work and never ran /wrap-up. A simplification that disables that check must turn it red.

Each test drives cmd_end, the code path the warning is written from, against a real git repo, with
commit times set explicitly (GIT_COMMITTER_DATE) relative to the Session Log's modification time.
"""
import importlib.util
import os
import shutil
import subprocess
import tempfile
import time
import unittest

HOOK = os.path.join(os.path.dirname(__file__), "..", ".claude", "hooks", "vault_context.py")
spec = importlib.util.spec_from_file_location("vault_context", HOOK)
vc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(vc)

LOG = "---\ntype: log\n---\n# Session Log\n" + vc.LOG_MARK + "\n\n### 2026-12-31 — SPEC-003 / 3a\n- Did: x\n"


class EndHook(unittest.TestCase):

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.project = os.path.join(self.tmp.name, "repo")
        self.vault = os.path.join(self.tmp.name, "vault")
        os.makedirs(os.path.join(self.vault, "Workflow"))
        for d in ("docs/specs", "docs/adr", "gateway"):
            os.makedirs(os.path.join(self.project, d))
        self.log = os.path.join(self.vault, "Workflow", "Session Log.md")
        self.sid = f"test-{os.getpid()}-{self.id().rsplit('.', 1)[-1]}"
        env = {"CLAUDE_PROJECT_DIR": self.project, "STRATA_VAULT": self.vault}
        self.old_env = {k: os.environ.get(k) for k in env}
        os.environ.update(env)
        # The session started 100 s ago; the times below are relative to now.
        self.now = int(time.time())
        _, _, self.marker = vc.paths({"session_id": self.sid})
        os.makedirs(os.path.dirname(self.marker), exist_ok=True)
        open(self.marker, "w").close()
        os.utime(self.marker, (self.now - 100, self.now - 100))
        self.git("init", "-q", "-b", "main")
        self.commit("base", {"README.md": "x"}, at=self.now - 200)  # before the session

    def tearDown(self):
        for k, v in self.old_env.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        try:
            os.remove(self.marker)
        except OSError:
            pass
        self.tmp.cleanup()

    def git(self, *args, at=None):
        env = dict(os.environ)
        if at is not None:
            env["GIT_COMMITTER_DATE"] = env["GIT_AUTHOR_DATE"] = f"@{at} +0000"
        subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", *args],
                       cwd=self.project, check=True, capture_output=True, env=env)

    def write(self, rel, body="x\n"):
        with open(os.path.join(self.project, rel), "w") as fh:
            fh.write(body)

    def commit(self, msg, files, at):
        for rel, body in files.items():
            self.write(rel, body)
        self.git("add", "-A")
        self.git("commit", "-q", "-m", msg, at=at)

    def log_updated(self, at):
        """The Session Log written (or amended) at `at`, as /wrap-up does."""
        with open(self.log, "w", encoding="utf-8") as fh:
            fh.write(LOG)
        os.utime(self.log, (at, at))

    def end(self):
        vc.cmd_end({"session_id": self.sid, "reason": "clear"})
        with open(self.log, encoding="utf-8") as fh:
            return fh.read()

    def assertClean(self):
        out = subprocess.run(["git", "status", "--porcelain"], cwd=self.project,
                             capture_output=True, text=True).stdout
        self.assertEqual(out, "", "the tree must be clean for this test to mean anything")

    # --- the case the hook exists for

    def test_source_committed_after_log_update_is_unrecorded(self):
        self.log_updated(self.now - 50)
        self.commit("work", {"gateway/main.go": "x"}, at=self.now - 10)
        self.assertClean()
        log = self.end()
        self.assertIn("unrecorded session", log)
        self.assertIn("gateway/main.go", log)

    def test_uncommitted_change_is_unrecorded_whatever_its_mtime(self):
        self.log_updated(self.now - 50)
        self.write("gateway/main.go")
        old = self.now - 1000  # older than the log: mtime must not decide
        os.utime(os.path.join(self.project, "gateway/main.go"), (old, old))
        self.assertIn("gateway/main.go", self.end())

    # --- what must not be flagged

    def test_wrap_up_commit_then_log_amended_is_recorded(self):
        # /wrap-up: entry written, commits made, then the entry amended with their hashes.
        self.log_updated(self.now - 50)
        self.commit("code", {"gateway/main.go": "x"}, at=self.now - 40)
        self.commit("export", {"docs/specs/SPEC-003-x.md": "x"}, at=self.now - 30)
        self.log_updated(self.now - 20)
        self.assertNotIn("unrecorded session", self.end())

    def test_commit_older_than_log_is_recorded(self):
        self.commit("work", {"gateway/main.go": "x"}, at=self.now - 60)
        self.log_updated(self.now - 50)
        self.assertNotIn("unrecorded session", self.end())

    def test_branch_switch_alone_is_not_work(self):
        # The original false positive: git switch refreshes mtimes on files that didn't change.
        self.git("switch", "-q", "-c", "feature")
        self.commit("feature work", {"gateway/main.go": "feature\n"}, at=self.now - 60)
        self.log_updated(self.now - 50)
        self.git("switch", "-q", "main")
        self.git("switch", "-q", "feature")
        path = os.path.join(self.project, "gateway/main.go")
        self.assertGreater(os.path.getmtime(path), self.now - 50, "the switch must have refreshed the mtime")
        self.assertClean()
        self.assertNotIn("unrecorded session", self.end())

    def test_committed_export_is_not_unrecorded_work(self):
        self.log_updated(self.now - 50)
        self.commit("export", {"docs/specs/SPEC-003-x.md": "x", "docs/adr/ADR-1.md": "x"}, at=self.now - 10)
        self.assertNotIn("unrecorded session", self.end())

    def test_export_never_listed_beside_real_work(self):
        self.log_updated(self.now - 50)
        self.commit("both", {"docs/specs/SPEC-003-x.md": "x", "gateway/main.go": "x"}, at=self.now - 10)
        log = self.end()
        self.assertIn("gateway/main.go", log)
        self.assertNotIn("SPEC-003-x.md", log)

    def test_other_docs_still_count(self):
        # Only the two export directories are excluded, not docs/ as a whole.
        self.log_updated(self.now - 50)
        self.commit("docs", {"docs/README.md": "x"}, at=self.now - 10)
        self.assertIn("docs/README.md", self.end())


    def test_commit_only_on_a_remote_ref_is_not_this_sessions_work(self):
        # Fetched commits (a PR merged on GitHub) live on refs/remotes, not on a local branch.
        self.log_updated(self.now - 50)
        self.git("switch", "-q", "-c", "tmp")
        self.commit("someone else's", {"gateway/theirs.go": "x"}, at=self.now - 10)
        self.git("update-ref", "refs/remotes/origin/main", "HEAD")
        self.git("switch", "-q", "main")
        self.git("branch", "-q", "-D", "tmp")
        self.assertClean()
        self.assertNotIn("unrecorded session", self.end())


class CommitTime(unittest.TestCase):
    """How a commit's time is read, checked on the parser directly."""

    def changed(self, log):
        def fake_git(project, *args):
            return "" if args[0] == "status" else log
        real, vc.git = vc.git, fake_git
        try:
            return [rel for _, rel in vc.git_changed_since("/nonexistent", since=1000.0)]
        finally:
            vc.git = real

    def test_utc_z_suffix_is_read(self):
        # git prints UTC as "Z", which Python 3.9's fromisoformat rejects.
        self.assertEqual(self.changed("\x011970-01-01T00:20:00Z\n\ngateway/new.go\n"), ["gateway/new.go"])
        self.assertEqual(self.changed("\x011970-01-01T00:10:00Z\n\ngateway/old.go\n"), [])

    def test_unreadable_time_is_flagged_not_skipped(self):
        self.assertEqual(self.changed("\x01not-a-time\n\ngateway/x.go\n"), ["gateway/x.go"])


class EndHookWithoutGit(unittest.TestCase):
    """Vault mode: no .git, so the hook falls back to the mtime walk. Tested so the fallback
    can't rot unnoticed until the day it is the only path running."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.project = os.path.join(self.tmp.name, "vault")
        os.makedirs(os.path.join(self.project, "Workflow"))
        os.makedirs(os.path.join(self.project, "Specs"))
        self.log = os.path.join(self.project, "Workflow", "Session Log.md")
        self.sid = f"test-{os.getpid()}-{self.id().rsplit('.', 1)[-1]}"
        env = {"CLAUDE_PROJECT_DIR": self.project, "STRATA_VAULT": self.project}
        self.old_env = {k: os.environ.get(k) for k in env}
        os.environ.update(env)
        now = time.time()
        _, _, self.marker = vc.paths({"session_id": self.sid})
        os.makedirs(os.path.dirname(self.marker), exist_ok=True)
        open(self.marker, "w").close()
        os.utime(self.marker, (now - 100, now - 100))
        with open(self.log, "w", encoding="utf-8") as fh:
            fh.write(LOG)
        os.utime(self.log, (now - 50, now - 50))
        self.assertIsNone(vc.git_changed_since(self.project, now - 50), "must not be a git repo")

    def tearDown(self):
        for k, v in self.old_env.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        try:
            os.remove(self.marker)
        except OSError:
            pass
        self.tmp.cleanup()

    def end(self):
        vc.cmd_end({"session_id": self.sid, "reason": "clear"})
        with open(self.log, encoding="utf-8") as fh:
            return fh.read()

    def test_file_changed_after_log_update_is_unrecorded(self):
        with open(os.path.join(self.project, "Specs", "SPEC-9.md"), "w") as fh:
            fh.write("x\n")
        log = self.end()
        self.assertIn("unrecorded session", log)
        self.assertIn("SPEC-9.md", log)

    def test_nothing_changed_is_recorded(self):
        self.assertNotIn("unrecorded session", self.end())


if __name__ == "__main__":
    unittest.main()
