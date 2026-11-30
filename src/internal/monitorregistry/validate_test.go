package monitorregistry

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func intp(v int) *int { return &v }

func boolp(v bool) *bool { return &v }

func strp(v string) *string { return &v }

// validRegistry is a registry that passes Validate: an agent with a stream
// and a delivery method, its own delivery channel (step 3), a host (step 5)
// and a blind channel (step 7), and an engine map to the agent. Each call
// returns a fresh value a case may mutate.
func validRegistry() *Registry {
	return &Registry{
		SchemaVersion: 1,
		General:       General{About: "general record", Source: "fixture", Warnings: []string{"not found"}},
		Agents: []Agent{{
			ID: "alpha", About: "fixture agent", Source: "fixture",
			Process: ProcessSign{Executables: []string{"alpha"}},
			Methods: []Method{
				{Kind: MethodStream, Instruction: "use the stream tool"},
				{Kind: MethodDelivery, Channel: "alpha-queue", Instruction: "run detached"},
			},
		}},
		Channels: []Channel{
			{
				ID: "alpha-queue", About: "own delivery", Source: "fixture", Step: StepOwnDelivery, Order: 1,
				Kind:     KindAddressed,
				Detect:   Conditions{Env: []EnvCondition{{Name: "ALPHA_THREAD", Pattern: "[0-9a-f-]+"}}},
				Executor: Executor{Type: ExecutorArgv, Argv: []string{"alpha", "queue", "{env:ALPHA_THREAD}"}, Feed: FeedStdin, TimeoutSec: 30},
				Idle:     Idle{Type: IdleNone},
				Outcomes: []OutcomeRow{
					{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeQueued},
					{Match: Match{ExitCode: intp(3)}, Outcome: OutcomeRefused},
				},
				Probes:    []Probe{{Type: ProbeDirWritable, Source: "fixture", Path: "{env:ALPHA_HOME}/queue"}},
				Addressee: AddresseeCheck{Process: ProcessNone},
				Binaries:  map[string][]string{PlatformLinux: {"alpha"}},
			},
			{
				ID: "host", About: "host", Source: "fixture", Step: StepHost, Order: 1,
				Kind:     KindAddressed,
				Detect:   Conditions{Env: []EnvCondition{{Name: "HOST_ID"}}},
				Executor: Executor{Type: ExecutorArgv, Argv: []string{"host", "send", "--file", "{textFile}"}, Feed: FeedFile, TimeoutSec: 30},
				Idle:     Idle{Type: IdleBuiltin},
				Outcomes: []OutcomeRow{
					{Match: Match{ExitCode: intp(0), JSON: map[string]string{"status": "queued"}}, Outcome: OutcomeQueued},
					{Match: Match{ExitCode: intp(1), JSON: map[string]string{"code": "gone"}}, Outcome: OutcomeAddresseeGone},
				},
				ProbeUndefined: true,
				Addressee:      AddresseeCheck{Process: ProcessNone, Limitation: "cannot tell a recreated session"},
				Binaries:       map[string][]string{PlatformLinux: {"host"}, PlatformWindows: {"host.exe"}},
			},
			{
				ID: "blind", About: "blind channel", Source: "fixture", Step: StepBlind, Order: 1,
				Kind: KindTerminal, Blind: true,
				Detect:    Conditions{Env: []EnvCondition{{Name: "PANE"}}},
				Executor:  Executor{Type: ExecutorArgv, Argv: []string{"mux", "paste", "{env:PANE}", "{text}"}, Feed: FeedArg, TimeoutSec: 5},
				Idle:      Idle{Type: IdleNone},
				Outcomes:  []OutcomeRow{{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeInputWritten}},
				Probes:    []Probe{{Type: ProbeArgv, Source: "fixture", Argv: []string{"mux", "list"}, Results: []ProbeResultRow{{Match: Match{ExitCode: intp(0)}, Result: ProbeAvailable}}}},
				Addressee: AddresseeCheck{Process: ProcessForeground},
				PanePID:   &PanePID{Argv: []string{"mux", "pid", "{env:PANE}"}},
				Binaries:  map[string][]string{PlatformLinux: {"mux"}, PlatformMacOS: {"mux"}},
			},
		},
		Shells:       Shells{Source: "fixture", Names: []string{"sh", "bash"}},
		ZavodEngines: map[string]string{"alpha-engine": "alpha"},
	}
}

func rulesOf(t *testing.T, err error) []Rule {
	t.Helper()
	var verrs ValidationErrors
	if !errors.As(err, &verrs) {
		t.Fatalf("error %v (%T) is not ValidationErrors", err, err)
	}
	rules := make([]Rule, len(verrs))
	for i, e := range verrs {
		rules[i] = e.Rule
	}
	return rules
}

func requireViolation(t *testing.T, err error, rule Rule, path string) *ValidationError {
	t.Helper()
	var violations ValidationErrors
	if !errors.As(err, &violations) || len(violations) != 1 || violations[0].Rule != rule || violations[0].Path != path {
		t.Fatalf("got %v, want one %s at %s", err, rule, path)
	}
	return violations[0]
}

func requireReportedRule(t *testing.T, err error, rule Rule, path string) {
	t.Helper()
	var violations ValidationErrors
	if !errors.As(err, &violations) || !slices.ContainsFunc(violations, func(v *ValidationError) bool {
		return v.Rule == rule && v.Path == path
	}) {
		t.Fatalf("got %v, want %s at %s", err, rule, path)
	}
}

// TestValidate_FixtureIsValid makes the rule cases below meaningful: the
// document they start from passes.
func TestValidate_FixtureIsValid(t *testing.T) {
	if err := validRegistry().Validate(); err != nil {
		t.Fatalf("fixture registry is invalid: %v", err)
	}
}

func TestValidate_AcceptsOneAtThePositiveLimitsAndTimeoutBoundaries(t *testing.T) {
	r := validRegistry()
	channel := &r.Channels[0]
	channel.Limits = &Limits{
		Rate:   &Rate{Burst: 1, IntervalSec: 1},
		Window: &Window{LengthMs: 1, Lines: 1, Budget: 1, RefillSec: 1},
	}
	channel.Executor.TimeoutSec = 1
	channel.Idle = Idle{Type: IdleArgv, Argv: []string{"alpha"}, TimeoutSec: 1}
	if err := r.Validate(); err != nil {
		t.Fatalf("positive limits and timeouts of one were refused: %v", err)
	}
}

func TestValidate_AcceptsAnAbsoluteQualifierPath(t *testing.T) {
	r := validRegistry()
	r.Channels[0].Address = &AddressSpec{
		Env:            "ALPHA_THREAD",
		Qualifiers:     []string{"ALPHA_HOME"},
		QualifierPaths: map[string]string{"ALPHA_HOME": t.TempDir()},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("absolute qualifier path was refused: %v", err)
	}
}

