package tools

import (
	"context"
	"strings"
	"testing"

	"skein-api/internal/projects"
)

// TestGetInstructions_ProjectAnswerWithinBudget — the budget of the guide
// bounds what the tool returns: the answer for a project whose name has
// the longest allowed length, header included, measured on the answer
// itself rather than on full.md.
func TestGetInstructions_ProjectAnswerWithinBudget(t *testing.T) {
	pool := newTestPool(t)
	owner, _ := seedUser(t, pool, "user")
	projectID, _ := seedProject(t, pool, owner, "guide")

	// A unique ASCII name of exactly projects.NameMaxLen bytes.
	name := projectID.String()
	name += strings.Repeat("n", projects.NameMaxLen-len(name))
	if _, err := pool.Exec(context.Background(),
		`UPDATE projects SET name = $1 WHERE id = $2`, name, projectID); err != nil {
		t.Fatalf("rename project: %v", err)
	}

	res := callToolDirect(withCtx(t, owner, "user"), t,
		handleGetInstructions(pool, projects.NewStore(pool)),
		map[string]any{"project": projectID.String()})
	if res.IsError {
		t.Fatalf("skein_get_instructions(project) failed: %s", resultText(t, res))
	}
	text := resultText(t, res)
	if !strings.HasPrefix(text, "Project: "+name+"\n\n") {
		t.Fatalf("the answer does not start with the header of the %d-byte name", len(name))
	}
	t.Logf("MEASURE_GUIDE answer with a %d-byte project name: %d bytes, budget %d",
		len(name), len(text), fullGuideBudgetBytes)
	if len(text) > fullGuideBudgetBytes {
		t.Errorf("the answer is %d bytes, over the %d-byte budget by %d",
			len(text), fullGuideBudgetBytes, len(text)-fullGuideBudgetBytes)
	}
}
