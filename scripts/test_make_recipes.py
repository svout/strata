"""Behaviour tests for Makefile recipes whose failure handling matters.

They run the real targets from the repository's Makefile, under whichever
`make` is on the PATH, rather than reading the recipe text: GNU Make 3.81
(macOS) ignores .SHELLFLAGS and Make 4 (CI) applies it, so a recipe can
behave differently on the two, and only running it shows which (SPEC-003 5a).
Stub `docker` and `go` executables stand in for the real ones, so the tests
need neither Docker nor Go, and a chosen benchmark can be made to fail.

`make bench` (SPEC-003 5a, Ivan 2026-12-31): a failed benchmark makes it exit
non-zero, and the benchmarks after it still run, so one run gives the whole
figure file.
"""

import os
import re
import shutil
import stat
import subprocess
import tempfile
import textwrap
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent

# The benchmarks `make bench` runs, in order, each with the package it runs
# in. Pinned so a benchmark dropped from the recipe fails here too, and so
# does a line pointing at the wrong package: `go test -bench` on a package
# without that benchmark runs nothing and exits 0, the silent-guard shape
# (SPEC-003 5b-i review nit 5; Ivan, 2027-01-01).
# test_each_benchmark_is_defined_in_its_package checks each pair against the
# source, so the pin can't itself name the wrong package.
BENCHMARKS = [
    ("BenchmarkCreatePayment", "./internal/payments"),
    ("BenchmarkCreatePaymentSettled", "./internal/payments"),
    ("BenchmarkCreatePaymentContended", "./internal/payments"),
    ("BenchmarkCreatePaymentConcurrentSettled", "./internal/payments"),
    ("BenchmarkVerifyCart", "./internal/mandate"),
    ("BenchmarkCheckCart", "./internal/mandate"),
    ("BenchmarkClaimCartNonceConcurrent", "./internal/idem"),
    ("BenchmarkInsert", "./internal/decision"),
]
NAMES = [name for name, _ in BENCHMARKS]

# The stub `go`. It logs each `go test` call's -bench pattern, its package
# (the last argument) and the STRATA_REQUIRE_DOCKER it saw, then fails if
# its pattern names FAIL_BENCH.
FAKE_GO = textwrap.dedent(
    """\
    #!/usr/bin/env bash
    if [ "$1" = version ]; then echo "go version fake"; exit 0; fi
    pattern=""
    prev=""
    for a in "$@"; do
      if [ "$prev" = -bench ]; then pattern="$a"; fi
      prev="$a"
    done
    echo "$pattern ${@: -1} require_docker=${STRATA_REQUIRE_DOCKER:-unset}" >> "$GO_LOG"
    if [ -n "${FAIL_BENCH:-}" ] && [ "$pattern" = "^${FAIL_BENCH}\\$" ]; then
      echo "--- FAIL: ${FAIL_BENCH} (stub)"
      echo FAIL
      exit 1
    fi
    echo "${pattern} ran (stub)"
    echo ok
    """
)

FAKE_DOCKER = "#!/usr/bin/env bash\necho 'docker stub'\nexit 0\n"


