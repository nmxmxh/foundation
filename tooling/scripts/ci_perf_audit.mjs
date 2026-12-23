#!/usr/bin/env node
// Analyzes recent GitHub Actions workflow runs for queue, setup, and execution
// latency, computes p50/p95 durations, exports a Perfetto-compatible Chrome
// Trace JSON file, and checks p50/p95 against tooling/ci_duration_budgets.tsv.
//
// Usage:
//   node tooling/scripts/ci_perf_audit.mjs --repo nmxmxh/foundation --workflow core-ci.yml --limit 150 --pftrace tmp/core-ci.pftrace.json
//   node tooling/scripts/ci_perf_audit.mjs --input tests/fixtures/ci_runs.json --budgets tooling/ci_duration_budgets.tsv --enforce

import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import path from "node:path";
import process from "node:process";

const SETUP_STEP_RE =
  /^(Set up job|Checkout|Set up Go|Set up Node|Set up Rust|Configure |Install |Restore |Cache |Log in |Download )/i;

const parseArgs = (argv) => {
  const option = (name, fallback = "") => {
    const idx = argv.indexOf(name);
    if (idx >= 0) return argv[idx + 1] ?? fallback;
    const prefix = `${name}=`;
    const eq = argv.find((a) => a.startsWith(prefix));
    return eq ? eq.slice(prefix.length) : fallback;
  };
  return {
    repo: option("--repo", process.env.GITHUB_REPOSITORY || ""),
    workflow: option("--workflow", "core-ci.yml"),
    limit: Math.max(1, Math.min(200, Number.parseInt(option("--limit", "150"), 10) || 150)),
    input: option("--input", ""),
    pftrace: option("--pftrace", ""),
    budgets: option("--budgets", ""),
    json: argv.includes("--json"),
    enforce: argv.includes("--enforce"),
  };
};

const toMs = (iso) => {
  if (!iso) return null;
  const ts = Date.parse(iso);
  return Number.isFinite(ts) ? ts : null;
};

const percentile = (values, p) => {
  if (values.length === 0) return 0;
  const sorted = [...values].sort((a, b) => a - b);
  const idx = Math.min(sorted.length - 1, Math.max(0, Math.ceil((p / 100) * sorted.length) - 1));
  return sorted[idx];
};

const round1 = (n) => Math.round(n * 10) / 10;

const fetchGitHubJson = (endpoint) => {
  const token = process.env.GITHUB_TOKEN || process.env.GH_TOKEN || "";
  if (token) {
    const url = `https://api.github.com${endpoint}`;
    const out = execFileSync(
      "curl",
      ["-fsSL", "-H", "Accept: application/vnd.github+json", "-H", `Authorization: Bearer ${token}`, url],
      { encoding: "utf8" },
    );
    return JSON.parse(out);
  }
  const out = execFileSync("gh", ["api", endpoint], { encoding: "utf8" });
  return JSON.parse(out);
};

const loadRunsFromGitHub = ({ repo, workflow, limit }) => {
  if (!repo) {
    throw new Error("--repo <owner/repo> is required when --input is omitted");
  }
  const runs = [];
  const perPage = Math.min(100, limit);
  const pages = Math.ceil(limit / perPage);
  for (let page = 1; page <= pages && runs.length < limit; page += 1) {
    const data = fetchGitHubJson(
      `/repos/${repo}/actions/workflows/${encodeURIComponent(workflow)}/runs?status=completed&per_page=${perPage}&page=${page}`,
    );
    const batch = Array.isArray(data.workflow_runs) ? data.workflow_runs : [];
    if (batch.length === 0) break;
    runs.push(...batch.slice(0, limit - runs.length));
  }
  return runs.map((run) => {
    const jobsPayload = fetchGitHubJson(`/repos/${repo}/actions/runs/${run.id}/jobs?per_page=100`);
    return {
      id: run.id,
      name: run.name,
      event: run.event,
      conclusion: run.conclusion,
      created_at: run.created_at,
      run_started_at: run.run_started_at || run.created_at,
      updated_at: run.updated_at,
      jobs: Array.isArray(jobsPayload.jobs) ? jobsPayload.jobs : [],
    };
  });
};

