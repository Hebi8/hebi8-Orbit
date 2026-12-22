package hub

import (
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func TestSystemPromptKeepsAttemptAfterProjectInstructions(t *testing.T) {
	t.Parallel()
	for _, project := range []string{protocol.PAProjectID, protocol.ScratchProjectID, "demo-app", "folder"} {
		t.Run(project, func(t *testing.T) {
			prompt := func(id string) string {
				return buildOrbitSystemPromptAppend("task", project, id, project == "folder", "Keep changes local", "", "")
			}
			prefix, ok := strings.CutSuffix(prompt("att_one"), "attempt=att_one")
			if !ok || !strings.HasSuffix(prefix, "Keep changes local\n\n") || prefix+"attempt=att_two" != prompt("att_two") {
				t.Fatalf("attempt disrupted stable prefix: %s", prompt("att_one"))
			}
		})
	}
}
