package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxseal/internal/browser"
	"github.com/colespringer/waxseal/internal/minter"
	"github.com/spf13/cobra"
)

func TestCommandTree(t *testing.T) {
	root := newRootCmd()
	have := map[string]bool{}
	for _, c := range root.Commands() {
		have[c.Name()] = true
	}
	for _, want := range []string{"server", "doctor", "get-pot", "ping"} {
		if !have[want] {
			t.Errorf("missing subcommand %q", want)
		}
	}
}

// TestGenerateRequiresBinding pins that generate mode without -c prints "{}"
// and fails before launching a browser.
func TestGenerateRequiresBinding(t *testing.T) {
	root := newRootCmd()
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs([]string{})
	if err := root.Execute(); err == nil {
		t.Error("expected an error when --content-binding is missing")
	}
	if out.String() != "{}\n" {
		t.Errorf("stdout = %q, want %q", out.String(), "{}\n")
	}
}

// TestGenerateShorthandEqualsIsUsageError pins that "-c=" is a usage error:
// pflag reads it as "=", which would otherwise be minted as a binding.
func TestGenerateShorthandEqualsIsUsageError(t *testing.T) {
	code, stdout, stderr := runCLI("-c=")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if stdout != "{}\n" {
		t.Errorf("stdout = %q, want %q (the bgutil contract holds for every failure)", stdout, "{}\n")
	}
	if !strings.Contains(stderr, "-c=") {
		t.Errorf("stderr = %q, want it to name the shorthand form", stderr)
	}
}

// A one-shot mint logs at warn, so an ignored WAXSEAL_UA_HINTS reaches stderr.
// internal/browser warns once per process (sync.Once), so this must stay the
// only test in the package that triggers that warning.
func TestGenerateWarnsAtDefaultLevel(t *testing.T) {
	t.Setenv("WAXSEAL_CHROME_BIN", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("WAXSEAL_UA_HINTS", "banana")
	code, _, stderr := runCLI("-c", "aqz-KE-bpKQ")
	if code != 1 {
		t.Errorf("exit = %d, want 1 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stderr, "ignoring WAXSEAL_UA_HINTS") {
		t.Errorf("stderr = %q, want the ignored-variable warning. "+
			"internal/browser guards it with a process-wide sync.Once, so if another "+
			"test in this package now sets an unrecognized WAXSEAL_UA_HINTS, it spent "+
			"the warning before this ran", stderr)
	}
}

func TestBuildLogger(t *testing.T) {
	if buildLogger("debug", &bytes.Buffer{}) == nil {
		t.Error("buildLogger returned nil")
	}
}

// runCLI executes a command and captures its output.
func runCLI(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = execute(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestExecuteUsageErrors(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStderr string
	}{
		{"unknown root flag", []string{"--bogusflag"}, 2, "waxseal: "},
		{"unknown flag on ping", []string{"ping", "--port", "4420"}, 2, "waxseal: "},
		// A stray subcommand reaches the root NoArgs validator because the root has RunE.
		{"unknown subcommand", []string{"bogussubcmd"}, 2, "waxseal: "},
		{"missing video id", []string{"player-context"}, 2, "provide a video ID"},
		{"URL via --video", []string{"player-context", "--video", "https://youtu.be/x"}, 2, "not a URL"},
		{"URL positional", []string{"player-context", "https://youtu.be/x"}, 2, "not a URL"},
		// newRootCmd initializes Cobra's completion commands before wrapping validators.
		{"too many args to completion", []string{"completion", "bash", "extra"}, 2, "waxseal: "},
		// Help and completion reject bad input with exit 2 like the other commands.
		{"unknown help topic", []string{"help", "frobnicate"}, 2, "waxseal: "},
		{"help with a trailing word", []string{"help", "server", "extra"}, 2, "waxseal: "},
		{"unknown completion shell", []string{"completion", "not-a-shell"}, 2, "waxseal: "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := runCLI(tt.args...)
			if code != tt.wantCode {
				t.Errorf("exit = %d, want %d (stderr=%q)", code, tt.wantCode, stderr)
			}
			if !strings.Contains(stderr, tt.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tt.wantStderr)
			}
		})
	}
}

// TestHelpCompletionExitZero keeps valid help and completion invocations on
// exit 0 while invalid inputs use the normal usage-error path.
func TestHelpCompletionExitZero(t *testing.T) {
	for _, args := range [][]string{
		{"help"},               // root help
		{"help", "server"},     // help for a real subcommand
		{"completion"},         // runnable parent prints instructions
		{"completion", "bash"}, // a valid shell generates a script
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			code, _, stderr := runCLI(args...)
			if code != 0 {
				t.Errorf("exit = %d, want 0 (stderr=%q)", code, stderr)
			}
		})
	}
}

// A missing -c argument must preserve the bgutil failure response.
func TestExecuteMissingBinding(t *testing.T) {
	code, stdout, stderr := runCLI()
	if code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
	if stdout != "{}\n" {
		t.Errorf("stdout = %q, want %q", stdout, "{}\n")
	}
	if !strings.Contains(stderr, "content-binding (-c) is required") {
		t.Errorf("stderr = %q, want the content-binding message", stderr)
	}
}

// Control characters in -c are rejected before the browser starts, and failures
// still return the bgutil empty-object response.
func TestGenerateRejectsControlChars(t *testing.T) {
	code, stdout, stderr := runCLI("-c", "a\x7fb") // a literal DEL byte
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if stdout != "{}\n" {
		t.Errorf("stdout = %q, want %q", stdout, "{}\n")
	}
	if !strings.Contains(stderr, "control characters") {
		t.Errorf("stderr = %q, want the control-characters message", stderr)
	}
}

func TestGetPotContentBindingTooLong(t *testing.T) {
	over := strings.Repeat("a", browser.MaxContentBindingBytes+1)
	code, stdout, stderr := runCLI("get-pot", "-c", over)
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if stdout != "{}\n" {
		t.Errorf("stdout = %q, want %q (bgutil contract)", stdout, "{}\n")
	}
	if !strings.Contains(stderr, "too long") {
		t.Errorf("stderr = %q, want it to mention the over-length binding", stderr)
	}
}

