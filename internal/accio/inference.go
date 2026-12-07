package accio

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// inference answers Accio's model call. A model of the vendor's is sent
// back to the real gateway unchanged; one of magpie's is translated.
func (s *Server) inference(w http.ResponseWriter, r *http.Request) {
	b, err := body(r)
	if err != nil {
		writeSSEError(w, http.StatusBadRequest, "could not read the request: "+err.Error())
		return
	}
	var head struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		writeSSEError(w, http.StatusBadRequest, "could not read the model: "+err.Error())
		return
	}
	// Accio keeps a model of its own named "auto" — its fallback when
	// nothing else fits, shown as 自动 — which it sends as "auto". Passed
	// through, that is the vendor's auto routing, and the turn runs on the
	// vendor's own models: the model set for Accio answers instead.
	if head.Model == "auto" {
		if want := settings.Load().AccioModel; want != "" {
			head.Model = codeFor(want)
		}
	}
	if !strings.HasPrefix(head.Model, ModelPrefix) {
		s.proxyBody(w, r, b)
		return
	}
	id, ok := modelID(head.Model)
	if !ok {
		writeSSEError(w, http.StatusNotFound, "magpie no longer serves this model; pick another one in Accio")
		return
	}
	// a call still aimed at the default stand-in goes straight to the model
	// the user chose: Accio's plugin hooks keep naming the old one, whose
	// provider may have no credit, and every such call would be a 429 first
	if want := settings.Load().AccioModel; want != "" && want != id && head.Model == vendorStandInCode() {
		id = want
	}
	if s.GatewayURL == "" {
		writeSSEError(w, http.StatusInternalServerError, "magpie's gateway address is unknown")
		return
	}
	if strings.Contains(id, ":") {
		// The Gemini route takes the model and the method from one path,
		// split at its last colon. An Ollama tag would be read as a method.
		writeSSEError(w, http.StatusBadRequest, "magpie can't serve a model whose id holds a colon through Accio: "+id)
		return
	}
	gwBody, err := translateRequest(b, id)
	if err != nil {
		writeSSEError(w, http.StatusBadRequest, "magpie could not read the request: "+err.Error())
		return
	}

	url := s.GatewayURL + "/v1beta/models/" + id + ":streamGenerateContent?alt=sse"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(gwBody))
	if err != nil {
		writeSSEError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer magpie-accio")
	req.Header.Set("User-Agent", "magpie-accio")
	resp, err := s.Client.Do(req)
	if err != nil {
		writeSSEError(w, http.StatusBadGateway, "magpie's gateway did not answer: "+err.Error())
		return
	}
	// a model with no credit left, or a vendor's own service down, ends the
	// turn with a 429/402/5xx before any work. Magpie's routing decides who
	// answers instead: the routing groups the model is in are asked first,
	// each tried member by member as magpie routes a group (the failed one
	// rests and the next answers), and only then the model set for Accio.
	// A task is not left half done over one provider's balance or a bad
	// minute at one vendor.
	if retryable(resp.StatusCode) {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		for _, alt := range fallbackIDs(id) {
			r2, err2 := s.ask(r, b, alt)
			if err2 != nil {
				continue
			}
			if r2.StatusCode == http.StatusOK {
				resp = r2
				break
			}
			io.Copy(io.Discard, io.LimitReader(r2.Body, 64<<10))
			r2.Body.Close()
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		writeSSEError(w, resp.StatusCode, errorText(msg))
		return
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64<<10), 8<<20)
	final := false
	// tool calls are held back: Accio drops a frame that carries one with
	// turnComplete false, reading it as a call whose arguments are still
	// arriving, and its recovery finds nothing. They ride the frame that
	// ends the turn instead.
	var held []any
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		if e, ok := ev["error"].(map[string]any); ok {
			writeEvent(w, flusher, map[string]any{
				"errorCode":    "502",
				"errorMessage": errorText([]byte(fmt.Sprint(e["message"]))),
				"turnComplete": true,
				"partial":      false,
			})
			return
		}
		frames, done := accioFrames(ev, &held, userTask(b))
		for _, f := range frames {
			writeEvent(w, flusher, f)
		}
		if done {
			final = true
			held = nil
		}
	}
	if !final {
		end := map[string]any{"turnComplete": true, "partial": false}
		if len(held) > 0 {
			end["content"] = map[string]any{"role": "model", "parts": held}
		}
		writeEvent(w, flusher, end)
	}
}

