package instructions

import "testing"

// TestFullGuide_MonitorTokenEndRules: a message about the end of a monitor
// token that has no room for its action names a rule of the guide and a
// journal record. The monitor section holds every rule so named, the times
// they start from, the stops that yield to the warning, and the journal
// directory of both platforms.
func TestFullGuide_MonitorTokenEndRules(t *testing.T) {
	requireSectionFacts(t, "## Monitoring a task / pairing with another agent", []string{
		"`token_expiring`",
		"`token_expired`",
		"`visibility_lost`",
		"`endsAt`",
		"`checkSince`",
		"`stoppedAt`",
		"`missedSince`",
		"`runner_mismatch`",
		"`token_file_missing`",
		"`token_file_insecure`",
		"${XDG_STATE_HOME:-~/.local/state}/skein-monitor/journal",
		`%LOCALAPPDATA%\skein-monitor\journal`,
	})
}
