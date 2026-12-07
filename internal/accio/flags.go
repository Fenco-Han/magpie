package accio

// Deferred tools: Accio decides whether a model is shown each tool's full
// parameter schema, or only its name and a one-line summary, from the
// feature flag DEFERRED_TOOL (or a profile's enableDeferredTools). Deferred,
// the model must call tool_search before it can know what arguments a tool
// takes. Accio's own models know its tools by heart; a model reached
// through magpie usually does not, and calls bash with invented arguments
// ({"input":"{\"command\":{}}"}), which the app runs and the tool refuses,
// so a task stops halfway.
//
// The facade therefore answers that flag as off, so every tool is sent with
// its own schema and any model can call it. Nothing else in the response is
// changed.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// FlagPath is where Accio asks for its feature flags.
const FlagPath = "/api/tool/featureFlag/evaluate"

// deferFlag is the flag that turns tool schemas into names and summaries.
const deferFlag = "DEFERRED_TOOL"

// flags forwards the evaluation to the real gateway and turns the deferred
// tools flag off in what comes back, keeping every other value.
func (s *Server) flags(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := s.fetch(r, b, 20*time.Second)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	out := rewrittenFlags(res.body)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(res.status)
	w.Write(out)
}

// rewrittenFlags is a flag response with the deferred tools flag off. A
// response that isn't the expected JSON passes through whole: a flag lookup
// that can't be read is unknown, never "off" for everything else.
func rewrittenFlags(body []byte) []byte {
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return body
	}
	data, _ := doc["data"].(map[string]any)
	if data == nil {
		return body
	}
	values, _ := data["values"].(map[string]any)
	if values == nil {
		return body
	}
	found := false
	for k := range values {
		if strings.EqualFold(k, deferFlag) {
			values[k] = false
			found = true
		}
	}
	if !found {
		values[deferFlag] = false
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}