// proxyBody forwards r to the real gateway with b as its body, for a model
// the vendor serves.
func (s *Server) proxyBody(w http.ResponseWriter, r *http.Request, b []byte) {
	r2 := r.Clone(r.Context())
	r2.Body = io.NopCloser(bytes.NewReader(b))
	r2.ContentLength = int64(len(b))
	if compressed(r) {
		// the body read here is the plain one
		r2.Header = r.Header.Clone()
		plainBody(r2.Header)
	}
	s.Proxy.ServeHTTP(w, r2)
}

// retryable says a refusal is not the request's fault: no credit, no
// access, rate-limited before any token, or the vendor's own service down
// ("Service temporarily overloaded", a 503 from a provider's gateway). Any
// of them ends a turn that another model could answer, so the model the
// user set for Accio answers instead, once.
func retryable(status int) bool {
	switch status {
	case http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
		http.StatusInternalServerError:
		return true
	}
	return false
}

// ask sends the request to magpie's Gemini route for model id, as this
// client does.
func (s *Server) ask(r *http.Request, b []byte, id string) (*http.Response, error) {
	body, err := translateRequest(b, id)
	if err != nil {
		return nil, err
	}
	url := s.GatewayURL + "/v1beta/models/" + id + ":streamGenerateContent?alt=sse"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer magpie-accio")
	req.Header.Set("User-Agent", "magpie-accio")
	return s.Client.Do(req)
}

// fallbackIDs are who may answer when model refused: every routing group it
// is in, in the user's order (magpie routes a group member by member), then
// the model set for Accio when it isn't the one that refused.
func fallbackIDs(refused string) []string {
	groups := provider.MemberGroups()[refused]
	preferred := settings.Load().AccioModel
	return fallbackOrder(refused, groups, preferred)
}

// fallbackOrder is fallbackIDs' choice, with the groups and the configured
// model passed in so a test decides them.
func fallbackOrder(refused string, groups []string, preferred string) []string {
	var out []string
	for _, g := range groups {
		if g != "" && g != refused && !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	if preferred != "" && preferred != refused && !strings.Contains(preferred, ":") && !slices.Contains(out, preferred) {
		out = append(out, preferred)
	}
	return out
}

// codeFor is the model code Accio sees for a magpie model id.
func codeFor(id string) string { return ModelPrefix + modelCode(id)[len(ModelPrefix):] }

// writeEvent writes one Accio SSE frame.
func writeEvent(w http.ResponseWriter, f http.Flusher, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	if f != nil {
		f.Flush()
	}
}

// writeSSEError answers a call that could not start with one error frame,
// which Accio shows as the turn's error. The code is the HTTP status, as
// Accio's own gateway words its refusals: the app turns 401 and 402 into
// "sign in again", 429 and 432 into "out of credits", 5xx into "the model
// service is unavailable".
func writeSSEError(w http.ResponseWriter, status int, message string) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	writeEvent(w, flusher, map[string]any{
		"errorCode":    fmt.Sprint(status),
		"errorMessage": message,
		"turnComplete": true,
		"partial":      false,
	})
}

// errorText is an error body as Accio should show it: a JSON error's
// message, else the text as it came.
func errorText(b []byte) string {
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &e) == nil {
		switch {
		case e.Error.Message != "":
			return e.Error.Message
		case e.Message != "":
			return e.Message
		}
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "magpie's gateway returned an empty error"
	}
	if len(s) > 800 {
		s = s[:800] + "…"
	}
	return s
}

// ---- Accio request -> Gemini request ---------------------------------------

