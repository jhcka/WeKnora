package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func writeFakeSh(t *testing.T, dir string) {
	t.Helper()
	// Completely harmless fake shell in an owned temp directory: it never
	// evaluates or executes any submitted -c command string.
	script := `#!/bin/sh
set -eu
audit_dir="${WEKNORA_SH_AUDIT_DIR:?}"
mode="${WEKNORA_SH_FAKE_MODE:?}"
if [ "${1:-}" = "-n" ] && [ "${2:-}" = "-c" ] && [ "${3:-}" = "printf WEKNORA_SYNTAX_ONLY_SENTINEL" ]; then
	printf 'probe\n' >> "$audit_dir/probe.log"
	case "$mode" in
	unsafe_sentinel)
		printf 'WEKNORA_SYNTAX_ONLY_SENTINEL'
		exit 0
		;;
	unsafe_stderr)
		printf 'sh: -n ignored\n' >&2
		exit 0
		;;
	unsafe_error)
		exit 2
		;;
	unsafe_timeout)
		exec sleep 30
		;;
	safe)
		exit 0
		;;
	*)
		exit 3
		;;
	esac
fi
printf 'submitted\n' >> "$audit_dir/payload.log"
exit 0
`
	shPath := filepath.Join(dir, "sh")
	require.NoError(t, os.WriteFile(shPath, []byte(script), 0o755))
}

func runScratchShapeSubprocess(
	t *testing.T,
	mode string,
	timeout time.Duration,
) (output string, err error, probeExists bool, payloadExists bool) {
	t.Helper()

	exe, err := os.Executable()
	require.NoError(t, err)

	fakeBinDir := t.TempDir()
	auditDir := t.TempDir()
	writeFakeSh(t, fakeBinDir)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCleanImageScratchCommandShape$", "-test.v")
	cmd.WaitDelay = 500 * time.Millisecond

	env := make([]string, 0, len(os.Environ())+3)
	origPath := os.Getenv("PATH")
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PATH=") ||
			strings.HasPrefix(entry, "WEKNORA_SH_AUDIT_DIR=") ||
			strings.HasPrefix(entry, "WEKNORA_SH_FAKE_MODE=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(
		env,
		"PATH="+fakeBinDir+string(os.PathListSeparator)+origPath,
		"WEKNORA_SH_AUDIT_DIR="+auditDir,
		"WEKNORA_SH_FAKE_MODE="+mode,
	)
	cmd.Env = env

	rawOut, runErr := cmd.CombinedOutput()
	_, probeErr := os.Stat(filepath.Join(auditDir, "probe.log"))
	_, payloadErr := os.Stat(filepath.Join(auditDir, "payload.log"))
	return string(rawOut), runErr, probeErr == nil, payloadErr == nil
}

func TestCleanImageScratchCommandShape_RejectsUnsafeSyntaxOnlyHosts(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		timeout time.Duration
	}{
		{name: "sentinel_stdout", mode: "unsafe_sentinel", timeout: 5 * time.Second},
		{name: "stderr_noise", mode: "unsafe_stderr", timeout: 5 * time.Second},
		{name: "nonzero_exit", mode: "unsafe_error", timeout: 5 * time.Second},
		{name: "probe_timeout", mode: "unsafe_timeout", timeout: 8 * time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err, probeExists, payloadExists := runScratchShapeSubprocess(
				t, tc.mode, tc.timeout,
			)
			require.NoError(t, err, "guarded test should skip cleanly on unsafe host; output:\n%s", out)
			require.False(t, payloadExists, "destructive payload must never reach an unsafe host shell; output:\n%s", out)
			require.True(t, probeExists, "harmless capability probe must run first; output:\n%s", out)
			require.Contains(t, out, "--- SKIP: TestCleanImageScratchCommandShape")
		})
	}
}

func TestCleanImageScratchCommandShape_SubmitsToSafeSyntaxOnlyHost(t *testing.T) {
	out, err, probeExists, payloadExists := runScratchShapeSubprocess(
		t, "safe", 5*time.Second,
	)
	require.NoError(t, err, "safe host should pass syntax check; output:\n%s", out)
	require.True(t, probeExists, "harmless capability probe must run first; output:\n%s", out)
	require.True(t, payloadExists, "existing syntax check must still run on a safe host; output:\n%s", out)
	require.Contains(t, out, "--- PASS: TestCleanImageScratchCommandShape")
}