// TestValidate_RejectsEachRule — P-1, INV-13 (row #8): each violation is
// refused, and the refusal names exactly that rule (one cause per case).
func TestValidate_RejectsEachRule(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(r *Registry)
		rule   Rule
	}{
		{"duplicate agent id", func(r *Registry) { r.Agents = append(r.Agents, r.Agents[0]) }, RuleDuplicateID},
		{"duplicate channel id", func(r *Registry) {
			dup := r.Channels[1]
			dup.Order = 2
			r.Channels = append(r.Channels, dup)
		}, RuleDuplicateID},
		{"sign mapped outside the outcomes", func(r *Registry) { r.Channels[1].Outcomes[0].Outcome = "delivered-probably" }, RuleUnknownOutcome},
		{"unknown executor type", func(r *Registry) { r.Channels[1].Executor.Type = "ssh" }, RuleUnknownExecutor},
		{"unknown method kind", func(r *Registry) { r.Agents[0].Methods[0].Kind = "poll" }, RuleUnknownMethod},
		{"unknown probe type", func(r *Registry) { r.Channels[0].Probes[0].Type = "ping" }, RuleUnknownProbe},
		{"probe feeding the event text", func(r *Registry) {
			r.Channels[2].Probes[0].Argv = []string{"mux", "list", "{text}"}
		}, RuleProbeFeedsText},
		{"socket-connect probe with a command to send", func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeSocketConnect, Source: "fixture", Path: "{env:ALPHA_HOME}/ctl.sock", Argv: []string{"hello"}}
		}, RuleProbeSends},
		{"agent without source", func(r *Registry) { r.Agents[0].Source = "" }, RuleMissingSource},
		{"probe without source", func(r *Registry) { r.Channels[0].Probes[0].Source = " " }, RuleMissingSource},
		{"channel without about", func(r *Registry) { r.Channels[1].About = "" }, RuleMissingAbout},
		{"channel without source", func(r *Registry) { r.Channels[1].Source = " " }, RuleMissingSource},
		{"blind channel outside step 7", func(r *Registry) { r.Channels[2].Step = StepTerminal }, RuleBlindStep},
		{"engine map to a missing record", func(r *Registry) { r.ZavodEngines["beta-engine"] = "beta" }, RuleUnknownEngineTarget},
		{"unknown schema version", func(r *Registry) { r.SchemaVersion = 2 }, RuleSchemaVersion},
		{"id outside the id form", func(r *Registry) { r.Channels[1].ID = "Host" }, RuleBadID},
		{"row without a criterion", func(r *Registry) {
			r.Channels[1].Outcomes = append(r.Channels[1].Outcomes, OutcomeRow{Outcome: OutcomeUnknown})
		}, RuleAmbiguousSign},
		{"probes and probe undefined at once", func(r *Registry) { r.Channels[0].ProbeUndefined = true }, RuleProbeChoice},
		{"neither probes nor probe undefined", func(r *Registry) { r.Channels[1].ProbeUndefined = false }, RuleProbeChoice},
		{"channel at step 7 that is not blind", func(r *Registry) {
			r.Channels[1].Step = StepBlind
			r.Channels[1].Order = 2
		}, RuleBlindStep},
		{"step outside the method order", func(r *Registry) { r.Channels[1].Step = 4 }, RuleInvalid},
		{"HTTP status in the table of an argv channel", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.HTTPStatus = intp(200)
		}, RuleInvalid},
		{"exit code in the table of an http channel", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Outcomes[0].Match.ExitCode = intp(0)
		}, RuleInvalid},
		{"Windows shell outside the closed set", func(r *Registry) { r.Agents[0].WindowsShell = "gitbash" }, RuleInvalid},
		{"records on a method of an agent", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.Records = []string{"alpha"}
		}, RuleInvalid},
		{"excluded records on a method of an agent", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.RecordsAbsent = []string{"alpha"}
		}, RuleInvalid},
		{"records and recordsAbsent together", func(r *Registry) {
			r.Channels[1].Detect.Records = []string{"alpha"}
			r.Channels[1].Detect.RecordsAbsent = []string{"alpha"}
		}, RuleInvalid},
		{"a record the registry does not have", func(r *Registry) {
			r.Channels[1].Detect.RecordsAbsent = []string{"omega"}
		}, RuleInvalid},
		{"stderr phrase in the table of an http channel", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Outcomes[0].Match.StderrContains = strp("busy")
		}, RuleInvalid},
		{"empty stderr in the table of an http channel", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Outcomes[0].Match.StderrEmpty = boolp(true)
		}, RuleInvalid},
		{"stderr phrase of two lines", func(r *Registry) {
			r.Channels[1].Outcomes[1].Match.StderrContains = strp("nothing\nwas sent")
		}, RuleInvalid},
		{"stderr phrase with an empty stderr", func(r *Registry) {
			r.Channels[1].Outcomes[1].Match.StderrContains = strp("nothing was sent")
			r.Channels[1].Outcomes[1].Match.StderrEmpty = boolp(true)
		}, RuleInvalid},
		{"stderr phrase and the same phrase", func(r *Registry) {
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{ExitCode: intp(1), StderrContains: strp("busy")}, Outcome: OutcomeRefused},
				OutcomeRow{Match: Match{ExitCode: intp(1), StderrContains: strp("busy")}, Outcome: OutcomeUnknown})
		}, RuleAmbiguousSign},
		{"empty stderr and a stderr JSON in one row", func(r *Registry) {
			r.Channels[1].Outcomes[1].Match = Match{ExitCode: intp(1), StderrEmpty: boolp(true),
				StderrJSON: map[string]string{"error.code": "X"}}
		}, RuleInvalid},
		{"a capture without a row that answers same", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "show"},
				Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(1)}, Result: AddresseeChanged}},
				Capture: []string{"id"}}
		}, RuleInvalid},
		{"a check that ends the addressee", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "show"},
				Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(1)}, Result: AddresseeGone}}}
		}, RuleUnknownOutcome},
		{"a path element that is not printable", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSON = map[string]string{"stages.\u0007": "turn_started"}
		}, RuleInvalid},
		{"a value under a parent the same row wants absent", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSON = map[string]string{"result.send.writeSettlement.outcome": "refused"}
			r.Channels[1].Outcomes[0].Match.JSONAbsent = []string{"result.send.writeSettlement"}
		}, RuleInvalid},
		{"http channel that names programs", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Binaries = map[string][]string{PlatformLinux: {"host"}}
		}, RuleInvalid},
		{"http URL of another host without TLS", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Executor.HTTP.URL = "http://api.example.com/{env:HOST_ID}"
		}, RuleInvalid},
		{"http URL with a brace that is no placeholder", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Executor.HTTP.URL = "{env:HOST_URL}/sessions/{id}"
		}, RuleInvalid},
		{"key variable that is no variable name", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Executor.HTTP.KeyEnv = []string{"HOST_KEY", "host key"}
		}, RuleInvalid},
		{"two rows one answer can match", func(r *Registry) {
			// exit 0 alone, and exit 0 with a JSON field: an answer with exit 0
			// and that field matches both.
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{ExitCode: intp(0), JSON: map[string]string{"warning": "stale"}}, Outcome: OutcomeUnknown})
		}, RuleAmbiguousSign},
		{"agent options in a channel's detection", func(r *Registry) {
			r.Channels[1].Detect.AgentOptionsAbsent = []string{"--remote"}
		}, RuleInvalid},
		{"agent option that is not a bare long option", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.AgentOptionsAbsent = []string{"--remote=ws://x"}
		}, RuleInvalid},
		{"a variable that must not carry a value, without that value", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.EnvNot = []EnvCondition{{Name: "ALPHA_MONITOR_ENABLED"}}
		}, RuleInvalid},
		{"a variable that must not carry an empty value", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.EnvNot = []EnvCondition{{Name: "ALPHA_MONITOR_ENABLED", Equals: strp("")}}
		}, RuleInvalid},
		{"a variable that must not carry a value, read by a pattern", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.EnvNot = []EnvCondition{
				{Name: "ALPHA_MONITOR_ENABLED", Pattern: "false|0", Equals: strp("false")}}
		}, RuleInvalid},
		{"a variable that must not carry a value, with a name that is no variable", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.EnvNot = []EnvCondition{{Name: "ALPHA MONITOR", Equals: strp("false")}}
		}, RuleInvalid},
		{"a variable that must not carry a value in a channel's detection", func(r *Registry) {
			r.Channels[1].Detect.EnvNot = []EnvCondition{{Name: "ALPHA_MONITOR_ENABLED", Equals: strp("false")}}
		}, RuleInvalid},
		{"a variable that must be unset in a channel's detection", func(r *Registry) {
			r.Channels[1].Detect.EnvAbsent = []string{"ALPHA_MODE"}
		}, RuleInvalid},
		{"a variable that must be unset, with a name that is no variable", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.EnvAbsent = []string{"ALPHA MODE"}
		}, RuleInvalid},
		{"a setting that must not carry a value in a channel's detection", func(r *Registry) {
			r.Channels[1].Detect.SettingsNot = []SettingCondition{{Path: "~/.alpha/c.yaml", Format: SettingYAMLScalar,
				Key: "display.notify", Equals: json.RawMessage(`"off"`)}}
		}, RuleInvalid},
		{"a setting that must not carry a value, without that value", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.SettingsNot = []SettingCondition{{Path: "~/.alpha/c.yaml",
				Format: SettingYAMLScalar, Key: "display.notify"}}
		}, RuleInvalid},
		{"a setting that must not carry a value, in an unknown format", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.SettingsNot = []SettingCondition{{Path: "~/.alpha/c.ini",
				Format: "ini", Key: "display.notify", Equals: json.RawMessage(`"off"`)}}
		}, RuleInvalid},
		{"alternatives in a channel's detection", func(r *Registry) {
			r.Channels[1].Detect.AnyOf = []Conditions{{Env: []EnvCondition{{Name: "A"}}}, {Env: []EnvCondition{{Name: "B"}}}}
		}, RuleInvalid},
		{"one alternative is no choice", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.AnyOf = []Conditions{{Env: []EnvCondition{{Name: "A"}}}}
		}, RuleInvalid},
		{"an empty alternative always holds", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.AnyOf = []Conditions{{Env: []EnvCondition{{Name: "A"}}}, {}}
		}, RuleInvalid},
		{"alternatives inside an alternative", func(r *Registry) {
			inner := []Conditions{{Env: []EnvCondition{{Name: "A"}}}, {Env: []EnvCondition{{Name: "B"}}}}
			r.Agents[0].Methods[1].Conditions.AnyOf = []Conditions{{Env: []EnvCondition{{Name: "C"}}, AnyOf: inner},
				{Env: []EnvCondition{{Name: "D"}}}}
		}, RuleInvalid},
		{"an alternative that names records", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.AnyOf = []Conditions{{Env: []EnvCondition{{Name: "A"}}, Records: []string{"alpha"}},
				{Env: []EnvCondition{{Name: "B"}}}}
		}, RuleInvalid},
		{"an invalid condition inside an alternative", func(r *Registry) {
			r.Agents[0].Methods[1].Conditions.AnyOf = []Conditions{{Env: []EnvCondition{{Name: "A B"}}},
				{Env: []EnvCondition{{Name: "B"}}}}
		}, RuleInvalid},
		{"a detached http call", func(r *Registry) {
			r.Channels[1].Executor = Executor{Type: ExecutorHTTP, TimeoutSec: 30, Detach: true,
				HTTP: &HTTPRequest{Method: "POST", URL: "{env:HOST_URL}", BodyField: "text"}}
			r.Channels[1].Binaries = nil
			r.Channels[1].Outcomes = []OutcomeRow{{Match: Match{HTTPStatus: intp(200)}, Outcome: OutcomeQueued}}
		}, RuleInvalid},
		{"a call still running in the table of a call that is not detached", func(r *Registry) {
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeUnknown})
		}, RuleInvalid},
		{"a call still running with an exit code", func(r *Registry) {
			r.Channels[0].Executor.Detach = true
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true), ExitCode: intp(9)}, Outcome: OutcomeUnknown})
		}, RuleInvalid},
		{"a call still running refused before send", func(r *Registry) {
			r.Channels[0].Executor.Detach = true
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeRefused})
		}, RuleInvalid},
		{"a call still running queued", func(r *Registry) {
			r.Channels[0].Executor.Detach = true
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeQueued})
		}, RuleInvalid},
		{"a call still running shortened", func(r *Registry) {
			r.Channels[0].Executor.Detach = true
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeRefused, Shorten: true})
		}, RuleInvalid},
		{"a detached call fed by a message file", func(r *Registry) {
			r.Channels[1].Executor.Detach = true
			r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeUnknown})
		}, RuleInvalid},
		{"a detached insert of a blind channel", func(r *Registry) {
			r.Channels[2].Executor.Detach = true
			r.Channels[2].Outcomes = append(r.Channels[2].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeUnknown})
		}, RuleInvalid},
		{"a detached stage of a blind channel", func(r *Registry) {
			blindTwoStep(r).Stage.Detach = true
		}, RuleInvalid},
		{"a detached submit of a blind channel", func(r *Registry) {
			blindTwoStep(r).Submit.Executor.Detach = true
		}, RuleInvalid},
		{"a call not still running as a sign", func(r *Registry) {
			r.Channels[0].Executor.Detach = true
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(false)}, Outcome: OutcomeUnknown})
		}, RuleInvalid},
		{"an endpoint file beside a key", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.KeyEnv = []string{"HOST_KEY"}
		}, RuleInvalid},
		{"an endpoint file without a path", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.EndpointFile.Paths = nil
		}, RuleInvalid},
		{"an endpoint file whose request does not start with the endpoint", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.URL = "{env:HOST_URL}/api/send"
		}, RuleInvalid},
		{"the endpoint without an endpoint file", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.EndpointFile = nil
		}, RuleInvalid},
		{"a password field without its user", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.EndpointFile.User = ""
		}, RuleInvalid},
		{"a fixed body field with a placeholder", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.BodyFixed = map[string]string{"description": "{env:HOST_ID}"}
		}, RuleInvalid},
		{"a fixed body field that is the field of the text", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Executor.HTTP.BodyFixed = map[string]string{"text": "fixed"}
		}, RuleInvalid},
		{"an http-get probe of an argv channel", func(r *Registry) {
			r.Channels[0].Probes = []Probe{{Type: ProbeHTTPGet, Source: "fixture", URL: "https://host.test/x",
				Results: []ProbeResultRow{{Match: Match{HTTPStatus: intp(200)}, Result: ProbeAvailable}}}}
		}, RuleInvalid},
		{"an http-get probe without its table", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Probes[0].Results = nil
		}, RuleInvalid},
		{"a URL on an argv probe", func(r *Registry) {
			r.Channels[0].Probes[0].URL = "https://host.test/x"
		}, RuleInvalid},
		{"a GET check of an argv channel", func(r *Registry) {
			r.Channels[0].Addressee.Command = &AddresseeCommand{HTTPGet: "https://host.test/x",
				Results: []AddresseeResultRow{{Match: Match{HTTPStatus: intp(200)}, Result: AddresseeSame}}}
		}, RuleInvalid},
		{"a GET check that is also a command", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Addressee.Command.Argv = []string{"host", "check"}
		}, RuleInvalid},
		{"a GET check that captures", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Addressee.Command.Capture = []string{"data.id"}
		}, RuleInvalid},
		{"a GET check read by an exit code", func(r *Registry) {
			endpointChannel(r)
			r.Channels[1].Addressee.Command.Results[0].Match = Match{ExitCode: intp(0)}
		}, RuleInvalid},
		{"a prefix before the text", func(r *Registry) {
			r.Channels[0].Executor.Argv = []string{"alpha", "queue", "--msg={text}"}
			r.Channels[0].Executor.Feed = FeedArg
		}, RuleInvalid},
		{"two variables in one element", func(r *Registry) {
			r.Channels[0].Executor.Argv = []string{"alpha", "queue", "{env:A}{env:B}"}
		}, RuleInvalid},
		{"a prefix with a space before a variable", func(r *Registry) {
			r.Channels[0].Executor.Argv = []string{"alpha", "queue", "id :{env:A}"}
		}, RuleInvalid},
		{"a suffix after a variable", func(r *Registry) {
			r.Channels[0].Executor.Argv = []string{"alpha", "queue", "{env:A}:x"}
		}, RuleInvalid},
		{"a pane PID field that is no path", func(r *Registry) {
			r.Channels[2].PanePID.JSONField = "0..pid"
		}, RuleInvalid},
		{"a pane PID field with an empty element at its end", func(r *Registry) {
			r.Channels[2].PanePID.JSONField = "0.tabs."
		}, RuleInvalid},
		{"the insert of a blind channel by http", func(r *Registry) {
			c := &r.Channels[2]
			c.Executor = Executor{Type: ExecutorHTTP, TimeoutSec: 10,
				HTTP: &HTTPRequest{Method: "POST", URL: "https://mux.test/send", BodyField: "text"}}
			c.Binaries = nil
			c.Outcomes = []OutcomeRow{{Match: Match{HTTPStatus: intp(200)}, Outcome: OutcomeInputWritten}}
		}, RuleInvalid},
		{"an insert that ends with Enter not sent", func(r *Registry) {
			r.Channels[2].Submit = &Submit{Executor: Executor{Type: ExecutorArgv, Argv: []string{"mux", "enter", "{env:PANE}"},
				Feed: FeedStdin, TimeoutSec: 5}, Outcomes: []OutcomeRow{{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeInputWritten}}}
			r.Channels[2].Outcomes = []OutcomeRow{{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeQueued}}
		}, RuleInvalid},
		{"a variable in stderrJson", func(r *Registry) {
			r.Channels[0].Outcomes[0].Match.StderrJSON = map[string]string{"id": "{env:ALPHA_ID}"}
		}, RuleInvalid},
		{"two rows of a call still running", func(r *Registry) {
			r.Channels[0].Executor.Detach = true
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeUnknown},
				OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeUnknown})
		}, RuleAmbiguousSign},
		{"stderr criterion in the table of an http channel", func(r *Registry) {
			r.Channels[1].Executor = Executor{Type: ExecutorHTTP, TimeoutSec: 30,
				HTTP: &HTTPRequest{Method: "POST", URL: "{env:HOST_URL}", BodyField: "text"}}
			r.Channels[1].Outcomes = []OutcomeRow{{Match: Match{HTTPStatus: intp(200), StderrEmpty: boolp(true)}, Outcome: OutcomeQueued}}
		}, RuleInvalid},
		{"exit code alone and exit code with an empty stderr", func(r *Registry) {
			// exit 0 with an empty stderr also matches the row of exit 0 alone.
			r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
				OutcomeRow{Match: Match{ExitCode: intp(0), StderrEmpty: boolp(true)}, Outcome: OutcomeUnknown})
		}, RuleAmbiguousSign},
		{"probe with a path and an order of paths", func(r *Registry) {
			r.Channels[0].Probes[0].Paths = []string{"~/.alpha"}
		}, RuleInvalid},
		{"home path with a placeholder", func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeDirWritable, Source: "fixture", Paths: []string{"{env:ALPHA_HOME}", "~/{env:ALPHA_DIR}"}}
		}, RuleInvalid},
		{"order of paths on a tcp-reach probe", func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeTCPReach, Source: "fixture", Address: "{env:ALPHA_ADDR}", Paths: []string{"~/.alpha"}}
		}, RuleInvalid},
		{"shortening on an outcome other than a refusal", func(r *Registry) {
			r.Channels[0].Outcomes[0].Shorten = true
		}, RuleInvalid},
		{"empty text note", func(r *Registry) { r.Channels[1].TextNotes = []string{" "} }, RuleInvalid},
		{"multiline text note", func(r *Registry) { r.Channels[1].TextNotes = []string{"first\nsecond"} }, RuleInvalid},
		{"address read from a variable of a bad name", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA THREAD"}
		}, RuleInvalid},
		{"address qualifier with a bad variable name", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA HOME"}}
		}, RuleInvalid},
		{"root process variable outside the qualifiers", func(r *Registry) {
			r.Channels[1].Address = &AddressSpec{Env: "HOST_ID", Qualifiers: []string{"HOST_ROOT_START"}, RootPIDEnv: "HOST_ROOT_PID"}
		}, RuleInvalid},
		{"path qualifier that is not a qualifier", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA_HOME"},
				QualifierPaths: map[string]string{"ALPHA_DATA": "~/.alpha"}}
		}, RuleInvalid},
		{"path qualifier with a relative default", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA_HOME"},
				QualifierPaths: map[string]string{"ALPHA_HOME": ".alpha"}}
		}, RuleInvalid},
		{"a default that is not a qualifier", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA_PORT"},
				QualifierDefaults: map[string]string{"ALPHA_HOST": "5050"}}
		}, RuleInvalid},
		{"an empty default", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA_PORT"},
				QualifierDefaults: map[string]string{"ALPHA_PORT": ""}}
		}, RuleInvalid},
		{"a default and a default path of one qualifier", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA_HOME"},
				QualifierPaths: map[string]string{"ALPHA_HOME": "~/.alpha"}, QualifierDefaults: map[string]string{"ALPHA_HOME": "x"}}
		}, RuleInvalid},
		{"a path that holds a value and something else", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSONNot = map[string]string{"status": "queued"}
		}, RuleInvalid},
		{"something else on an absent path", func(r *Registry) {
			m := &r.Channels[1].Outcomes[0].Match
			m.JSONNot, m.JSONAbsent = map[string]string{"id": "x"}, []string{"id"}
		}, RuleInvalid},
		{"something else than a variable of no name", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSONNot = map[string]string{"id": "{env:1X}"}
		}, RuleInvalid},
		{"one path both required and absent", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSONAbsent = []string{"status"}
		}, RuleInvalid},
		{"an index with a leading zero", func(r *Registry) {
			m := &r.Channels[1].Outcomes[0].Match
			m.JSONAbsent = []string{"result.stages.00"}
			m.JSON = map[string]string{"status": "queued", "result.stages.0.state": "x"}
		}, RuleInvalid},
		{"dotted path with an empty element", func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSON = map[string]string{"result..stages": "queued"}
		}, RuleInvalid},
		{"list element and its absence in rows that differ on nothing else", func(r *Registry) {
			// Absence of one path does not part a row from a row of another
			// path: an answer with stages.0 and without stages.1 matches both.
			r.Channels[1].Outcomes = []OutcomeRow{
				{Match: Match{ExitCode: intp(0), JSON: map[string]string{"stages.0": "input_accepted"}}, Outcome: OutcomeInputWritten},
				{Match: Match{ExitCode: intp(0), JSONAbsent: []string{"stages.1"}}, Outcome: OutcomeUnknown},
			}
		}, RuleAmbiguousSign},
		{"capture path with an empty element", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "show"},
				Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(0)}, Result: AddresseeSame}}, Capture: []string{"id."}}
		}, RuleInvalid},
		{"path captured twice", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "show"},
				Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(0)}, Result: AddresseeSame}}, Capture: []string{"id", "id"}}
		}, RuleInvalid},
		{"program that is neither a name nor a variable", func(r *Registry) {
			r.Channels[1].Binaries[PlatformLinux] = []string{"{env:HOST_CLI}/host"}
		}, RuleInvalid},
		{"program from a variable of a bad name", func(r *Registry) {
			r.Channels[1].Binaries[PlatformLinux] = []string{"{env:HOST CLI}"}
		}, RuleInvalid},
		{"launcher on a channel outside step 5", func(r *Registry) {
			r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD"}
			r.Channels[0].Launcher = &Launcher{Process: ProcessSign{Executables: []string{"alpha-daemon"}}}
		}, RuleInvalid},
		{"launcher on a host without an address", func(r *Registry) {
			r.Channels[1].Launcher = &Launcher{Process: ProcessSign{Executables: []string{"host-daemon"}}}
		}, RuleInvalid},
		{"launcher without a process sign", func(r *Registry) {
			r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
			r.Channels[1].Launcher = &Launcher{}
		}, RuleInvalid},
		{"launcher keeping methods of a missing record", func(r *Registry) {
			r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
			r.Channels[1].Launcher = &Launcher{Process: ProcessSign{Executables: []string{"host-daemon"}},
				Keeps: map[string][]string{"beta": {MethodStream}}}
		}, RuleInvalid},
		{"launcher keeping a method kind outside the set", func(r *Registry) {
			r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
			r.Channels[1].Launcher = &Launcher{Process: ProcessSign{Executables: []string{"host-daemon"}},
				Keeps: map[string][]string{"alpha": {"poll"}}}
		}, RuleUnknownMethod},
		{"stderr JSON in the table of an http channel", func(r *Registry) {
			httpHost(r)
			r.Channels[1].Outcomes[0].Match.StderrJSON = map[string]string{"error.code": "BUSY"}
		}, RuleInvalid},
		{"two rows of one stderr code", func(r *Registry) {
			r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
				OutcomeRow{Match: Match{ExitCode: intp(1), StderrJSON: map[string]string{"error.code": "busy"}}, Outcome: OutcomeRefused},
				OutcomeRow{Match: Match{ExitCode: intp(1), StderrJSON: map[string]string{"error.code": "busy"}}, Outcome: OutcomeUnknown})
		}, RuleAmbiguousSign},
		{"rows on different criteria that one answer can match", func(r *Registry) {
			r.Channels[1].Outcomes = []OutcomeRow{
				{Match: Match{JSON: map[string]string{"status": "queued"}}, Outcome: OutcomeQueued},
				{Match: Match{JSON: map[string]string{"code": "busy"}}, Outcome: OutcomeRefused},
			}
		}, RuleAmbiguousSign},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			tc.mutate(r)
			err := r.Validate()
			if err == nil {
				t.Fatalf("Validate accepted the violation, want rule %s", tc.rule)
			}
			for _, got := range rulesOf(t, err) {
				if got != tc.rule {
					t.Fatalf("Validate reported %v, want only %s", err, tc.rule)
				}
			}
		})
	}
}

