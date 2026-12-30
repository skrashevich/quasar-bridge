package assistant

import (
	"encoding/json/v2"
	"strings"
	"testing"
)

// TestConfigurationSchemasAreGrammarFriendly guards the configuration and
// routing tool schemas against keywords strict grammar compilers reject.
// xgrammar (used by SGLang and vLLM for constrained tool calls) fails with
// "minProperties is greater than the number of properties, but additional
// properties aren't allowed" when minProperties exceeds the declared
// properties. The set_quasar_bridge_config handler enforces its 1..32 limit
// itself, so its schema stays a plain object.
func TestConfigurationSchemasAreGrammarFriendly(t *testing.T) {
	definitions := append(configurationDefinitions(), routingDefinitions()...)
	for _, tool := range definitions {
		params, err := json.Marshal(tool.Function.Parameters)
		if err != nil {
			t.Fatalf("%s parameters do not marshal: %v", tool.Function.Name, err)
		}
		if strings.Contains(string(params), "minProperties") {
			t.Errorf("%s schema uses minProperties, which strict grammar compilers reject: %s", tool.Function.Name, params)
		}
	}
}