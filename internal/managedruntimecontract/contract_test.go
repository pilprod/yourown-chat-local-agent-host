package managedruntimecontract

import "testing"

func TestKagentExternalContractsAreExplicitAndNormalized(t *testing.T) {
	for _, contract := range []Contract{KagentCodexV1, KagentClaudeV1} {
		got, err := Normalize(contract)
		if err != nil || got != contract || !IsKagentExternal(got) {
			t.Fatalf("Normalize(%q) = %q, %v; external=%v", contract, got, err, IsKagentExternal(got))
		}
	}
	legacy, err := Normalize("")
	if err != nil || legacy != ClientLocalV2 || IsKagentExternal(legacy) {
		t.Fatalf("Normalize(empty) = %q, %v; external=%v", legacy, err, IsKagentExternal(legacy))
	}
	if _, err := Normalize("cluster-selected"); err == nil {
		t.Fatal("Normalize() accepted an unknown cluster-selected contract")
	}
}
