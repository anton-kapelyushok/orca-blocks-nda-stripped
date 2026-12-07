//go:build integration

package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"testing"
)

func stopSession(t *testing.T, session map[string]string) {
	t.Helper()
	t.Logf("stopping session %s on %s", session["session_id"], session["node_url"])
	postJSON(t, fmt.Sprintf("%s/sessions/%s/stop", session["node_url"], session["session_id"]), nil, nil)
}

func runComposeExec(t *testing.T, service, script string) []byte {
	t.Helper()
	cmd := exec.Command("docker", "compose", "exec", "-T", service, "sh", "-lc", script)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker compose exec %s failed: %v\n%s", service, err, out)
	}
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func trimTrailingNewline(data []byte) string {
	return string(bytes.TrimRight(data, "\n"))
}

func logFirecrackerTimings(t *testing.T, node string, session map[string]string) {
	t.Helper()
	var timings []struct {
		Name       string `json:"name"`
		DurationMS int64  `json:"duration_ms"`
		Status     string `json:"status"`
		Error      string `json:"error"`
	}
	if err := json.Unmarshal([]byte(session["firecracker_timings"]), &timings); err != nil {
		t.Fatalf("decode firecracker timings for %s: %v body=%s", node, err, session["firecracker_timings"])
	}
	if len(timings) == 0 {
		t.Fatalf("expected firecracker timings for %s", node)
	}

	var lines strings.Builder
	lines.WriteString(node)
	lines.WriteString(" firecracker timings:\n")
	for _, timing := range timings {
		lines.WriteString(fmt.Sprintf("  %-26s %6dms  %s", timing.Name, timing.DurationMS, timing.Status))
		if timing.Error != "" {
			lines.WriteString("  error=")
			lines.WriteString(timing.Error)
		}
		lines.WriteByte('\n')
	}
	t.Log(strings.TrimRight(lines.String(), "\n"))
}

func assertFirecrackerSessionData(t *testing.T, service string, session map[string]string) {
	t.Helper()
	workDir := session["firecracker_work_dir"]
	t.Logf("checking retained firecracker session data on %s at %s", service, workDir)
	runComposeExec(t, service, fmt.Sprintf("test -d %s && test -f %s/serial.log && test -f %s/timings.json && test -f %s/firecracker.json", shellQuote(workDir), shellQuote(workDir), shellQuote(workDir), shellQuote(workDir)))
}
