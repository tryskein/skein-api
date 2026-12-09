package tools

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"

	"skein-api/internal/imports"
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
	if !slices.Equal(atomic, imports.AtomicModes()) {
		t.Errorf("atomic enum = %v, want the modes the service accepts %v", atomic, imports.AtomicModes())
	}
}
