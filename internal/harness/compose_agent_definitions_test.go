package harness

import "testing"

func TestCompositionRetainsOverriddenAgentDefinitions(t *testing.T) {
	base := &Harness{Agent: "agents/fix.md"}
	child := &Harness{Agent: "agents/team-fix.md"}
	if err := mergeBaseIntoChild(base, child); err != nil {
		t.Fatal(err)
	}
	leaf := &Harness{Agent: "agents/custom.md"}
	if err := mergeBaseIntoChild(child, leaf); err != nil {
		t.Fatal(err)
	}
	got := leaf.AgentDefinitions()
	if len(got) != 3 || got[0] != "agents/custom.md" || got[1] != "agents/team-fix.md" || got[2] != "agents/fix.md" {
		t.Fatalf("lost base definitions: %v", got)
	}
	got[1] = "changed"
	if leaf.AgentDefinitions()[1] != "agents/team-fix.md" {
		t.Fatal("caller mutated retained definitions")
	}
}