func TestBindListener(t *testing.T) {
	// Port 0 asks the operating system to assign an available port.
	ln, err := bindListener("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("bindListener(0) error = %v, want nil", err)
	}
	defer ln.Close()
	if port := ln.Addr().(*net.TCPAddr).Port; port == 0 {
		t.Error("bindListener(0) returned port 0, want an OS-assigned port")
	}

	// Out-of-range ports are usage errors and do not bind a socket.
	for _, port := range []int{-1, 99999999} {
		l, err := bindListener("127.0.0.1", port)
		if l != nil {
			l.Close()
			t.Errorf("bindListener(%d) returned a listener, want nil", port)
		}
		if _, ok := errors.AsType[*usageError](err); !ok {
			t.Errorf("bindListener(%d) error = %v (%T), want *usageError", port, err, err)
		}
	}

	// An unavailable port is a runtime error, not a usage error.
	taken := ln.Addr().(*net.TCPAddr).Port
	if l, err := bindListener("127.0.0.1", taken); err == nil {
		l.Close()
		t.Fatal("bindListener on an in-use port = nil error, want an address-in-use error")
	} else if _, ok := errors.AsType[*usageError](err); ok {
		t.Errorf("in-use bind error is *usageError, want a runtime error (exit 1)")
	}
}

func TestBindListenerBracketedIPv6(t *testing.T) {
	l, err := bindListener("[::1]", 0)
	if err != nil {
		t.Skipf("IPv6 loopback unavailable: %v", err)
	}
	defer l.Close()
	if ip := l.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		t.Errorf("bindListener(\"[::1]\") bound %v, want an IPv6 loopback address", ip)
	}
}

// The listener's own address is what decides exposure: "LOCALHOST" and a host
// name both resolve before the bind, and 0.0.0.0 binds dual-stack.
func TestIsExposedAddr(t *testing.T) {
	addr := func(ip string) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 4416} }
	for _, ip := range []string{"127.0.0.1", "127.0.1.1", "::1"} {
		if isExposedAddr(addr(ip)) {
			t.Errorf("isExposedAddr(%q) = true, want false (loopback)", ip)
		}
	}
	for _, ip := range []string{"0.0.0.0", "::", "192.168.1.5", "2001:db8::1"} {
		if !isExposedAddr(addr(ip)) {
			t.Errorf("isExposedAddr(%q) = false, want true (exposed)", ip)
		}
	}
}

// TestWarnKeylessExposure checks that the guest-identity warning is emitted only
// for keyless daemons bound to an exposed address, and that it names the address
// the daemon actually bound.
func TestWarnKeylessExposure(t *testing.T) {
	cases := []struct {
		keyed    bool
		ip       string
		wantWarn bool
	}{
		{false, "0.0.0.0", true},    // keyless and exposed
		{false, "::", true},         // keyless and exposed through IPv6 any
		{false, "127.0.0.1", false}, // loopback stays local
		{false, "::1", false},       // IPv6 loopback stays local
		{true, "0.0.0.0", false},    // keys protect exposed hosts
	}
	for _, tt := range cases {
		var buf bytes.Buffer
		a := &net.TCPAddr{IP: net.ParseIP(tt.ip), Port: 4416}
		warnKeylessExposure(slog.New(slog.NewTextHandler(&buf, nil)), tt.keyed, a)
		warned := strings.Contains(buf.String(), "keyless daemon exposes")
		if warned != tt.wantWarn {
			t.Errorf("warnKeylessExposure(keyed=%v, addr=%q): warned=%v, want %v (log=%q)",
				tt.keyed, tt.ip, warned, tt.wantWarn, buf.String())
		}
		if warned && !strings.Contains(buf.String(), "addr="+a.String()) {
			t.Errorf("log = %q, want it to name the bound address", buf.String())
		}
	}
}

// clearServerEnv unsets every environment variable the server command reads, so
// a test sees only what it passes. Emptying them would not do: an empty
// WAXSEAL_STREAMING_MAX_AGE disables recycling instead of meaning unset.
func clearServerEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"WAXSEAL_STREAMING_MAX_AGE", "WAXSEAL_REPORT_DEBOUNCE", "WAXSEAL_SHUTDOWN_TIMEOUT",
		"WAXSEAL_MINT_SEPARATION", "WAXSEAL_IDLE_TIMEOUT",
		"WAXSEAL_TENANT_KEYS", "WAXSEAL_TENANT_KEYS_FILE",
		"WAXSEAL_METRICS_KEY", "WAXSEAL_METRICS_KEY_FILE",
	} {
		// t.Setenv has no unset form, but it is what records the restore and marks
		// the test as unsafe for t.Parallel, so it runs first and the unset follows.
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
}

// keyFile writes content to a scratch file and returns its path.
func keyFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return path
}

func TestServerInvalidPortUsageError(t *testing.T) {
	clearServerEnv(t)
	code, stdout, stderr := runCLI("server", "--port", "99999999")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stderr, "invalid --port") {
		t.Errorf("stderr = %q, want it to mention the invalid port", stderr)
	}
	// The port is validated before any setting is announced, so the refusal is
	// the first log line.
	first, _, _ := strings.Cut(stdout, "\n")
	if !strings.Contains(first, "startup: invalid configuration") {
		t.Errorf("first log line = %q, want the configuration refusal", first)
	}
	if before, _, found := strings.Cut(stdout, "startup: invalid configuration"); found && strings.Contains(before, "streaming-max-age set") {
		t.Errorf("log = %q, want no settings announced before the refusal", stdout)
	}
}

// Invalid tenant-key configurations are usage errors. Error messages must not
// reveal API keys.
func TestServerInvalidTenantKeysUsageError(t *testing.T) {
	clearServerEnv(t)
	for _, tc := range []struct {
		name, keys, wantMsg string
	}{
		{"all empty keys", "alice=,bob=", "empty key"},
		{"dropped pair", "alice=KEYA, bob=", "empty key"},
		{"duplicate key", "alice=KEYA, bob=KEYA", "duplicate API key"},
		{"duplicate label", "alice=KEYA, alice=KEYB", "duplicate tenant label"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCLI("server", "--tenant-keys", tc.keys)
			if code != 2 {
				t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
			}
			if !strings.Contains(stderr, tc.wantMsg) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, tc.wantMsg)
			}
			if strings.Contains(stderr, "KEYA") || strings.Contains(stderr, "KEYB") {
				t.Errorf("stderr leaks key material: %q", stderr)
			}
		})
	}
}

