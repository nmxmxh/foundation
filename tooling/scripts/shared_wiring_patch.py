#!/usr/bin/env python3
"""Move copied worker and startup wiring in an application to server-kit/go/startup.

Applications used to hold copies of this code, and later fixes did not reach the
copies that had changed. This patch does two things:

1. It replaces cmd/worker main with startup.RunWorker. It keeps the statements
   that build application services.
2. It replaces helper bodies in internal/startup with calls. Signatures stay.

It changes a function only when its code, without comments, names, and layout, is a
shape that Foundation shipped. It prints one line for each change. A line that
starts with "manual:" needs a person.
"""

import hashlib
import re
import sys
from pathlib import Path

KIT = "github.com/nmxmxh/ovasabi_foundation/server-kit/go/"
FUNC = r"(?:^//[^\n]*\n)*^func %s\(.*?^\}\n"
CANONICAL = {"database": "database", "redis": "rediskit", "logger": "kitlogger", "worker": "workerkit", "events": "events"}


def digest(code):
    return hashlib.sha256(code.encode()).hexdigest()[:16]


def aliases(text):
    """Return package path suffix -> local name for the server-kit imports."""
    found = {}
    for alias, path in re.findall(r'^\t(?:(\w+) )?"' + re.escape(KIT) + r'([\w/]+)"', text, re.M):
        found[path] = alias or path.rsplit("/", 1)[-1]
    return found


def normalize(code, names):
    code = re.sub(r"^\s*//[^\n]*\n", "", code, flags=re.M)
    for path, canonical in CANONICAL.items():
        if path in names and names[path] != canonical:
            code = re.sub(rf"\b{names[path]}\.", f"{canonical}.", code)
    # A linter renames errors that shadow each other. The behaviour is the same.
    code = re.sub(r"\b(?:err|\w+Err)\b", "err", code)
    return re.sub(r"\s+", " ", code).strip()


def find(text, name):
    return re.search(FUNC % name, text, re.M | re.S)


def uses(code, name):
    code = re.sub(r'"(?:[^"\\\n]|\\.)*"|//[^\n]*', "", code)
    return re.search(rf"(?<![\w.]){re.escape(name)}\.", code) is not None


def replace_imports(before, text, needed):
    """Add the needed imports, and drop each import that only the old code used."""
    match = re.search(r"^import \(\n(.*?)^\)\n", text, re.M | re.S)
    block, rest = match[1], text[match.end():]
    for line, use in needed:
        if use in rest and line not in block:
            first = re.search(r'^\t(?:\w+ )?"github\.com/', block, re.M)
            block = block[: first.start()] + line + block[first.start():] if first else block + "\n" + line
    kept = []
    for line in block.splitlines(keepends=True):
        entry = re.match(r'\t(?:(\w+|_|\.) )?"([^"]+)"', line)
        if entry and entry[1] not in ("_", "."):
            name = entry[1] or re.sub(r"^go-|/v\d+$", "", entry[2]).rsplit("/", 1)[-1]
            if uses(before, name) and not uses(rest, name):
                continue
        kept.append(line)
    return text[: match.start(1)] + "".join(kept) + text[match.end(1):]


def config_type(project):
    config = project / "internal/config/config.go"
    return set(re.findall(r"^\t(\w+)\s", config.read_text(), re.M)) if config.is_file() else set()


def queue_fields(url, pool, fields):
    rows = [("DatabaseURL", url), ("DirectURL", "cfg.RiverDirectURL"), ("Pool", pool), ("MaxConns", "cfg.DBRiverMaxConns"),
            ("RetentionTier", "cfg.RiverRetentionTier"), ("CompletedRetention", "cfg.RiverCompletedJobRetention")]
    return [(k, v) for k, v in rows if v and (not re.fullmatch(r"cfg\.\w+", v) or v[4:] in fields)]


# --- internal/startup helpers -------------------------------------------------

