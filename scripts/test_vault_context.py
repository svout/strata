"""Tests for the session-end hook's "unrecorded work" check (.claude/hooks/vault_context.py).

The case that matters is the second one: a guard against unrecorded work must keep seeing a
committed source file. Excluding the generated exports must not blind it to that.
"""
import importlib.util
import os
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
    """Drives cmd_end, the code path the warning lives in, against a committed git repo."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.project = os.path.join(self.tmp.name, "repo")
        self.vault = os.path.join(self.tmp.name, "vault")
        os.makedirs(os.path.join(self.vault, "Workflow"))
        os.makedirs(os.path.join(self.project, "docs", "specs"))
        os.makedirs(os.path.join(self.project, "docs", "adr"))
        os.makedirs(os.path.join(self.project, "gateway"))
        self.log = os.path.join(self.vault, "Workflow", "Session Log.md")
        self.sid = "test-" + str(os.getpid()) + "-" + self.id().rsplit(".", 1)[-1]
        self.env = {"CLAUDE_PROJECT_DIR": self.project, "STRATA_VAULT": self.vault}
        self.old_env = {k: os.environ.get(k) for k in self.env}
        os.environ.update(self.env)
        self.git("init", "-q")

    def tearDown(self):
        for k, v in self.old_env.items():
            if v is None:
                os.environ.pop(k, None)
            else:
                os.environ[k] = v
        self.tmp.cleanup()

    def git(self, *args):
        subprocess.run(["git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", *args],
                       cwd=self.project, check=True, capture_output=True)

    def session(self, after_log):
        """A session: start marker, Session Log written (as /wrap-up does), then `after_log`
        writes files and commits them, then the session ends."""
        _, _, marker = vc.paths({"session_id": self.sid})
        os.makedirs(os.path.dirname(marker), exist_ok=True)
        open(marker, "w").close()
        past = time.time() - 10
        os.utime(marker, (past, past))
        with open(self.log, "w", encoding="utf-8") as fh:
            fh.write(LOG)
        os.utime(self.log, (past + 1, past + 1))
        after_log()
        self.git("add", "-A")
        self.git("commit", "-q", "-m", "work")
        self.assertEqual(subprocess.run(["git", "status", "--porcelain"], cwd=self.project,
                                        capture_output=True, text=True).stdout, "",
                         "the files must be clean and committed for this test to mean anything")
        vc.cmd_end({"session_id": self.sid, "reason": "clear"})
        with open(self.log, encoding="utf-8") as fh:
            return fh.read()

    def write(self, rel):
        with open(os.path.join(self.project, rel), "w") as fh:
            fh.write("x\n")

    def test_committed_export_is_not_unrecorded_work(self):
        log = self.session(lambda: (self.write("docs/specs/SPEC-003-x.md"), self.write("docs/adr/ADR-1.md")))
        self.assertNotIn("unrecorded session", log)

    def test_committed_source_file_is_still_unrecorded_work(self):
        log = self.session(lambda: (self.write("docs/specs/SPEC-003-x.md"), self.write("gateway/main.go")))
        self.assertIn("unrecorded session", log)
        self.assertIn("gateway/main.go", log)
        self.assertNotIn("SPEC-003-x.md", log, "the export is never listed, even beside real work")

    def test_other_docs_still_count(self):
        # Only the two export directories are excluded, not docs/ as a whole.
        log = self.session(lambda: self.write("docs/README.md"))
        self.assertIn("docs/README.md", log)


if __name__ == "__main__":
    unittest.main()