// The metrics access flags parse on the server command.
func TestServerMetricsFlagsParse(t *testing.T) {
	c := newServerCmd()
	if err := c.ParseFlags([]string{"--metrics-public", "--metrics-key", "OPSKEY"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if pub, _ := c.Flags().GetBool("metrics-public"); !pub {
		t.Error("--metrics-public did not parse to true")
	}
	if mk, _ := c.Flags().GetString("metrics-key"); mk != "OPSKEY" {
		t.Errorf("--metrics-key = %q, want OPSKEY", mk)
	}
}

// A --metrics-key equal to a tenant key is a usage error (exit 2). The message
// names the colliding tenant label and never leaks key material.
func TestServerMetricsKeyCollisionUsageError(t *testing.T) {
	clearServerEnv(t)
	code, _, stderr := runCLI("server", "--tenant-keys", "alice=KEYA,bob=KEYB", "--metrics-key", "KEYA")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stderr, "metrics key collides") {
		t.Errorf("stderr = %q, want it to mention the collision", stderr)
	}
	if !strings.Contains(stderr, "alice") {
		t.Errorf("stderr = %q, want it to name the colliding tenant label", stderr)
	}
	if strings.Contains(stderr, "KEYA") || strings.Contains(stderr, "KEYB") {
		t.Errorf("stderr leaks key material: %q", stderr)
	}
}

// Tenant keys come from a flag, a file flag, or either environment variable,
// flags outranking envs; a tier that sets both its value and its file is
// refused. The key material repeats a label, so reading a source fails with an
// exit-2 refusal naming the source and the label before anything binds or
// launches.
func TestServerTenantKeySources(t *testing.T) {
	clearServerEnv(t)
	const (
		fromA = "dupA=K1,dupA=K2" // parses to: duplicate tenant label "dupA"
		fromB = "dupB=K1,dupB=K2"
	)
	for _, tc := range []struct {
		name    string
		args    []string
		env     map[string]string
		file    string // written to a scratch file the args or env may name
		want    []string
		notWant []string
	}{
		{
			name: "the flag is read",
			args: []string{"--tenant-keys", fromA},
			want: []string{`--tenant-keys: duplicate tenant label "dupA"`},
		},
		{
			name: "the file flag is read",
			file: fromA,
			args: []string{"--tenant-keys-file", "$FILE"},
			want: []string{`--tenant-keys-file: duplicate tenant label "dupA"`},
		},
		{
			name: "the value env is read",
			env:  map[string]string{"WAXSEAL_TENANT_KEYS": fromA},
			want: []string{`WAXSEAL_TENANT_KEYS: duplicate tenant label "dupA"`},
		},
		{
			name: "the file env is read",
			file: fromA,
			env:  map[string]string{"WAXSEAL_TENANT_KEYS_FILE": "$FILE"},
			want: []string{`WAXSEAL_TENANT_KEYS_FILE: duplicate tenant label "dupA"`},
		},
		{
			name:    "a flag outranks an env",
			args:    []string{"--tenant-keys", fromA},
			env:     map[string]string{"WAXSEAL_TENANT_KEYS": fromB},
			want:    []string{"dupA"},
			notWant: []string{"dupB"},
		},
		{
			// A compose file that leaves a variable blank has said nothing, so the
			// file beside it wins instead of colliding with it.
			name: "a blank value env leaves the file env alone",
			file: fromA,
			env:  map[string]string{"WAXSEAL_TENANT_KEYS": "", "WAXSEAL_TENANT_KEYS_FILE": "$FILE"},
			want: []string{`WAXSEAL_TENANT_KEYS_FILE: duplicate tenant label "dupA"`},
		},
		{
			name: "a trailing newline is not part of the value",
			file: fromA + "\n",
			args: []string{"--tenant-keys-file", "$FILE"},
			want: []string{`duplicate tenant label "dupA"`},
		},
		{
			name: "the flag and its file are mutually exclusive",
			file: fromB,
			args: []string{"--tenant-keys", fromA, "--tenant-keys-file", "$FILE"},
			want: []string{"--tenant-keys", "--tenant-keys-file", "mutually exclusive"},
		},
		{
			name: "the two envs are mutually exclusive",
			file: fromB,
			env:  map[string]string{"WAXSEAL_TENANT_KEYS": fromA, "WAXSEAL_TENANT_KEYS_FILE": "$FILE"},
			want: []string{"WAXSEAL_TENANT_KEYS", "WAXSEAL_TENANT_KEYS_FILE", "mutually exclusive"},
		},
		{
			name: "an empty file is refused",
			file: "\n",
			args: []string{"--tenant-keys-file", "$FILE"},
			want: []string{"--tenant-keys-file", "is empty", "$FILE"},
		},
		{
			// Whitespace is the same nothing a blank variable is, so the file
			// beside it still wins.
			name: "a whitespace-only value env counts as unset",
			file: fromA,
			env:  map[string]string{"WAXSEAL_TENANT_KEYS": "  ", "WAXSEAL_TENANT_KEYS_FILE": "$FILE"},
			want: []string{`WAXSEAL_TENANT_KEYS_FILE: duplicate tenant label "dupA"`},
		},
		{
			// A flag the operator typed is a choice, so a blank one is loud
			// rather than a silent fall-through to the environment.
			name: "a blank value flag is refused",
			args: []string{"--tenant-keys", ""},
			want: []string{"--tenant-keys is empty"},
		},
		{
			name:    "a blank value flag does not silently win over the env",
			args:    []string{"--tenant-keys", " "},
			env:     map[string]string{"WAXSEAL_TENANT_KEYS": fromB},
			want:    []string{"--tenant-keys is empty"},
			notWant: []string{"dupB"},
		},
		{
			// Only an unset source means keyless: a value with no entry was
			// meant to key the daemon, whichever source carried it.
			name: "a flag holding only separators is refused",
			args: []string{"--tenant-keys", ","},
			want: []string{"--tenant-keys: tenant keys contain no entries"},
		},
		{
			name: "a value env holding only separators is refused",
			env:  map[string]string{"WAXSEAL_TENANT_KEYS": ","},
			want: []string{"WAXSEAL_TENANT_KEYS: tenant keys contain no entries"},
		},
		{
			name: "a key file holding only separators is refused",
			file: ",\n,\n",
			args: []string{"--tenant-keys-file", "$FILE"},
			want: []string{"--tenant-keys-file: tenant keys contain no entries"},
		},
		{
			name: "a flag holding only a byte-order mark is refused",
			args: []string{"--tenant-keys", "\ufeff"},
			want: []string{"--tenant-keys: tenant keys contain no entries"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runKeySourceCase(t, "K1", "K2", tc.file, tc.args, tc.env, tc.want, tc.notWant)
		})
	}
}

// The metrics key comes from the same four sources. Each arm's key collides
// with a tenant key, and the refusal naming that tenant shows which source was
// read; nothing else reveals the value without serving traffic.
func TestServerMetricsKeySources(t *testing.T) {
	clearServerEnv(t)
	const tenants = "alice=KEYA,bob=KEYB"
	for _, tc := range []struct {
		name    string
		args    []string
		env     map[string]string
		file    string
		want    []string
		notWant []string
	}{
		{
			name: "the flag is read",
			args: []string{"--metrics-key", "KEYA"},
			want: []string{"metrics key collides", "alice"},
		},
		{
			name: "the file flag is read",
			file: "KEYB",
			args: []string{"--metrics-key-file", "$FILE"},
			want: []string{"metrics key collides", "bob"},
		},
		{
			name: "the value env is read",
			env:  map[string]string{"WAXSEAL_METRICS_KEY": "KEYA"},
			want: []string{"metrics key collides", "alice"},
		},
		{
			name: "the file env is read",
			file: "KEYB",
			env:  map[string]string{"WAXSEAL_METRICS_KEY_FILE": "$FILE"},
			want: []string{"metrics key collides", "bob"},
		},
		{
			name:    "a flag outranks an env",
			args:    []string{"--metrics-key", "KEYA"},
			env:     map[string]string{"WAXSEAL_METRICS_KEY": "KEYB"},
			want:    []string{"alice"},
			notWant: []string{"bob"},
		},
		{
			// The collision is an exact match, so it fires only once the BOM
			// and the whitespace are stripped.
			name: "surrounding whitespace and a BOM are not part of the value",
			file: "\ufeff  KEYA\n",
			args: []string{"--metrics-key-file", "$FILE"},
			want: []string{"metrics key collides", "alice"},
		},
		{
			name: "the flag and its file are mutually exclusive",
			file: "KEYB",
			args: []string{"--metrics-key", "KEYA", "--metrics-key-file", "$FILE"},
			want: []string{"--metrics-key", "--metrics-key-file", "mutually exclusive"},
		},
		{
			name: "the two envs are mutually exclusive",
			file: "KEYB",
			env:  map[string]string{"WAXSEAL_METRICS_KEY": "KEYA", "WAXSEAL_METRICS_KEY_FILE": "$FILE"},
			want: []string{"WAXSEAL_METRICS_KEY", "WAXSEAL_METRICS_KEY_FILE", "mutually exclusive"},
		},
		{
			name: "an empty file is refused",
			file: "  \n",
			args: []string{"--metrics-key-file", "$FILE"},
			want: []string{"--metrics-key-file", "is empty", "$FILE"},
		},
		{
			// Trimming is applied to every source, not only to a file.
			name: "the flag value is trimmed",
			args: []string{"--metrics-key", " KEYA "},
			want: []string{"metrics key collides", "alice"},
		},
		{
			name: "a metrics key with whitespace inside is refused",
			args: []string{"--metrics-key", "KE YA"},
			want: []string{"metrics key", "whitespace"},
		},
		{
			name: "a blank metrics key flag is refused",
			args: []string{"--metrics-key", ""},
			want: []string{"--metrics-key is empty"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"--tenant-keys", tenants}, tc.args...)
			runKeySourceCase(t, "KEYA", "KEYB", tc.file, args, tc.env, tc.want, tc.notWant)
		})
	}
}

