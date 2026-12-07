package accio

import (
	"encoding/json"
	"testing"
)

// TestAccioAnswersDeferredToolsOff: Accio sends a tool's full schema to the
// model only when DEFERRED_TOOL is off. On, a model must call tool_search
// first, and one that doesn't invents the arguments ({"input":…}), which the
// app runs and the tool refuses. The facade answers the flag off and leaves
// every other flag as the real gateway said.
func TestAccioAnswersDeferredToolsOff(t *testing.T) {
	in := `{"code":0,"data":{"values":{"DEFERRED_TOOL":true,"OTHER_FLAG":true,"count":3}}}`
	var got map[string]any
	if err := json.Unmarshal(rewrittenFlags([]byte(in)), &got); err != nil {
		t.Fatal(err)
	}
	values := got["data"].(map[string]any)["values"].(map[string]any)
	if values["DEFERRED_TOOL"] != false {
		t.Errorf("DEFERRED_TOOL is %v", values["DEFERRED_TOOL"])
	}
	if values["OTHER_FLAG"] != true {
		t.Errorf("another flag changed: %v", values["OTHER_FLAG"])
	}
	if values["count"].(float64) != 3 {
		t.Errorf("a number changed: %v", values["count"])
	}
	// absent, it is still answered off: a flag the gateway never names must
	// not leave the model without schemas
	in = `{"data":{"values":{"OTHER_FLAG":false}}}`
	if err := json.Unmarshal(rewrittenFlags([]byte(in)), &got); err != nil {
		t.Fatal(err)
	}
	values = got["data"].(map[string]any)["values"].(map[string]any)
	if values["DEFERRED_TOOL"] != false {
		t.Errorf("absent flag answered %v", values["DEFERRED_TOOL"])
	}
	// a response that isn't the expected JSON passes through untouched
	for _, bad := range []string{``, `not json`, `{"data":null}`, `{"data":{"values":null}}`} {
		if got := rewrittenFlags([]byte(bad)); string(got) != bad {
			t.Errorf("%q became %q", bad, got)
		}
	}
}

// TestAccioFlagPathIsTheApps is the request the app makes: POST, and the
// facade must answer it rather than proxy the body unchanged.
func TestAccioFlagPathIsTheApps(t *testing.T) {
	if FlagPath != "/api/tool/featureFlag/evaluate" {
		t.Fatalf("path %q", FlagPath)
	}
}