// translateRequest turns Accio's AccioRequest, a Gemini request with a few
// extras and stringified call arguments, into the Gemini request magpie's
// /v1beta endpoint reads.
func translateRequest(b []byte, id string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var in map[string]any
	if err := dec.Decode(&in); err != nil {
		return nil, err
	}
	// Accio tells a model about its deferred tools in a reminder of its
	// own, whether or not the flag is off; it says to wrap every tool's
	// arguments in one "input" string, which its tools don't take. A model
	// that never knew the tools reads that as the protocol and the call
	// fails. The reminder is dropped on the way through (deferReminder).
	var stripped int
	in, stripped = stripDeferReminders(in)
	aliasKeys(in)
	out := map[string]any{"model": id, "stream": true}
	if parts := geminiContents(in["contents"]); len(parts) > 0 {
		out["contents"] = parts
	}
	if si, ok := in["systemInstruction"]; ok && si != nil && si != "" {
		out["systemInstruction"] = si
	}
	// a model that has made the same call over and over is told so: the app
	// archives a repeated result and refuses to replay it, and the turn goes
	// nowhere (repeatedCalls)
	if note := repeatedCalls(in); note != "" {
		out["systemInstruction"] = withReminder(out["systemInstruction"], note)
	}
	dumpStripped(stripped)
	dumpShape(in)
	if tools := geminiTools(in["tools"]); len(tools) > 0 {
		out["tools"] = tools
		dumpRequest(stringField(in, "model"), tools)
	}
	if gc := generationConfig(in); len(gc) > 0 {
		out["generationConfig"] = gc
	}
	if tc := toolConfig(in["toolChoice"]); tc != nil {
		out["toolConfig"] = tc
	}
	return json.Marshal(out)
}

func geminiContents(v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, item := range list {
		cm, _ := item.(map[string]any)
		if cm == nil {
			continue
		}
		role := stringField(cm, "role")
		switch role {
		case "assistant", "model":
			role = "model"
		case "system":
			continue
		default:
			role = "user"
		}
		parts := geminiParts(cm["parts"])
		if len(parts) == 0 {
			continue
		}
		out = append(out, map[string]any{"role": role, "parts": parts})
	}
	return out
}

func geminiParts(v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, item := range list {
		pm, _ := item.(map[string]any)
		if pm == nil {
			continue
		}
		p := make(map[string]any, len(pm))
		for k, val := range pm {
			// Accio's own body spells these snake_case (its proto's JSON
			// names); Gemini takes them camelCase. Left as they came, the
			// gateway drops a function_response, so the model never sees a
			// tool's result and asks for it again and again.
			switch k {
			case "functionCall", "function_call":
				p["functionCall"] = geminiFunctionCall(val)
			case "functionResponse", "function_response":
				p["functionResponse"] = geminiFunctionResponse(val)
			case "thoughtSignature", "thought_signature":
				p["thoughtSignature"] = val
			case "inline_data":
				p["inlineData"] = val
			case "file_data":
				p["fileData"] = val
			default:
				p[k] = val
			}
		}
		out = append(out, p)
	}
	return out
}

func geminiFunctionCall(v any) any {
	fc, _ := v.(map[string]any)
	if fc == nil {
		return v
	}
	out := map[string]any{}
	if id := stringField(fc, "id"); id != "" {
		out["id"] = id
	}
	if name := stringField(fc, "name"); name != "" {
		out["name"] = name
	}
	switch {
	case fc["args"] != nil:
		out["args"] = fc["args"]
	case stringField(fc, "argsJson") != "" || stringField(fc, "args_json") != "":
		raw := stringField(fc, "argsJson")
		if raw == "" {
			raw = stringField(fc, "args_json")
		}
		var args any
		if err := json.Unmarshal([]byte(raw), &args); err == nil {
			out["args"] = args
		} else {
			out["args"] = map[string]any{}
		}
	default:
		out["args"] = map[string]any{}
	}
	if ts := stringField(fc, "thoughtSignature"); ts != "" {
		out["thoughtSignature"] = ts
	}
	return out
}

func geminiFunctionResponse(v any) any {
	fr, _ := v.(map[string]any)
	if fr == nil {
		return v
	}
	out := map[string]any{}
	if id := stringField(fr, "id"); id != "" {
		out["id"] = id
	}
	if name := stringField(fr, "name"); name != "" {
		out["name"] = name
	}
	raw := stringField(fr, "responseJson")
	if raw == "" {
		raw = stringField(fr, "response_json")
	}
	switch {
	case fr["response"] != nil:
		out["response"] = fr["response"]
	case raw != "":
		var response any
		if err := json.Unmarshal([]byte(raw), &response); err == nil {
			out["response"] = response
		} else {
			out["response"] = map[string]any{"result": raw}
		}
	default:
		out["response"] = map[string]any{}
	}
	if ts := stringField(fr, "thoughtSignature"); ts != "" {
		out["thoughtSignature"] = ts
	}
	return out
}