const analyzeRun = (run) => {
  const createdMs = toMs(run.created_at);
  const jobs = Array.isArray(run.jobs) ? run.jobs : [];
  let maxCompletedMs = toMs(run.updated_at) ?? createdMs ?? 0;
  let totalRunnerMs = 0;
  let criticalJob = null;
  const analyzedJobs = [];

  for (const job of jobs) {
    const jobCreated = toMs(job.created_at) ?? createdMs;
    const jobStarted = toMs(job.started_at) ?? jobCreated;
    const jobCompleted = toMs(job.completed_at) ?? jobStarted;
    if (jobCompleted && jobCompleted > maxCompletedMs) maxCompletedMs = jobCompleted;

    const queueSec = jobCreated && jobStarted ? Math.max(0, (jobStarted - jobCreated) / 1000) : 0;
    const wallSec = jobStarted && jobCompleted ? Math.max(0, (jobCompleted - jobStarted) / 1000) : 0;
    totalRunnerMs += Math.max(0, (jobCompleted ?? 0) - (jobStarted ?? 0));

    let setupSec = 0;
    let execSec = 0;
    const steps = Array.isArray(job.steps) ? job.steps : [];
    for (const step of steps) {
      const sStart = toMs(step.started_at);
      const sEnd = toMs(step.completed_at);
      const dur = sStart && sEnd ? Math.max(0, (sEnd - sStart) / 1000) : 0;
      if (SETUP_STEP_RE.test(step.name || "")) {
        setupSec += dur;
      } else {
        execSec += dur;
      }
    }
    if (steps.length === 0) {
      execSec = wallSec;
    }

    const item = {
      name: job.name || "unnamed",
      conclusion: job.conclusion || "",
      queue_sec: round1(queueSec),
      setup_sec: round1(setupSec),
      exec_sec: round1(execSec),
      wall_sec: round1(wallSec),
      started_ms: jobStarted,
      completed_ms: jobCompleted,
      steps,
    };
    analyzedJobs.push(item);
    if (!criticalJob || item.wall_sec + item.queue_sec > criticalJob.wall_sec + criticalJob.queue_sec) {
      criticalJob = item;
    }
  }

  const pushToDoneSec = createdMs && maxCompletedMs ? Math.max(0, (maxCompletedMs - createdMs) / 1000) : 0;
  return {
    id: run.id,
    event: run.event || "",
    conclusion: run.conclusion || "",
    push_to_done_sec: round1(pushToDoneSec),
    runner_minutes: round1(totalRunnerMs / 60000),
    critical_job: criticalJob ? criticalJob.name : "",
    jobs: analyzedJobs,
  };
};

const buildPerfettoTrace = (analyzedRuns) => {
  const events = [];
  const latest = analyzedRuns[0];
  if (!latest) return { traceEvents: events };

  const originMs = Math.min(
    ...latest.jobs.map((j) => j.started_ms ?? Number.MAX_SAFE_INTEGER),
    Number.MAX_SAFE_INTEGER,
  );
  const baseMs = Number.isFinite(originMs) && originMs < Number.MAX_SAFE_INTEGER ? originMs : 0;

  latest.jobs.forEach((job, idx) => {
    const pid = 1;
    const tid = idx + 1;
    events.push({ name: "thread_name", ph: "M", pid, tid, args: { name: job.name } });
    if (job.started_ms && job.completed_ms) {
      events.push({
        name: job.name,
        cat: "ci.job",
        ph: "X",
        pid,
        tid,
        ts: Math.max(0, (job.started_ms - baseMs) * 1000),
        dur: Math.max(1, (job.completed_ms - job.started_ms) * 1000),
        args: { queue_sec: job.queue_sec, setup_sec: job.setup_sec, exec_sec: job.exec_sec, conclusion: job.conclusion },
      });
    }
    for (const step of job.steps) {
      const sStart = toMs(step.started_at);
      const sEnd = toMs(step.completed_at);
      if (!sStart || !sEnd) continue;
      events.push({
        name: step.name || "step",
        cat: SETUP_STEP_RE.test(step.name || "") ? "ci.setup" : "ci.exec",
        ph: "X",
        pid,
        tid,
        ts: Math.max(0, (sStart - baseMs) * 1000),
        dur: Math.max(1, (sEnd - sStart) * 1000),
        args: { conclusion: step.conclusion || "" },
      });
    }
  });
  return { displayTimeUnit: "ms", traceEvents: events };
};

const loadBudgets = (budgetsPath) => {
  if (!budgetsPath || !existsSync(budgetsPath)) return [];
  const rows = [];
  for (const line of readFileSync(budgetsPath, "utf8").split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    const [metric, maxP50, maxP95] = trimmed.split("\t");
    if (!metric) continue;
    rows.push({
      metric: metric.trim(),
      max_p50_sec: Number.parseFloat(maxP50),
      max_p95_sec: Number.parseFloat(maxP95),
    });
  }
  return rows;
};