// runKeySourceCase runs one key-source arm. "$FILE" in args, env, and want is
// replaced with the scratch file's path. Every arm must exit 2 and keep key
// material off stderr.
func runKeySourceCase(t *testing.T, secretA, secretB, file string, args []string, env map[string]string, want, notWant []string) {
	t.Helper()
	path := ""
	if file != "" {
		path = keyFile(t, file)
	}
	fill := func(s string) string { return strings.ReplaceAll(s, "$FILE", path) }
	for name, value := range env {
		t.Setenv(name, fill(value))
	}
	// An arm the command wrongly accepts then fails at the browser launch
	// instead of serving on the default port until the test times out.
	t.Setenv("WAXSEAL_CHROME_BIN", filepath.Join(t.TempDir(), "missing"))
	cmdArgs := []string{"server", "--port", "0"}
	for _, a := range args {
		cmdArgs = append(cmdArgs, fill(a))
	}

	code, _, stderr := runCLI(cmdArgs...)
	if code != 2 {
		t.Fatalf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	for _, w := range want {
		if !strings.Contains(stderr, fill(w)) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, fill(w))
		}
	}
	for _, w := range notWant {
		if strings.Contains(stderr, w) {
			t.Errorf("stderr = %q, want it not to name %q: the other source won", stderr, w)
		}
	}
	for _, secret := range []string{secretA, secretB} {
		if strings.Contains(stderr, secret) {
			t.Errorf("stderr leaks key material: %q", stderr)
		}
	}
}