// Each case changes one field, or one relationship, of the working fixture.
// The refusal locates the invalid part of the document for the person editing it.
func TestValidate_RejectsMalformedRecords(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Registry)
		rule   Rule
		path   string
	}{
		{"general record without about", func(r *Registry) { r.General.About = "" }, RuleMissingAbout, "general.about"},
		{"general record without source", func(r *Registry) { r.General.Source = "" }, RuleMissingSource, "general.source"},
		{"a blank general warning after a valid one", func(r *Registry) {
			r.General.Warnings = append(r.General.Warnings, " ")
		}, RuleInvalid, "general.warnings[1]"},
		{"shell list without a source", func(r *Registry) { r.Shells.Source = "" }, RuleMissingSource, "shells.source"},
		{"shell list without names", func(r *Registry) { r.Shells.Names = nil }, RuleInvalid, "shells.names"},
		{"shell given as a path", func(r *Registry) { r.Shells.Names[1] = "bin/bash" }, RuleInvalid, "shells.names[1]"},
		{"shell given as whitespace", func(r *Registry) { r.Shells.Names[1] = " " }, RuleInvalid, "shells.names[1]"},
		{"same order within a step", func(r *Registry) {
			other := r.Channels[0]
			other.ID = "other-queue"
			r.Channels = append(r.Channels, other)
		}, RuleInvalid, "channels[3].order"},
		{"invalid engine id pointing at a known record", func(r *Registry) {
			r.ZavodEngines = map[string]string{"Upper": "alpha"}
		}, RuleInvalid, "zavodEngines.Upper"},
		{"an agent id outside the id form", func(r *Registry) {
			r.Agents[0].ID = "Upper"
			r.ZavodEngines = nil
		}, RuleBadID, "agents[0].id"},
		{"agent without a process sign", func(r *Registry) { r.Agents[0].Process = ProcessSign{} }, RuleInvalid, "agents[0].process"},
		{"an agent executable given as a path", func(r *Registry) {
			r.Agents[0].Process.Executables = []string{"bin/alpha"}
		}, RuleInvalid, "agents[0].process.executables[0]"},
		{"an agent argument basename given as a path", func(r *Registry) {
			r.Agents[0].Process.ArgvBaseNames = []string{"app/alpha.js"}
		}, RuleInvalid, "agents[0].process.argvBaseNames[0]"},
		{"empty argument after a valid process sign", func(r *Registry) {
			r.Agents[0].Process.Argv = []string{"--quiet", " "}
		}, RuleInvalid, "agents[0].process.argv[1]"},
		{"an agent with a blank warning", func(r *Registry) {
			r.Agents[0].Warnings = []string{" "}
		}, RuleInvalid, "agents[0].warnings[0]"},
		{"an agent method with a blank instruction", func(r *Registry) {
			r.Agents[0].Methods[0].Instruction = " "
		}, RuleInvalid, "agents[0].methods[0].instruction"},
		{"delivery to a missing channel", func(r *Registry) { r.Agents[0].Methods[1].Channel = "missing" }, RuleInvalid, "agents[0].methods[1].channel"},
		{"delivery to a host channel", func(r *Registry) { r.Agents[0].Methods[1].Channel = "host" }, RuleInvalid, "agents[0].methods[1].channel"},
		{"process path with an empty element", func(r *Registry) {
			r.Agents[0].Process.Scripts = []ScriptSign{{Interpreters: []string{"node"}, PathTail: "lib//alpha.js"}}
		}, RuleInvalid, "agents[0].process.scripts[0].pathTail"},
		{"variable fold without a comparison", func(r *Registry) {
			r.Channels[0].Detect.Env[0] = EnvCondition{Name: "ALPHA_THREAD", Fold: FoldStripLower}
		}, RuleInvalid, "channels[0].detect.env[0].fold"},
		{"variable fold with only an empty comparison", func(r *Registry) {
			r.Channels[0].Detect.Env[0] = EnvCondition{Name: "ALPHA_THREAD", Equals: strp(""), Fold: FoldStripLower}
		}, RuleInvalid, "channels[0].detect.env[0].fold"},
		{"a negative launch option inside an alternative", func(r *Registry) {
			r.Agents[0].Methods[0].Conditions.AnyOf = []Conditions{
				{Platform: "windows"},
				{Platform: "posix", AgentOptionsAbsent: []string{"--no-stream"}},
			}
		}, RuleInvalid, "agents[0].methods[0].conditions.anyOf[1]"},
		{"setting path without a root", func(r *Registry) {
			r.Agents[0].Methods[0].Conditions.Settings = []SettingCondition{{Path: "settings.json", Format: SettingJSON, Key: "x", Equals: json.RawMessage(`true`)}}
		}, RuleInvalid, "agents[0].methods[0].conditions.settings[0].path"},
		{"setting path with an invalid home variable", func(r *Registry) {
			r.Agents[0].Methods[0].Conditions.Settings = []SettingCondition{{Path: "{env:9HOME}/settings.json", Format: SettingJSON, Key: "x", Equals: json.RawMessage(`true`)}}
		}, RuleInvalid, "agents[0].methods[0].conditions.settings[0].path"},
		{"a setting without a key", func(r *Registry) {
			r.Agents[0].Methods[0].Conditions.Settings = []SettingCondition{
				{Path: "~/.alpha/settings.json", Format: SettingJSON, Key: " ", Equals: json.RawMessage(`true`)},
			}
		}, RuleInvalid, "agents[0].methods[0].conditions.settings[0].key"},
		{"a zero line limit", func(r *Registry) {
			r.Channels[0].Limits = &Limits{Line: &Limit{Max: 0, Unit: "chars"}}
		}, RuleInvalid, "channels[0].limits.line.max"},
		{"a batch limit with an unknown unit", func(r *Registry) {
			r.Channels[0].Limits = &Limits{Batch: &Limit{Max: 2, Unit: "pages"}}
		}, RuleInvalid, "channels[0].limits.batch.unit"},
		{"rate limit without a positive burst", func(r *Registry) {
			r.Channels[0].Limits = &Limits{Rate: &Rate{Burst: 0, IntervalSec: 5}}
		}, RuleInvalid, "channels[0].limits.rate"},
		{"rate limit without a positive interval", func(r *Registry) {
			r.Channels[0].Limits = &Limits{Rate: &Rate{Burst: 2, IntervalSec: 0}}
		}, RuleInvalid, "channels[0].limits.rate"},
		{"an unknown channel kind", func(r *Registry) { r.Channels[0].Kind = "queue" }, RuleInvalid, "channels[0].kind"},
		{"channel without a detection sign", func(r *Registry) { r.Channels[1].Detect = Conditions{} }, RuleInvalid, "channels[1].detect"},
		{"channel without outcome rows", func(r *Registry) { r.Channels[0].Outcomes = nil }, RuleInvalid, "channels[0].outcomes"},
		{"a pane PID source on an addressed channel", func(r *Registry) {
			r.Channels[0].PanePID = &PanePID{Argv: []string{"alpha", "pid"}}
		}, RuleInvalid, "channels[0].panePid"},
		{"an argv channel without platforms", func(r *Registry) { r.Channels[0].Binaries = nil }, RuleInvalid, "channels[0].binaries"},
		{"an unknown platform", func(r *Registry) {
			r.Channels[0].Binaries = map[string][]string{"plan9": {"alpha"}}
		}, RuleInvalid, "channels[0].binaries.plan9"},
		{"a platform without a binary", func(r *Registry) {
			r.Channels[0].Binaries = map[string][]string{PlatformLinux: nil}
		}, RuleInvalid, "channels[0].binaries.linux"},
		{"a binary with a partial variable", func(r *Registry) {
			r.Channels[0].Binaries[PlatformLinux] = []string{"{env:BIN}/alpha"}
		}, RuleInvalid, "channels[0].binaries.linux[0]"},
		{"a binary with a literal prefix before its variable", func(r *Registry) {
			r.Channels[0].Binaries[PlatformLinux] = []string{"alpha-{env:BIN}"}
		}, RuleInvalid, "channels[0].binaries.linux[0]"},
		{"a channel with a blank warning", func(r *Registry) {
			r.Channels[1].Warnings = []string{" "}
		}, RuleInvalid, "channels[1].warnings[0]"},
		{"a launcher with an invalid script sign", func(r *Registry) {
			c := &r.Channels[1]
			c.Address = &AddressSpec{Env: "HOST_ID"}
			c.Launcher = &Launcher{Process: ProcessSign{Scripts: []ScriptSign{
				{Interpreters: []string{"node"}, PathTail: "app//host.js"},
			}}}
		}, RuleInvalid, "channels[1].launcher.process.scripts[0].pathTail"},
		{"a launcher executable given as a path", func(r *Registry) {
			c := &r.Channels[1]
			c.Address = &AddressSpec{Env: "HOST_ID"}
			c.Launcher = &Launcher{Process: ProcessSign{Executables: []string{"app/host"}}}
		}, RuleInvalid, "channels[1].launcher.process.executables[0]"},
		{"a launcher argument basename given as a path", func(r *Registry) {
			c := &r.Channels[1]
			c.Address = &AddressSpec{Env: "HOST_ID"}
			c.Launcher = &Launcher{Process: ProcessSign{ArgvBaseNames: []string{"app/host.js"}}}
		}, RuleInvalid, "channels[1].launcher.process.argvBaseNames[0]"},
		{"a blank launcher argument after a valid argument", func(r *Registry) {
			c := &r.Channels[1]
			c.Address = &AddressSpec{Env: "HOST_ID"}
			c.Launcher = &Launcher{Process: ProcessSign{Argv: []string{"host.js", " "}}}
		}, RuleInvalid, "channels[1].launcher.process.argv[1]"},
		{"an argv executor with no timeout", func(r *Registry) { r.Channels[0].Executor.TimeoutSec = 0 }, RuleInvalid, "channels[0].executor.timeoutSec"},
		{"an HTTP request mixed into an argv executor", func(r *Registry) {
			r.Channels[0].Executor.HTTP = &HTTPRequest{}
		}, RuleInvalid, "channels[0].executor.http"},
		{"an unknown argument feed", func(r *Registry) { r.Channels[0].Executor.Feed = "pipe" }, RuleInvalid, "channels[0].executor.feed"},
		{"a text argument in a stdin executor", func(r *Registry) {
			r.Channels[0].Executor.Argv = append(r.Channels[0].Executor.Argv, "{text}")
		}, RuleInvalid, "channels[0].executor.argv"},
		{"a missing file argument in a file executor", func(r *Registry) {
			r.Channels[1].Executor.Argv = []string{"host", "send"}
		}, RuleInvalid, "channels[1].executor.argv"},
		{"an argv executor without arguments", func(r *Registry) { r.Channels[0].Executor.Argv = nil }, RuleInvalid, "channels[0].executor.argv"},
		{"a variable as the argv program", func(r *Registry) {
			r.Channels[0].Executor.Argv[0] = "{env:PROGRAM}"
		}, RuleInvalid, "channels[0].executor.argv[0]"},
		{"a blank argv program", func(r *Registry) {
			r.Channels[0].Executor.Argv[0] = " "
		}, RuleInvalid, "channels[0].executor.argv[0]"},
		{"an invalid argv placeholder after a valid argument", func(r *Registry) {
			r.Channels[0].Executor.Argv = []string{"alpha", "queue", "{env:ALPHA THREAD}"}
		}, RuleInvalid, "channels[0].executor.argv[2]"},
		{"a variable as a pane probe program", func(r *Registry) {
			r.Channels[2].PanePID.Argv[0] = "{env:PROGRAM}"
		}, RuleInvalid, "channels[2].panePid.argv[0]"},
		{"an empty pane probe program", func(r *Registry) {
			r.Channels[2].PanePID.Argv[0] = " "
		}, RuleInvalid, "channels[2].panePid.argv[0]"},
		{"a pane probe without arguments", func(r *Registry) { r.Channels[2].PanePID.Argv = nil }, RuleInvalid, "channels[2].panePid.argv"},
		{"an invalid pane probe placeholder after a valid argument", func(r *Registry) {
			r.Channels[2].PanePID.Argv = []string{"mux", "pid", "{env:BAD PANE}"}
		}, RuleInvalid, "channels[2].panePid.argv[2]"},
		{"an empty argument in a pane probe", func(r *Registry) {
			r.Channels[2].PanePID.Argv = []string{"mux", "pid", ""}
		}, RuleInvalid, "channels[2].panePid.argv[2]"},
		{"an unknown idle mode", func(r *Registry) { r.Channels[0].Idle.Type = "until-ready" }, RuleInvalid, "channels[0].idle.type"},
		{"an idle command without a positive timeout", func(r *Registry) {
			r.Channels[0].Idle = Idle{Type: IdleArgv, Argv: []string{"alpha", "status"}}
		}, RuleInvalid, "channels[0].idle.timeoutSec"},
		{"a command in a builtin idle check", func(r *Registry) {
			r.Channels[1].Idle.Argv = []string{"host"}
		}, RuleInvalid, "channels[1].idle.argv"},
		{"an idle command with an event text", func(r *Registry) {
			r.Channels[0].Idle = Idle{Type: IdleArgv, Argv: []string{"alpha", "{text}"}, TimeoutSec: 1}
		}, RuleProbeFeedsText, "channels[0].idle.argv[1]"},
		{"a command in a directory probe", func(r *Registry) {
			r.Channels[0].Probes[0].Argv = []string{"alpha"}
		}, RuleInvalid, "channels[0].probes[0].argv"},
		{"a directory probe with a result table", func(r *Registry) {
			r.Channels[0].Probes[0].Results = []ProbeResultRow{{Match: Match{ExitCode: intp(0)}, Result: ProbeAvailable}}
		}, RuleInvalid, "channels[0].probes[0].results"},
		{"a directory probe with an address", func(r *Registry) {
			r.Channels[0].Probes[0].Address = "localhost:80"
		}, RuleInvalid, "channels[0].probes[0].address"},
		{"a probe path with a placeholder after the home variable", func(r *Registry) {
			r.Channels[0].Probes[0].Paths = []string{"{env:HOME}/{env:DIR}"}
			r.Channels[0].Probes[0].Path = ""
		}, RuleInvalid, "channels[0].probes[0].paths[0]"},
		{"a probe path with a home prefix alone", func(r *Registry) {
			r.Channels[0].Probes[0].Path = "~/"
		}, RuleInvalid, "channels[0].probes[0].path"},
		{"a probe path with an invalid variable", func(r *Registry) {
			r.Channels[0].Probes[0].Path = "{env:BAD NAME}/queue"
		}, RuleInvalid, "channels[0].probes[0].path"},
		{"a probe path with an unfinished variable", func(r *Registry) {
			r.Channels[0].Probes[0].Path = "{env:ALPHA_HOME/queue"
		}, RuleInvalid, "channels[0].probes[0].path"},
		{"an argv probe without results", func(r *Registry) { r.Channels[2].Probes[0].Results = nil }, RuleInvalid, "channels[2].probes[0].results"},
		{"a path in an argv probe", func(r *Registry) {
			r.Channels[2].Probes[0].Path = "/opt/pane.sock"
		}, RuleInvalid, "channels[2].probes[0]"},
		{"a path list in an argv probe", func(r *Registry) {
			r.Channels[2].Probes[0].Paths = []string{"/opt/pane.sock"}
		}, RuleInvalid, "channels[2].probes[0]"},
		{"an address in an argv probe", func(r *Registry) {
			r.Channels[2].Probes[0].Address = "localhost:80"
		}, RuleInvalid, "channels[2].probes[0]"},
		{"an unknown result of an argv probe", func(r *Registry) {
			r.Channels[2].Probes[0].Results[0].Result = "running"
		}, RuleUnknownOutcome, "channels[2].probes[0].results[0].result"},
		{"an HTTP status on an argv probe", func(r *Registry) {
			r.Channels[2].Probes[0].Results[0].Match = Match{HTTPStatus: intp(200)}
		}, RuleInvalid, "channels[2].probes[0].results[0].match.httpStatus"},
		{"a command on a TCP reachability probe", func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeTCPReach, Source: "fixture",
				Address: "localhost:8080", Argv: []string{"helper"}}
		}, RuleProbeSends, "channels[0].probes[0].argv"},
		{"a single path on a TCP reachability probe", func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeTCPReach, Source: "fixture",
				Address: "localhost:8080", Path: "/run/service.sock"}
		}, RuleInvalid, "channels[0].probes[0].path"},
		{"an invalid variable for a TCP reachability probe", func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeTCPReach, Source: "fixture", Address: "{env:INVALID NAME}"}
		}, RuleInvalid, "channels[0].probes[0].address"},
		{"an unknown addressee process check", func(r *Registry) {
			r.Channels[0].Addressee.Process = "busy"
		}, RuleInvalid, "channels[0].addressee.process"},
		{"a process check on an addressed channel", func(r *Registry) {
			r.Channels[0].Addressee.Process = ProcessAlive
		}, RuleInvalid, "channels[0].addressee.process"},
		{"a blind channel checking only that the process is alive", func(r *Registry) {
			r.Channels[2].Addressee.Process = ProcessAlive
		}, RuleInvalid, "channels[2].addressee.process"},
		{"an addressee command without results", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "check"}}
		}, RuleInvalid, "channels[1].addressee.command.results"},
		{"an invalid argument in an addressee command", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{
				Argv:    []string{"host", "check", "{env:INVALID NAME}"},
				Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(0)}, Result: AddresseeSame}},
			}
		}, RuleInvalid, "channels[1].addressee.command.argv[2]"},
		{"an addressee result without a criterion", func(r *Registry) {
			r.Channels[1].Addressee.Command = &AddresseeCommand{
				Argv:    []string{"host", "check"},
				Results: []AddresseeResultRow{{Result: AddresseeSame}},
			}
		}, RuleAmbiguousSign, "channels[1].addressee.command.results[0].match"},
		{"root boot id outside the address qualifiers", func(r *Registry) {
			c := &r.Channels[1]
			c.Address = &AddressSpec{Env: "HOST_ID", Qualifiers: []string{"ROOT_PID", "ROOT_START"}}
			c.Addressee.RootLife = &RootLife{PIDEnv: "ROOT_PID", StartEnv: "ROOT_START", BootIDEnv: "ROOT_BOOT"}
		}, RuleInvalid, "channels[1].addressee.rootLife.bootIdEnv"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			tc.mutate(r)
			requireViolation(t, r.Validate(), tc.rule, tc.path)
		})
	}
}

func TestValidate_ReportsConflictingBlindChannelFields(t *testing.T) {
	r := validRegistry()
	r.Channels[2].Kind = KindAddressed

	var violations ValidationErrors
	err := r.Validate()
	if !errors.As(err, &violations) || len(violations) != 2 {
		t.Fatalf("want the two violations of an addressed channel with a blind process check, got %v", err)
	}
	for _, violation := range violations {
		if violation.Rule != RuleInvalid {
			t.Fatalf("got %s at %s, want %s", violation.Rule, violation.Path, RuleInvalid)
		}
	}
	paths := []string{violations[0].Path, violations[1].Path}
	slices.Sort(paths)
	if !slices.Equal(paths, []string{"channels[2].addressee.process", "channels[2].kind"}) {
		t.Fatalf("want the addresses of the process check and kind fields, got %v", paths)
	}
}

func TestValidate_ReportsTextInEveryArgumentOfAConnectOnlyProbe(t *testing.T) {
	r := validRegistry()
	r.Channels[0].Probes[0] = Probe{
		Type:    ProbeTCPReach,
		Source:  "fixture",
		Address: "localhost:8080",
		Argv:    []string{"helper", "{text}", "{textFile}"},
	}
	err := r.Validate()
	requireReportedRule(t, err, RuleProbeSends, "channels[0].probes[0].argv")
	requireReportedRule(t, err, RuleProbeFeedsText, "channels[0].probes[0].argv[1]")
	requireReportedRule(t, err, RuleProbeFeedsText, "channels[0].probes[0].argv[2]")
}

func TestValidate_ReportsInvalidRootVariableNames(t *testing.T) {
	r := validRegistry()
	c := &r.Channels[1]
	c.Address = &AddressSpec{
		Env:        "HOST_ID",
		Qualifiers: []string{"BAD PID", "ROOT_START", "ROOT_BOOT"},
		RootPIDEnv: "BAD PID",
	}
	c.Addressee.RootLife = &RootLife{PIDEnv: "BAD PID", StartEnv: "ROOT_START", BootIDEnv: "ROOT_BOOT"}
	err := r.Validate()
	requireReportedRule(t, err, RuleInvalid, "channels[1].address.rootPidEnv")
	requireReportedRule(t, err, RuleInvalid, "channels[1].addressee.rootLife.pidEnv")
}

