#!/usr/bin/env python3
"""Contract for tooling/scripts/deployment_policy_patch.py."""

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PATCH = ROOT / "tooling/scripts/deployment_policy_patch.py"

PARSER = '''func normalizeEnv(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "production", "prod":
		return "production", nil
	default:
		return "", fmt.Errorf("APP_ENV %q is not a recognized environment", raw)
	}
}
'''
SECRETS = '''// The old comment.
var knownWeakJWTSecrets = map[string]struct{}{
	"dev-change-me": {},
	// A value that this application published.
	devJWTSecret: {},
	"app-value":  {}, // compose default
}
'''


def config(parser=PARSER, secrets=SECRETS, imports='import (\n\t"fmt"\n\t"os"\n\t"strings"\n)\n'):
    return f"package config\n\n{imports}\nvar home = os.Getenv(\"HOME\")\n\n{secrets}\n{parser}"


class DeploymentPolicyPatchTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.app = Path(self.tmp.name)
        self.file = self.app / "internal/config/config.go"
        self.policy = self.app / "foundation/server-kit/go/security/deployment.go"
        for path in (self.file, self.policy):
            path.parent.mkdir(parents=True)
        self.policy.touch()

    def run_patch(self, text):
        self.file.write_text(text)
        out = subprocess.run([sys.executable, "-I", str(PATCH), str(self.app)], capture_output=True, text=True, check=True)
        return out.stdout, self.file.read_text()

    def test_secret_list_keeps_only_application_values(self):
        out, text = self.run_patch(config())
        self.assertIn('security.PublishedJWTSecrets(devJWTSecret, "app-value")', text)
        self.assertNotIn("dev-change-me", text)
        self.assertIn("ovasabi_foundation/server-kit/go/security", text)
        self.assertIn("reads published JWT secrets", out)

    def test_customized_parser_is_reported_and_kept(self):
        out, text = self.run_patch(config())
        self.assertIn("manual: normalizeEnv is customized", out)
        self.assertIn(PARSER, text)
        self.assertIn('"strings"', text)

    def test_unknown_secret_shape_is_reported_and_kept(self):
        custom = SECRETS.replace("devJWTSecret: {},", "build(1): {},")
        out, text = self.run_patch(config(secrets=custom))
        self.assertIn("manual: knownWeakJWTSecrets is customized", out)
        self.assertIn(custom, text)

    def test_second_run_changes_nothing(self):
        _, first = self.run_patch(config())
        _, second = self.run_patch(first)
        self.assertEqual(first, second)

    def test_old_vendored_server_kit_is_left_alone(self):
        self.policy.unlink()
        out, text = self.run_patch(config())
        self.assertEqual((out, text), ("", config()))

    def test_import_name_conflict_is_reported_and_kept(self):
        text = config(imports='import (\n\t"os"\n\n\tsecurity "example.invalid/other"\n)\n')
        out, after = self.run_patch(text)
        self.assertIn("manual: config.go imports", out)
        self.assertEqual(after, text)

    def test_shipped_parser_becomes_a_delegate(self):
        # The digest pins the parser that Foundation shipped, read here from history.
        old = subprocess.run(["git", "-C", str(ROOT), "show", "23571f0:templates/backend/internal/config/config.go"], capture_output=True, text=True, check=False).stdout
        if "func normalizeEnv(" not in old:
            self.skipTest("the shipped parser is not in this clone's history")
        out, text = self.run_patch(old)
        self.assertIn("parses APP_ENV through server-kit", out)
        self.assertIn("security.ParseDeploymentEnv(raw)", text)
        self.assertNotIn("manual:", out)


if __name__ == "__main__":
    unittest.main()