func TestValidateLandingVideo(t *testing.T) {
	for _, ok := range []string{browser.DefaultVideo, "aqz-KE-bpKQ", "abc123"} {
		if err := validateLandingVideo(ok); err != nil {
			t.Errorf("validateLandingVideo(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{"https://youtu.be/x", "@@invalid@@", ""} {
		err := validateLandingVideo(bad)
		if err == nil {
			t.Errorf("validateLandingVideo(%q) = nil, want a usage error", bad)
		}
		if got := exitCodeFor(err); got != 2 {
			t.Errorf("validateLandingVideo(%q) exitCodeFor = %d, want 2", bad, got)
		}
	}
}

// Every command validates its landing video before launching Chromium.
func TestCommandsRejectInvalidLandingVideo(t *testing.T) {
	clearServerEnv(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"server", []string{"server", "--video", "@@invalid@@"}},
		{"doctor", []string{"doctor", "--video", "@@invalid@@"}},
		{"generate", []string{"get-pot", "-c", "vd", "--video", "@@invalid@@"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLI(tc.args...)
			if code != 2 {
				t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
			}
			if !strings.Contains(stderr, "video ID must contain") {
				t.Errorf("stderr = %q, want the invalid-video message", stderr)
			}
			if tc.name == "generate" && stdout != "{}\n" {
				t.Errorf("stdout = %q, want %q (bgutil contract)", stdout, "{}\n")
			}
		})
	}
}

func TestExitCodeFor(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{nil, 0},
		{&usageError{"bad"}, 2},
		{context.Canceled, 130},
		{browser.ErrUnplayable, 3},
		{&browser.UnplayableError{Status: "LOGIN_REQUIRED"}, 3},
		// A bot check shares LOGIN_REQUIRED with an age gate but is not a verdict on
		// the video, so it must not claim exit 3. It is an ordinary runtime failure.
		{&browser.BotCheckError{Status: "LOGIN_REQUIRED", Reason: "Sign in to confirm you're not a bot"}, 1},
		{errors.New("other"), 1},
	}
	for _, tt := range cases {
		if got := exitCodeFor(tt.err); got != tt.want {
			t.Errorf("exitCodeFor(%v) = %d, want %d", tt.err, got, tt.want)
		}
	}
}

func TestRenderError(t *testing.T) {
	var b bytes.Buffer
	renderError(&b, errors.New("waxseal: boom"))
	if got := b.String(); got != "waxseal: boom\n" { // existing prefix is not duplicated
		t.Errorf("renderError = %q, want %q", got, "waxseal: boom\n")
	}
	b.Reset()
	renderError(&b, &usageError{"bad flag"})
	if got := b.String(); got != "waxseal: bad flag\n" {
		t.Errorf("renderError = %q, want %q", got, "waxseal: bad flag\n")
	}
	// Wrapped internal errors may carry the prefix after a stage name.
	b.Reset()
	renderError(&b, fmt.Errorf("player-context: %w", errors.New("waxseal: video unplayable")))
	if got := b.String(); got != "waxseal: player-context: video unplayable\n" {
		t.Errorf("renderError did not collapse the inner prefix: %q", got)
	}
	// The DevTools layer's tag goes too, as the daemon drops it.
	b.Reset()
	renderError(&b, errors.New("waxseal: navigate landing page: cdp: navigate https://www.youtube.com/watch?v=aqz-KE-bpKQ: net::ERR_NAME_NOT_RESOLVED"))
	if got, want := b.String(), "waxseal: navigate landing page: navigate https://www.youtube.com/watch?v=aqz-KE-bpKQ: net::ERR_NAME_NOT_RESOLVED\n"; got != want {
		t.Errorf("renderError = %q, want %q", got, want)
	}
	b.Reset()
	renderError(&b, nil)
	if b.Len() != 0 {
		t.Errorf("renderError(nil) wrote %q", b.String())
	}
}

// TestMaybeWarnURLBinding checks that a URL-shaped content-binding warns on the
// writer (stderr in production) while a bare ID or visitor_data stays silent.
func TestMaybeWarnURLBinding(t *testing.T) {
	warns := []string{
		"https://youtube.com/watch?v=aqz-KE-bpKQ",
		"youtube.com/watch?v=aqz-KE-bpKQ", // scheme-less paste
		"youtu.be/aqz-KE-bpKQ",
	}
	for _, s := range warns {
		var b bytes.Buffer
		maybeWarnURLBinding(&b, s)
		if !strings.Contains(b.String(), "warning: content-binding") {
			t.Errorf("maybeWarnURLBinding(%q) = %q, want a warning", s, b.String())
		}
	}
	silent := []string{"aqz-KE-bpKQ", "CgtHQVZQX1lEMUJ3ayiIyLtBjIKCgJVUxIEGgAgVw", ""}
	for _, s := range silent {
		var b bytes.Buffer
		maybeWarnURLBinding(&b, s)
		if b.Len() != 0 {
			t.Errorf("maybeWarnURLBinding(%q) wrote %q, want silence", s, b.String())
		}
	}
}

// A deployment that still sets the retired WAXSEAL_MINT_SEPARATION is told it
// no longer does anything, and one that does not is told nothing.
func TestWarnRetiredEnv(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		warns     bool
	}{
		{name: "unset"},
		{name: "blank", env: "  "},
		{name: "set", env: "20s", warns: true},
		{name: "set to what used to be refused", env: "banana", warns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("WAXSEAL_MINT_SEPARATION", tc.env)
			var buf bytes.Buffer
			warnRetiredEnv(slog.New(slog.NewTextHandler(&buf, nil)))
			if got := strings.Contains(buf.String(), "WAXSEAL_MINT_SEPARATION is set but no longer used"); got != tc.warns {
				t.Errorf("warned = %v, want %v (log %q)", got, tc.warns, buf.String())
			}
		})
	}
}

// A TZ that names no timezone is said so at startup, since Chromium runs it as
// UTC; a zone, glibc's file form, or no TZ says nothing.
func TestWarnUnknownTimezone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the check runs on Linux, where Chromium's fallback to UTC was measured")
	}
	for _, tc := range []struct {
		name, tz string
		warns    bool
	}{
		{name: "empty"},
		{name: "a zone", tz: "America/Chicago"},
		{name: "glibc's file form", tz: ":/etc/localtime"},
		{name: "a misspelled zone", tz: "Asia/Tokio", warns: true},
		{name: "a space for an underscore", tz: "America/Los Angeles", warns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TZ", tc.tz)
			var buf bytes.Buffer
			warnUnknownTimezone(slog.New(slog.NewTextHandler(&buf, nil)))
			if got := strings.Contains(buf.String(), "level=WARN"); got != tc.warns {
				t.Errorf("warned = %v, want %v (log %q)", got, tc.warns, buf.String())
			}
		})
	}
}