func TestValidate_RejectsMalformedHTTPChannel(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Channel)
		rule   Rule
		path   string
	}{
		{"argv alongside the request", func(c *Channel) { c.Executor.Argv = []string{"host"} }, RuleInvalid, "executor"},
		{"feed alongside the request", func(c *Channel) { c.Executor.Feed = FeedStdin }, RuleInvalid, "executor"},
		{"unknown request method", func(c *Channel) { c.Executor.HTTP.Method = "GET" }, RuleInvalid, "executor.http.method"},
		{"empty name for a fixed field", func(c *Channel) {
			c.Executor.HTTP.BodyFixed = map[string]string{"": "value"}
		}, RuleInvalid, "executor.http.bodyFixed"},
		{"missing request text field", func(c *Channel) {
			c.Executor.HTTP.BodyField = ""
		}, RuleInvalid, "executor.http.bodyField"},
		{"missing endpoint URL field", func(c *Channel) {
			c.Executor.HTTP.EndpointFile.URLField = ""
		}, RuleInvalid, "executor.http.endpointFile.urlField"},
		{"bad second endpoint path", func(c *Channel) {
			c.Executor.HTTP.EndpointFile.Paths[1] = "~/{env:HOST_DIR}/service.json"
		}, RuleInvalid, "executor.http.endpointFile.paths[1]"},
		{"endpoint followed by text outside its path", func(c *Channel) {
			c.Executor.HTTP.URL = "{endpoint}messages"
		}, RuleInvalid, "executor.http.url"},
		{"endpoint path with a broken percent escape", func(c *Channel) {
			c.Executor.HTTP.URL = "{endpoint}/messages/%zz"
		}, RuleInvalid, "executor.http.url"},
		{"a path in a GET probe", func(c *Channel) { c.Probes[0].Path = "/ready" }, RuleInvalid, "probes[0]"},
		{"a path list in a GET probe", func(c *Channel) { c.Probes[0].Paths = []string{"/ready"} }, RuleInvalid, "probes[0]"},
		{"argv in a GET probe", func(c *Channel) { c.Probes[0].Argv = []string{"host"} }, RuleInvalid, "probes[0]"},
		{"an address in a GET probe", func(c *Channel) { c.Probes[0].Address = "localhost:8080" }, RuleInvalid, "probes[0]"},
		{"unknown result of a GET probe", func(c *Channel) {
			c.Probes[0].Results[0].Result = "queued"
		}, RuleUnknownOutcome, "probes[0].results[0].result"},
		{"GET probe result without a criterion", func(c *Channel) {
			c.Probes[0].Results[0].Match = Match{}
		}, RuleAmbiguousSign, "probes[0].results[0].match"},
		{"GET probe result with an exit code", func(c *Channel) {
			c.Probes[0].Results[0].Match = Match{ExitCode: intp(0)}
		}, RuleInvalid, "probes[0].results[0].match.exitCode"},
		{"GET probe ignores the endpoint file", func(c *Channel) {
			c.Probes[0].URL = "https://api.example.com/ready"
		}, RuleInvalid, "probes[0].url"},
		{"GET probe gives the endpoint path without its base", func(c *Channel) {
			c.Probes[0].URL = "/ready"
		}, RuleInvalid, "probes[0].url"},
		{"GET check ignores the endpoint file", func(c *Channel) {
			c.Addressee.Command.HTTPGet = "https://api.example.com/ready"
		}, RuleInvalid, "addressee.command.httpGet"},
		{"one argument in a GET check", func(c *Channel) {
			c.Addressee.Command.Argv = []string{"host"}
		}, RuleInvalid, "addressee.command"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			endpointChannel(r)
			tc.mutate(&r.Channels[1])
			requireViolation(t, r.Validate(), tc.rule, "channels[1]."+tc.path)
		})
	}
	t.Run("HTTP executor without a request", func(t *testing.T) {
		r := validRegistry()
		httpHost(r)
		r.Channels[1].Executor.HTTP = nil
		requireViolation(t, r.Validate(), RuleInvalid, "channels[1].executor.http")
	})
	t.Run("GET probe when the request is missing", func(t *testing.T) {
		r := validRegistry()
		endpointChannel(r)
		channel := &r.Channels[1]
		channel.Executor.HTTP = nil
		channel.Addressee.Command = nil
		var violations ValidationErrors
		if err := r.Validate(); !errors.As(err, &violations) || len(violations) != 2 {
			t.Fatalf("expected invalid request and GET probe, got %v", err)
		}
		for _, path := range []string{"channels[1].executor.http", "channels[1].probes[0].url"} {
			if !slices.ContainsFunc(violations, func(v *ValidationError) bool { return v.Rule == RuleInvalid && v.Path == path }) {
				t.Fatalf("expected invalid field %s, got %v", path, violations)
			}
		}
	})
}

// TestValidate_AcceptsEveryProbeType — P-7 (row #8): each of the four probe
// types in a correct record passes, so the schema takes all of them before
// any record uses them.
func TestValidate_AcceptsEveryProbeType(t *testing.T) {
	probes := map[string]Probe{
		ProbeArgv: {Type: ProbeArgv, Source: "fixture", Argv: []string{"alpha", "ping"},
			Results: []ProbeResultRow{{Match: Match{ExitCode: intp(0)}, Result: ProbeAvailable}, {Match: Match{ExitCode: intp(2)}, Result: ProbeUnavailable}}},
		ProbeDirWritable:   {Type: ProbeDirWritable, Source: "fixture", Path: "{env:ALPHA_HOME}/queue"},
		ProbeSocketConnect: {Type: ProbeSocketConnect, Source: "fixture", Path: "{env:ALPHA_HOME}/ctl.sock"},
		ProbeTCPReach:      {Type: ProbeTCPReach, Source: "fixture", Address: "{env:ALPHA_ADDR}"},
	}
	for typ, p := range probes {
		t.Run(typ, func(t *testing.T) {
			r := validRegistry()
			r.Channels[0].Probes = []Probe{p}
			if err := r.Validate(); err != nil {
				t.Fatalf("a correct %s probe was refused: %v", typ, err)
			}
		})
	}
}