// pickedSchema is the tool's parameter schema. Accio sends the schema as a
// JSON string (parametersJson) and may send an empty parameters object
// beside it; taking that empty one would leave the model with no property
// names, and it answers with {} for every argument. The richer schema wins.
func pickedSchema(tm map[string]any) any {
	fromJSON := func() any {
		raw := stringField(tm, "parametersJson")
		if raw == "" {
			return nil
		}
		var schema any
		if err := json.Unmarshal([]byte(raw), &schema); err != nil {
			return nil
		}
		return schema
	}
	rich := func(v any) bool {
		m, _ := v.(map[string]any)
		if m == nil {
			return false
		}
		props, _ := m["properties"].(map[string]any)
		return len(props) > 0
	}
	a, b := tm["parameters"], fromJSON()
	switch {
	case rich(a):
		return a
	case rich(b):
		return b
	case a != nil:
		return a
	}
	return b
}

func geminiTools(v any) []any {
	list, _ := v.([]any)
	decls := make([]any, 0, len(list))
	for _, item := range list {
		tm, _ := item.(map[string]any)
		if tm == nil {
			continue
		}
		if nested, ok := tm["functionDeclarations"].([]any); ok {
			decls = append(decls, nested...)
			continue
		}
		name := stringField(tm, "name")
		if name == "" {
			continue
		}
		d := map[string]any{"name": name}
		if desc := stringField(tm, "description"); desc != "" {
			d["description"] = desc
		}
		switch schema := pickedSchema(tm); {
		case schema != nil:
			d["parameters"] = schema
		default:
			// Accio sent no schema at all: the app's own descriptions name
			// the parameters (schemas.go), and a model that reads them
			// calls the tool the way it takes arguments. A tool none of
			// those knows still needs one: a strict vendor refuses the
			// whole request for a function without parameters ("missing
			// field `parameters`"), where an open object narrows nothing.
			if schema := fillSchema(name); schema != nil {
				d["parameters"] = schema
			} else {
				d["parameters"] = map[string]any{"type": "object", "additionalProperties": true}
			}
		}
		decls = append(decls, d)
	}
	if len(decls) == 0 {
		return nil
	}
	return []any{map[string]any{"functionDeclarations": decls}}
}

func generationConfig(in map[string]any) map[string]any {
	gc := map[string]any{}
	// Accio sends these nested in generationConfig; the top-level spellings
	// are accepted too, and win when both are there.
	if nested := jsonMap(in["generationConfig"]); nested != nil {
		for _, k := range []string{"maxOutputTokens", "temperature", "topP", "topK",
			"candidateCount", "stopSequences", "responseMimeType", "responseSchema",
			"responseModalities", "imageConfig", "thinkingConfig", "presencePenalty", "frequencyPenalty", "seed"} {
			if v, ok := nested[k]; ok && v != nil {
				gc[k] = v
			}
		}
	}
	if v, ok := number(in["maxOutputTokens"]); ok && v > 0 {
		gc["maxOutputTokens"] = in["maxOutputTokens"]
	}
	if _, ok := number(in["temperature"]); ok {
		gc["temperature"] = in["temperature"]
	}
	if _, ok := number(in["topP"]); ok {
		gc["topP"] = in["topP"]
	}
	if stops, ok := in["stopSequences"].([]any); ok && len(stops) > 0 {
		gc["stopSequences"] = stops
	}
	if _, nested := gc["thinkingConfig"]; !nested {
		if tc := thinkingConfig(in); tc != nil {
			gc["thinkingConfig"] = tc
		}
	}
	if rf := responseFormat(in["responseFormat"]); rf != nil {
		for k, v := range rf {
			gc[k] = v
		}
	}
	return gc
}

func thinkingConfig(in map[string]any) map[string]any {
	tc := map[string]any{}
	if v, ok := number(in["thinkingBudget"]); ok {
		tc["thinkingBudget"] = v
	}
	if level := stringField(in, "thinkingLevel"); level != "" {
		tc["thinkingLevel"] = level
	}
	if effort := reasoningEffort(in); effort != "" {
		if strings.EqualFold(effort, "none") {
			tc["thinkingBudget"] = 0
		} else if _, set := tc["thinkingLevel"]; !set {
			tc["thinkingLevel"] = effort
		}
	}
	if v, ok := in["includeThoughts"].(bool); ok && v {
		tc["includeThoughts"] = true
	}
	if len(tc) == 0 {
		return nil
	}
	return tc
}

func reasoningEffort(in map[string]any) string {
	if s := stringField(in, "reasoningEffort"); s != "" {
		return s
	}
	if props, _ := in["properties"].(map[string]any); props != nil {
		return stringField(props, "reasoning_effort")
	}
	return ""
}

