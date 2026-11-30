// Command vapidkeys generates a Web Push (VAPID) key pair.
//
//	go run github.com/nmxmxh/ovasabi_foundation/server-kit/go/adapter/pushx/cmd/vapidkeys -env-file .env
//
// With -env-file it fills WEB_PUSH_PUBLIC_KEY, WEB_PUSH_PRIVATE_KEY and
// WEB_PUSH_SUBJECT in that file, replacing empty entries and keeping a
// configured pair: rotating keys silently would unsubscribe every browser.
// Without it, it prints the three lines.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/nmxmxh/ovasabi_foundation/server-kit/go/adapter/pushx"
)

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdout, os.Stderr))
}

// runCLI parses flags, runs the command, and returns the process exit code.
func runCLI(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("vapidkeys", flag.ContinueOnError)
	flags.SetOutput(stderr)
	envFile := flags.String("env-file", "", "env file to fill (created if missing)")
	subject := flags.String("subject", "mailto:ops@example.com", "contact URL push services may use (mailto: or https:)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if err := run(stdout, *envFile, *subject); err != nil {
		_, _ = fmt.Fprintln(stderr, "vapidkeys:", err)
		return 1
	}
	return 0
}

func run(stdout io.Writer, envFile, subject string) error {
	public, private, err := pushx.GenerateVAPIDKeys()
	if err != nil {
		return err
	}
	if !(pushx.WebPushConfig{PublicKey: public, PrivateKey: private, Subject: subject}).Valid() {
		return fmt.Errorf("subject %q must be a mailto: address or an https URL", subject)
	}
	values := map[string]string{"WEB_PUSH_PUBLIC_KEY": public, "WEB_PUSH_PRIVATE_KEY": private, "WEB_PUSH_SUBJECT": subject}
	order := []string{"WEB_PUSH_PUBLIC_KEY", "WEB_PUSH_PRIVATE_KEY", "WEB_PUSH_SUBJECT"}
	if envFile == "" {
		for _, k := range order {
			if _, err := fmt.Fprintf(stdout, "%s=%s\n", k, values[k]); err != nil {
				return err
			}
		}
		return nil
	}
	lines, err := readLines(envFile)
	if err != nil {
		return err
	}
	existing := map[string]int{}
	for i, line := range lines {
		if k, v, ok := strings.Cut(line, "="); ok && values[strings.TrimSpace(k)] != "" {
			existing[strings.TrimSpace(k)] = i
			if strings.TrimSpace(k) == "WEB_PUSH_PRIVATE_KEY" && strings.TrimSpace(v) != "" {
				_, err := fmt.Fprintln(stdout, "WEB_PUSH_PRIVATE_KEY is already set in", envFile, "- keeping the existing pair.")
				return err
			}
		}
	}
	for _, k := range order {
		if i, ok := existing[k]; ok {
			lines[i] = k + "=" + values[k]
		} else {
			lines = append(lines, k+"="+values[k])
		}
	}
	if err := os.WriteFile(envFile, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "Wrote a new Web Push key pair to %s.\nWEB_PUSH_PUBLIC_KEY=%s\n", envFile, public)
	return err
}

func readLines(path string) ([]string, error) {
	// #nosec G304 -- path is the operator-supplied env file flag in the CLI.
	f, err := os.Open(filepath.Clean(path))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	scanErr := scanner.Err()
	if closeErr := f.Close(); scanErr == nil {
		scanErr = closeErr
	}
	return lines, scanErr
}