def _executable(path: Path, body: str) -> None:
    path.write_text(body)
    path.chmod(path.stat().st_mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def _require(tool: str) -> str:
    # No silent guards: a missing tool fails the test, it doesn't skip it.
    found = shutil.which(tool)
    if found is None:
        raise AssertionError(f"{tool} is not on the PATH: these tests run the real target with it")
    return found


class MakeBenchTest(unittest.TestCase):
    def setUp(self):
        _require("make")
        _require("git")
        self.tmp = Path(tempfile.mkdtemp(prefix="make-bench-"))
        self.addCleanup(shutil.rmtree, self.tmp, ignore_errors=True)

        # A throwaway repository holding the real Makefile, committed, because
        # bench refuses a dirty gateway/ or Makefile.
        shutil.copy(REPO / "Makefile", self.tmp / "Makefile")
        (self.tmp / "gateway").mkdir()
        (self.tmp / "gateway" / ".keep").write_text("")
        git = ["git", "-c", "user.name=test", "-c", "user.email=test@example.invalid"]
        for args in (["init", "-q"], ["add", "-A"], ["commit", "-q", "-m", "fixture"]):
            subprocess.run(git + args, cwd=self.tmp, check=True, capture_output=True)

        self.bin = self.tmp / "bin"
        self.bin.mkdir()
        _executable(self.bin / "go", FAKE_GO)
        _executable(self.bin / "docker", FAKE_DOCKER)
        self.log = self.tmp / "go.log"

    def bench(self, fail_bench=None, permissive=False):
        """Run `make bench` in the fixture repository.

        permissive=True passes .SHELLFLAGS=-c on the command line, which
        overrides the Makefile's -eu -o pipefail, so the recipe runs with no
        shell flags on any Make version: what Make 3.81 (macOS) does anyway,
        and what Make 4 (CI) does only with the override (checked: the
        recipe's $- goes from ehuBc to hBc). Use it where the assertion is
        that a failure part-way through a line isn't lost: a recipe that keeps
        it without .SHELLFLAGS keeps it with them, so CI catches the recipe's
        own `set -o pipefail` being removed, not only a local run.

        permissive=False runs under the Makefile's own flags, which pins the
        other direction: -e or -u can break a recipe that passes without them
        (an unset variable, an early exit). Keep cases on both.
        """
        env = dict(os.environ)
        env["PATH"] = f"{self.bin}{os.pathsep}{env['PATH']}"
        env["GO_LOG"] = str(self.log)
        env.pop("FAIL_BENCH", None)
        if fail_bench:
            env["FAIL_BENCH"] = fail_bench
        argv = ["make", "--no-print-directory", "bench"]
        if permissive:
            argv.append(".SHELLFLAGS=-c")
        if self.log.exists():
            self.log.unlink()
        for old in self.tmp.glob("bench-*.txt"):
            old.unlink()
        proc = subprocess.run(argv, cwd=self.tmp, env=env, capture_output=True, text=True, timeout=60)
        figures = list(self.tmp.glob("bench-*.txt"))
        self.assertEqual(len(figures), 1, f"want one figure file, got {figures}\n{proc.stdout}\n{proc.stderr}")
        return proc, figures[0].read_text()

    def ran(self):
        """The (pattern, package) of each go test call, in order."""
        return [tuple(line.split()[:2]) for line in self.log.read_text().splitlines()]

    def want(self):
        return [(f"^{name}$", pkg) for name, pkg in BENCHMARKS]

    def test_all_pass_exits_zero(self):
        # The baseline, under the Makefile's own flags: without it, a recipe
        # that always exits non-zero would pass the failure tests below, and
        # an -eu breakage (an unset variable) would go unseen.
        proc, figures = self.bench()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(self.ran(), self.want())
        self.assertIn("commit: ", figures)
        for b in NAMES:
            self.assertIn(f"^{b}$ ran (stub)", figures)

    def test_failure_exits_nonzero_and_later_benchmarks_run(self):
        # The second benchmark fails. Both halves are pinned: the exit status
        # (lost if pipefail goes: tee's 0 would count), and that the six after
        # it still ran (lost if the calls are chained with &&). Run in both
        # environments: permissively, so a lost status shows on any Make;
        # under the Makefile's flags, so -e can't end the run early.
        failing = NAMES[1]
        for permissive in (True, False):
            with self.subTest(permissive=permissive):
                proc, figures = self.bench(fail_bench=failing, permissive=permissive)
                self.assertNotEqual(proc.returncode, 0, "make bench exited 0 with a failed benchmark")
                self.assertEqual(self.ran(), self.want(), "benchmarks after the failure did not run")
                self.assertIn(f"--- FAIL: {failing} (stub)", figures)
                self.assertIn(f"^{NAMES[-1]}$ ran (stub)", figures)
                self.assertIn("at least one benchmark failed", proc.stderr)

    def test_last_failure_exits_nonzero(self):
        # A failure in the last call too, so the status isn't only the first
        # failure's by accident. Permissive: the assertion is a lost status.
        proc, _ = self.bench(fail_bench=NAMES[-1], permissive=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(len(self.ran()), len(BENCHMARKS))

    def test_every_benchmark_requires_docker(self):
        # STRATA_REQUIRE_DOCKER=1 reaches every go test call, so a benchmark
        # whose container is unreachable fails rather than skips.
        self.bench()
        lines = self.log.read_text().splitlines()
        self.assertEqual(len(lines), len(BENCHMARKS))
        for line in lines:
            self.assertTrue(line.endswith("require_docker=1"), line)



class BenchmarkSourceTest(unittest.TestCase):
    def test_each_benchmark_is_defined_in_its_package(self):
        # Each pinned (name, package) pair names a benchmark that exists in
        # that package's test files, so a pin that moved with a wrong
        # Makefile line, or a renamed benchmark, fails here rather than
        # running nothing.
        for name, pkg in BENCHMARKS:
            with self.subTest(benchmark=name):
                pkg_dir = REPO / "gateway" / pkg
                sources = list(pkg_dir.glob("*_test.go"))
                self.assertTrue(sources, f"{pkg_dir} has no test files")
                pattern = re.compile(rf"^func {name}\(b \*testing\.B\)", re.MULTILINE)
                self.assertTrue(
                    any(pattern.search(f.read_text()) for f in sources),
                    f"{name} is not defined in {pkg}",
                )


if __name__ == "__main__":
    unittest.main()
