"""Verify the patch that moves copied wiring to server-kit/go/startup."""

from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
PATCH = ROOT / "tooling/scripts/shared_wiring_patch.py"
FIXTURES = ROOT / "tests/fixtures"
WORKER = "cmd/worker/main.go"
STARTUP = "internal/startup/dependencies.go"


class SharedWiringPatchTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.app = Path(directory.name)
        for name in ("cmd/worker", "internal/startup", "internal/config", "foundation/server-kit/go/startup"):
            (self.app / name).mkdir(parents=True)
        shutil.copy(FIXTURES / "worker_main_legacy.go.txt", self.app / WORKER)
        shutil.copy(FIXTURES / "startup_dependencies_legacy.go.txt", self.app / STARTUP)
        shutil.copy(ROOT / "templates/backend/internal/config/config.go", self.app / "internal/config/config.go")
        shutil.copy(ROOT / "server-kit/go/startup/jobs.go", self.app / "foundation/server-kit/go/startup/jobs.go")

    def read(self, name):
        return (self.app / name).read_text()

    def edit(self, name, old, new):
        text = self.read(name)
        self.assertIn(old, text)
        (self.app / name).write_text(text.replace(old, new, 1))

    def patch(self):
        result = subprocess.run([sys.executable, "-I", str(PATCH), str(self.app)], text=True, capture_output=True, timeout=30)
        self.assertEqual(result.returncode, 0, result.stderr)
        for name in (WORKER, STARTUP):
            source = self.read(name).replace("{{MODULE_PATH}}", "example.invalid/app")
            formatted = subprocess.run(["gofmt"], input=source, text=True, capture_output=True, timeout=10)
            self.assertEqual(formatted.returncode, 0, formatted.stderr)
        return result.stdout

    def test_moves_every_known_shape(self):
        output = self.patch()
        self.assertNotIn("manual:", output)
        worker, startup = self.read(WORKER), self.read(STARTUP)
        self.assertIn("kitstartup.RunWorker(", worker)
        self.assertIn("cfg.RiverDirectURL", worker)
        self.assertNotIn("river.NewClient(", worker + startup)
        self.assertNotIn("pgxpool.", worker)
        for call in ("StartEngine", "WarmProjectionScopes", "TailProjectionEnvelopes", "CacheStateStore", "RegisterResilience"):
            self.assertIn(f"kitstartup.{call}(", startup)

    def test_second_run_changes_nothing(self):
        self.patch()
        before = self.read(WORKER), self.read(STARTUP)
        self.assertEqual(self.patch().strip(), "")
        self.assertEqual((self.read(WORKER), self.read(STARTUP)), before)

    def test_keeps_application_services(self):
        self.edit(WORKER, "\tdeps := &worker.Dependencies{", "\tbilling := newBilling(dbPool)\n\tdeps := &worker.Dependencies{\n\t\tBilling: billing,")
        self.assertNotIn("manual:", self.patch())
        self.assertIn("billing := newBilling(setup.DB)", self.read(WORKER))

    def test_reports_customized_code_and_leaves_it(self):
        self.edit(WORKER, "\tengine := ", "\tcustomStep()\n\tcancel()\n\tengine := ")
        self.edit(STARTUP, "func warmProjectionScopes(", "func warmProjectionScopes( /* custom */ ")
        text = self.read(STARTUP)
        start = text.index("func warmProjectionScopes(")
        custom = text[start:text.index("\n}\n", start)]
        worker = self.read(WORKER)
        output = self.patch()
        self.assertIn("manual: cmd/worker/main.go", output)
        self.assertIn("manual: warmProjectionScopes", output)
        self.assertEqual(self.read(WORKER), worker)
        self.assertIn(custom, self.read(STARTUP))

    def test_refuses_an_exit_inside_the_service_block(self):
        self.edit(WORKER, "\tdeps := &worker.Dependencies{", "\tif broken() {\n\t\tos.Exit(1)\n\t}\n\tdeps := &worker.Dependencies{")
        before = self.read(WORKER)
        self.assertIn("manual: cmd/worker/main.go", self.patch())
        self.assertEqual(self.read(WORKER), before)

    def test_waits_for_the_vendored_package(self):
        (self.app / "foundation/server-kit/go/startup/jobs.go").unlink()
        before = self.read(WORKER), self.read(STARTUP)
        self.assertEqual(self.patch().strip(), "")
        self.assertEqual((self.read(WORKER), self.read(STARTUP)), before)

    def test_keeps_a_helper_that_a_test_still_uses(self):
        (self.app / "internal/startup/cache_test.go").write_text("package startup\n\nvar _ = firstCacheFallbackLogger(nil, nil)\n")
        self.patch()
        self.assertIn("func firstCacheFallbackLogger(", self.read(STARTUP))


if __name__ == "__main__":
    unittest.main()
