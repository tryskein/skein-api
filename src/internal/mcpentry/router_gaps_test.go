package mcpentry

import (
	"testing"

	"skein-api/internal/oauthmeta"
)

// TestNewRouter_RequiresEachDependency: the router of the listener is not
// built when any one required dependency is missing alone (among them the
// handler of the upload form and the handler of the result file of an
// import), nor with OAuth discovery on and no handler of its document.
func TestNewRouter_RequiresEachDependency(t *testing.T) {
	for _, c := range []struct {
		name string
		drop func(*Deps)
	}{
		{"no pool", func(d *Deps) { d.Pool = nil }},
		{"no MCP handler", func(d *Deps) { d.MCP = nil }},
		{"no monitor token check", func(d *Deps) { d.MonitorToken = nil }},
		{"no monitor loader", func(d *Deps) { d.MonitorLoader = nil }},
		{"no monitor script", func(d *Deps) { d.MonitorScript = nil }},
		{"no monitor poll", func(d *Deps) { d.MonitorPoll = nil }},
		{"no upload handler", func(d *Deps) { d.ImportUpload = nil }},
		{"no result handler", func(d *Deps) { d.ImportResult = nil }},
		{"no admission gate", func(d *Deps) { d.Inflight = nil }},
		{"OAuth without its document", func(d *Deps) { d.OAuth = &oauthmeta.Descriptor{} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := stubDeps(t, "")
			c.drop(&d)
			defer func() {
				if recover() == nil {
					t.Errorf("NewRouter built a router with %s", c.name)
				}
			}()
			NewRouter(d)
		})
	}
}