const summarize = (runs, budgetsPath) => {
  const analyzed = runs.map(analyzeRun);
  const pushVals = analyzed.map((r) => r.push_to_done_sec);
  const runnerMins = analyzed.map((r) => r.runner_minutes);
  const byJob = new Map();
  const criticalCounts = new Map();

  for (const run of analyzed) {
    if (run.critical_job) {
      criticalCounts.set(run.critical_job, (criticalCounts.get(run.critical_job) || 0) + 1);
    }
    for (const job of run.jobs) {
      if (!byJob.has(job.name)) {
        byJob.set(job.name, { queue: [], setup: [], exec: [], wall: [] });
      }
      const bucket = byJob.get(job.name);
      bucket.queue.push(job.queue_sec);
      bucket.setup.push(job.setup_sec);
      bucket.exec.push(job.exec_sec);
      bucket.wall.push(job.wall_sec);
    }
  }

  const jobsSummary = {};
  for (const [name, b] of Array.from(byJob.entries()).sort((a, b) => a[0].localeCompare(b[0]))) {
    jobsSummary[name] = {
      samples: b.wall.length,
      queue_p50_sec: round1(percentile(b.queue, 50)),
      queue_p95_sec: round1(percentile(b.queue, 95)),
      setup_p50_sec: round1(percentile(b.setup, 50)),
      setup_p95_sec: round1(percentile(b.setup, 95)),
      exec_p50_sec: round1(percentile(b.exec, 50)),
      exec_p95_sec: round1(percentile(b.exec, 95)),
      wall_p50_sec: round1(percentile(b.wall, 50)),
      wall_p95_sec: round1(percentile(b.wall, 95)),
    };
  }

  const allQueue = analyzed.flatMap((r) => r.jobs.map((j) => j.queue_sec));
  const allSetup = analyzed.flatMap((r) => r.jobs.map((j) => j.setup_sec));

  const pipeline = {
    runs: analyzed.length,
    push_to_done_p50_sec: round1(percentile(pushVals, 50)),
    push_to_done_p95_sec: round1(percentile(pushVals, 95)),
    queue_p50_sec: round1(percentile(allQueue, 50)),
    queue_p95_sec: round1(percentile(allQueue, 95)),
    setup_p50_sec: round1(percentile(allSetup, 50)),
    setup_p95_sec: round1(percentile(allSetup, 95)),
    runner_minutes_p50: round1(percentile(runnerMins, 50)),
    runner_minutes_p95: round1(percentile(runnerMins, 95)),
    top_critical_job: Array.from(criticalCounts.entries()).sort((a, b) => b[1] - a[1])[0]?.[0] || "",
  };

  const budgets = loadBudgets(budgetsPath);
  const breaches = [];
  for (const b of budgets) {
    let actualP50 = null;
    let actualP95 = null;
    if (b.metric === "pipeline.push_to_done") {
      actualP50 = pipeline.push_to_done_p50_sec;
      actualP95 = pipeline.push_to_done_p95_sec;
    } else if (b.metric === "pipeline.queue") {
      actualP50 = pipeline.queue_p50_sec;
      actualP95 = pipeline.queue_p95_sec;
    } else if (b.metric === "pipeline.setup") {
      actualP50 = pipeline.setup_p50_sec;
      actualP95 = pipeline.setup_p95_sec;
    } else if (b.metric.startsWith("job.")) {
      const jobName = b.metric.slice(4);
      const js = jobsSummary[jobName];
      if (js) {
        actualP50 = js.wall_p50_sec;
        actualP95 = js.wall_p95_sec;
      }
    }
    if (actualP50 !== null && Number.isFinite(b.max_p50_sec) && actualP50 > b.max_p50_sec) {
      breaches.push({ metric: b.metric, quantile: "p50", actual_sec: actualP50, budget_sec: b.max_p50_sec });
    }
    if (actualP95 !== null && Number.isFinite(b.max_p95_sec) && actualP95 > b.max_p95_sec) {
      breaches.push({ metric: b.metric, quantile: "p95", actual_sec: actualP95, budget_sec: b.max_p95_sec });
    }
  }

  return { pipeline, jobs: jobsSummary, breaches, analyzed };
};

const main = () => {
  const opts = parseArgs(process.argv.slice(2));
  const rawRuns = opts.input
    ? JSON.parse(readFileSync(path.resolve(opts.input), "utf8"))
    : loadRunsFromGitHub(opts);
  const runs = Array.isArray(rawRuns) ? rawRuns : rawRuns.runs || [];
  const report = summarize(runs, opts.budgets);

  if (opts.pftrace) {
    const traceAbs = path.resolve(opts.pftrace);
    mkdirSync(path.dirname(traceAbs), { recursive: true });
    writeFileSync(traceAbs, `${JSON.stringify(buildPerfettoTrace(report.analyzed), null, 2)}\n`);
  }

  const output = {
    pipeline: report.pipeline,
    jobs: report.jobs,
    breaches: report.breaches,
  };

  if (opts.json) {
    process.stdout.write(`${JSON.stringify(output, null, 2)}\n`);
  } else {
    const p = report.pipeline;
    process.stdout.write(
      `CI Perf Audit (${p.runs} runs): push->done p50=${p.push_to_done_p50_sec}s p95=${p.push_to_done_p95_sec}s | queue p50=${p.queue_p50_sec}s | setup p50=${p.setup_p50_sec}s | runner_min p50=${p.runner_minutes_p50} | critical=${p.top_critical_job || "n/a"}\n`,
    );
    for (const [name, j] of Object.entries(report.jobs)) {
      process.stdout.write(
        `  - ${name}: wall p50=${j.wall_p50_sec}s p95=${j.wall_p95_sec}s (queue=${j.queue_p50_sec}s setup=${j.setup_p50_sec}s exec=${j.exec_p50_sec}s)\n`,
      );
    }
    for (const b of report.breaches) {
      process.stdout.write(`[BREACH] ${b.metric} ${b.quantile}: ${b.actual_sec}s > ${b.budget_sec}s budget\n`);
    }
  }

  if (opts.enforce && report.breaches.length > 0) {
    process.exit(1);
  }
};

main();