// TestPingAddrSchemeGuard pins that the --addr guard is scheme-only: a doubled
// scheme is a usage error before any network call, while a youtube.com
// host:port passes the guard, which browser.LooksLikeWatchURL would reject.
func TestPingAddrSchemeGuard(t *testing.T) {
	if !hasScheme("http://h:1") {
		t.Error(`hasScheme("http://h:1") = false, want true (a scheme is rejected)`)
	}
	if hasScheme("youtube.com:4416") {
		t.Error(`hasScheme("youtube.com:4416") = true, want false (a host:port is not a URL)`)
	}
	// browser.LooksLikeWatchURL disagrees on the host:port, which is exactly why the
	// guard must not use it.
	if !browser.LooksLikeWatchURL("youtube.com:4416") {
		t.Error("expected browser.LooksLikeWatchURL to flag the youtube.com host (guard-separation invariant)")
	}
	if got := exitCodeFor(runPingGuard(t, "http://127.0.0.1:4416")); got != 2 {
		t.Errorf("ping --addr http://127.0.0.1:4416 exit = %d, want 2 (usage error at the scheme guard)", got)
	}
	if got := exitCodeFor(runPingGuard(t, "youtube.com:4416")); got == 2 {
		t.Errorf("ping --addr youtube.com:4416 exit = %d, want it past the scheme guard (not a usage error)", got)
	}
}

// runPingGuard runs runPing with a canceled context, so an address that clears
// the guards fails at once instead of dialing. It passes pingTimeout itself: no
// flags are bound here, and a zero budget is its own usage error.
func runPingGuard(t *testing.T, addr string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cmd := &cobra.Command{}
	cmd.SetContext(ctx)
	return runPing(cmd, &pingOpts{addr: addr, timeout: pingTimeout})
}

// resolveSMA binds the flag before resolving it so Changed reflects command-line
// input.
func resolveSMA(t *testing.T, flagArgs ...string) (time.Duration, error) {
	t.Helper()
	var o serverOpts
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().StringVar(&o.streamingMaxAge, "streaming-max-age", "", "")
	if err := cmd.ParseFlags(flagArgs); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	return resolveStreamingMaxAge(cmd, &o, slog.New(slog.DiscardHandler))
}

func TestResolveStreamingMaxAge(t *testing.T) {
	t.Run("default when unset", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_STREAMING_MAX_AGE")
		d, err := resolveSMA(t)
		if err != nil || d != streamingMaxAgeDefault {
			t.Fatalf("default = (%v, %v), want %v", d, err, streamingMaxAgeDefault)
		}
	})
	t.Run("env overrides default", func(t *testing.T) {
		t.Setenv("WAXSEAL_STREAMING_MAX_AGE", "10m")
		d, err := resolveSMA(t)
		if err != nil || d != 10*time.Minute {
			t.Fatalf("env = (%v, %v), want 10m", d, err)
		}
	})
	t.Run("flag overrides env", func(t *testing.T) {
		t.Setenv("WAXSEAL_STREAMING_MAX_AGE", "10m")
		d, err := resolveSMA(t, "--streaming-max-age", "2m")
		if err != nil || d != 2*time.Minute {
			t.Fatalf("flag>env = (%v, %v), want 2m", d, err)
		}
	})
	t.Run("zero disables", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_STREAMING_MAX_AGE")
		if d, err := resolveSMA(t, "--streaming-max-age", "0"); err != nil || d != 0 {
			t.Fatalf("0 = (%v, %v), want (0, nil)", d, err)
		}
	})
	t.Run("empty flag disables", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_STREAMING_MAX_AGE")
		if d, err := resolveSMA(t, "--streaming-max-age", ""); err != nil || d != 0 {
			t.Fatalf("empty = (%v, %v), want (0, nil)", d, err)
		}
	})
	t.Run("floor is accepted", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_STREAMING_MAX_AGE")
		if d, err := resolveSMA(t, "--streaming-max-age", "1m"); err != nil || d != time.Minute {
			t.Fatalf("1m = (%v, %v), want (1m, nil)", d, err)
		}
	})
	t.Run("large value warns but is accepted", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_STREAMING_MAX_AGE")
		if d, err := resolveSMA(t, "--streaming-max-age", "5h"); err != nil || d != 5*time.Hour {
			t.Fatalf("5h = (%v, %v), want (5h, nil)", d, err)
		}
	})
	for _, bad := range []string{"abc", "-5m", "30s", "59s"} {
		t.Run("reject "+bad, func(t *testing.T) {
			os.Unsetenv("WAXSEAL_STREAMING_MAX_AGE")
			d, err := resolveSMA(t, "--streaming-max-age", bad)
			if err == nil {
				t.Fatalf("%q = (%v, nil), want an error", bad, d)
			}
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("%q exitCodeFor = %d, want 2", bad, got)
			}
		})
	}
}

// resolveIT binds the flag before resolving it.
func resolveIT(t *testing.T, flagArgs ...string) (time.Duration, error) {
	t.Helper()
	var o serverOpts
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().StringVar(&o.idleTimeout, "idle-timeout", "", "")
	if err := cmd.ParseFlags(flagArgs); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	return resolveIdleTimeout(cmd, &o, slog.New(slog.DiscardHandler))
}

