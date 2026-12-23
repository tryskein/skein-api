package instructions

import (
	"strings"
	"testing"
)

// TestFullGuide_HasMonitorSection asserts the agent operational guide
// (returned by skein_get_instructions) documents the task-monitor /
// inter-agent pairing feature (sk-142.11). This is the only surface that
// teaches a headless agent how to subscribe to a task and stream new
// comments into its context — if the section is dropped, the feature is
// effectively undiscoverable. This test guards the section heading.
func TestFullGuide_HasMonitorSection(t *testing.T) {
	if !strings.Contains(FullGuide, "## Monitoring a task / pairing with another agent") {
		t.Fatal("full.md is missing the \"## Monitoring a task / pairing with another agent\" section")
	}
}

// TestFullGuide_MonitorOperationalFacts asserts the guide carries the
// facts an agent cannot take from the tool description — the runner's
// line protocol and stop protocol (sk-579) — plus the setup tool and the
// token-file step the description also names, because they are what the
// steps below hang on. Credential lifetime (renewal window, hard cap) and
// the token's read-only scope are carried by the skein_get_monitor_script
// description and are deliberately NOT pinned here since sk-908. Each
// string is a contiguous substring of the section.
func TestFullGuide_MonitorOperationalFacts(t *testing.T) {
	wants := []string{
		"skein_get_monitor_script", // the setup MCP tool
		"tokenFilePath",            // write the token to the 0600 file
		"Claude Code `Monitor`",    // run the bootstrap under Claude Code's Monitor
		"one JSON object",          // the stdout line protocol
		// runner behavior facts
		"reads from the token's mint", // where a monitor without a saved cursor starts
		"same `bootstrap`",            // sk-579: a paused monitor restarts on the same bootstrap
		"token_expired",               // the stop reason of a dead credential
		// sk-579: the runner ends itself on root close
		"root_closed",  // the runner's own stop on the root closing
		"ROOT task",    // ... only when the ROOT id closes
		"monitor_stop", // the agent's explicit stop by monitorId
	}
	for _, w := range wants {
		if !strings.Contains(FullGuide, w) {
			t.Errorf("full.md monitor section is missing operational fact %q", w)
		}
	}
}

// TestFullGuide_MonitorEchoAndVisibilityContract checks that the served
// guide refers to usage for rebinding and distinguishes credential loss
// from visibility loss.
func TestFullGuide_MonitorEchoAndVisibilityContract(t *testing.T) {
	wants := []string{
		"The runner skips your own events",
		"After an MCP reconnect",
		"session ID as `usage` says",
		"status: 401",     // credential dead → re-mint
		"status: 403",     // visibility lost → do NOT re-mint in a loop
		"visibility_lost", // the wire error for 403
	}
	for _, w := range wants {
		if !strings.Contains(FullGuide, w) {
			t.Errorf("full.md monitor section is missing sk-164 echo/visibility contract fact %q", w)
		}
	}
}
