#!/usr/bin/env node
// Bounded parallel runner for Foundation Makefile lint checks.
//
// Runs independent make check-* targets concurrently, enforces per-check
// timeouts via detached process groups, preserves clear [RUN]/[OK]/[FAIL]
// output, supports FOUNDATION_LINT_FAILFAST, and writes optional timing JSON.

import { spawn } from "node:child_process";
import { mkdirSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import process from "node:process";

const parseArgs = (argv) => {
  const checks = [];
  let jobs = Number.parseInt(process.env.FOUNDATION_LINT_JOBS || "", 10);
  if (!Number.isFinite(jobs) || jobs < 1) {
    jobs = Math.max(1, Math.min(os.cpus().length || 2, process.env.CI ? 8 : 4));
  }
  let timeoutSec = Number.parseInt(process.env.FOUNDATION_LINT_CHECK_TIMEOUT_SEC || "600", 10);
  if (!Number.isFinite(timeoutSec) || timeoutSec < 1) timeoutSec = 600;
  let makeBin = process.env.MAKE || "make";
  let failfast = Boolean(process.env.FOUNDATION_LINT_FAILFAST);
  let timingsOut = process.env.FOUNDATION_LINT_TIMINGS_OUT || "";
  let cwd = process.cwd();

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--jobs" && argv[i + 1]) {
      jobs = Math.max(1, Number.parseInt(argv[++i], 10) || 1);
    } else if (arg.startsWith("--jobs=")) {
      jobs = Math.max(1, Number.parseInt(arg.slice(7), 10) || 1);
    } else if (arg === "--timeout-sec" && argv[i + 1]) {
      timeoutSec = Math.max(1, Number.parseInt(argv[++i], 10) || 600);
    } else if (arg.startsWith("--timeout-sec=")) {
      timeoutSec = Math.max(1, Number.parseInt(arg.slice(14), 10) || 600);
    } else if (arg === "--make" && argv[i + 1]) {
      makeBin = argv[++i];
    } else if (arg === "--cwd" && argv[i + 1]) {
      cwd = path.resolve(argv[++i]);
    } else if (arg === "--timings-out" && argv[i + 1]) {
      timingsOut = argv[++i];
    } else if (arg === "--failfast") {
      failfast = true;
    } else if (arg === "--") {
      checks.push(...argv.slice(i + 1));
      break;
    } else if (!arg.startsWith("--")) {
      checks.push(arg);
    }
  }
  return { checks, jobs, timeoutSec, makeBin, failfast, timingsOut, cwd };
};

const killTree = (child) => {
  if (!child.pid) return;
  try {
    process.kill(-child.pid, "SIGTERM");
  } catch {
    try {
      child.kill("SIGTERM");
    } catch {
      // ignore
    }
  }
  const hard = setTimeout(() => {
    try {
      process.kill(-child.pid, "SIGKILL");
    } catch {
      try {
        child.kill("SIGKILL");
      } catch {
        // ignore
      }
    }
  }, 500);
  hard.unref();
};

const runCheck = ({ makeBin, cwd, timeoutSec }, check) =>
  new Promise((resolve) => {
    const startedAt = Date.now();
    const chunks = [];
    let timedOut = false;

    process.stdout.write(`[RUN] ${check}\n`);
    const child = spawn(makeBin, ["--no-print-directory", check], {
      cwd,
      env: process.env,
      detached: true,
      stdio: ["ignore", "pipe", "pipe"],
    });

    child.stdout.on("data", (buf) => chunks.push(buf));
    child.stderr.on("data", (buf) => chunks.push(buf));

    const timer = setTimeout(() => {
      timedOut = true;
      killTree(child);
    }, timeoutSec * 1000);
    timer.unref();

    child.on("error", (err) => {
      clearTimeout(timer);
      const ms = Date.now() - startedAt;
      resolve({ check, ok: false, code: 1, ms, timedOut, output: `${err.message}\n` });
    });

    child.on("close", (code, signal) => {
      clearTimeout(timer);
      const ms = Date.now() - startedAt;
      const output = Buffer.concat(chunks).toString("utf8");
      const exitCode = timedOut ? 124 : code ?? (signal ? 128 : 1);
      resolve({
        check,
        ok: exitCode === 0 && !timedOut,
        code: exitCode,
        ms,
        timedOut,
        output: timedOut ? `${output}\ncheck timed out after ${timeoutSec}s\n` : output,
      });
    });
  });

const main = async () => {
  const opts = parseArgs(process.argv.slice(2));
  if (opts.checks.length === 0) {
    process.stdout.write("foundation checks passed (0 checks)\n");
    return;
  }

  const startedWall = Date.now();
  const queue = [...opts.checks];
  const results = [];
  const failed = [];
  let aborted = false;

  const workerCount = Math.min(opts.jobs, queue.length);
  const workers = Array.from({ length: workerCount }, async () => {
    while (queue.length > 0 && !aborted) {
      const check = queue.shift();
      if (!check) break;
      const res = await runCheck(opts, check);
      results.push(res);
      if (res.ok) {
        process.stdout.write(`[OK] ${res.check} (${res.ms}ms)\n`);
      } else {
        failed.push(res);
        process.stdout.write(`[FAIL] ${res.check} (${res.ms}ms)\n`);
        if (res.output.trim()) {
          process.stdout.write(`${res.output.trimEnd()}\n`);
        }
        if (opts.failfast) {
          aborted = true;
          break;
        }
      }
    }
  });

  await Promise.all(workers);

  const wallMs = Date.now() - startedWall;
  const sorted = [...results].sort((a, b) => b.ms - a.ms);
  if (opts.timingsOut) {
    const outAbs = path.resolve(opts.cwd, opts.timingsOut);
    mkdirSync(path.dirname(outAbs), { recursive: true });
    writeFileSync(
      outAbs,
      `${JSON.stringify(
        {
          wall_ms: wallMs,
          jobs: workerCount,
          total_checks: results.length,
          failed_checks: failed.length,
          steps: sorted.map(({ check, ok, code, ms, timedOut }) => ({
            name: check,
            ok,
            code,
            ms,
            timed_out: timedOut,
          })),
        },
        null,
        2,
      )}\n`,
    );
  }

  if (failed.length > 0) {
    const names = failed.map((f) => f.check).join(" ");
    if (opts.failfast) {
      process.stdout.write(`\nfoundation checks aborted (FOUNDATION_LINT_FAILFAST) at: ${names}\n`);
    } else {
      process.stdout.write(`\nfoundation checks FAILED — ${names}\n`);
    }
    process.exit(1);
  }

  const slowest = sorted
    .slice(0, 3)
    .map((s) => `${s.check}=${s.ms}ms`)
    .join(", ");
  process.stdout.write(
    `foundation checks passed (${results.length} checks, ${workerCount} workers, ${wallMs}ms wall${slowest ? `; slowest: ${slowest}` : ""})\n`,
  );
};

main().catch((err) => {
  process.stderr.write(`${err.stack || err.message}\n`);
  process.exit(1);
});
