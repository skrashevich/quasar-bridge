package assistant

import "testing"

func TestSetConfigurationChangesSchema(t *testing.T) {
	for _, tool := range configurationDefinitions() {
		if tool.Function.Name != "set_quasar_bridge_config" {
			continue
		}
		properties, _ := tool.Function.Parameters["properties"].(map[string]any)
		changes, _ := properties["changes"].(map[string]any)
		if changes["type"] != "object" || changes["minProperties"] != 1 || changes["additionalProperties"] != true {
			t.Fatalf("expected a non-empty changes object with dynamic keys, got %v", changes)
		}
		return
	}
	t.Fatal("set_quasar_bridge_config missing from configuration tools")
}