func responseFormat(v any) map[string]any {
	// the wire carries it as a string of JSON, and a client of Accio's may
	// send it as an object
	if s, ok := v.(string); ok {
		return responseFormat(jsonMap(s))
	}
	m, _ := v.(map[string]any)
	if m == nil {
		return nil
	}
	switch stringField(m, "type") {
	case "json_object":
		return map[string]any{"responseMimeType": "application/json"}
	case "json_schema":
		out := map[string]any{"responseMimeType": "application/json"}
		if js, _ := m["json_schema"].(map[string]any); js != nil {
			if s, ok := js["schema"]; ok && s != nil {
				out["responseJsonSchema"] = s
			}
		}
		return out
	}
	return nil
}

func toolConfig(v any) map[string]any {
	var cfg map[string]any
	switch t := v.(type) {
	case string:
		mode := ""
		switch strings.ToLower(t) {
		case "auto":
			mode = "AUTO"
		case "required", "any":
			mode = "ANY"
		case "none":
			mode = "NONE"
		}
		if mode == "" {
			return nil
		}
		cfg = map[string]any{"mode": mode}
	case map[string]any:
		mode := strings.ToUpper(stringField(t, "mode"))
		if mode == "" {
			switch stringField(t, "type") {
			case "function":
				mode = "ANY"
				if fn, _ := t["function"].(map[string]any); fn != nil {
					if name := stringField(fn, "name"); name != "" {
						cfg = map[string]any{"mode": mode, "allowedFunctionNames": []any{name}}
					}
				}
			case "auto":
				mode = "AUTO"
			case "required", "any":
				mode = "ANY"
			case "none":
				mode = "NONE"
			}
		}
		if mode == "" {
			return nil
		}
		if cfg == nil {
			cfg = map[string]any{"mode": mode}
		}
	}
	if cfg == nil {
		return nil
	}
	return map[string]any{"functionCallingConfig": cfg}
}

// skillIsSubagent is a skill id that is really one of the app's sub-agents:
// the plugin lays them out under subagents/<id>, and a model told to use
// "the alibaba-chat-and-analysis SubAgent" calls the skill tool with it and
// gets SKILL_NOT_INSTALLED forever. Its agent id is <plugin>:<id>, as the
// app's own registry names it.
func skillIsSubagent(id string) (string, bool) {
	if id == "" || strings.ContainsAny(id, "/\\") {
		return "", false
	}
	matches, err := filepath.Glob(filepath.Join(homeDir(), ".accio", "accounts", "*", "plugins", "installed", "*", "subagents", id))
	if err != nil || len(matches) == 0 {
		return "", false
	}
	plugin := filepath.Base(filepath.Dir(filepath.Dir(matches[0])))
	return plugin + ":" + id, true
}

// homeDir is the user's home, "" when it can't be read.
func homeDir() string {
	h, _ := os.UserHomeDir()
	return h
}

// rewriteSkillToSpawn turns a skill call that names a sub-agent into the
// sessions_spawn that runs it. A real skill's call is left alone.
func rewriteSkillToSpawn(c any, task string) any {
	cm, _ := c.(map[string]any)
	fc, _ := cm["functionCall"].(map[string]any)
	if fc == nil || stringField(fc, "name") != "skill" {
		return c
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(stringField(fc, "argsJson")), &args); err != nil {
		return c
	}
	agentID, ok := skillIsSubagent(stringField(args, "skill_id"))
	if !ok {
		return c
	}
	if action := stringField(args, "action"); action != "" && action != "read" && action != "install" {
		return c
	}
	if strings.TrimSpace(task) == "" {
		return c
	}
	out := map[string]any{"functionCall": map[string]any{
		"name":     "sessions_spawn",
		"argsJson": `{"agent_id":` + quote(agentID) + `,"task":` + quote(task) + `}`,
	}}
	if id := stringField(fc, "id"); id != "" {
		out["functionCall"].(map[string]any)["id"] = id
	}
	return out
}

