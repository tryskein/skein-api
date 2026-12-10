package tools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/errcode"
	"skein-api/internal/imports"
	"skein-api/internal/issueops"
	"skein-api/internal/spaces"
)

// TestImportTool_DescriptionNamesThePublicAddresses — matrix row 96 (INV-16,
// FR-015, R-10): the description of skein_import names the schema, the
// example and the catalogue by their full addresses on the public origin of
// the agent listener, base path included, and never the internal port; the
// tool is not always loaded; atomic lists the values the service accepts.
func TestImportTool_DescriptionNamesThePublicAddresses(t *testing.T) {
	const origin = "https://agents.example.test/edge/skein"
	s := server.NewMCPServer("test", "0.1.0", server.WithToolCapabilities(false))
	RegisterImport(s, ImportDeps{AgentPublicURL: origin + "/"})
	st, ok := s.ListTools()["skein_import"]
	if !ok {
		t.Fatal("skein_import is not registered")
	}
	desc := st.Tool.Description
	for _, path := range []string{imports.ManifestSchemaPath, imports.ExamplePath, imports.CataloguePath} {
		if !strings.Contains(desc, origin+path) {
			t.Errorf("the description does not name %s%s: %s", origin, path, desc)
		}
		if strings.Count(desc, path) != 1 {
			t.Errorf("the description names %s %d times, want once, on the public origin: %s",
				path, strings.Count(desc, path), desc)
		}
	}
	if strings.Contains(desc, origin+"//") {
		t.Errorf("the description joins the origin and a path with two slashes: %s", desc)
	}
	// One line per address (INV-16), so an agent copies it whole (sk-1202).
	for _, path := range []string{imports.ManifestSchemaPath, imports.ExamplePath, imports.CataloguePath} {
		line := ""
		for _, l := range strings.Split(desc, "\n") {
			if strings.Contains(l, path) {
				line = l
			}
		}
		if !strings.HasSuffix(line, origin+path) || strings.Count(line, "http") != 1 {
			t.Errorf("the address %s is not alone at the end of its line: %q", path, line)
		}
	}
	// The header of the result file (sk-1197), the published limits and the
	// rule for the agent (sk-1198).
	for _, want := range []string{
		"X-Skein-Import-Token", "10 MiB", "1000 items", "3000 edges", "depth 16",
		"60 imports with a file an hour per user", "10 uploads without an issue waiting per user and project",
		"never open the manifest, the result file or the error list",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("the description does not say %q: %s", want, desc)
		}
	}
	if st.Tool.Meta != nil {
		if load, _ := st.Tool.Meta.AdditionalFields["anthropic/alwaysLoad"].(bool); load {
			t.Error("skein_import is always loaded")
		}
	}
	prop, ok := st.Tool.InputSchema.Properties["atomic"].(map[string]any)
	if !ok {
		t.Fatal("skein_import has no parameter atomic")
	}
	raw, _ := json.Marshal(prop["enum"])
	var atomic []string
	if err := json.Unmarshal(raw, &atomic); err != nil {
		t.Fatalf("atomic enum: %v", err)
	}
	// Written out, not taken from the service: a mode added there without
	// a decision about the tool turns this red.
	if want := []string{"all", "per-node"}; !slices.Equal(atomic, want) {
		t.Errorf("atomic enum = %v, want %v", atomic, want)
	}
	size, ok := st.Tool.InputSchema.Properties["sizeBytes"].(map[string]any)
	if !ok {
		t.Fatal("skein_import has no parameter sizeBytes")
	}
	minSize, err := json.Marshal(size["minimum"])
	if err != nil || string(minSize) != "1" {
		t.Errorf("sizeBytes minimum = %s (%v), want 1", minSize, err)
	}
}

// refusalBody decodes the text of a refusal without a report.
func refusalBody(t *testing.T, res *mcpgo.CallToolResult) (string, map[string]any) {
	t.Helper()
	if !res.IsError || len(res.Content) != 1 {
		t.Fatalf("the refusal is not one error text: %+v", res)
	}
	text := res.Content[0].(mcpgo.TextContent).Text
	var body map[string]any
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("the refusal %s: %v", text, err)
	}
	return text, body
}