// TestLoad — P-1, R-1 (row #9): Load refuses a malformed document and a
// well-formed but invalid one (it runs Validate), loads the embedded
// registry.json, and resolves a known id to its record and any other name
// of the right form to the general record.
func TestLoad(t *testing.T) {
	t.Run("malformed", func(t *testing.T) {
		for _, tc := range []struct{ name, doc string }{
			{"empty document", ""},
			{"unclosed object", `{"schemaVersion":1`},
			{"unclosed array", `{"agents":[{}`},
			{"invalid object field", `{"agents":[{}, {"id":}]}`},
			{"invalid scalar", `{"schemaVersion":truth}`},
			{"wrong scalar type", `{"schemaVersion":"1"}`},
			{"array in a scalar field", `{"schemaVersion":[1]}`},
			{"object in a scalar field", `{"schemaVersion":{"value":1}}`},
			{"trailing document", `{} {}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				loaded, err := Load([]byte(tc.doc))
				if loaded != nil {
					t.Fatal("Load returned a registry for a malformed document")
				}
				requireViolation(t, err, RuleMalformed, "$")
			})
		}
	})
	t.Run("case and repeated keys", func(t *testing.T) {
		r := validRegistry()
		httpHost(r)
		r.Agents[0].Methods[0].Conditions.Settings = []SettingCondition{{
			Path: "~/.alpha/settings.json", Format: SettingJSON, Key: "delivery",
			Equals: json.RawMessage(`{"mode":"queue","Mode":"literal"}`),
		}}
		doc, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		valid := string(doc)
		for _, tc := range []struct{ name, before, after, path string }{
			{"unknown top-level key", `"schemaVersion":1`, `"schemaVersion":1,"surprise":true`, "$.surprise"},
			{"top-level key in another case", `"schemaVersion":1`, `"SchemaVersion":1`, "$.SchemaVersion"},
			{"nested key in another case", `"about":"fixture agent"`, `"About":"fixture agent"`, "$.agents[0].About"},
			{"key under an optional request", `"method":"POST"`, `"method":"POST","Method":"POST"`, "$.channels[1].executor.http.Method"},
			{"repeated top-level key", `"schemaVersion":1`, `"schemaVersion":1,"schemaVersion":1`, "$.schemaVersion"},
			{"repeated key in a schema object", `"method":"POST"`, `"method":"POST","method":"POST"`, "$.channels[1].executor.http.method"},
			{"repeated key of a map", `"alpha-engine":"alpha"`, `"alpha-engine":"alpha","alpha-engine":"alpha"`, "$.zavodEngines.alpha-engine"},
			{"repeated key in a raw setting value", `"mode":"queue"`, `"mode":"queue","mode":"stream"`,
				"$.agents[0].methods[0].conditions.settings[0].equals.mode"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if count := strings.Count(valid, tc.before); count != 1 {
					t.Fatalf("key for the test fixture occurs %d times, want 1", count)
				}
				bad := strings.Replace(valid, tc.before, tc.after, 1)
				loaded, err := Load([]byte(bad))
				if loaded != nil {
					t.Fatal("Load returned a registry with an invalid key")
				}
				violation := requireViolation(t, err, RuleMalformed, "$")
				path, _, _ := strings.Cut(violation.Detail, ": ")
				if path != tc.path {
					t.Fatalf("invalid key reported at %q, want %q", path, tc.path)
				}
			})
		}
		if _, err := Load(doc); err != nil {
			t.Fatalf("the unaltered document does not load: %v", err)
		}
	})
	t.Run("invalid document runs into Validate", func(t *testing.T) {
		r := validRegistry()
		r.Agents[0].About = ""
		doc, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Load(doc)
		requireViolation(t, err, RuleMissingAbout, "agents[0].about")
	})
	t.Run("embedded registry", func(t *testing.T) {
		if _, err := Load(Embedded()); err != nil {
			t.Fatalf("the embedded registry.json does not load: %v", err)
		}
	})
	t.Run("resolve", func(t *testing.T) {
		doc, err := json.Marshal(validRegistry())
		if err != nil {
			t.Fatal(err)
		}
		reg, err := Load(doc)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		known := reg.Resolve("alpha")
		if !known.Known() || known.Agent.ID != "alpha" {
			t.Fatalf("Resolve(alpha) = %+v, want the alpha record", known)
		}
		other := reg.Resolve("gamma")
		if other.Known() || other.General == nil || other.General.About != "general record" {
			t.Fatalf("Resolve(gamma) = %+v, want the general record", other)
		}
	})
}

func TestStrictRegistryJSON_ReportsSyntaxErrors(t *testing.T) {
	schema := reflect.TypeFor[Registry]()
	for _, tc := range []struct{ name, doc, path string }{
		{"invalid object key", `{1:"value"}`, "$"},
		{"missing value", `{"schemaVersion":`, "$.schemaVersion"},
		{"invalid value in the second array element", `{"agents":[{},{"id":}]}`, "$.agents[1].id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkStrictJSON([]byte(tc.doc), schema)
			if err == nil {
				t.Fatal("invalid JSON was accepted")
			}
			path, _, _ := strings.Cut(err.Error(), ": ")
			if path != tc.path {
				t.Fatalf("syntax failure reported at %q, want %q", path, tc.path)
			}
		})
	}
	for _, tc := range []struct{ name, doc string }{
		{"missing object closer", `{"schemaVersion":1`},
		{"missing array closer", `{"agents":[{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkStrictJSON([]byte(tc.doc), schema); err == nil {
				t.Fatal("unfinished JSON was accepted")
			}
		})
	}
	// A JSON number can be syntactically valid even when it is too large
	// to decode into the field. The schema decoder handles its range.
	t.Run("valid number outside the schema range", func(t *testing.T) {
		doc := []byte(`{"schemaVersion":1e400}`)
		if err := checkStrictJSON(doc, schema); err != nil {
			t.Fatalf("strict parser rejected a valid JSON number: %v", err)
		}
		_, err := Load(doc)
		requireViolation(t, err, RuleMalformed, "$")
	})
}

// TestValidate_EnvPatternSubset — an EnvCondition pattern is validated by
// Go and applied by Python, so only the subset both read alike passes:
// constructs whose meaning differs (escape classes, anchors, POSIX classes,
// {,m}, flags, class set operations) are refused.
func TestValidate_EnvPatternSubset(t *testing.T) {
	accepted := []string{
		"[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}",
		"skm_[A-Za-z0-9]+",
		`a\.b|c(?:d|e)*?`,
		"[^/]+",
		`(alpha|beta).+?`,
		`[\[\]\-\^\\]{2,10}?`,
		`[a-z]{1000}`,
		`(?:a+b?|c[ab]{9})`,
		`r{3,}?`,
		`\-{1,2}`,
		`x [ ~]~\]\}`,
	}
	refused := []string{
		`\d+`, "^abc$", `a\z`, "[[:alpha:]]+", "a{,3}", "(?i)abc", "[a&&b]", "a{2", "(ab", "x{1001}", "é",
		"a\x00z", `ab\`, `ab)`, `[]ab]`, `[^]ab]`, `[`, `[a-z`, "[a\x00z]", `[\d]`, `[a~~z]`,
		`a{00001}`, `a{zero}`, `a{.}`, `a{2,x}`, `a{3,1001}`, `a{3,2}`, `a{2}(?i:b)`,
		`ab{2`, `ab{zero}`,
		`a|+b`, `a({2})`, `a+{2}`, `a{2}+`, `[z-a]`,
		`[[]`, `[a||z]`, `[a--z]`,
		`a)b(c`, `a[a||z]`, `[]a[b]`, `[^]a[b]`,
		`a|{01}`, `(?:{01})`, `a({01})`, `a+{01}`, `a{2}{01}`,
		"x\x1fy", "x\x7fy", "[x\x1f]", "[x\x7f]", `a]`, `a}`,
	}
	for _, p := range accepted {
		r := validRegistry()
		r.Channels[0].Detect.Env[0].Pattern = p
		if err := r.Validate(); err != nil {
			t.Fatalf("pattern %q was refused: %v", p, err)
		}
	}
	for _, p := range refused {
		t.Run(p, func(t *testing.T) {
			r := validRegistry()
			r.Channels[0].Detect.Env[0].Pattern = p
			requireViolation(t, r.Validate(), RuleInvalid, "channels[0].detect.env[0].pattern")
		})
	}
}

func TestValidate_EnvPatternRejectsZeroPaddedRepeatCounts(t *testing.T) {
	for _, pattern := range []string{`x{01}`, `x{00,}`, `x{01,2}`, `x{0,02}`} {
		t.Run(pattern, func(t *testing.T) {
			r := validRegistry()
			r.Channels[0].Detect.Env[0].Pattern = pattern
			requireViolation(t, r.Validate(), RuleInvalid, "channels[0].detect.env[0].pattern")
		})
	}
	for _, pattern := range []string{`x{0}`, `x{0,}`, `x{0,2}`} {
		t.Run(pattern, func(t *testing.T) {
			r := validRegistry()
			r.Channels[0].Detect.Env[0].Pattern = pattern
			if err := r.Validate(); err != nil {
				t.Fatalf("pattern %q with a zero count was refused: %v", pattern, err)
			}
		})
	}
}

// TestValidate_AcceptsEveryWindowsShell: each shell of the closed set, and
// none named, passes.
func TestValidate_AcceptsEveryWindowsShell(t *testing.T) {
	for _, sh := range []string{"", WindowsShellPowerShell, WindowsShellPwsh, WindowsShellGitBash} {
		r := validRegistry()
		r.Agents[0].WindowsShell = sh
		if err := r.Validate(); err != nil {
			t.Fatalf("Windows shell %q was refused: %v", sh, err)
		}
	}
}

// TestValidate_RefusesAShellWithoutCommands — US-11: the monitor builds its
// commands for Git Bash, pwsh and Windows PowerShell only, so a record that
// names another shell (cmd among them) is refused with RuleInvalid instead
// of being given commands of a shell it does not run.
func TestValidate_RefusesAShellWithoutCommands(t *testing.T) {
	for _, sh := range []string{"cmd", "bash", "PowerShell"} {
		r := validRegistry()
		r.Agents[0].WindowsShell = sh
		err := r.Validate()
		if err == nil {
			t.Fatalf("Windows shell %q was accepted", sh)
		}
		if rules := rulesOf(t, err); len(rules) != 1 || rules[0] != RuleInvalid {
			t.Fatalf("Windows shell %q: %v, want one %s", sh, err, RuleInvalid)
		}
	}
}

// TestValidate_Window — US-10 (the window model of a harness, row #42): a
// whole window passes, a method without one passes, and a window given in
// part (a field left out of the document) or with a field that is not
// positive is refused with RuleInvalid naming that field.
func TestValidate_Window(t *testing.T) {
	whole := `{"lengthMs":200,"lines":50,"budget":30,"refillSec":20}`
	withWindow := func(doc string) *Registry {
		var w Window
		if err := json.Unmarshal([]byte(doc), &w); err != nil {
			t.Fatalf("decode the window %s: %v", doc, err)
		}
		r := validRegistry()
		r.Agents[0].Methods[0].Limits = &Limits{Window: &w}
		return r
	}
	if err := withWindow(whole).Validate(); err != nil {
		t.Fatalf("a whole window was refused: %v", err)
	}
	r := validRegistry()
	r.Agents[0].Methods[0].Limits = &Limits{Line: &Limit{Max: 400, Unit: UnitChars}}
	if err := r.Validate(); err != nil {
		t.Fatalf("limits without a window were refused: %v", err)
	}
	for _, tc := range []struct{ doc, field string }{
		{`{"lengthMs":200,"lines":50,"budget":30}`, "refillSec"},
		{`{"lines":50,"budget":30,"refillSec":20}`, "lengthMs"},
		{`{"lengthMs":200,"lines":0,"budget":30,"refillSec":20}`, "lines"},
		{`{"lengthMs":200,"lines":50,"budget":-1,"refillSec":20}`, "budget"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			err := withWindow(tc.doc).Validate()
			if err == nil {
				t.Fatalf("the window %s was accepted", tc.doc)
			}
			var verrs ValidationErrors
			if !errors.As(err, &verrs) || len(verrs) != 1 || verrs[0].Rule != RuleInvalid ||
				!strings.HasSuffix(verrs[0].Path, ".limits.window."+tc.field) {
				t.Fatalf("the window %s: got %v, want one RuleInvalid at .limits.window.%s", tc.doc, err, tc.field)
			}
		})
	}
}

// TestValidate_AcceptsTheCodexReadings — the schema readings the Codex record
// needs pass in a correct record: a stderr criterion telling an empty stderr
// from a warning under one exit code, an order of probe paths ending in a
// home path, a method condition on the agent's options, and an address with
// a qualifier.
func TestValidate_AcceptsTheCodexReadings(t *testing.T) {
	r := validRegistry()
	r.Channels[0].Outcomes = []OutcomeRow{
		{Match: Match{ExitCode: intp(0), StderrEmpty: boolp(true)}, Outcome: OutcomeQueued},
		{Match: Match{ExitCode: intp(0), StderrEmpty: boolp(false)}, Outcome: OutcomeUnknown},
	}
	r.Channels[0].Probes = []Probe{{Type: ProbeDirWritable, Source: "fixture",
		Paths: []string{"{env:ALPHA_SQLITE_HOME}", "{env:ALPHA_HOME}", "~/.alpha"}}}
	r.Channels[0].Address = &AddressSpec{Env: "ALPHA_THREAD", Qualifiers: []string{"ALPHA_HOME"}, PerProcess: true,
		QualifierPaths: map[string]string{"ALPHA_HOME": "~/.alpha"}}
	r.Agents[0].Methods[1].Conditions.AgentOptionsAbsent = []string{"--remote"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with the Codex readings was refused: %v", err)
	}
}

// TestValidate_AcceptsAVariableThatMustNotCarryAValue — a method available
// unless the agent's own switch turns its tool off (CodeBuddy:
// CODEBUDDY_MONITOR_ENABLED=false) passes in a correct record.
func TestValidate_AcceptsAVariableThatMustNotCarryAValue(t *testing.T) {
	r := validRegistry()
	r.Agents[0].Methods[1].Conditions.EnvNot = []EnvCondition{{Name: "ALPHA_MONITOR_ENABLED", Equals: strp("false")}}
	if err := r.Validate(); err != nil {
		t.Fatalf("a method with a variable that must not carry a value was refused: %v", err)
	}
}

// TestValidate_AcceptsTheHermesReadings — a detached call with its row of a
// call still running beside the rows of its exit, and a method whose
// alternatives read a variable or, without it, a setting, pass in a correct
// record.
func TestValidate_AcceptsTheHermesReadings(t *testing.T) {
	r := validRegistry()
	r.Channels[0].Executor.Detach = true
	r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
		OutcomeRow{Match: Match{StillRunning: boolp(true)}, Outcome: OutcomeUnknown})
	r.Agents[0].Methods[1].Conditions = Conditions{
		Env: []EnvCondition{{Name: "ALPHA_SESSION"}},
		AnyOf: []Conditions{
			{Env: []EnvCondition{{Name: "ALPHA_MODE", Pattern: "[Qq]ueue"}}},
			{EnvAbsent: []string{"ALPHA_MODE"}, Settings: []SettingCondition{{Path: "~/.alpha/c.yaml",
				Format: SettingYAMLScalar, Key: "display.mode", Equals: json.RawMessage(`"queue"`)}}},
		},
		SettingsNot: []SettingCondition{{Path: "~/.alpha/c.yaml", Format: SettingYAMLScalar,
			Key: "display.notify", Equals: json.RawMessage(`false`)}},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with the Hermes readings was refused: %v", err)
	}
}

// TestValidate_AcceptsTheHermesPlaceAndFoldReadings — a folded variable
// and setting, the platform of the runner and an optional variable in a
// setting path (Hermes: its home by platform and data suffix, its modes read
// stripped and lower-cased) pass.
func TestValidate_AcceptsTheHermesPlaceAndFoldReadings(t *testing.T) {
	r := validRegistry()
	suffix := "{env?:ALPHA_SUFFIX}"
	r.Agents[0].Methods[1].Conditions = Conditions{
		AnyOf: []Conditions{
			{Env: []EnvCondition{{Name: "ALPHA_MODE", Pattern: ".+", Fold: FoldStripLower}},
				EnvNot: []EnvCondition{{Name: "ALPHA_MODE", Equals: strp("off"), Fold: FoldStripLower}}},
			{EnvAbsent: []string{"ALPHA_MODE"}, Platform: PlatformPosix,
				SettingsNot: []SettingCondition{{Path: "~/.alpha" + suffix + "/c.yaml", Format: SettingYAMLScalar,
					Key: "display.mode", Equals: json.RawMessage(`"off"`), Fold: FoldStripLower}}},
			{EnvAbsent: []string{"ALPHA_MODE"}, Platform: PlatformWindows, Env: []EnvCondition{{Name: "LOCALAPPDATA"}},
				Settings: []SettingCondition{{Path: "{env:LOCALAPPDATA}/alpha" + suffix + "/c.yaml", Format: SettingYAMLScalar,
					Key: "display.mode", Equals: json.RawMessage(`"queue"`), Fold: FoldStripLower}}},
		},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with the place and fold readings was refused: %v", err)
	}
}

// TestValidate_ThePlaceAndFoldReadingsRefuseTheirMisuse — each new reading
// refuses what it does not read.
func TestValidate_ThePlaceAndFoldReadingsRefuseTheirMisuse(t *testing.T) {
	setting := func(path, equals, fold string) SettingCondition {
		return SettingCondition{Path: path, Format: SettingYAMLScalar, Key: "display.mode",
			Equals: json.RawMessage(equals), Fold: fold}
	}
	for name, conds := range map[string]Conditions{
		"a fold of another kind":                 {Env: []EnvCondition{{Name: "A", Equals: strp("off"), Fold: "lower"}}},
		"a fold with nothing to compare":         {Env: []EnvCondition{{Name: "A", Fold: FoldStripLower}}},
		"a folded variable compared as Off":      {EnvNot: []EnvCondition{{Name: "A", Equals: strp("Off"), Fold: FoldStripLower}}},
		"a folded variable compared with spaces": {Env: []EnvCondition{{Name: "A", Equals: strp(" queue"), Fold: FoldStripLower}}},
		"a fold of a boolean setting":            {Settings: []SettingCondition{setting("~/.a/c.yaml", `false`, FoldStripLower)}},
		"a folded setting compared as Off":       {SettingsNot: []SettingCondition{setting("~/.a/c.yaml", `"Off"`, FoldStripLower)}},
		"a setting fold of another kind":         {Settings: []SettingCondition{setting("~/.a/c.yaml", `"off"`, "upper")}},
		"a platform that is no platform":         {Platform: "linux"},
		"an optional variable first":             {Settings: []SettingCondition{setting("{env?:A}/c.yaml", `"off"`, "")}},
		"an optional variable of no name":        {Settings: []SettingCondition{setting("~/.a{env?:a b}/c.yaml", `"off"`, "")}},
		"another placeholder in a path":          {Settings: []SettingCondition{setting("~/.a{env:A}/c.yaml", `"off"`, "")}},
		"a relative setting path":                {Settings: []SettingCondition{setting("c.yaml", `"off"`, "")}},
		"a home that names no file":              {Settings: []SettingCondition{setting("~/", `"off"`, "")}},
		// Review round 2 of wave 14, rows 13 and 14: a JSON null is no
		// string to fold; a variable is a directory, a file is named after it.
		"a fold of a null setting":      {Settings: []SettingCondition{setting("~/.a/c.yaml", `null`, FoldStripLower)}},
		"a variable that names no file": {Settings: []SettingCondition{setting("{env:A_HOME}", `"off"`, "")}},
		"a variable and a slash only":   {Settings: []SettingCondition{setting("{env:A_HOME}/", `"off"`, "")}},
		// Review round 2 of wave 14, row 17: only the value of a variable
		// that starts the path is expanded.
		"an expanded home path": {Settings: []SettingCondition{func() SettingCondition {
			c := setting("~/.a/c.yaml", `"off"`, "")
			c.Expand = true
			return c
		}()}},
		"an expanded absolute path": {Settings: []SettingCondition{func() SettingCondition {
			c := setting("/etc/a/c.yaml", `"off"`, "")
			c.Expand = true
			return c
		}()}},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRegistry()
			r.Agents[0].Methods[1].Conditions = conds
			err := r.Validate()
			if err == nil {
				t.Fatal("Validate accepted the violation")
			}
			for _, got := range rulesOf(t, err) {
				if got != RuleInvalid {
					t.Fatalf("Validate reported %v, want only %s", err, RuleInvalid)
				}
			}
		})
	}
	t.Run("a platform in a channel's detection", func(t *testing.T) {
		r := validRegistry()
		r.Channels[0].Detect.Platform = PlatformPosix
		if err := r.Validate(); err == nil {
			t.Fatal("Validate accepted a platform in a detection")
		}
	})
}

// TestValidate_APlaceholderIsOneElementOfItsOwn — warnings 9 and 10 of
// wave 13 round 2: a program format (the pane PID command, the addressee
// command) keeps its own braces, but a placeholder of the runner in it is
// a whole element; a probe path takes a placeholder only as its whole
// first element, as the runner expands it.
func TestValidate_APlaceholderIsOneElementOfItsOwn(t *testing.T) {
	r := validRegistry()
	blindTwoStep(r)
	r.Channels[2].PanePID.Argv = []string{"mux", "show", "-F", `{"pid":#{pane_pid}}`, "id:{env:PANE}"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a format with the program's own braces was refused: %v", err)
	}
	for name, mutate := range map[string]func(r *Registry){
		"two variables in one element": func(r *Registry) {
			blindTwoStep(r).PanePID.Argv = []string{"mux", "show", "{env:PANE}{env:SERVER}"}
		},
		"a variable cut short": func(r *Registry) {
			blindTwoStep(r).PanePID.Argv = []string{"mux", "show", "pane={env:PANE"}
		},
		"a variable inside a format": func(r *Registry) {
			blindTwoStep(r).PanePID.Argv = []string{"mux", "show", `{"pane":"{env:PANE}"}`}
		},
		"the text inside a format": func(r *Registry) {
			blindTwoStep(r).PanePID.Argv = []string{"mux", "show", "#{x}{text}"}
		},
		"a prefixed variable as a probe path": func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeDirWritable, Source: "fixture", Path: "q-{env:ALPHA_HOME}"}
		},
		"a prefixed variable first in a probe path": func(r *Registry) {
			r.Channels[0].Probes[0] = Probe{Type: ProbeDirWritable, Source: "fixture", Path: "q-{env:ALPHA_HOME}/queue"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRegistry()
			mutate(r)
			err := r.Validate()
			if err == nil {
				t.Fatal("Validate accepted the violation")
			}
			for _, got := range rulesOf(t, err) {
				if got != RuleInvalid {
					t.Fatalf("Validate reported %v, want only %s", err, RuleInvalid)
				}
			}
		})
	}
}

// endpointChannel makes the second fixture channel an http channel whose
// address and password come from an endpoint file, with an http-get probe
// and a GET check (the OpenCode readings).
func endpointChannel(r *Registry) {
	url := "{endpoint}/api/session/{env:HOST_ID}"
	r.Channels[1].Executor = Executor{Type: ExecutorHTTP, TimeoutSec: 15, HTTP: &HTTPRequest{
		Method: "POST", URL: url + "/synthetic", BodyField: "text",
		BodyFixed: map[string]string{"delivery": "queue"},
		EndpointFile: &EndpointFile{Paths: []string{"{env:XDG_STATE_HOME}/host/service.json", "~/.local/state/host/service.json"},
			URLField: "url", PasswordField: "password", User: "host"},
	}}
	r.Channels[1].Binaries = nil
	r.Channels[1].Outcomes = []OutcomeRow{
		{Match: Match{HTTPStatus: intp(200)}, Outcome: OutcomeQueued},
		{Match: Match{HTTPStatus: intp(404)}, Outcome: OutcomeRefused},
	}
	r.Channels[1].ProbeUndefined = false
	r.Channels[1].Probes = []Probe{{Type: ProbeHTTPGet, Source: "fixture", URL: url,
		Results: []ProbeResultRow{{Match: Match{HTTPStatus: intp(200)}, Result: ProbeAvailable}}}}
	r.Channels[1].Addressee.Command = &AddresseeCommand{HTTPGet: url,
		Results: []AddresseeResultRow{{Match: Match{HTTPStatus: intp(200)}, Result: AddresseeSame}}}
}

// TestValidate_AcceptsTheOpenCodeReadings — an http channel with an endpoint
// file, fixed body fields, an http-get probe and a GET check passes in a
// correct record.
func TestValidate_AcceptsTheOpenCodeReadings(t *testing.T) {
	r := validRegistry()
	endpointChannel(r)
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with the OpenCode readings was refused: %v", err)
	}
	channel := &r.Channels[1]
	channel.Executor.HTTP.URL = "{endpoint}"
	channel.Probes[0].URL = "{endpoint}"
	if err := r.Validate(); err != nil {
		t.Fatalf("the endpoint's base alone was refused: %v", err)
	}
}

// TestValidate_AcceptsAPrefixedVariable — a selector of a literal prefix and
// one variable in one element (kitty's --match id:<window>) passes.
func TestValidate_AcceptsAPrefixedVariable(t *testing.T) {
	r := validRegistry()
	r.Channels[0].Executor.Argv = []string{"alpha", "queue", "--match", "id:{env:ALPHA_THREAD}"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a prefixed variable was refused: %v", err)
	}
}

// TestValidate_AcceptsTheZavodReadings — a refusal that shortens the text
// and the notes every text of a channel carries pass in a correct record.
func TestValidate_AcceptsTheZavodReadings(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
		OutcomeRow{Match: Match{ExitCode: intp(11), JSON: map[string]string{"code": "too_large"}}, Outcome: OutcomeRefused, Shorten: true})
	r.Channels[1].TextNotes = []string{"Do not reply to this letter."}
	r.Channels[1].Address = &AddressSpec{Env: "HOST_ID", Qualifiers: []string{"HOST_ROOT_PID"}, RootPIDEnv: "HOST_ROOT_PID"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with the Zavod readings was refused: %v", err)
	}
}

// TestValidate_AcceptsTheOrcaAndPaseoReadings — the readings the Orca and
// Paseo records need pass in a correct record: a list element and the
// absence of the next one telling two receipts apart under one exit code,
// an addressee check whose values the preflight captures, a program named
// by a variable, and a host that launches agents.
func TestValidate_AcceptsTheOrcaAndPaseoReadings(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes = []OutcomeRow{
		{Match: Match{ExitCode: intp(0), JSON: map[string]string{"stages.0": "input_accepted", "stages.1": "turn_started"}},
			Outcome: OutcomeTurnStarted},
		{Match: Match{ExitCode: intp(0), JSON: map[string]string{"stages.0": "input_accepted"}, JSONAbsent: []string{"stages.1"}},
			Outcome: OutcomeInputWritten},
	}
	r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "show", "{env:HOST_ID}"},
		Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(0)}, Result: AddresseeSame}},
		Capture: []string{"result.terminal.incarnationId", "result.terminal.agentIdentity"}}
	r.Channels[1].Binaries[PlatformLinux] = []string{"host", "{env:HOST_CLI}"}
	r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
		OutcomeRow{Match: Match{ExitCode: intp(1), StderrJSON: map[string]string{"error.code": "DAEMON_UNREACHABLE"}}, Outcome: OutcomeRefused},
		OutcomeRow{Match: Match{ExitCode: intp(1), StderrJSON: map[string]string{"error.code": "AUTH_REQUIRED"}}, Outcome: OutcomeRefused})
	r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
	r.Channels[1].Launcher = &Launcher{Process: ProcessSign{Argv: []string{"/opt/host/daemon.js"}},
		Keeps: map[string][]string{"alpha": {MethodStream}}}
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with the Orca and Paseo readings was refused: %v", err)
	}
}

// httpHost turns the host channel of validRegistry into a correct http
// channel: a URL template, an ordered key, a status table and no programs.
func httpHost(r *Registry) {
	c := &r.Channels[1]
	c.Executor = Executor{Type: ExecutorHTTP, TimeoutSec: 30, HTTP: &HTTPRequest{Method: "POST",
		URL:    "{env:HOST_URL}/v0/sessions/{env:HOST_ID}/messages",
		KeyEnv: []string{"HOST_KEY", "HOST_TOKEN"}, BodyField: "message"}}
	c.Outcomes = []OutcomeRow{
		{Match: Match{HTTPStatus: intp(201), JSON: map[string]string{"state": "queued"}}, Outcome: OutcomeQueued},
		{Match: Match{HTTPStatus: intp(201), JSON: map[string]string{"state": "sent"}}, Outcome: OutcomeInputWritten},
	}
	c.Binaries = nil
}

// TestValidate_AcceptsAnHTTPChannel — P-7 http: a record of the http
// executor (a URL template with a base variable, a key by an ordered list
// of variables, no programs) passes, and so does a literal URL of a local
// test server.
func TestValidate_AcceptsAnHTTPChannel(t *testing.T) {
	for _, url := range []string{
		"{env:HOST_URL}",
		"{env:HOST_URL}/v0/sessions/{env:HOST_ID}/messages",
		"{env:HOST_URL}/accounts/{env:ACCOUNT}/sessions/{env:HOST_ID}/messages",
		"https://api.example.com/v0/sessions/{env:HOST_ID}/messages",
		"https://api.example.com:65535/v0/sessions/{env:HOST_ID}/messages",
		"http://127.0.0.1:8080/sessions/{env:HOST_ID}",
		"http://localhost/sessions/{env:HOST_ID}",
	} {
		r := validRegistry()
		httpHost(r)
		r.Channels[1].Executor.HTTP.URL = url
		if err := r.Validate(); err != nil {
			t.Fatalf("a correct http record with URL %q was refused: %v", url, err)
		}
	}
}