// The idle timeout is off unless asked for, and otherwise reads like the other
// duration settings: flag over variable, with a floor that keeps a short
// timeout from re-attesting between every pair of requests.
func TestResolveIdleTimeout(t *testing.T) {
	t.Run("off when unset", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_IDLE_TIMEOUT")
		if d, err := resolveIT(t); err != nil || d != 0 {
			t.Fatalf("default = (%v, %v), want (0, nil)", d, err)
		}
	})
	t.Run("env sets it", func(t *testing.T) {
		t.Setenv("WAXSEAL_IDLE_TIMEOUT", "30m")
		if d, err := resolveIT(t); err != nil || d != 30*time.Minute {
			t.Fatalf("env = (%v, %v), want 30m", d, err)
		}
	})
	t.Run("flag overrides env", func(t *testing.T) {
		t.Setenv("WAXSEAL_IDLE_TIMEOUT", "30m")
		if d, err := resolveIT(t, "--idle-timeout", "2h"); err != nil || d != 2*time.Hour {
			t.Fatalf("flag>env = (%v, %v), want 2h", d, err)
		}
	})
	t.Run("zero turns an env value off", func(t *testing.T) {
		t.Setenv("WAXSEAL_IDLE_TIMEOUT", "30m")
		if d, err := resolveIT(t, "--idle-timeout", "0"); err != nil || d != 0 {
			t.Fatalf("0 = (%v, %v), want (0, nil)", d, err)
		}
	})
	t.Run("blank env is off", func(t *testing.T) {
		t.Setenv("WAXSEAL_IDLE_TIMEOUT", "  ")
		if d, err := resolveIT(t); err != nil || d != 0 {
			t.Fatalf("blank = (%v, %v), want (0, nil)", d, err)
		}
	})
	t.Run("floor is accepted", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_IDLE_TIMEOUT")
		if d, err := resolveIT(t, "--idle-timeout", "1m"); err != nil || d != time.Minute {
			t.Fatalf("1m = (%v, %v), want (1m, nil)", d, err)
		}
	})
	for _, bad := range []string{"abc", "-5m", "30s", "59s"} {
		t.Run("reject "+bad, func(t *testing.T) {
			os.Unsetenv("WAXSEAL_IDLE_TIMEOUT")
			d, err := resolveIT(t, "--idle-timeout", bad)
			if err == nil {
				t.Fatalf("%q = (%v, nil), want an error", bad, d)
			}
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("%q exitCodeFor = %d, want 2", bad, got)
			}
		})
	}
}

// resolveRD binds the flag before resolving it.
func resolveRD(t *testing.T, flagArgs ...string) (time.Duration, error) {
	t.Helper()
	var o serverOpts
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().StringVar(&o.reportDebounce, "report-debounce", "", "")
	if err := cmd.ParseFlags(flagArgs); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	return resolveReportDebounce(cmd, &o, slog.New(slog.DiscardHandler))
}

func TestResolveReportDebounce(t *testing.T) {
	t.Run("default when unset", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_REPORT_DEBOUNCE")
		d, err := resolveRD(t)
		if err != nil || d != minter.DefaultReportDebounce {
			t.Fatalf("default = (%v, %v), want %v", d, err, minter.DefaultReportDebounce)
		}
	})
	t.Run("empty resolves to default (not disabled)", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_REPORT_DEBOUNCE")
		d, err := resolveRD(t, "--report-debounce", "")
		if err != nil || d != minter.DefaultReportDebounce {
			t.Fatalf("empty = (%v, %v), want default", d, err)
		}
	})
	t.Run("env overrides default", func(t *testing.T) {
		t.Setenv("WAXSEAL_REPORT_DEBOUNCE", "30s")
		d, err := resolveRD(t)
		if err != nil || d != 30*time.Second {
			t.Fatalf("env = (%v, %v), want 30s", d, err)
		}
	})
	t.Run("flag overrides env", func(t *testing.T) {
		t.Setenv("WAXSEAL_REPORT_DEBOUNCE", "30s")
		d, err := resolveRD(t, "--report-debounce", "10s")
		if err != nil || d != 10*time.Second {
			t.Fatalf("flag>env = (%v, %v), want 10s", d, err)
		}
	})
	t.Run("floor is accepted", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_REPORT_DEBOUNCE")
		if d, err := resolveRD(t, "--report-debounce", reportDebounceFloor.String()); err != nil || d != reportDebounceFloor {
			t.Fatalf("floor = (%v, %v), want (%v, nil)", d, err, reportDebounceFloor)
		}
	})
	for _, bad := range []string{"abc", "0", "-5s", "1s", "4s"} {
		t.Run("reject "+bad, func(t *testing.T) {
			os.Unsetenv("WAXSEAL_REPORT_DEBOUNCE")
			d, err := resolveRD(t, "--report-debounce", bad)
			if err == nil {
				t.Fatalf("%q = (%v, nil), want an error below the minimum debounce", bad, d)
			}
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("%q exitCodeFor = %d, want 2", bad, got)
			}
		})
	}
}

// resolveSDT binds the flag before resolving it.
func resolveSDT(t *testing.T, flagArgs ...string) (time.Duration, error) {
	t.Helper()
	var o serverOpts
	cmd := &cobra.Command{Use: "test"}
	cmd.Flags().StringVar(&o.shutdownTimeout, "shutdown-timeout", "", "")
	if err := cmd.ParseFlags(flagArgs); err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	return resolveShutdownTimeout(cmd, &o, slog.New(slog.DiscardHandler))
}

func TestResolveShutdownTimeout(t *testing.T) {
	t.Run("flag set", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_SHUTDOWN_TIMEOUT")
		d, err := resolveSDT(t, "--shutdown-timeout", "30s")
		if err != nil || d != 30*time.Second {
			t.Fatalf("flag = (%v, %v), want 30s", d, err)
		}
	})
	t.Run("env set", func(t *testing.T) {
		t.Setenv("WAXSEAL_SHUTDOWN_TIMEOUT", "90s")
		d, err := resolveSDT(t)
		if err != nil || d != 90*time.Second {
			t.Fatalf("env = (%v, %v), want 90s", d, err)
		}
	})
	t.Run("both set: flag wins", func(t *testing.T) {
		t.Setenv("WAXSEAL_SHUTDOWN_TIMEOUT", "45s")
		d, err := resolveSDT(t, "--shutdown-timeout", "15s")
		if err != nil || d != 15*time.Second {
			t.Fatalf("both set = (%v, %v), want the flag's 15s", d, err)
		}
	})
	t.Run("neither set: default", func(t *testing.T) {
		os.Unsetenv("WAXSEAL_SHUTDOWN_TIMEOUT")
		d, err := resolveSDT(t)
		if err != nil || d != defaultShutdownTimeout {
			t.Fatalf("neither set = (%v, %v), want %v", d, err, defaultShutdownTimeout)
		}
	})
	for _, bad := range []string{"abc", "-5m", "0", "0s"} {
		t.Run("reject "+bad, func(t *testing.T) {
			os.Unsetenv("WAXSEAL_SHUTDOWN_TIMEOUT")
			d, err := resolveSDT(t, "--shutdown-timeout", bad)
			if err == nil {
				t.Fatalf("%q = (%v, nil), want an error", bad, d)
			}
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("%q exitCodeFor = %d, want 2", bad, got)
			}
		})
	}
}