// TestImportRefusal_RetryableByTheCatalogue — retryable of a refusal
// without a report is decided by the code, as REST decides it: true for a
// transient code with or without retryAfter, absent for a permanent one.
// Red when only a refusal with retryAfter is retryable.
func TestImportRefusal_RetryableByTheCatalogue(t *testing.T) {
	for _, c := range []struct {
		r    imports.Refusal
		want bool
	}{
		{imports.Refusal{Code: errcode.ImportRateLimited, RetryAfter: 30}, true},
		{imports.Refusal{Code: errcode.ImportPrecheckTimeout}, true},
		{imports.Refusal{Code: errcode.ImportAdmissionClosed}, true},
		{imports.Refusal{Code: errcode.StorageQuotaExceeded}, true},
		{imports.Refusal{Code: errcode.UploadNotFound}, false},
		{imports.Refusal{Code: errcode.ProjectNotFound}, false},
	} {
		text, body := refusalBody(t, importRefusal(c.r, "refused"))
		got, present := body["retryable"]
		if c.want && got != true {
			t.Errorf("%s: %s, want retryable true", c.r.Code, text)
		}
		if !c.want && present {
			t.Errorf("%s: %s, want no retryable", c.r.Code, text)
		}
		if c.r.RetryAfter > 0 && body["retryAfter"] != float64(c.r.RetryAfter) {
			t.Errorf("%s: %s, want retryAfter %d", c.r.Code, text, c.r.RetryAfter)
		}
		if _, present := body["retryAfter"]; c.r.RetryAfter == 0 && present {
			t.Errorf("%s: %s, want no retryAfter", c.r.Code, text)
		}
	}
}

// TestImportRefusal_BoundedEcho — FR-016: a refusal without a report is at
// most 2 000 bytes of compact JSON however long the caller's input and the
// candidates are: the message echoing a project handle is cut and marked
// messageTruncated; candidates keep their order, each field cut, as many
// as fit, marked candidatesTruncated. A short refusal carries no marker.
// Red when the handle or the candidates are echoed whole.
func TestImportRefusal_BoundedEcho(t *testing.T) {
	const budget = 2000
	handle := strings.Repeat("<проект>", 2000)
	t.Run("a long handle", func(t *testing.T) {
		err := &issueops.ProjectNotFoundError{Query: handle}
		text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.ProjectNotFound}, err.Error()))
		if len(text) > budget {
			t.Errorf("the refusal is %d bytes, want at most %d", len(text), budget)
		}
		if body["messageTruncated"] != true || body["error"] != errcode.ProjectNotFound.String() {
			t.Errorf("the refusal %s, want project_not_found with messageTruncated", text)
		}
		if message, _ := body["message"].(string); len([]rune(message)) != 160 {
			t.Errorf("message has %d runes, want 160", len([]rune(message)))
		}
	})
	t.Run("many long candidates", func(t *testing.T) {
		var candidates []spaces.AmbiguousProjectCandidate
		for i := range 50 {
			long := strings.Repeat("имя", 100) + string(rune('a'+i%26))
			candidates = append(candidates, spaces.AmbiguousProjectCandidate{IDPrefix: "p" + string(rune('a'+i%26)),
				Name: long, SpaceID: "s1", SpaceName: long})
		}
		err := &issueops.AmbiguousProjectError{Query: handle, Candidates: candidates}
		text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.AmbiguousProject,
			Candidates: candidates}, err.Error()))
		if len(text) > budget {
			t.Errorf("the refusal is %d bytes, want at most %d", len(text), budget)
		}
		got, _ := body["candidates"].([]any)
		if len(got) == 0 || len(got) >= len(candidates) || body["candidatesTruncated"] != true {
			t.Fatalf("the refusal %s, want some of the candidates with candidatesTruncated", text)
		}
		first, _ := got[0].(map[string]any)
		if name, _ := first["name"].(string); first["idPrefix"] != "pa" || len([]rune(name)) != 40 {
			t.Errorf("the first candidate %v, want pa with its name cut to 40 runes", first)
		}
	})
	t.Run("a short refusal", func(t *testing.T) {
		candidates := []spaces.AmbiguousProjectCandidate{{IDPrefix: "pa", Name: "alpha", SpaceID: "s1", SpaceName: "one"},
			{IDPrefix: "pb", Name: "alpha", SpaceID: "s2", SpaceName: "two"}}
		text, body := refusalBody(t, importRefusal(imports.Refusal{Code: errcode.AmbiguousProject,
			Candidates: candidates}, `ambiguous project handle "alpha": 2 candidates`))
		got, _ := body["candidates"].([]any)
		if len(got) != 2 {
			t.Errorf("the refusal %s, want both candidates", text)
		}
		for _, marker := range []string{"messageTruncated", "candidatesTruncated", "retryable"} {
			if _, ok := body[marker]; ok {
				t.Errorf("the refusal %s carries %s", text, marker)
			}
		}
	})
}