func TestValidate_HTTPGetProbeChecksTheRequestURL(t *testing.T) {
	tests := []struct {
		name    string
		http    bool
		url     string
		invalid bool
	}{
		{"literal URL of the HTTP channel", true, "https://api.example.com/ready", false},
		{"malformed path in a GET URL", true, "https://api.example.com/ready/%zz", true},
		{"GET needs an HTTP channel", false, "https://api.example.com/ready", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			if tc.http {
				httpHost(r)
			}
			channel := &r.Channels[1]
			channel.ProbeUndefined = false
			channel.Probes = []Probe{{
				Type: ProbeHTTPGet, Source: "fixture", URL: tc.url,
				Results: []ProbeResultRow{{Match: Match{HTTPStatus: intp(200)}, Result: ProbeAvailable}},
			}}
			err := r.Validate()
			if tc.invalid {
				requireViolation(t, err, RuleInvalid, "channels[1].probes[0].url")
			} else if err != nil {
				t.Fatalf("a valid probe URL was refused: %v", err)
			}
		})
	}
}

// TestValidate_AcceptsRecordsAndStderrPhrases — two channels of one
// environment split by the agent record (records, recordsAbsent), and rows
// told apart by a literal phrase on stderr, pass.
func TestValidate_AcceptsRecordsAndStderrPhrases(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Detect = Conditions{Programs: []string{"host"}}
	r.Channels[1].Detect.Records = []string{"alpha"}
	r.Channels[0].Detect.RecordsAbsent = []string{"alpha"}
	r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
		OutcomeRow{Match: Match{ExitCode: intp(4), StderrContains: strp("so nothing was sent")}, Outcome: OutcomeRefused},
		OutcomeRow{Match: Match{ExitCode: intp(4), StderrContains: strp("(SESSION_COMPOSER_BUSY)")}, Outcome: OutcomeRefused},
		OutcomeRow{Match: Match{ExitCode: intp(5), StderrEmpty: boolp(true)}, Outcome: OutcomeRefused},
		OutcomeRow{Match: Match{ExitCode: intp(5), StderrContains: strp("usage")}, Outcome: OutcomeUnknown})
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct record with records and stderr phrases was refused: %v", err)
	}
}

// TestValidate_AParentAbsentIsApartFromItsChild — a row that wants a whole
// object absent and a row that reads a field of it cannot both match one
// answer (the Orca refusals: no writeSettlement, or its outcome refused).
func TestValidate_AParentAbsentIsApartFromItsChild(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes = []OutcomeRow{
		{Match: Match{ExitCode: intp(1), JSONAbsent: []string{"result.settlement"}}, Outcome: OutcomeRefused},
		{Match: Match{ExitCode: intp(1), JSON: map[string]string{"result.settlement.outcome": "refused"}},
			Outcome: OutcomeRefused},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("rows apart by a parent's absence were refused: %v", err)
	}
	// A sibling's absence does not keep them apart.
	r.Channels[1].Outcomes[0].Match.JSONAbsent = []string{"result.settle"}
	if err := r.Validate(); err == nil {
		t.Fatal("rows one answer can match both were accepted")
	}
}

// TestValidate_AnEmptyStderrIsApartFromAStderrJSON — one exit code, one row
// for an empty stderr and one for a JSON document on it: no answer matches
// both.
func TestValidate_AnEmptyStderrIsApartFromAStderrJSON(t *testing.T) {
	r := validRegistry()
	r.Channels[0].Outcomes = append(r.Channels[0].Outcomes,
		OutcomeRow{Match: Match{ExitCode: intp(1), StderrEmpty: boolp(true)}, Outcome: OutcomeRefused},
		OutcomeRow{Match: Match{ExitCode: intp(1), StderrJSON: map[string]string{"error.code": "BUSY"}},
			Outcome: OutcomeRefused})
	if err := r.Validate(); err != nil {
		t.Fatalf("rows apart by an empty stderr were refused: %v", err)
	}
}

func TestValidate_AcceptsNonemptyStderrWithAnOutputCriterion(t *testing.T) {
	for _, tc := range []struct {
		name  string
		match Match
	}{
		{"JSON", Match{StderrJSON: map[string]string{"error.code": "BUSY"}}},
		{"phrase", Match{StderrContains: strp("session busy")}},
		{"line prefix", Match{StderrLinePrefix: strp("status: ")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			tc.match.ExitCode = intp(3)
			tc.match.StderrEmpty = boolp(false)
			r.Channels[0].Outcomes[1].Match = tc.match
			if err := r.Validate(); err != nil {
				t.Fatalf("nonempty stderr with an output criterion was refused: %v", err)
			}
		})
	}
}

func TestOutcomeSignsWithEmptyOrNonemptyStderr(t *testing.T) {
	for _, tc := range []struct {
		name string
		sign Match
	}{
		{"JSON", Match{StderrJSON: map[string]string{"error.code": "BUSY"}}},
		{"phrase", Match{StderrContains: strp("session busy")}},
		{"line prefix", Match{StderrLinePrefix: strp("status: ")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			empty := Match{StderrEmpty: boolp(true)}
			nonempty := Match{StderrEmpty: boolp(false)}
			if empty.overlaps(tc.sign) || tc.sign.overlaps(empty) {
				t.Fatal("an empty stderr matched an output criterion")
			}
			if !nonempty.overlaps(tc.sign) || !tc.sign.overlaps(nonempty) {
				t.Fatal("a nonempty stderr can satisfy the output criterion")
			}
		})
	}
}

func TestOutcomeSignThatExcludesALiteralRequiresAScalar(t *testing.T) {
	exclusion := Match{JSONNot: map[string]string{"value": "retired"}}
	for _, tc := range []struct {
		kind    string
		overlap bool
	}{{"object", false}, {"list", false}, {"string", true}, {"number", true}} {
		t.Run(tc.kind, func(t *testing.T) {
			typed := Match{JSONType: map[string]string{"value": tc.kind}}
			if exclusion.overlaps(typed) != tc.overlap || typed.overlaps(exclusion) != tc.overlap {
				t.Fatalf("expected overlap %t for a %s compared with a literal", tc.overlap, tc.kind)
			}
		})
	}
}

// blindTwoStep turns the fixture's blind channel into a multiplexer with
// the calls of a two-step delivery: a stage that carries the text, the
// insert, an unstage and a submit, each naming the transfer's {delivery},
// and a pane PID command with a format of the program's own braces.
func blindTwoStep(r *Registry) *Channel {
	c := &r.Channels[2]
	c.Multiplexer = true
	c.Stage = &Executor{Type: ExecutorArgv, Argv: []string{"mux", "load", "{delivery}"}, Feed: FeedStdin, TimeoutSec: 5}
	c.Executor = Executor{Type: ExecutorArgv, Argv: []string{"mux", "paste", "{delivery}", "{env:PANE}"}, Feed: FeedStdin, TimeoutSec: 5}
	c.Unstage = &Executor{Type: ExecutorArgv, Argv: []string{"mux", "drop", "{delivery}"}, Feed: FeedStdin, TimeoutSec: 5}
	c.Submit = &Submit{
		Executor: Executor{Type: ExecutorArgv, Argv: []string{"mux", "keys", "{env:PANE}", "Enter"}, Feed: FeedStdin, TimeoutSec: 5},
		Outcomes: []OutcomeRow{{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeInputWritten}},
	}
	c.PanePID = &PanePID{Argv: []string{"mux", "show", "-t", "{env:PANE}", "#{pane_pid}"}}
	return c
}

// TestValidate_AcceptsABlindTwoStepChannel — a blind multiplexer with a
// stage, an unstage and a submit (tmux), and a submit that takes its key as
// literal text on stdin (WezTerm), pass.
func TestValidate_AcceptsABlindTwoStepChannel(t *testing.T) {
	r := validRegistry()
	blindTwoStep(r)
	if err := r.Validate(); err != nil {
		t.Fatalf("a correct two-step blind record was refused: %v", err)
	}
	r = validRegistry()
	c := &r.Channels[2]
	c.Submit = &Submit{
		Executor: Executor{Type: ExecutorArgv, Argv: []string{"mux", "send", "--no-paste"}, Feed: FeedStdin, TimeoutSec: 5},
		Text:     "\r",
		Outcomes: []OutcomeRow{{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeInputWritten}},
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("a submit with a literal text on stdin was refused: %v", err)
	}
	c.Submit.Executor.Argv = append(c.Submit.Executor.Argv, "{text}")
	c.Submit.Executor.Feed = FeedArg
	if err := r.Validate(); err != nil {
		t.Fatalf("a submit with a literal text argument was refused: %v", err)
	}
	c.Submit.Outcomes[0].Match = Match{}
	requireViolation(t, r.Validate(), RuleAmbiguousSign, "channels[2].submit.outcomes[0].match")
}

// TestValidate_RejectsABlindCallOutOfItsPlace — the calls of a blind
// delivery are a blind channel's only, and each takes the text where the
// delivery hands it over; every violation is refused alone.
func TestValidate_RejectsABlindCallOutOfItsPlace(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(r *Registry)
	}{
		{"a multiplexer mark on a host", func(r *Registry) { r.Channels[1].Multiplexer = true }},
		{"a stage on a host", func(r *Registry) { r.Channels[1].Stage = blindTwoStep(validRegistry()).Stage }},
		{"an unstage on a host", func(r *Registry) { r.Channels[1].Unstage = blindTwoStep(validRegistry()).Unstage }},
		{"a submit on a host", func(r *Registry) { r.Channels[1].Submit = blindTwoStep(validRegistry()).Submit }},
		{"{delivery} in a host's call", func(r *Registry) {
			r.Channels[1].Executor.Argv = []string{"host", "send", "{delivery}", "--file", "{textFile}"}
		}},
		{"{delivery} in the probe of a blind channel", func(r *Registry) {
			blindTwoStep(r).Probes[0].Argv = []string{"mux", "list", "{delivery}"}
		}},
		{"an unstage without a stage", func(r *Registry) { blindTwoStep(r).Stage = nil }},
		{"an unstage with an invalid placeholder", func(r *Registry) {
			blindTwoStep(r).Unstage.Argv = []string{"mux", "drop", "{unknown}"}
		}},
		{"a stage with an insert that takes the text", func(r *Registry) {
			blindTwoStep(r).Executor = Executor{Type: ExecutorArgv, Argv: []string{"mux", "paste", "{text}"}, Feed: FeedArg, TimeoutSec: 5}
		}},
		{"an unstage that takes the text", func(r *Registry) {
			blindTwoStep(r).Unstage = &Executor{Type: ExecutorArgv, Argv: []string{"mux", "drop", "{text}"}, Feed: FeedArg, TimeoutSec: 5}
		}},
		{"a submit that refuses before send", func(r *Registry) {
			blindTwoStep(r).Submit.Outcomes[0].Outcome = OutcomeRefused
		}},
		{"a submit row outside the outcomes", func(r *Registry) {
			blindTwoStep(r).Submit.Outcomes[0].Outcome = "entered"
		}},
		{"a submit without a table", func(r *Registry) { blindTwoStep(r).Submit.Outcomes = nil }},
		{"a submit fed by a message file", func(r *Registry) {
			submit := blindTwoStep(r).Submit
			submit.Executor.Feed = FeedFile
			submit.Executor.Argv = []string{"mux", "send", "{textFile}"}
		}},
		{"a submit that shortens the delivered text", func(r *Registry) {
			blindTwoStep(r).Submit.Outcomes[0].Shorten = true
		}},
		{"a submit read by an HTTP status", func(r *Registry) {
			blindTwoStep(r).Submit.Outcomes[0].Match = Match{HTTPStatus: intp(200)}
		}},
		{"a submit that compares an unrelated variable", func(r *Registry) {
			blindTwoStep(r).Submit.Outcomes[0].Match.JSON = map[string]string{"pane": "{env:OTHER_PANE}"}
		}},
		{"a submit by an argument without its text", func(r *Registry) {
			blindTwoStep(r).Submit.Executor = Executor{Type: ExecutorArgv, Argv: []string{"mux", "keys", "{text}"}, Feed: FeedArg, TimeoutSec: 5}
		}},
		{"a submit that is a request", func(r *Registry) {
			submit := blindTwoStep(r).Submit
			submit.Executor = Executor{Type: ExecutorHTTP, TimeoutSec: 5,
				HTTP: &HTTPRequest{Method: "POST", URL: "{env:PANE_URL}", BodyField: "text"}}
			submit.Outcomes[0].Match = Match{HTTPStatus: intp(200)}
		}},
		{"a pane PID element shaped as an unknown placeholder", func(r *Registry) {
			blindTwoStep(r).PanePID.Argv = []string{"mux", "show", "{pane_pid}"}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			tc.mutate(r)
			want := RuleInvalid
			if tc.name == "a submit row outside the outcomes" {
				want = RuleUnknownOutcome
			}
			err := r.Validate()
			if err == nil {
				t.Fatalf("Validate accepted the violation, want rule %s", want)
			}
			for _, got := range rulesOf(t, err) {
				if got != want {
					t.Fatalf("Validate reported %v, want only %s", err, want)
				}
			}
		})
	}
}

func withEnvironment(r *Registry) *Environment {
	r.Environments = append(r.Environments, Environment{
		ID: "env-x", Name: "Env X", About: "an environment without a channel", Source: "fixture",
		Detect: Conditions{Env: []EnvCondition{{Name: "ENV_X_ID"}}}, HostMessage: HostMessageCannotWake,
	})
	return &r.Environments[len(r.Environments)-1]
}

// TestValidate_AcceptsAnEnvironmentWithoutAChannel — an environment known
// by its variables with either host message passes.
func TestValidate_AcceptsAnEnvironmentWithoutAChannel(t *testing.T) {
	for _, kind := range []string{HostMessageCannotWake, HostMessageUnsupported} {
		r := validRegistry()
		e := withEnvironment(r)
		e.HostMessage = kind
		e.Detect.Env = append(e.Detect.Env, EnvCondition{Name: "ENV_X_MODE", Equals: new(string)})
		*e.Detect.Env[1].Equals = "remote"
		if err := r.Validate(); err != nil {
			t.Fatalf("a correct environment with message %q was refused: %v", kind, err)
		}
	}
}

// TestValidate_RejectsAnEnvironmentOutOfShape — an environment is known by
// variables only and says one of the two messages; each violation is
// refused alone.
func TestValidate_RejectsAnEnvironmentOutOfShape(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(e *Environment, r *Registry)
		rule   Rule
	}{
		{"no variable", func(e *Environment, _ *Registry) { e.Detect.Env = nil }, RuleInvalid},
		{"a setting among its signs", func(e *Environment, _ *Registry) {
			e.Detect.Settings = []SettingCondition{{Path: "~/.x.json", Format: SettingJSON, Key: "k", Equals: json.RawMessage(`"v"`)}}
		}, RuleInvalid},
		{"a program among its signs", func(e *Environment, _ *Registry) { e.Detect.Programs = []string{"x"} }, RuleInvalid},
		{"a required agent among its signs", func(e *Environment, _ *Registry) {
			e.Detect.Records = []string{"alpha"}
		}, RuleInvalid},
		{"an excluded agent among its signs", func(e *Environment, _ *Registry) {
			e.Detect.RecordsAbsent = []string{"alpha"}
		}, RuleInvalid},
		{"an unknown message", func(e *Environment, _ *Registry) { e.HostMessage = "wakes" }, RuleInvalid},
		{"no name", func(e *Environment, _ *Registry) { e.Name = "" }, RuleInvalid},
		{"no source", func(e *Environment, _ *Registry) { e.Source = "" }, RuleMissingSource},
		{"no description", func(e *Environment, _ *Registry) { e.About = "" }, RuleMissingAbout},
		{"an invalid id", func(e *Environment, _ *Registry) { e.ID = "env x" }, RuleBadID},
		{"an invalid variable name", func(e *Environment, _ *Registry) { e.Detect.Env[0].Name = "ENV X" }, RuleInvalid},
		{"the id of a channel", func(e *Environment, _ *Registry) { e.ID = "host" }, RuleDuplicateID},
		{"the id of another environment", func(_ *Environment, r *Registry) { withEnvironment(r) }, RuleDuplicateID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			tc.mutate(withEnvironment(r), r)
			err := r.Validate()
			if err == nil {
				t.Fatalf("Validate accepted the violation, want rule %s", tc.rule)
			}
			for _, got := range rulesOf(t, err) {
				if got != tc.rule {
					t.Fatalf("Validate reported %v, want only %s", err, tc.rule)
				}
			}
		})
	}
}

func TestValidate_EnvironmentDetectionRejectsAgentArguments(t *testing.T) {
	r := validRegistry()
	withEnvironment(r).Detect.AgentOptionsAbsent = []string{"--local"}
	err := r.Validate()
	requireReportedRule(t, err, RuleInvalid, "environments[0].detect")
	requireReportedRule(t, err, RuleInvalid, "environments[0].detect.agentOptionsAbsent")
}

// TestValidate_AVariableIsComparedOnlyByAChecks — a JSON criterion
// "{env:NAME}" (the answer names the id the delivery addresses) is a sign
// of a probe or of the addressee command, never of a delivery's outcome; it
// may equal any value, so it overlaps a literal on the same path.
func TestValidate_AVariableIsComparedOnlyByAChecks(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Addressee.Command = &AddresseeCommand{Argv: []string{"host", "current"},
		Results: []AddresseeResultRow{{Match: Match{ExitCode: intp(0), JSON: map[string]string{"id": "{env:HOST_ID}"}}, Result: AddresseeSame}}}
	r.Channels[2].Probes[0].Results[0].Match.JSON = map[string]string{"pane": "{env:PANE}"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a check comparing a variable was refused: %v", err)
	}
	for name, mutate := range map[string]func(r *Registry){
		"in an outcome row": func(r *Registry) {
			r.Channels[1].Outcomes[0].Match.JSON["session"] = "{env:HOST_ID}"
		},
		"of no variable name": func(r *Registry) {
			r.Channels[2].Probes[0].Results[0].Match.JSON = map[string]string{"pane": "{env:pane id}"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := validRegistry()
			mutate(r)
			err := r.Validate()
			if err == nil {
				t.Fatal("Validate accepted the violation")
			}
			for _, got := range rulesOf(t, err) {
				if got != RuleInvalid {
					t.Fatalf("Validate reported %v, want only %s", err, RuleInvalid)
				}
			}
		})
	}
	a := Match{ExitCode: intp(0), JSON: map[string]string{"id": "{env:HOST_ID}"}}
	b := Match{ExitCode: intp(0), JSON: map[string]string{"id": "other"}}
	if !a.overlaps(b) || !b.overlaps(a) {
		t.Fatal("a variable and a literal on one path do not overlap")
	}
}

