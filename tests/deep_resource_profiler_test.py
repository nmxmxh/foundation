"""Verify diagnostic parsing, deadlines, and remote argument boundaries."""

import argparse
import importlib.util
import pathlib
import shlex
import subprocess
import unittest
from unittest.mock import patch

ROOT = pathlib.Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location(
    "profiler", ROOT / "tooling/scripts/deep_resource_profiler.py"
)
profiler = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(profiler)


def options(**values):
    defaults = dict(ssh_target="", ssh_port=22, container="", user="postgres",
                    database="postgres", dsn="", host="localhost", port=5432, limit=10)
    defaults.update(values)
    return argparse.Namespace(**defaults)


class ProfilerTests(unittest.TestCase):
    def execute(self, output, opts=None, code=0):
        with patch.object(profiler.shutil, "which", return_value="/bin/psql"), \
                patch.object(profiler.subprocess, "run", return_value=subprocess.CompletedProcess(
                    [], code, output, "private connection details")) as run:
            rows = profiler.run_query("SELECT 1;", opts or options())
            return rows, run.call_args

    def test_csv_preserves_commas_tabs_and_newlines(self):
        rows, _ = self.execute('table_name,count\n"table,with\ttab\nand newline",12\n')
        self.assertEqual(rows, [{"table_name": "table,with\ttab\nand newline", "count": "12"}])

    def test_empty_result_and_unknown_measurement(self):
        self.assertEqual(self.execute("table_name,count\n")[0], [])
        self.assertEqual(self.execute("heap_hit_ratio,idx_hit_ratio\n,\n")[0],
                         [{"heap_hit_ratio": "", "idx_hit_ratio": ""}])

    def test_malformed_rows_fail(self):
        for output in ["a,b\n1\n", "a,b\n1,2,3\n"]:
            with self.subTest(output=output), self.assertRaises(RuntimeError):
                self.execute(output)

    def test_transaction_and_process_bounds(self):
        _, call = self.execute("value\n1\n")
        cmd = call.args[0]
        for arg in ["-X", "-q", "-w", "--csv", "ON_ERROR_STOP=1"]:
            self.assertIn(arg, cmd)
        self.assertNotIn("-c", cmd)
        sql = call.kwargs["input"]
        self.assertTrue(sql.startswith("BEGIN READ ONLY;"))
        self.assertIn("SET LOCAL statement_timeout = '5s';", sql)
        self.assertIn("SET LOCAL lock_timeout = '1s';", sql)
        self.assertTrue(sql.endswith("COMMIT;\n"))
        self.assertEqual(call.kwargs["timeout"], 15)
        self.assertEqual(call.kwargs["env"]["PGCONNECT_TIMEOUT"], "5")

    def test_remote_shell_preserves_literal_arguments(self):
        for container in ["", "db; echo injected"]:
            opts = options(ssh_target="host", container=container,
                           user="user$(echo injected)", database="db' with spaces")
            _, call = self.execute("value\n1\n", opts)
            cmd = call.args[0]
            self.assertIn("BatchMode=yes", cmd)
            self.assertEqual(cmd[-3:-1], ["--", "host"])
            remote = shlex.split(cmd[-1])
            self.assertIn(opts.user, remote)
            self.assertIn(opts.database, remote)
            if container:
                self.assertIn(container, remote)
            self.assertNotIn("SELECT", cmd[-1])

    def test_container_receives_sql_through_stdin(self):
        _, call = self.execute("value\n1\n", options(container="db"))
        self.assertEqual(call.args[0][:6],
                         ["docker", "exec", "-i", "-e", "PGCONNECT_TIMEOUT=5", "db"])
        self.assertIn("SELECT 1;", call.kwargs["input"])

    def test_failure_does_not_expose_client_output(self):
        with self.assertRaisesRegex(RuntimeError, "exit 3") as failure:
            self.execute("private", code=3)
        self.assertNotIn("private", str(failure.exception))

    def test_timeout_does_not_expose_command(self):
        with patch.object(profiler.shutil, "which", return_value="/bin/psql"), \
                patch.object(profiler.subprocess, "run", side_effect=subprocess.TimeoutExpired(
                    ["private"], 15)), self.assertRaisesRegex(RuntimeError, "15-second") as failure:
            profiler.run_query("SELECT 1;", options())
        self.assertNotIn("private", str(failure.exception))

    def test_limit_rejected_before_connection(self):
        for value in ["0", "-1", "1001"]:
            with patch.object(profiler.sys, "argv", ["profiler", "--limit", value]), \
                    patch.object(profiler.subprocess, "run") as run, \
                    patch.object(profiler.sys, "stderr"), self.assertRaises(SystemExit):
                profiler.main()
            run.assert_not_called()

    def test_role_timeout_gaps(self):
        rows = [
            {"role_name": "app_rw", "server_version": "180001",
             "settings": "statement_timeout=60s;idle_in_transaction_session_timeout=30000ms;transaction_timeout=5min"},
            {"role_name": "migrator", "server_version": "180001",
             "settings": "statement_timeout=0;idle_in_transaction_session_timeout=0ms"},
            {"role_name": "postgres", "server_version": "180001", "settings": ""},
            {"role_name": "legacy", "server_version": "160004",
             "settings": "statement_timeout=60s;idle_in_transaction_session_timeout=30s"},
        ]
        self.assertEqual(profiler.role_timeout_gaps(rows), [
            {"role_name": "migrator",
             "missing": "statement_timeout,idle_in_transaction_session_timeout,transaction_timeout"},
            {"role_name": "postgres",
             "missing": "statement_timeout,idle_in_transaction_session_timeout,transaction_timeout"},
        ])

    def test_wal_audit_reports_missing_extension(self):
        with patch.object(profiler, "run_query", return_value=[{"view_exists": ""}]) as run:
            self.assertEqual(profiler.audit_wal_by_statement(options()),
                             {"status": "pg_stat_statements not installed"})
            run.assert_called_once()
        with patch.object(profiler, "run_query",
                          return_value=[{"view_exists": "pg_stat_statements", "preloaded": "f"}]) as run:
            self.assertEqual(profiler.audit_wal_by_statement(options()),
                             {"status": "pg_stat_statements not in shared_preload_libraries"})
            run.assert_called_once()

    def test_new_audits_stay_bounded_and_read_only(self):
        captured = []
        def fake(sql, opts):
            captured.append(sql)
            return [{"view_exists": "pg_stat_statements", "preloaded": "t"}]
        with patch.object(profiler, "run_query", side_effect=fake):
            profiler.audit_wal_by_statement(options(limit=7))
            profiler.audit_hot_updates(options(limit=7))
            profiler.audit_horizon_holders(options(limit=7))
            profiler.audit_session_churn(options())
        for sql in captured[1:]:
            upper = sql.upper()
            for verb in ("INSERT", "UPDATE ", "DELETE", "ALTER", "DROP"):
                self.assertNotIn(verb, upper.replace("N_TUP_UPD", "").replace("_UPDATE", ""))
        for sql in (captured[1], captured[2], captured[3]):
            self.assertIn("LIMIT 7", sql)
        self.assertIn("ORDER BY wal_bytes DESC", captured[1])
        self.assertIn("n_tup_hot_upd", captured[2])
        self.assertIn("backend_xmin", captured[3])
        self.assertIn("sessions_abandoned", captured[4])

    def test_entrypoint_matches_tooling_source(self):
        self.assertEqual((ROOT / "scripts/deep_resource_profiler.py").read_bytes(),
                         (ROOT / "tooling/scripts/deep_resource_profiler.py").read_bytes())


if __name__ == "__main__":
    unittest.main()
