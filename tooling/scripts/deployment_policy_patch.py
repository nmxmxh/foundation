#!/usr/bin/env python3
"""Point an application's config.go at the server-kit deployment policy.

The environment parser and the published-secret list used to be copied into each
config.go. This patch replaces those copies with calls to server-kit/go/security.
It keeps the local names, so call sites and tests do not change.

It prints one line for each change. A line that starts with "manual:" needs a
person: the code there does not have the shape that Foundation shipped.
"""

import hashlib
import re
import sys
from pathlib import Path

IMPORT = "github.com/nmxmxh/ovasabi_foundation/server-kit/go/security"
STOCK_PARSER = "65bdcb95e764d17da6cd6294a3e22ab7718cb991fbf9bf4de7ba5b909cf9bd66"
PUBLISHED = {
    '"dev-change-me"',
    '"change-this-to-a-secure-random-string-in-production"',
    '"test-secret-key"',
    '"Nx7Qk2vZpR8mYcJ4hLwT9sBdF3aVuGeHqMoI1jXnKrPyZ0AbCdEfSgUvWiOhLtMn"',
}
PARSER = re.compile(r"(?:^//[^\n]*\n)*^func normalizeEnv\(raw string\) \(string, error\) \{\n.*?^\}\n", re.M | re.S)
SECRETS = re.compile(r"(?:^//[^\n]*\n)*^var knownWeakJWTSecrets = map\[string\]struct\{\}\{\n(.*?)^\}\n", re.M | re.S)
ENTRY = re.compile(r'\s*("(?:[^"\\]|\\.)*"|\w+):\s*\{\},\s*(?://.*)?')

NEW_PARSER = """// normalizeEnv returns the canonical APP_ENV value and refuses an unknown one.
// server-kit owns the rule, so a Foundation update changes it here too.
func normalizeEnv(raw string) (string, error) {
	env, err := security.ParseDeploymentEnv(raw)
	return string(env), err
}
"""
NEW_SECRETS = """// knownWeakJWTSecrets are signing keys that are public knowledge. server-kit owns
// the shared list. Arguments are values that this application published itself.
var knownWeakJWTSecrets = security.PublishedJWTSecrets(%s)
"""


def patch_parser(text, notes):
    match = PARSER.search(text)
    if not match or "security.ParseDeploymentEnv" in match[0]:
        return text
    body = match[0][match[0].index("func normalizeEnv"):]
    if hashlib.sha256(body.encode()).hexdigest() != STOCK_PARSER:
        notes.append("manual: normalizeEnv is customized; make it call security.ParseDeploymentEnv")
        return text
    notes.append("config parses APP_ENV through server-kit")
    return text[: match.start()] + NEW_PARSER + text[match.end():]


def patch_secrets(text, notes):
    match = SECRETS.search(text)
    if not match:
        return text
    extra = []
    for line in match[1].splitlines():
        if not line.strip() or line.strip().startswith("//"):
            continue
        entry = ENTRY.fullmatch(line)
        if not entry:
            notes.append("manual: knownWeakJWTSecrets is customized; build it with security.PublishedJWTSecrets")
            return text
        if entry[1] not in PUBLISHED:
            extra.append(entry[1])
    notes.append("config reads published JWT secrets from server-kit")
    return text[: match.start()] + NEW_SECRETS % ", ".join(extra) + text[match.end():]


def fix_imports(text):
    match = re.search(r"^import \(\n(.*?)^\)\n", text, re.M | re.S)
    if not match:
        return None
    block, rest = match[1], text[match.end():]
    if f'"{IMPORT}"' not in block:
        if re.search(r"\bsecurity\s*(:=|=[^=])|\bsecurity\s+\"", text):
            return None
        block += ("" if "\n\n" in block else "\n") + f'\t"{IMPORT}"\n'
    for name in ("strings", "fmt"):
        if not re.search(rf"\b{name}\.", rest):
            block = re.sub(rf'^\t"{name}"\n', "", block, flags=re.M)
    return text[: match.start(1)] + block + text[match.end(1):]


def main():
    project = Path(sys.argv[1])
    config = project / "internal/config/config.go"
    policy = project / "foundation/server-kit/go/security/deployment.go"
    # A partial update can run before the vendored server-kit has the policy.
    if not config.is_file() or not policy.is_file():
        return
    before = config.read_text()
    notes = []
    after = patch_secrets(patch_parser(before, notes), notes)
    if after != before:
        after = fix_imports(after)
        if after is None:
            print("manual: config.go imports have an unknown shape; call server-kit/go/security by hand")
            return
        config.write_text(after)
    for note in notes:
        print(note)


if __name__ == "__main__":
    main()
