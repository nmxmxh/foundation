package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/adapter/pushx"
)

func TestFillsEmptyEntriesAndKeepsAConfiguredPair(t *testing.T) {
	env := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(env, []byte("APP_ENV=development\nWEB_PUSH_PUBLIC_KEY=\nWEB_PUSH_PRIVATE_KEY=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(io.Discard, env, "mailto:ops@example.com"); err != nil {
		t.Fatal(err)
	}
	first, _ := os.ReadFile(env)
	values := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(string(first)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		if _, seen := values[k]; seen {
			t.Fatalf("%s written twice:\n%s", k, first)
		}
		values[k] = v
	}
	if values["APP_ENV"] != "development" || !(pushx.WebPushConfig{PublicKey: values["WEB_PUSH_PUBLIC_KEY"], PrivateKey: values["WEB_PUSH_PRIVATE_KEY"], Subject: values["WEB_PUSH_SUBJECT"]}).Valid() {
		t.Fatalf("env file =\n%s", first)
	}
	if err := run(io.Discard, env, "mailto:ops@example.com"); err != nil {
		t.Fatal(err)
	}
	if second, _ := os.ReadFile(env); string(second) != string(first) {
		t.Error("a configured pair was rotated")
	}
	if err := run(io.Discard, filepath.Join(t.TempDir(), "new.env"), "ftp://nope"); err == nil {
		t.Error("an invalid subject was accepted")
	}
}

func TestRunCLIPrintsAPairWithoutAnEnvFile(t *testing.T) {
	var stdout, stderr strings.Builder
	if code := runCLI([]string{"-subject", "https://example.com/contact"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	values := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout.String()), "\n") {
		k, v, _ := strings.Cut(line, "=")
		values[k] = v
	}
	if !(pushx.WebPushConfig{PublicKey: values["WEB_PUSH_PUBLIC_KEY"], PrivateKey: values["WEB_PUSH_PRIVATE_KEY"], Subject: values["WEB_PUSH_SUBJECT"]}).Valid() {
		t.Fatalf("printed pair is not valid:\n%s", stdout.String())
	}
}

func TestRunCLICreatesAMissingEnvFile(t *testing.T) {
	env := filepath.Join(t.TempDir(), "fresh.env")
	var stdout strings.Builder
	if code := runCLI([]string{"-env-file", env}, &stdout, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	info, err := os.Stat(env)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("env file mode = %v, want 0600 for a private key", info.Mode().Perm())
	}
	if !strings.Contains(stdout.String(), "Wrote a new Web Push key pair") {
		t.Fatalf("stdout = %q", stdout.String())
	}
}

func TestRunCLIErrors(t *testing.T) {
	var stderr strings.Builder
	if code := runCLI([]string{"-no-such-flag"}, io.Discard, &stderr); code != 2 {
		t.Fatalf("bad flag exit = %d, want 2", code)
	}
	stderr.Reset()
	if code := runCLI([]string{"-subject", "ftp://nope"}, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "vapidkeys:") {
		t.Fatalf("bad subject exit = %d, stderr %q", code, stderr.String())
	}
	// A directory opens, but reading it fails.
	if err := run(io.Discard, t.TempDir(), "mailto:ops@example.com"); err == nil {
		t.Fatal("want error when the env file is a directory")
	}
	// A file under a missing directory cannot be written.
	if err := run(io.Discard, filepath.Join(t.TempDir(), "missing", ".env"), "mailto:ops@example.com"); err == nil {
		t.Fatal("want error when the env file cannot be written")
	}
	unreadable := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(unreadable, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if err := run(io.Discard, unreadable, "mailto:ops@example.com"); err == nil {
			t.Fatal("want error when the env file cannot be opened")
		}
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestRunReportsStdoutWriteFailures(t *testing.T) {
	if err := run(failingWriter{}, "", "mailto:ops@example.com"); err == nil {
		t.Fatal("want error when printing the pair fails")
	}
	if err := run(failingWriter{}, filepath.Join(t.TempDir(), ".env"), "mailto:ops@example.com"); err == nil {
		t.Fatal("want error when printing the summary fails")
	}
}