// TestValidate_AUserAgentIsALiteralHeaderValue — the User-Agent of an http
// request is a literal of printable ASCII: no placeholder (no variable, no
// secret), no line break, no padding.
func TestValidate_AUserAgentIsALiteralHeaderValue(t *testing.T) {
	for _, ua := range []string{"skein-monitor/1 (agent)", strings.Repeat("a", 200), "a b~"} {
		r := validRegistry()
		httpHost(r)
		r.Channels[1].Executor.HTTP.UserAgent = ua
		if err := r.Validate(); err != nil {
			t.Fatalf("a literal User-Agent was refused: %v", err)
		}
	}
	for _, ua := range []string{"{env:HOST_KEY}", "a\r\nX-Injected: 1", " padded", "café", strings.Repeat("a", 201),
		"\x1fa", "a\x1fb", "a\x7fb",
	} {
		r := validRegistry()
		httpHost(r)
		r.Channels[1].Executor.HTTP.UserAgent = ua
		requireViolation(t, r.Validate(), RuleInvalid, "channels[1].executor.http.userAgent")
	}
}

func TestValidate_EachConditionCanMakeAnAlternativeNonempty(t *testing.T) {
	setting := SettingCondition{Path: "~/.alpha/settings.json", Format: SettingJSON, Key: "enabled", Equals: json.RawMessage("true")}
	alternatives := []struct {
		name string
		alt  Conditions
	}{
		{"environment variable", Conditions{Env: []EnvCondition{{Name: "ALPHA_THREAD"}}}},
		{"negated environment variable", Conditions{EnvNot: []EnvCondition{{Name: "ALPHA_THREAD", Equals: strp("off")}}}},
		{"absent environment variable", Conditions{EnvAbsent: []string{"ALPHA_THREAD"}}},
		{"setting", Conditions{Settings: []SettingCondition{setting}}},
		{"setting at an absolute path", Conditions{Settings: []SettingCondition{
			{Path: "/etc/alpha/settings.json", Format: SettingJSON, Key: "enabled", Equals: json.RawMessage("true")},
		}}},
		{"negated setting", Conditions{SettingsNot: []SettingCondition{setting}}},
		{"program", Conditions{Programs: []string{"alpha"}}},
		{"platform", Conditions{Platform: PlatformPosix}},
	}
	for _, tc := range alternatives {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			r.Agents[0].Methods[0].Conditions.AnyOf = []Conditions{{Platform: PlatformWindows}, tc.alt}
			if err := r.Validate(); err != nil {
				t.Fatalf("the alternative was refused: %v", err)
			}
		})
	}
}

func TestValidate_ConditionProgramsMustBeLiteralNames(t *testing.T) {
	r := validRegistry()
	r.Agents[0].Methods[0].Conditions.Programs = []string{"alpha", "dir/helper"}
	requireViolation(t, r.Validate(), RuleInvalid, "agents[0].methods[0].conditions.programs[1]")
}

func TestValidate_RejectsConditionsOutsideAnAlternative(t *testing.T) {
	base := Conditions{Env: []EnvCondition{{Name: "ALPHA_THREAD"}}}
	for _, tc := range []struct {
		name string
		alt  Conditions
	}{
		{"nested alternatives", Conditions{AnyOf: []Conditions{base}}},
		{"required record", Conditions{Records: []string{"alpha"}}},
		{"excluded record", Conditions{RecordsAbsent: []string{"alpha"}}},
		{"agent option", Conditions{AgentOptionsAbsent: []string{"--local"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			tc.alt.Env = base.Env
			r.Agents[0].Methods[0].Conditions.AnyOf = []Conditions{base, tc.alt}
			requireReportedRule(t, r.Validate(), RuleInvalid, "agents[0].methods[0].conditions.anyOf[1]")
		})
	}
}

// TestValidate_RejectsAURLOutOfItsRules — the authority is read by the
// standard parse: user information, a missing host or a port that is no
// number in 1..65535 are refused, and so is a broken percent escape in a
// literal after a placeholder; a placeholder past the base is one element of the
// path, never the authority, the query or the fragment.
func TestValidate_RejectsAURLOutOfItsRules(t *testing.T) {
	for _, u := range []string{
		"",
		"https://api.example.com/v0}",
		"https://api.example.com/v0/{env:HOST_ID",
		"http://localhost:80@evil.example/v0/{env:HOST_ID}",
		"http://127.0.0.1:80@evil.example/v0/{env:HOST_ID}",
		"https://user@api.example.com/v0/{env:HOST_ID}",
		"https://",
		"https:///v0/{env:HOST_ID}",
		"http://localhost:port/{env:HOST_ID}",
		"http://localhost:0/{env:HOST_ID}",
		"https://api.example.com:0/v0",
		"https://api.example.com:65536/v0",
		"https://api.example.com/v0/{env:HOST_ID}/bad%zz",
		"https://api.example.com/v0/{env:HOST_ID}%2",
		"{env:HOST_URL}/v0/%zz",
		"https://{env:HOST_ID}.example.com/v0",
		"https://node-{env:HOST_ID}.example.com/v0",
		"//[::1{env:HOST_ID}]/v0",
		"https://api.example.com/v0?session={env:HOST_ID}",
		"https://api.example.com/v0#{env:HOST_ID}",
		"{env:HOST_URL}/accounts/{env:ACCOUNT}/sessions/{env:HOST_ID}?format={env:FORMAT}",
		"{env:HOST_URL}?{env:HOST_ID}",
		"{env:HOST_URL}api",
		"{env:HOST_URL}{env:HOST_ID}",
	} {
		t.Run(u, func(t *testing.T) {
			r := validRegistry()
			httpHost(r)
			r.Channels[1].Executor.HTTP.URL = u
			requireViolation(t, r.Validate(), RuleInvalid, "channels[1].executor.http.url")
		})
	}
}

func TestValidate_AcceptsEscapesBetweenURLVariables(t *testing.T) {
	r := validRegistry()
	httpHost(r)
	r.Channels[1].Executor.HTTP.URL = "https://api.example.com/{env:ACCOUNT}/%2F{env:HOST_ID}"
	if err := r.Validate(); err != nil {
		t.Fatalf("a URL with an escape between placeholders was refused: %v", err)
	}
	r.Channels[1].Executor.HTTP.URL = "https://api.example.com" + strings.Repeat("/{env:PART}", 12)
	if err := r.Validate(); err != nil {
		t.Fatalf("a URL with multiple templated segments was refused: %v", err)
	}
}

func TestValidate_HTTPGetNeedsAnHTTPExecutor(t *testing.T) {
	r := validRegistry()
	c := &r.Channels[0]
	c.Executor.HTTP = &HTTPRequest{Method: "POST", URL: "https://api.example.com/send"}
	c.Probes[0] = Probe{
		Type: ProbeHTTPGet, Source: "fixture", URL: "https://api.example.com/ready",
		Results: []ProbeResultRow{{Match: Match{HTTPStatus: intp(200)}, Result: ProbeAvailable}},
	}
	err := r.Validate()
	requireReportedRule(t, err, RuleInvalid, "channels[0].executor.http")
	requireReportedRule(t, err, RuleInvalid, "channels[0].probes[0].url")
}

// TestValidate_APhraseInsideAnotherOverlapsIt — one stderr that holds a
// phrase holds every phrase inside it, so rows of "busy" and "session busy"
// can match one answer; an empty phrase or one of spaces says nothing.
func TestValidate_APhraseInsideAnotherOverlapsIt(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
		OutcomeRow{Match: Match{ExitCode: intp(4), StderrContains: strp("busy")}, Outcome: OutcomeRefused},
		OutcomeRow{Match: Match{ExitCode: intp(4), StderrContains: strp("session busy")}, Outcome: OutcomeUnknown})
	if got := rulesOf(t, r.Validate()); !slices.Contains(got, RuleAmbiguousSign) {
		t.Fatalf("nested phrases were taken as apart: %v", got)
	}
	for _, phrase := range []string{"", "   "} {
		r := validRegistry()
		r.Channels[1].Outcomes[0].Match.StderrContains = strp(phrase)
		err := r.Validate()
		if err == nil {
			t.Fatalf("phrase %q was accepted", phrase)
		}
		for _, got := range rulesOf(t, err) {
			if got != RuleInvalid {
				t.Fatalf("phrase %q: %v, want only %s", phrase, err, RuleInvalid)
			}
		}
	}
}

// TestValidate_ATypedPath — jsonType names the type a path must hold: a
// known type, never at a path also absent; two types of one path are apart,
// so are a typed path and its absence.
func TestValidate_ATypedPath(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match.JSONType = map[string]string{"messageId": "string", "submit": "object"}
	r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
		OutcomeRow{Match: Match{ExitCode: intp(0), JSON: map[string]string{"status": "queued"}, JSONAbsent: []string{"submit"}},
			Outcome: OutcomeQueued})
	if err := r.Validate(); err != nil {
		t.Fatalf("typed and absent rows of one path were refused: %v", err)
	}
	for name, m := range map[string]Match{
		"an unknown type":      {ExitCode: intp(9), JSONType: map[string]string{"a": "map"}},
		"a typed absent path":  {ExitCode: intp(9), JSONType: map[string]string{"a.b": "string"}, JSONAbsent: []string{"a"}},
		"an object as a value": {ExitCode: intp(9), JSONType: map[string]string{"a": "object"}, JSON: map[string]string{"a": "x"}},
	} {
		r := validRegistry()
		r.Channels[1].Outcomes = append(r.Channels[1].Outcomes, OutcomeRow{Match: m, Outcome: OutcomeUnknown})
		err := r.Validate()
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		for _, got := range rulesOf(t, err) {
			if got != RuleInvalid {
				t.Fatalf("%s: %v, want only %s", name, err, RuleInvalid)
			}
		}
	}
	a := Match{ExitCode: intp(0), JSONType: map[string]string{"submit": "object"}}
	b := Match{ExitCode: intp(0), JSONType: map[string]string{"submit": "list"}}
	c := Match{ExitCode: intp(0), JSONAbsent: []string{"submit"}}
	if a.overlaps(b) || a.overlaps(c) || c.overlaps(a) {
		t.Fatal("two types of one path, or a type and the absence, overlap")
	}
}

// TestValidate_AKeyMayBeAnyPrintableText — a key of an object in a path may
// hold any printable character but the separator (a space, Cyrillic, "²");
// only an element read as a list index is ASCII digits, as the runner reads
// it.
func TestValidate_AKeyMayBeAnyPrintableText(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match.JSON = map[string]string{"result.agent name": "a", "result.сессия": "b",
		"stages.\u00b2": "c", "stages.0name": "d", "stages.10": "e", "stages.1": "f"}
	if err := r.Validate(); err != nil {
		t.Fatalf("a path with printable Unicode keys was refused: %v", err)
	}
}

// TestValidate_PhrasesThatRunOnOverlap — "session busy" and "busy now" are
// both in "session busy now": such rows are refused; phrases no run of text
// joins stay apart (review of wave 12 round 2, warning 15).
func TestValidate_PhrasesThatRunOnOverlap(t *testing.T) {
	for _, tc := range []struct {
		a, b      string
		ambiguous bool
	}{
		{"session busy", "busy now", true},
		{"busy now", "session busy", true},
		{"not found", "found it", true},
		{"beta", "apple", true},
		{"session is busy now", "busy", true},
		{"busy", "session is busy now", true},
		{"busy", "gone", false},
	} {
		r := validRegistry()
		r.Channels[1].Outcomes = append(r.Channels[1].Outcomes,
			OutcomeRow{Match: Match{ExitCode: intp(4), StderrContains: strp(tc.a)}, Outcome: OutcomeRefused},
			OutcomeRow{Match: Match{ExitCode: intp(4), StderrContains: strp(tc.b)}, Outcome: OutcomeUnknown})
		err := r.Validate()
		if got := err != nil && slices.Contains(rulesOf(t, err), RuleAmbiguousSign); got != tc.ambiguous {
			t.Fatalf("%q and %q: ambiguous %v, want %v (%v)", tc.a, tc.b, got, tc.ambiguous, err)
		}
	}
}

// TestValidate_ATypeAndALiteralOnOnePath — a row with jsonType object (or
// list) and a row with a literal on the same path cannot match one answer:
// the runner never compares an object or a list with a literal. A string
// type and any literal, a boolean and "true", a number and "3" can.
func TestValidate_ATypeAndALiteralOnOnePath(t *testing.T) {
	for _, tc := range []struct {
		kind, literal string
		ambiguous     bool
	}{
		{"object", "x", false},
		{"list", "{env:ALPHA_ID}", false},
		{"boolean", "yes", false},
		{"boolean", "false", true},
		{"boolean", "{env:ALPHA_ID}", true},
		{"number", "abc", false},
		{"number", "{env:ALPHA_ID}", true},
		{"number", " 3 ", false},
		{"number", "-3.5e2", true},
		{"string", "x", true},
		{"boolean", "true", true},
		{"number", "3", true},
	} {
		t.Run(tc.kind+"/"+tc.literal, func(t *testing.T) {
			typed := Match{JSONType: map[string]string{"data": tc.kind}}
			literal := Match{JSON: map[string]string{"data": tc.literal}}
			for _, order := range [][2]Match{{typed, literal}, {literal, typed}} {
				r := validRegistry()
				r.Channels[1].Outcomes = []OutcomeRow{
					{Match: order[0], Outcome: OutcomeRefused},
					{Match: order[1], Outcome: OutcomeUnknown},
				}
				if tc.literal == "{env:ALPHA_ID}" {
					r.Channels[1].Address = &AddressSpec{Env: "ALPHA_ID"}
				}
				err := r.Validate()
				if tc.ambiguous {
					requireViolation(t, err, RuleAmbiguousSign, "channels[1].outcomes[1].match")
				} else if err != nil {
					t.Fatalf("rows match different values: %v", err)
				}
			}
		})
	}
}