# Digests of the helper shapes that Foundation shipped. Print others with --digests.
HELPERS = {
    "warmProjectionScopes": ({"c7509b8f38b98ea6"}, "kitstartup.WarmProjectionScopes(ctx, projected, scopes, log)"),
    "startProjectionEnvelopeFallback": ({"b70328f4ec074949"}, "kitstartup.TailProjectionEnvelopes(ctx, projected, client, scopes, log)"),
    "bindResilienceDependencies": ({"590db86f0a3f1678", "14bccc260bd367a1", "1d4ac88ae61d64e3"}, "if deps != nil {\n\t\tkitstartup.RegisterResilience(deps.Resilience, deps.DB, deps.Redis)\n\t}"),
    "wrapCachedStateStore": ({"67f94cb7806be382", "5408b96d5ea5a6d0"}, """if !strings.EqualFold(cfg.StateStore, {database}.DriverPostgres) {
		return db, nil
	}
	return kitstartup.CacheStateStore(ctx, db, kitstartup.StateCacheOptions{
		Driver:      cfg.StateStoreCacheDriver,
		TTL:         cfg.StateStoreCacheTTL,
		NegativeTTL: cfg.StateStoreCacheNegativeTTL,
		Prefix:      cfg.RedisPrefix,
		Redis:       redisClient,
	}, log)"""),
    "initWorkerEngine": ({"6cf91f190355ccdf", "2e44ed3295f5d811", "1ac066406adbbc5e", "c2cc4db36856c11a"}, None),
}
UNUSED = ("firstCacheFallbackLogger", "openRiverPool")


def engine_body(fields):
    pool = [(f, f"cfg.DB{f}") for f in ("MaxConns", "MinConns", "HealthCheckPeriod", "ConnectTimeout") if f"DB{f}" in fields]
    options = "{database}.PoolOptions{" + ", ".join(f"{k}: {v}" for k, v in pool) + "}" if pool else ""
    rows = "\n".join(f"\t\t\t{k}: {v}," for k, v in queue_fields("cfg.DatabaseURL", options, fields))
    return ("return kitstartup.StartEngine(ctx, kitstartup.EngineOptions{\n\t\tQueue: kitstartup.JobQueueOptions{\n" + rows
            + "\n\t\t},\n\t\tLogger: log,\n\t\tProjected: projected,\n\t\tFetch: ProjectionFetcher,\n\t})")


def patch_startup(path, fields, notes, show):
    text = before = path.read_text()
    names = aliases(text)
    for name, (known, body) in HELPERS.items():
        match = find(text, name)
        if not match or "kitstartup." in match[0]:
            continue
        code = match[0][match[0].index("func "):]
        found = digest(normalize(code, names))
        if show:
            print(f"{name} {found}")
        if found not in known:
            notes.append(f"manual: {name} is customized; call server-kit/go/startup from it")
            continue
        body = engine_body(fields) if body is None else body
        body = body.replace("{database}", names.get("database", "database"))
        signature = code[: code.index("{\n") + 2]
        doc = f"// {name} delegates to server-kit, so a Foundation update changes it here too.\n"
        text = text[: match.start()] + doc + signature + "\t" + body + "\n}\n" + text[match.end():]
        notes.append(f"{name} calls server-kit/go/startup")
    if text == before:
        return
    others = "".join(p.read_text() for p in path.parent.glob("*.go") if p != path)
    for name in UNUSED:
        match = find(text, name)
        if match and len(re.findall(rf"\b{name}\b\(", text + others)) == 1:
            text = text[: match.start()] + text[match.end():].lstrip("\n")
    write(path, replace_imports(before, text, [(f'\tkitstartup "{KIT}startup"\n', "kitstartup.")]))


# --- cmd/worker ---------------------------------------------------------------

MAIN = re.compile(r"""
func\ main\(\)\ \{\n
(?P<load>.*?)
\t(?://[^\n]*\n\t)*dbConfig,\ err\ :=\ pgxpool\.ParseConfig\((?P<url>cfg\.\w+)\)\n
(?P<open>.*?)
\t(?://[^\n]*\n\t)*ctx,\ cancel\ =\ context\.WithCancel\(context\.Background\(\)\)\n\tdefer\ cancel\(\)\n
(?P<app>.*?)
\t(?://[^\n]*\n\t)*engine\ :=\ (?P<kit>\w+)\.NewEngine\(nil,\ (?P<log>\w+)\)\n
(?P<rest>.*?)
^\}\n""", re.M | re.S | re.X)
# The load part is kept as it is, so only the two replaced parts need a known shape.
OPENS = {"727926b205a04697", "fbb37d69047bfd01"}
RESTS = {"67d22e3dc2c8e2e7", "ce674c1a55c6e0ef", "fec59e2ca7c81cab", "f78fdc592a1d0ba6"}