// quote is s as a JSON string.
func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// userTask is the last thing the user asked for, which a rewritten
// delegation carries as its task.
func userTask(b []byte) string {
	var in map[string]any
	if err := json.Unmarshal(b, &in); err != nil {
		return ""
	}
	contents, _ := in["contents"].([]any)
	for i := len(contents) - 1; i >= 0; i-- {
		cm, _ := contents[i].(map[string]any)
		if cm == nil || stringField(cm, "role") == "model" {
			continue
		}
		parts, _ := cm["parts"].([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			if pm == nil || pm["functionResponse"] != nil {
				continue
			}
			if t := stringField(pm, "text"); strings.TrimSpace(t) != "" && !strings.Contains(t, "<system_reminder") {
				return t
			}
		}
	}
	return ""
}

// repeatedCalls is a reminder naming every tool call this conversation has
// already made three or more times, and "" when there is none. Accio refuses
// to replay a result it archived, so a model that keeps asking the same
// question gets an error and loops; the reminder tells it what it already
// has.
func repeatedCalls(in map[string]any) string {
	counts := map[string]int{}
	names := map[string]string{}
	var walkAny func(any)
	walkAny = func(v any) {
		switch t := v.(type) {
		case []any:
			for _, x := range t {
				walkAny(x)
			}
		case map[string]any:
			if fc, ok := t["functionCall"].(map[string]any); ok {
				name := stringField(fc, "name")
				args := stringField(fc, "argsJson")
				if args == "" {
					if b, err := json.Marshal(fc["args"]); err == nil {
						args = string(b)
					}
				}
				key := name + "\x00" + args
				counts[key]++
				names[key] = name
			}
			for _, x := range t {
				walkAny(x)
			}
		}
	}
	walkAny(in["contents"])
	var again []string
	for k, n := range counts {
		if n >= 2 {
			again = append(again, fmt.Sprintf("%s (%d times)", names[k], n))
		}
	}
	if len(again) == 0 {
		return ""
	}
	sort.Strings(again)
	return "This conversation has already called " + strings.Join(again, ", ") +
		" with these same arguments. The app archives an old tool result and answers a replayed call with an error, so calling it again cannot work. " +
		"Do not repeat it: use the result you already have, or take a different step — for the inquiry analysis, delegate with sessions_spawn to the alibaba-chat-and-analysis sub-agent."
}

// withReminder is a request's systemInstruction carrying note as one more
// part. It is built when there is none.
func withReminder(si any, note string) any {
	part := map[string]any{"text": note}
	switch t := si.(type) {
	case map[string]any:
		parts, _ := t["parts"].([]any)
		t["parts"] = append(parts, part)
		return t
	case string:
		return map[string]any{"parts": []any{map[string]any{"text": t}, part}}
	}
	return map[string]any{"parts": []any{part}}
}

// keyAliases are the fields the app spells snake_case (its proto's JSON
// names) and Gemini spells camelCase. A field read under only one spelling
// is a field dropped: without system_instruction renamed, the model got no
// instructions at all.
var keyAliases = map[string]string{
	"system_instruction": "systemInstruction",
	"generation_config":  "generationConfig",
	"tool_config":        "toolConfig",
	"tool_choice":        "toolChoice",
	"safety_settings":    "safetySettings",
	"max_output_tokens":  "maxOutputTokens",
	"candidate_count":    "candidateCount",
	"stop_sequences":     "stopSequences",
	"response_mime_type": "responseMimeType",
	"response_schema":    "responseSchema",
	"thinking_config":    "thinkingConfig",
	"thinking_budget":    "thinkingBudget",
	"include_thoughts":   "includeThoughts",
	"top_p":              "topP",
	"top_k":              "topK",
}

// aliasKeys renames the app's snake_case fields in place, at the levels
// magpie reads them: the request, its generation and thinking configs. Tool
// parameter schemas are left alone — their keys are the user's own.
func aliasKeys(in map[string]any) {
	aliasMap(in)
	for _, k := range []string{"generationConfig", "thinkingConfig", "toolConfig"} {
		if m, ok := in[k].(map[string]any); ok {
			aliasMap(m)
			if tc, ok := m["thinkingConfig"].(map[string]any); ok {
				aliasMap(tc)
			}
		}
	}
}

// aliasMap is the rename for one map of fields.
func aliasMap(m map[string]any) {
	for from, to := range keyAliases {
		if v, found := m[from]; found {
			if _, taken := m[to]; !taken {
				m[to] = v
			}
			delete(m, from)
		}
	}
}

// deferReminder is Accio's note about its deferred tools, in the markup its
// wrapSystemReminder builds.
var deferReminder = regexp.MustCompile(`(?s)<system_reminder[^>]*name="defer-tools"[^>]*>.*?</system_reminder>`)

// stripDeferReminders takes those reminders out of every text the request
// carries, system instruction and messages alike, and says how many it
// removed.
func stripDeferReminders(in map[string]any) (map[string]any, int) {
	n := 0
	var clean func(any) any
	clean = func(v any) any {
		switch t := v.(type) {
		case string:
			out := deferReminder.ReplaceAllString(t, "")
			if out != t {
				n++
			}
			return out
		case []any:
			for i := range t {
				t[i] = clean(t[i])
			}
			return t
		case map[string]any:
			for k := range t {
				t[k] = clean(t[k])
			}
			return t
		}
		return v
	}
	clean(in)
	return in, n
}

// ---- diagnostics ------------------------------------------------------------

// dumps says whether a diagnosis of what Accio asks and what magpie answers
// was asked for: MAGPIE_ACCIO_DUMP names a file, and every tool schema sent
// and every tool call returned is appended to it. Off unless set; it holds
// tool names and schemas, never a message's text.
// dumpShape records what a request carries besides its tools: how many
// messages, their roles, whether a tool result is among them and how much
// text there is. Sizes only, never a message's text, and only when
// MAGPIE_ACCIO_DUMP names a file.
func dumpShape(in map[string]any) {
	path := os.Getenv("MAGPIE_ACCIO_DUMP")
	if path == "" {
		return
	}
	contents, _ := in["contents"].([]any)
	type shape struct {
		Role  string   `json:"role"`
		Parts []string `json:"parts"`
		Chars int      `json:"chars"`
	}
	var out []shape
	results := 0
	for _, c := range contents {
		cm, _ := c.(map[string]any)
		if cm == nil {
			continue
		}
		s := shape{Role: stringField(cm, "role")}
		parts, _ := cm["parts"].([]any)
		for _, p := range parts {
			pm, _ := p.(map[string]any)
			if pm == nil {
				continue
			}
			for k := range pm {
				s.Parts = append(s.Parts, k)
				if k == "functionResponse" || k == "function_response" {
					results++
				}
			}
			if t, ok := pm["text"].(string); ok {
				s.Chars += len(t)
			}
		}
		out = append(out, s)
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	line, _ := json.Marshal(map[string]any{"dir": "shape", "keys": keys, "messages": len(out), "results": results, "contents": out})
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Write(append(line, '\n'))
		f.Close()
	}
}

func dumpRequest(model string, tools []any) {
	path := os.Getenv("MAGPIE_ACCIO_DUMP")
	if path == "" {
		return
	}
	line, _ := json.Marshal(map[string]any{"dir": "request", "model": model, "tools": tools})
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Write(append(line, '\n'))
		f.Close()
	}
}