// The default drain must keep real headroom over first-session establishment
// (typically under 10 s), or a routine stop under load severs connections.
func TestDefaultShutdownTimeoutCoversEstablishment(t *testing.T) {
	if defaultShutdownTimeout < 45*time.Second {
		t.Errorf("defaultShutdownTimeout = %v, want at least 45s", defaultShutdownTimeout)
	}
}

// TestShutdownOutcome pins shutdownOutcome's classification: nil and a wrapped
// or bare DeadlineExceeded are routine; any other error is a failed stop.
func TestShutdownOutcome(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, true},
		{"bare deadline exceeded", context.DeadlineExceeded, true},
		{"wrapped deadline exceeded", fmt.Errorf("shutdown: %w", context.DeadlineExceeded), true},
		{"unrelated error", errors.New("listener close failed"), false},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if got := shutdownOutcome(tt.err); got != tt.want {
				t.Errorf("shutdownOutcome(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// --full needs an attested session, so pairing it with a flag that stops short of
// one is a usage error (exit 2) reported before any browser starts.
func TestDoctorSkipAttestWithFullIsUsageError(t *testing.T) {
	for _, stage := range []string{"--skip-attest", "--stop-after-load"} {
		t.Run(stage, func(t *testing.T) {
			code, stdout, stderr := runCLI("doctor", stage, "--full")
			if code != 2 {
				t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
			}
			if !strings.Contains(stderr, "--full needs an attested session") {
				t.Errorf("stderr = %q, want it to explain that --full needs an attested session", stderr)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want nothing written before the usage error", stdout)
			}
		})
	}
}

// --stop-after-load stops before attestation runs, so combining it with
// --skip-attest would silently let the earlier stage win; reject the pair
// instead.
func TestDoctorStopAfterLoadWithSkipAttestIsUsageError(t *testing.T) {
	code, stdout, stderr := runCLI("doctor", "--stop-after-load", "--skip-attest")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stderr, "--stop-after-load") || !strings.Contains(stderr, "--skip-attest") {
		t.Errorf("stderr = %q, want it to name both flags", stderr)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want nothing written before the usage error", stdout)
	}
}

// --landing-url only makes sense with --stop-after-load: identity capture reads
// ytcfg, which only a watch page exposes.
func TestDoctorLandingURLRequiresStopAfterLoad(t *testing.T) {
	code, _, stderr := runCLI("doctor", "--landing-url", "http://127.0.0.1:1/")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (stderr=%q)", code, stderr)
	}
	if !strings.Contains(stderr, "--landing-url needs --stop-after-load") {
		t.Errorf("stderr = %q, want it to name the missing flag", stderr)
	}
	// A blank value is a typo or an unset variable, not a request for the
	// default: with or without --stop-after-load, it is refused before launch.
	for _, args := range [][]string{
		{"doctor", "--landing-url", ""},
		{"doctor", "--stop-after-load", "--landing-url", ""},
	} {
		code, _, stderr := runCLI(args...)
		if code != 2 {
			t.Errorf("%v: exit = %d, want 2 (stderr=%q)", args, code, stderr)
		}
		if !strings.Contains(stderr, "--landing-url is empty") {
			t.Errorf("%v: stderr = %q, want it to name the empty flag", args, stderr)
		}
	}
}

// The stage flags bind to their fields.
func TestDoctorStageFlagsParse(t *testing.T) {
	c := newDoctorCmd()
	if err := c.ParseFlags([]string{"--skip-attest", "--stop-after-load", "--landing-url", "file:///tmp/x.html"}); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if skip, _ := c.Flags().GetBool("skip-attest"); !skip {
		t.Error("--skip-attest did not parse to true")
	}
	if stop, _ := c.Flags().GetBool("stop-after-load"); !stop {
		t.Error("--stop-after-load did not parse to true")
	}
	if u, _ := c.Flags().GetString("landing-url"); u != "file:///tmp/x.html" {
		t.Errorf("--landing-url = %q, want file:///tmp/x.html", u)
	}
}

// A skipped attestation omits the attest key entirely, so it cannot be read as a
// failed grade. An attestation that ran reports its grade.
func TestDoctorReportOmitsSkippedAttestation(t *testing.T) {
	id := browser.Identity{VisitorData: "VD"}
	skipped := doctorReport(id, "")
	if _, ok := skipped["attest"]; ok {
		t.Errorf("skipped report = %v, want no attest key", skipped)
	}
	if skipped["identity"] != any(id) {
		t.Errorf("skipped report identity = %v, want %v", skipped["identity"], id)
	}
	attested := doctorReport(id, "integrity")
	if attested["attest"] != "integrity" {
		t.Errorf("attested report attest = %v, want integrity", attested["attest"])
	}
}

// The default --stop-after-load target is served from loopback, so the check
// needs no external network. The server stops when the returned function runs.
func TestDoctorLandingPageServesOnLoopback(t *testing.T) {
	pageURL, stop, err := serveLandingPage()
	if err != nil {
		t.Fatalf("serveLandingPage: %v", err)
	}
	defer stop()

	u, err := url.Parse(pageURL)
	if err != nil {
		t.Fatalf("landing URL %q: %v", pageURL, err)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		t.Errorf("landing URL %q does not bind loopback", pageURL)
	}
	resp, err := http.Get(pageURL)
	if err != nil {
		t.Fatalf("GET %s: %v", pageURL, err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", resp.StatusCode)
	}
	if got := string(body); got != landingPageHTML {
		t.Errorf("body = %q, want %q", got, landingPageHTML)
	}
	stop()
	if resp, err := http.Get(pageURL); err == nil {
		resp.Body.Close()
		t.Error("the landing page still answers after stop()")
	}
}