def patch_worker(path, fields, notes, show):
    text = path.read_text()
    if "kitstartup.RunWorker" in text or "startup.RunWorker" in text:
        return
    match = MAIN.search(text)
    problem = "manual: cmd/worker/main.go is customized; run the worker with server-kit/go/startup.RunWorker"
    if not match:
        notes.append(problem)
        return
    names = aliases(text)
    log = match["log"]

    def shape(part):
        code = normalize(re.sub(rf"\b{log}\b", "log", part), names)
        code = re.sub(r'"[^"]*worker started"', '"worker started"', code)
        code = code.replace(match["url"], "cfg.DatabaseURL").replace("workerPoolOptions(cfg)", "workerPoolOptions()")
        code = re.sub(r"\blog\.(\w+)Context\(\w+, ", r"log.\1(", code)
        return digest(code)

    shapes = [("open", shape(match["open"]), OPENS), ("rest", shape(match["rest"]), RESTS)]
    if show:
        print(" ".join(f"{part} {value}" for part, value, _ in shapes))
    if any(value not in known for _, value, known in shapes):
        notes.append(problem)
        return

    app = re.sub(r"^\t(?://[^\n]*\n\t)*workers := river\.NewWorkers\(\)\n", "", match["app"], flags=re.M)
    app = re.sub(r"\bworkers\b", "setup.River.Workers", app)
    app = re.sub(r"\bdbPool\b", "setup.DB", app)
    app = re.sub(r"^(?=.)", "\t\t", app.strip("\n") + "\n", flags=re.M)
    if re.search(r"\bos\.Exit\(|\bdefer\b|\bcancel\b", app):
        notes.append(problem)
        return
    returns_error = re.search(r"(?:err|Err) := worker\.RegisterProcessors\(", match["rest"])
    skip_check = "\t\t\tsetup.River.SkipUnknownJobCheck = true\n" if "SkipUnknownJobCheck: true" in match["rest"] else ""
    register = "\t\t\treturn worker.RegisterProcessors(setup.Engine, deps)\n" if returns_error else \
        "\t\t\tworker.RegisterProcessors(setup.Engine, deps)\n\t\t\treturn nil\n"
    pool = re.search(r"workerPoolOptions\((?:cfg)?\)", match["open"])[0]
    rows = "".join(f"\t\t\t{k}: {v},\n" for k, v in queue_fields(match["url"], pool, fields))
    context_name = "ctx" if re.search(r"\bctx\b", app) else "_"
    main = f"""func main() {{
{match["load"].rstrip()}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	// server-kit owns the pools, the River client, retention, event log
	// maintenance, and the drain at shutdown. This file only registers jobs.
	if err := kitstartup.RunWorker(ctx, kitstartup.WorkerOptions{{
		Queue: kitstartup.JobQueueOptions{{
{rows}		}},
		Logger: {log},
		Configure: func({context_name} context.Context, setup *kitstartup.JobSetup) error {{
{app}			setup.River.Queues = worker.DefaultQueueConfig(cfg)
			setup.River.PeriodicJobs = worker.PeriodicJobs(cfg)
{skip_check}{register}		}},
	}}); err != nil {{
		// The logger is asynchronous, so an exit can drop its last message.
		_, _ = fmt.Fprintf(os.Stderr, "worker failed: %v\\n", err)
		cancel()
		os.Exit(1) //nolint:gocritic // cancel ran above
	}}
}}
"""
    before, text = text, text[: match.start()] + main + text[match.end():]
    needed = [('\t"fmt"\n', "fmt."), (f'\tkitstartup "{KIT}startup"\n', "kitstartup.")]
    write(path, replace_imports(before, text, needed))
    notes.append("cmd/worker runs through server-kit/go/startup")


def write(path, text):
    temporary = path.with_name(path.name + ".foundation-tmp")
    temporary.write_text(text)
    temporary.replace(path)


def main():
    project, show = Path(sys.argv[1]), "--digests" in sys.argv[2:]
    # A partial update can run before the vendored server-kit has the wiring.
    if not (project / "foundation/server-kit/go/startup/jobs.go").is_file():
        return
    fields, notes = config_type(project), []
    worker = project / "cmd/worker/main.go"
    if worker.is_file():
        patch_worker(worker, fields, notes, show)
    startup = project / "internal/startup/dependencies.go"
    if startup.is_file():
        patch_startup(startup, fields, notes, show)
    print("\n".join(notes))


if __name__ == "__main__":
    main()