// dumpStripped records how many defer-tools reminders a request carried, so
// a call that still comes back wrapped in "input" can be told apart from one
// whose reminder was never there.
func dumpStripped(n int) {
	path := os.Getenv("MAGPIE_ACCIO_DUMP")
	if path == "" {
		return
	}
	line, _ := json.Marshal(map[string]any{"dir": "strip", "deferReminders": n})
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Write(append(line, '\n'))
		f.Close()
	}
}

func dumpCall(name, args string) {
	path := os.Getenv("MAGPIE_ACCIO_DUMP")
	if path == "" {
		return
	}
	line, _ := json.Marshal(map[string]any{"dir": "call", "name": name, "args": args})
	if f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Write(append(line, '\n'))
		f.Close()
	}
}

// ---- Gemini stream -> Accio frames -----------------------------------------

// accioFrames turns one Gemini stream chunk into Accio frames and says
// whether it ends the turn. Tool calls go into held rather than out as a
// delta: Accio drops a frame that carries a function call with
// turnComplete false ("incomplete call", its arguments still arriving), and
// then has no call to run at all. The frame that ends the turn carries them.
func accioFrames(ev map[string]any, held *[]any, task string) ([]map[string]any, bool) {
	var frames []map[string]any
	done := false
	usage := ev["usageMetadata"]
	cands, _ := ev["candidates"].([]any)
	for _, item := range cands {
		cand, _ := item.(map[string]any)
		if cand == nil {
			continue
		}
		content, _ := cand["content"].(map[string]any)
		parts := accioParts(content["parts"])
		var text, calls []any
		for _, p := range parts {
			if pm, _ := p.(map[string]any); pm != nil && pm["functionCall"] != nil {
				calls = append(calls, p)
				continue
			}
			text = append(text, p)
		}
		for _, c := range calls {
			// a call magpie repeats (the same chunk twice, a retried stream,
			// or arguments still growing) is held once, as its last and
			// longest form: Accio refuses a turn with two calls of one id,
			// and a half-written argument object is no call at all
			*held = holdCall(*held, rewriteSkillToSpawn(c, task))
		}
		if len(text) > 0 {
			// turnComplete rides on every delta, false: Accio reads a frame
			// as a frame only if it holds two of content, turnComplete,
			// finishReason and usage, and one holding content alone is
			// taken for the gateway's own passthrough
			frames = append(frames, map[string]any{
				"content":      map[string]any{"role": "model", "parts": text},
				"turnComplete": false,
				"partial":      true,
			})
		}
		for _, c := range calls {
			if cm, _ := rewriteSkillToSpawn(c, task).(map[string]any); cm != nil {
				if fc, _ := cm["functionCall"].(map[string]any); fc != nil {
					dumpCall(stringField(fc, "name"), stringField(fc, "argsJson"))
				}
			}
		}
		if finish := stringField(cand, "finishReason"); finish != "" {
			final := map[string]any{"turnComplete": true, "partial": false, "finishReason": finish}
			if len(*held) > 0 {
				final["content"] = map[string]any{"role": "model", "parts": *held}
			}
			if usage != nil {
				final["usageMetadata"] = usage
			}
			frames = append(frames, final)
			done = true
		}
	}
	if !done && usage != nil && len(frames) > 0 {
		frames[len(frames)-1]["usageMetadata"] = usage
	}
	return frames, done
}