func TestValidate_DistinguishesOutcomeRows(t *testing.T) {
	cases := []struct {
		name string
		a, b Match
		http bool
	}{
		{"different HTTP statuses", Match{HTTPStatus: intp(201)}, Match{HTTPStatus: intp(202)}, true},
		{"empty and nonempty stderr", Match{StderrEmpty: boolp(true)}, Match{StderrEmpty: boolp(false)}, false},
		{"empty stderr and a whole line", Match{StderrEmpty: boolp(true)}, Match{StderrLinePrefix: strp("status: ")}, false},
		{"empty stderr and a phrase", Match{StderrEmpty: boolp(true)}, Match{StderrContains: strp("busy")}, false},
		{"different stderr JSON values", Match{StderrJSON: map[string]string{"status": "ready"}},
			Match{StderrJSON: map[string]string{"status": "busy"}}, false},
		{"different JSON prefixes", Match{JSONPrefix: map[string]string{"status": "ready:"}},
			Match{JSONPrefix: map[string]string{"status": "busy:"}}, false},
		{"JSON prefix and numeric type", Match{JSONPrefix: map[string]string{"status": "ready:"}},
			Match{JSONType: map[string]string{"status": "number"}}, false},
		{"JSON value is present or absent", Match{JSONNot: map[string]string{"state.name": "idle"}},
			Match{JSONAbsent: []string{"state"}}, false},
		{"JSON value is compared as text or is an object", Match{JSONNot: map[string]string{"state": "idle"}},
			Match{JSONType: map[string]string{"state": "object"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range [][2]Match{{tc.a, tc.b}, {tc.b, tc.a}} {
				r := validRegistry()
				if tc.http {
					httpHost(r)
				}
				r.Channels[1].Outcomes = []OutcomeRow{
					{Match: order[0], Outcome: OutcomeQueued},
					{Match: order[1], Outcome: OutcomeRefused},
				}
				if err := r.Validate(); err != nil {
					t.Fatalf("rows match different answers: %v", err)
				}
			}
		})
	}
}

func TestValidate_RejectsOutcomeRowsThatCanMatchOneAnswer(t *testing.T) {
	tests := []struct {
		name string
		a, b Match
		http bool
	}{
		{"same exit code", Match{ExitCode: intp(0)}, Match{ExitCode: intp(0)}, false},
		{"same HTTP status", Match{HTTPStatus: intp(202)}, Match{HTTPStatus: intp(202)}, true},
		{"exit code and JSON", Match{ExitCode: intp(0)}, Match{JSON: map[string]string{"state": "sent"}}, false},
		{"HTTP status and JSON", Match{HTTPStatus: intp(202)}, Match{JSON: map[string]string{"state": "sent"}}, true},
		{"same JSON field and value", Match{JSON: map[string]string{"state": "sent"}},
			Match{JSON: map[string]string{"state": "sent"}}, false},
		{"empty stderr and exit code", Match{StderrEmpty: boolp(true)}, Match{ExitCode: intp(0)}, false},
		{"both require empty stderr", Match{StderrEmpty: boolp(true)}, Match{StderrEmpty: boolp(true)}, false},
		{"stderr JSON fields on separate paths", Match{StderrJSON: map[string]string{"report.state": "busy"}},
			Match{StderrJSON: map[string]string{"report.retry": "true"}}, false},
		{"same stderr JSON field and value", Match{StderrJSON: map[string]string{"state": "busy"}},
			Match{StderrJSON: map[string]string{"state": "busy"}}, false},
		{"overlapping JSON prefixes", Match{JSONPrefix: map[string]string{"state": "ready"}},
			Match{JSONPrefix: map[string]string{"state": "ready:"}}, false},
		{"JSON prefixes on separate paths", Match{JSONPrefix: map[string]string{"state": "ready"}},
			Match{JSONPrefix: map[string]string{"detail": "queued"}}, false},
		{"JSON prefix and type on separate paths", Match{JSONPrefix: map[string]string{"state": "ready"}},
			Match{JSONType: map[string]string{"attempt": "number"}}, false},
		{"JSON prefix and string on the same path", Match{JSONPrefix: map[string]string{"state": "ready"}},
			Match{JSONType: map[string]string{"state": "string"}}, false},
		{"JSON exclusion and value on separate paths", Match{JSONNot: map[string]string{"state": ""}},
			Match{JSON: map[string]string{"detail": "queued"}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, order := range [][2]Match{{tc.a, tc.b}, {tc.b, tc.a}} {
				r := validRegistry()
				if tc.http {
					httpHost(r)
				}
				r.Channels[1].Outcomes = []OutcomeRow{
					{Match: order[0], Outcome: OutcomeQueued},
					{Match: order[1], Outcome: OutcomeRefused},
				}
				requireViolation(t, r.Validate(), RuleAmbiguousSign, "channels[1].outcomes[1].match")
			}
		})
	}
}

func TestValidate_ReportsAnEmptyOutcomeRowAtItsOwnPath(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match = Match{}
	requireViolation(t, r.Validate(), RuleAmbiguousSign, "channels[1].outcomes[0].match")
}

func TestValidate_ReportsAnInvalidOutcomeAfterAnEmptyRow(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match = Match{}
	r.Channels[1].Outcomes[1].Match.JSON = map[string]string{"state..name": "ready"}
	err := r.Validate()
	requireReportedRule(t, err, RuleAmbiguousSign, "channels[1].outcomes[0].match")
	requireReportedRule(t, err, RuleInvalid, "channels[1].outcomes[1].match.json")
}

func TestValidate_ReportsAnAmbiguousOutcomeOnceAtItsPath(t *testing.T) {
	r := validRegistry()
	row := OutcomeRow{Match: Match{ExitCode: intp(0)}, Outcome: OutcomeQueued}
	r.Channels[0].Outcomes = []OutcomeRow{row, row, row}

	err := r.Validate()
	var violations ValidationErrors
	if !errors.As(err, &violations) || len(violations) != 2 {
		t.Fatalf("want two ambiguous outcome rows, got %v", err)
	}
	requireReportedRule(t, err, RuleAmbiguousSign, "channels[0].outcomes[1].match")
	requireReportedRule(t, err, RuleAmbiguousSign, "channels[0].outcomes[2].match")
}

func TestValidate_ChecksAllOutcomePaths(t *testing.T) {
	tests := []struct {
		field string
		match Match
	}{
		{"jsonNot", Match{JSONNot: map[string]string{"state..phase": "idle"}}},
		{"jsonPrefix", Match{JSONPrefix: map[string]string{"state..phase": "idle:"}}},
		{"jsonType", Match{JSONType: map[string]string{"state..phase": "string"}}},
		{"stderrJson", Match{StderrJSON: map[string]string{"state..phase": "idle"}}},
	}
	for _, tc := range tests {
		t.Run(tc.field, func(t *testing.T) {
			r := validRegistry()
			tc.match.ExitCode = intp(1)
			r.Channels[1].Outcomes[1].Match = tc.match
			requireViolation(t, r.Validate(), RuleInvalid, "channels[1].outcomes[1].match."+tc.field)
		})
	}
}

func TestValidate_RejectsComparingAJSONContainerAsText(t *testing.T) {
	for _, kind := range []string{"object", "list"} {
		for _, tc := range []struct{ name, value string }{
			{"literal", "ready"},
			{"variable", "{env:PANE}"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				r := validRegistry()
				r.Channels[2].Probes[0].Results[0].Match = Match{
					JSON:     map[string]string{"pane": tc.value},
					JSONType: map[string]string{"pane": kind},
				}
				requireViolation(t, r.Validate(), RuleInvalid, "channels[2].probes[0].results[0].match.jsonType.pane")
			})
		}
	}
}

func TestValidate_ChecksJSONExclusionsInProbeResults(t *testing.T) {
	for _, tc := range []struct {
		name  string
		match Match
		valid bool
	}{
		{"invalid variable", Match{JSONNot: map[string]string{"state": "{env:BAD NAME}"}}, false},
		{"equality and exclusion of the same value", Match{
			JSON: map[string]string{"state": "ready"}, JSONNot: map[string]string{"state": "ready"},
		}, false},
		{"object and exclusion of a scalar", Match{
			JSONType: map[string]string{"state": "object"}, JSONNot: map[string]string{"state": "ready"},
		}, false},
		{"list and exclusion of a scalar", Match{
			JSONType: map[string]string{"state": "list"}, JSONNot: map[string]string{"state": "ready"},
		}, false},
		{"equality and exclusion of a different value", Match{
			JSON: map[string]string{"state": "ready"}, JSONNot: map[string]string{"state": "stopped"},
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := validRegistry()
			r.Channels[2].Probes[0].Results[0].Match = tc.match
			err := r.Validate()
			if !tc.valid {
				requireViolation(t, err, RuleInvalid, "channels[2].probes[0].results[0].match.jsonNot.state")
			} else if err != nil {
				t.Fatalf("compatible equality and exclusion were refused: %v", err)
			}
		})
	}
}

// TestValidate_AnotherValueIsApartFromTheValue — a row of the id a check
// expects and a row of any other id cannot match one answer; two rows of
// "something else" can.
func TestValidate_AnotherValueIsApartFromTheValue(t *testing.T) {
	for _, tc := range []struct {
		name      string
		other     Match
		ambiguous bool
	}{
		{"another id", Match{ExitCode: intp(0), JSONNot: map[string]string{"status": "queued"}}, false},
		{"another id than another literal", Match{ExitCode: intp(0), JSONNot: map[string]string{"status": "sent"}}, true},
		{"another id on another path", Match{ExitCode: intp(0), JSONNot: map[string]string{"id": "x"}}, true},
	} {
		r := validRegistry()
		r.Channels[1].Outcomes = []OutcomeRow{
			{Match: Match{ExitCode: intp(0), JSON: map[string]string{"status": "queued"}}, Outcome: OutcomeQueued},
			{Match: tc.other, Outcome: OutcomeUnknown},
		}
		err := r.Validate()
		if got := err != nil && slices.Contains(rulesOf(t, err), RuleAmbiguousSign); got != tc.ambiguous {
			t.Fatalf("%s: ambiguous %v, want %v (%v)", tc.name, got, tc.ambiguous, err)
		}
	}
}

// TestValidate_EnvAliases — each rule of envAliases: a source, a variable
// name, one entry per variable, at least one alias, each another variable
// name (review of wave 12 round 2, warning 17).
func TestValidate_EnvAliases(t *testing.T) {
	good := EnvAlias{Name: "OLD_ID", Aliases: []string{"NEW_ID"}, Source: "fixture"}
	r := validRegistry()
	r.EnvAliases = []EnvAlias{good}
	if err := r.Validate(); err != nil {
		t.Fatalf("a valid alias was refused: %v", err)
	}
	for _, tc := range []struct {
		name    string
		aliases []EnvAlias
		rule    Rule
	}{
		{"no source", []EnvAlias{{Name: "OLD_ID", Aliases: []string{"NEW_ID"}}}, RuleMissingSource},
		{"a name that is no variable", []EnvAlias{{Name: "1OLD", Aliases: []string{"NEW_ID"}, Source: "fixture"}}, RuleInvalid},
		{"one variable twice", []EnvAlias{good, good}, RuleDuplicateID},
		{"no alias", []EnvAlias{{Name: "OLD_ID", Source: "fixture"}}, RuleInvalid},
		{"an alias that is no variable", []EnvAlias{{Name: "OLD_ID", Aliases: []string{"NEW-ID"}, Source: "fixture"}}, RuleInvalid},
		{"the variable as its own alias", []EnvAlias{{Name: "OLD_ID", Aliases: []string{"OLD_ID"}, Source: "fixture"}}, RuleInvalid},
	} {
		r := validRegistry()
		r.EnvAliases = tc.aliases
		err := r.Validate()
		if err == nil {
			t.Fatalf("%s: accepted", tc.name)
		}
		for _, got := range rulesOf(t, err) {
			if got != tc.rule {
				t.Fatalf("%s: %v, want only %s", tc.name, err, tc.rule)
			}
		}
	}
}

// TestValidate_ScriptSigns — a script sign names its interpreters and a
// relative tail of whole elements; a runner names its tail and argument.
func TestValidate_ScriptSigns(t *testing.T) {
	good := ScriptSign{Interpreters: []string{"node"}, PathTail: "server/worker.js",
		Runner: &ScriptRunner{PathTail: "dist/runner.js", Arg: "node-script"}}
	r := validRegistry()
	r.Agents[0].Process = ProcessSign{Scripts: []ScriptSign{good}}
	if err := r.Validate(); err != nil {
		t.Fatalf("a script sign alone was refused: %v", err)
	}
	for name, change := range map[string]func(*ScriptSign){
		"no interpreter":             func(s *ScriptSign) { s.Interpreters = nil },
		"an interpreter with a path": func(s *ScriptSign) { s.Interpreters = []string{"/usr/bin/node"} },
		"an empty tail":              func(s *ScriptSign) { s.PathTail = "" },
		"an absolute tail":           func(s *ScriptSign) { s.PathTail = "/server/worker.js" },
		"a tail with a backslash":    func(s *ScriptSign) { s.PathTail = "server\\worker.js" },
		"a runner without its argument": func(s *ScriptSign) {
			s.Runner = &ScriptRunner{PathTail: "dist/runner.js"}
		},
		"a runner tail with an empty element": func(s *ScriptSign) {
			s.Runner = &ScriptRunner{PathTail: "dist//runner.js", Arg: "x"}
		},
	} {
		sign := good
		runner := *good.Runner
		sign.Runner = &runner
		change(&sign)
		r := validRegistry()
		r.Agents[0].Process = ProcessSign{Scripts: []ScriptSign{sign}}
		err := r.Validate()
		if err == nil {
			t.Fatalf("%s: accepted", name)
		}
		for _, got := range rulesOf(t, err) {
			if got != RuleInvalid {
				t.Fatalf("%s: %v, want only %s", name, err, RuleInvalid)
			}
		}
	}
}

// TestValidate_APrefixedPath — jsonPrefix names a literal prefix a path's
// string starts with and goes on past (an id of the form its source gives:
// "msg_" and more; review round 2 of wave 14, K7). A prefix is a non-empty
// literal, on a path that holds a string and is present; a literal of the
// same row it does not start is refused. Two rows apart by their prefixes,
// or by a literal one prefix does not start, do not overlap.
func TestValidate_APrefixedPath(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match.JSONPrefix = map[string]string{"messageId": "msg_"}
	r.Channels[1].Outcomes[0].Match.JSONType = map[string]string{"messageId": "string"}
	r.Channels[1].Outcomes[0].Match.JSON["messageId"] = "msg_52"
	if err := r.Validate(); err != nil {
		t.Fatalf("a prefixed string path was refused: %v", err)
	}
	for name, m := range map[string]Match{
		"an empty prefix":              {ExitCode: intp(9), JSONPrefix: map[string]string{"a": ""}},
		"a variable prefix":            {ExitCode: intp(9), JSONPrefix: map[string]string{"a": "{env:HOST_ID}"}},
		"a prefixed number":            {ExitCode: intp(9), JSONPrefix: map[string]string{"a": "msg_"}, JSONType: map[string]string{"a": "number"}},
		"a prefixed absent path":       {ExitCode: intp(9), JSONPrefix: map[string]string{"a.b": "msg_"}, JSONAbsent: []string{"a"}},
		"a literal it does not start":  {ExitCode: intp(9), JSONPrefix: map[string]string{"a": "msg_"}, JSON: map[string]string{"a": "ses_1"}},
		"the bare prefix as a literal": {ExitCode: intp(9), JSONPrefix: map[string]string{"a": "msg_"}, JSON: map[string]string{"a": "msg_"}},
	} {
		r := validRegistry()
		r.Channels[1].Outcomes = append(r.Channels[1].Outcomes, OutcomeRow{Match: m, Outcome: OutcomeUnknown})
		err := r.Validate()
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		for _, got := range rulesOf(t, err) {
			if got != RuleInvalid {
				t.Fatalf("%s: %v, want only %s", name, err, RuleInvalid)
			}
		}
	}
	msg := Match{HTTPStatus: intp(200), JSONPrefix: map[string]string{"id": "msg_"}}
	for name, tc := range map[string]struct {
		other   Match
		overlap bool
	}{
		"another prefix":         {Match{HTTPStatus: intp(200), JSONPrefix: map[string]string{"id": "ses"}}, false},
		"a longer prefix of it":  {Match{HTTPStatus: intp(200), JSONPrefix: map[string]string{"id": "msg_01"}}, true},
		"a literal it starts":    {Match{HTTPStatus: intp(200), JSON: map[string]string{"id": "msg_7"}}, true},
		"a literal it does not":  {Match{HTTPStatus: intp(200), JSON: map[string]string{"id": "ses_7"}}, false},
		"the bare prefix":        {Match{HTTPStatus: intp(200), JSON: map[string]string{"id": "msg_"}}, false},
		"a number there":         {Match{HTTPStatus: intp(200), JSONType: map[string]string{"id": "number"}}, false},
		"the path absent":        {Match{HTTPStatus: intp(200), JSONAbsent: []string{"id"}}, false},
		"a variable on the path": {Match{HTTPStatus: intp(200), JSON: map[string]string{"id": "{env:HOST_ID}"}}, true},
	} {
		if got := msg.overlaps(tc.other); got != tc.overlap {
			t.Fatalf("%s: overlap %v, want %v", name, got, tc.overlap)
		}
		if got := tc.other.overlaps(msg); got != tc.overlap {
			t.Fatalf("%s, the other way: overlap %v, want %v", name, got, tc.overlap)
		}
	}
}

// TestValidate_AnOutcomeRowComparesOnlyTheAddress — an outcome row may
// compare a path with the variable of the channel's address (a receipt
// names the session the delivery went to; review round 2 of wave 14, K7),
// and with no other variable.
func TestValidate_AnOutcomeRowComparesOnlyTheAddress(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
	r.Channels[1].Outcomes[0].Match.JSON["session"] = "{env:HOST_ID}"
	if err := r.Validate(); err != nil {
		t.Fatalf("an outcome row comparing the address was refused: %v", err)
	}
	// Review round 3 of wave 14, row 17: the rule holds for jsonNot too.
	for name, mutate := range map[string]func(m *Match){
		"another variable in json":    func(m *Match) { m.JSON["session"] = "{env:OTHER_ID}" },
		"another variable in jsonNot": func(m *Match) { m.JSONNot = map[string]string{"session": "{env:OTHER_ID}"} },
	} {
		r := validRegistry()
		r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
		mutate(&r.Channels[1].Outcomes[0].Match)
		err := r.Validate()
		if err == nil {
			t.Fatalf("%s: an outcome row comparing another variable was accepted", name)
		}
		for _, got := range rulesOf(t, err) {
			if got != RuleInvalid {
				t.Fatalf("%s: Validate reported %v, want only %s", name, err, RuleInvalid)
			}
		}
	}
	r = validRegistry()
	r.Channels[1].Address = &AddressSpec{Env: "HOST_ID"}
	r.Channels[1].Outcomes[0].Match.JSONNot = map[string]string{"session": "{env:HOST_ID}"}
	if err := r.Validate(); err != nil {
		t.Fatalf("an outcome row comparing the address in jsonNot was refused: %v", err)
	}
}

func TestValidate_LiteralOutcomeValuesMayContainAPlaceholderFragment(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match.JSON = map[string]string{
		"status":  "done}",
		"receipt": "{env:HOST_ID",
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("literal outcome values were refused: %v", err)
	}
}

// TestValidate_AStderrLine — stderrLinePrefix names the start of a whole
// line of an argv program's stderr, followed by one token (an id a CLI prints
// on a line of its own; review round 2 of wave 14, row 11): a non-empty
// prefix of one line, never on an http answer or with an empty stderr; one
// stderr may hold any line and phrase besides, so only an empty stderr sets
// it apart.
func TestValidate_AStderrLine(t *testing.T) {
	r := validRegistry()
	r.Channels[1].Outcomes[0].Match.StderrLinePrefix = strp("session_id: ")
	if err := r.Validate(); err != nil {
		t.Fatalf("a line prefix was refused: %v", err)
	}
	for name, m := range map[string]Match{
		"an empty prefix":       {ExitCode: intp(9), StderrLinePrefix: strp(" ")},
		"a prefix of two lines": {ExitCode: intp(9), StderrLinePrefix: strp("a\nb: ")},
		"a line of no stderr":   {ExitCode: intp(9), StderrLinePrefix: strp("id: "), StderrEmpty: boolp(true)},
	} {
		r := validRegistry()
		r.Channels[1].Outcomes = append(r.Channels[1].Outcomes, OutcomeRow{Match: m, Outcome: OutcomeUnknown})
		err := r.Validate()
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		for _, got := range rulesOf(t, err) {
			if got != RuleInvalid {
				t.Fatalf("%s: %v, want only %s", name, err, RuleInvalid)
			}
		}
	}
	line := Match{ExitCode: intp(0), StderrLinePrefix: strp("session_id: ")}
	if !line.overlaps(Match{ExitCode: intp(0), StderrContains: strp("hint")}) {
		t.Fatal("a line and a phrase of one stderr were taken as apart")
	}
	if !line.overlaps(Match{ExitCode: intp(0), StderrLinePrefix: strp("other: ")}) {
		t.Fatal("two lines of one stderr were taken as apart")
	}
	if line.overlaps(Match{ExitCode: intp(0), StderrEmpty: boolp(true)}) {
		t.Fatal("a line and an empty stderr were taken as overlapping")
	}
}