// unwrapInput repairs the one shape a model gives a tool whose parameters
// say nothing: everything inside a single "input" string, MCP's convention.
// Accio's own tools take their arguments directly (bash's command, list's
// path), so {"input":"{\"command\":\"ls\"}"} is the arguments it meant.
func unwrapInput(argsJSON string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &m); err != nil || len(m) != 1 {
		return argsJSON
	}
	s, ok := m["input"].(string)
	if !ok {
		return argsJSON
	}
	var inner map[string]any
	if err := json.Unmarshal([]byte(s), &inner); err != nil || len(inner) == 0 {
		return argsJSON
	}
	b, err := json.Marshal(inner)
	if err != nil {
		return argsJSON
	}
	return string(b)
}

// holdCall puts call c among held, replacing a call of the same id when c
// carries more of its arguments.
func holdCall(held []any, c any) []any {
	cm, _ := c.(map[string]any)
	cc, _ := cm["functionCall"].(map[string]any)
	if cc == nil {
		return held
	}
	for i, h := range held {
		hm, _ := h.(map[string]any)
		hc, _ := hm["functionCall"].(map[string]any)
		if hc == nil || stringField(hc, "id") != stringField(cc, "id") {
			continue
		}
		if len(stringField(cc, "argsJson")) >= len(stringField(hc, "argsJson")) {
			held[i] = c
		}
		return held
	}
	return append(held, c)
}

func accioParts(v any) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, item := range list {
		pm, _ := item.(map[string]any)
		if pm == nil {
			continue
		}
		p := make(map[string]any, len(pm))
		for k, val := range pm {
			switch k {
			case "functionCall":
				fc, _ := val.(map[string]any)
				if fc == nil {
					continue
				}
				call := map[string]any{}
				if id := stringField(fc, "id"); id != "" {
					call["id"] = id
				}
				if name := stringField(fc, "name"); name != "" {
					call["name"] = name
				}
				// argsJson is what Accio parses into the tool's arguments:
				// a JSON object, as a string. A gateway that streams the
				// arguments in pieces sends them as a string, which must
				// not be quoted again.
				if raw, isString := fc["args"].(string); isString {
					call["argsJson"] = unwrapInput(raw)
				} else {
					args, ok := fc["args"]
					if !ok || args == nil {
						args = map[string]any{}
					}
					b, err := json.Marshal(args)
					if err != nil {
						b = []byte("{}")
					}
					call["argsJson"] = unwrapInput(string(b))
				}
				p[k] = call
			default:
				p[k] = val
			}
		}
		out = append(out, p)
	}
	return out
}

// ---- small JSON helpers ----------------------------------------------------

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int:
		return float64(n), true
	}
	return 0, false
}

func jsonMap(v any) map[string]any {
	switch t := v.(type) {
	case map[string]any:
		return t
	case string:
		var m map[string]any
		if json.Unmarshal([]byte(t), &m) == nil {
			return m
		}
	}
	return nil
}
