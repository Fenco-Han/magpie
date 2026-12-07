package accio

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// saveModel gives magpie a provider with one model, so the catalog has
// something to publish.
func saveModel(t *testing.T, id, model string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if err := provider.Save(provider.Provider{ID: id, Name: id, Key: "k", Chat: "http://127.0.0.1:1/v1", Models: []string{model}}); err != nil {
		t.Fatal(err)
	}
}

// vendor is the real Accio gateway, as far as the facade sees it.
func vendor(t *testing.T, h http.HandlerFunc) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(h)
	t.Cleanup(up.Close)
	return up
}

// call sends a request to the facade, as Accio's app does.
func call(t *testing.T, s *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, r)
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

// TestAccioCatalogPublishesMagpieModels: magpie's models are in the list
// Accio reads, beside the vendor's, and the version changes with them so
// Accio asks again.
func TestAccioCatalogPublishesMagpieModels(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/llm/config/v2" {
			t.Errorf("asked %s", r.URL.Path)
		}
		if r.Header.Get("If-None-Match") != "" {
			t.Errorf("sent a conditional request: %s", r.Header.Get("If-None-Match"))
		}
		io.WriteString(w, `{"success":true,"code":"200","message":"0","data":[{"provider":"accio","providerDisplayName":"Accio","modelList":[{"modelCode":"1Nexus-native","modelName":"1Nexus-native","modelDisplayName":"Native"}]}],"ext":{"version":"v1-native","ttlSeconds":300,"labelList":[{"labelKey":"llm.model.name.1Nexus-native","displayName":"Native","targetModelCode":"1Nexus-native"}]}}`)
	})
	s := New("http://127.0.0.1:3425", up.URL)
	req := httptest.NewRequest("POST", "/api/llm/config/v2", strings.NewReader(`{"supportAutoModel":true}`))
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("If-None-Match", `W/"v1-native"`)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	providers, _ := out["data"].([]any)
	var seen []string
	var ours int
	for _, p := range providers {
		pm := p.(map[string]any)
		seen = append(seen, stringField(pm, "provider"))
		for _, m := range pm["modelList"].([]any) {
			mm := m.(map[string]any)
			if !strings.HasPrefix(stringField(mm, "modelCode"), ModelPrefix) {
				continue
			}
			ours++
			if stringField(mm, "modelName") != stringField(mm, "modelCode") {
				t.Errorf("modelName %q, code %q", stringField(mm, "modelName"), stringField(mm, "modelCode"))
			}
		}
	}
	// the vendor's group (its own models hidden there) and one group per
	// provider of magpie's, each model in exactly one
	if strings.Join(seen, ",") != "accio,relay" {
		t.Fatalf("providers %v", seen)
	}
	if ours != 1 {
		t.Fatalf("magpie's models listed %d times", ours)
	}
	ext, _ := out["ext"].(map[string]any)
	if v := stringField(ext, "version"); !strings.Contains(v, "-magpie-") || !strings.HasPrefix(v, "v1-native") {
		t.Errorf("version %q", v)
	}
	if got := rec.Header().Get("ETag"); !strings.Contains(got, "-magpie-") {
		t.Errorf("ETag %q", got)
	}
}

// TestAccioCatalogAnswers304OnlyForItsOwnVersion: the vendor's ETag is not
// the facade's, so a 304 would leave the app without magpie's models.
func TestAccioCatalogAnswers304OnlyForItsOwnVersion(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"data":[],"ext":{"version":"v1-native"}}`)
	})
	s := New("http://127.0.0.1:3425", up.URL)
	first := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag")
	}
	req := httptest.NewRequest("POST", "/api/llm/config/v2", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAccioCatalogWithoutTheVendor: with the vendor unreachable, Accio
// still gets magpie's models, so a custom model works offline from it.
func TestAccioCatalogWithoutTheVendor(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	s := New("http://127.0.0.1:3425", up.URL)
	rec := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	providers, _ := out["data"].([]any)
	if len(providers) != 1 || stringField(providers[0].(map[string]any), "provider") != "relay" {
		t.Fatalf("providers %+v", providers)
	}
}

// TestAccioRoutingInheritsAMagpieParent: a sub-agent of a magpie model is
// on the same model, and Accio's own rules are kept for its models.
func TestAccioRoutingInheritsAMagpieParent(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"policy":{"version":"2026-11-13-16","defaultAction":{"type":"fixed_model","modelCode":"1Nexus-cheap"},"ruleList":[{"id":"cad","priority":400,"match":{"parentModelCodeList":["*"],"subAgentIdList":["cad:modeler"]},"action":{"type":"fixed_model","modelCode":"1Helix-cad"}}]}}`)
	})
	s := New("http://127.0.0.1:3425", up.URL)
	rec := call(t, s, "GET", "/api/llm/subAgent/routing", "")
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Policy struct {
			Version string `json:"version"`
			Rules   []struct {
				ID     string `json:"id"`
				Action struct {
					Type string `json:"type"`
				} `json:"action"`
				Match struct {
					Parents []string `json:"parentModelCodeList"`
				} `json:"match"`
			} `json:"ruleList"`
			Default struct {
				Type  string `json:"type"`
				Model string `json:"modelCode"`
			} `json:"defaultAction"`
		} `json:"policy"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Policy.Rules) != 2 || out.Policy.Rules[0].ID != "magpie-custom-inherit" {
		t.Fatalf("rules %+v", out.Policy.Rules)
	}
	if out.Policy.Rules[0].Action.Type != "inherit_parent" {
		t.Errorf("magpie's rule is %q", out.Policy.Rules[0].Action.Type)
	}
	if len(out.Policy.Rules[0].Match.Parents) != 1 || !strings.HasPrefix(out.Policy.Rules[0].Match.Parents[0], ModelPrefix) {
		t.Errorf("parents %v", out.Policy.Rules[0].Match.Parents)
	}
	if out.Policy.Rules[1].ID != "cad" || len(out.Policy.Rules[1].Match.Parents) != 1 || out.Policy.Rules[1].Match.Parents[0] != "*" {
		t.Errorf("the vendor's rule changed: %+v", out.Policy.Rules[1])
	}
	if out.Policy.Default.Type != "fixed_model" || out.Policy.Default.Model != "1Nexus-cheap" {
		t.Errorf("default %+v", out.Policy.Default)
	}
	if !strings.HasSuffix(out.Policy.Version, "-magpie-"+versionTag()) {
		t.Errorf("version %q", out.Policy.Version)
	}
}

// versionTag is the tag routingVersion gives the models saved by saveModel.
func versionTag() string {
	v := routingVersion("x", models())
	return v[strings.LastIndex(v, "-magpie-")+len("-magpie-"):]
}

// TestAccioInferenceTranslatesAMagpieModel: Accio's request reaches
// magpie's Gemini route as Gemini, and magpie's stream reaches Accio as
// its own frames, the tool call's arguments as a JSON string.
func TestAccioInferenceTranslatesAMagpieModel(t *testing.T) {
	saveModel(t, "relay", "some-model")
	var gotPath, gotKey, gotModel string
	var got map[string]any
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		gotKey = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &got); err != nil {
			t.Errorf("magpie got %s", b)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, strings.Join([]string{
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Hel","thought":true}]}}],"modelVersion":"m"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]}}],"modelVersion":"m"}`,
			`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read","args":{"file_path":"/tmp/x"}}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":2,"totalTokenCount":7},"modelVersion":"m"}`,
			``,
		}, "\n\n"))
	}))
	defer gw.Close()
	s := New(gw.URL, "http://127.0.0.1:1")

	id := models()[0].ID
	code := modelCode(id)
	body := `{
	  "model":"` + code + `",
	  "contents":[
	    {"role":"user","parts":[{"text":"read /tmp/x"}]},
	    {"role":"model","parts":[{"functionCall":{"id":"call_0","name":"list","argsJson":"{\"dir\":\"/tmp\"}"}}]},
	    {"role":"user","parts":[{"functionResponse":{"id":"call_0","name":"list","responseJson":"{\"files\":[\"x\"]}"}}]}
	  ],
	  "systemInstruction":"be brief",
	  "tools":[{"name":"read","description":"read a file","parametersJson":"{\"type\":\"object\",\"properties\":{\"file_path\":{\"type\":\"string\"}}}"}],
	  "maxOutputTokens":64,
	  "temperature":0.2,
	  "thinkingBudget":1024,
	  "includeThoughts":true,
	  "reasoningEffort":"high"
	}`
	rec := call(t, s, "POST", "/api/adk/llm/generateContent?sg_k=abc", body)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if want := "/v1beta/models/" + id + ":streamGenerateContent?alt=sse"; gotPath != want {
		t.Fatalf("magpie asked at %q, want %q", gotPath, want)
	}
	if gotKey != "Bearer magpie-accio" {
		t.Errorf("key %q", gotKey)
	}
	if gotModel != "" {
		t.Errorf("model %q", gotModel)
	}
	if stringField(got, "model") != id || got["systemInstruction"] != "be brief" {
		t.Errorf("request %+v", got)
	}
	contents, _ := got["contents"].([]any)
	if len(contents) != 3 {
		t.Fatalf("contents %v", contents)
	}
	call0 := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionCall"].(map[string]any)
	if args, _ := call0["args"].(map[string]any); args["dir"] != "/tmp" {
		t.Errorf("a call's argsJson didn't become args: %+v", call0)
	}
	resp0 := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)["functionResponse"].(map[string]any)
	if r, _ := resp0["response"].(map[string]any); r["files"] == nil {
		t.Errorf("a result's responseJson didn't become response: %+v", resp0)
	}
	tools, _ := got["tools"].([]any)
	decls := tools[0].(map[string]any)["functionDeclarations"].([]any)
	decl := decls[0].(map[string]any)
	if decl["name"] != "read" || decl["parameters"] == nil || decl["parametersJson"] != nil {
		t.Errorf("tool %+v", decl)
	}
	gc, _ := got["generationConfig"].(map[string]any)
	if gc["maxOutputTokens"] == nil || gc["temperature"] == nil {
		t.Errorf("generationConfig %+v", gc)
	}
	tc, _ := gc["thinkingConfig"].(map[string]any)
	if tc["thinkingBudget"] == nil || tc["thinkingLevel"] != "high" || tc["includeThoughts"] != true {
		t.Errorf("thinkingConfig %+v", tc)
	}

	// what Accio reads back
	out := rec.Body.String()
	for _, want := range []string{`"text":"Hel","thought":true`, `"text":"lo"`, `"turnComplete":false`, `"argsJson":"{\"file_path\":\"/tmp/x\"}"`, `"turnComplete":true`, `"finishReason":"STOP"`, `"usageMetadata"`} {
		if !strings.Contains(out, want) {
			t.Errorf("Accio's stream is missing %s:\n%s", want, out)
		}
	}
}

// TestAccioInferenceLeavesTheVendorsModelsAlone: a model the vendor
// serves is sent on to the real gateway as it came.
func TestAccioInferenceLeavesTheVendorsModelsAlone(t *testing.T) {
	saveModel(t, "relay", "some-model")
	var got []byte
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"turnComplete\":true}\n\n")
	})
	s := New("http://127.0.0.1:1", up.URL)
	body := `{"model":"1Nexus-native","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	rec := call(t, s, "POST", "/api/adk/llm/generateContent", body)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if string(got) != body {
		t.Errorf("the vendor got %s", got)
	}
	if rec.Body.String() != "data: {\"turnComplete\":true}\n\n" {
		t.Errorf("Accio got %s", rec.Body.String())
	}
}

// TestAccioInferenceWithoutAMagpieModel: an unknown magpie model is one
// error frame, not a 404 body Accio can't read.
func TestAccioInferenceWithoutAMagpieModel(t *testing.T) {
	saveModel(t, "relay", "some-model")
	s := New("http://127.0.0.1:1", "http://127.0.0.1:1")
	rec := call(t, s, "POST", "/api/adk/llm/generateContent", `{"model":"`+ModelPrefix+`0000000000000000"}`)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "errorCode") || !strings.Contains(rec.Body.String(), "turnComplete") {
		t.Errorf("body %s", rec.Body.String())
	}
}

// TestAccioProxiesEverythingElse: the paths the facade doesn't own go to
// the real gateway with the caller's own headers.
func TestAccioProxiesEverythingElse(t *testing.T) {
	saveModel(t, "relay", "some-model")
	var gotAuth, gotToken string
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/api/entitlement/quota" {
			t.Errorf("asked %s", r.URL.Path)
		}
		var in map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &in)
		gotToken, _ = in["token"].(string)
		io.WriteString(w, `{"quota":1}`)
	})
	s := New("http://127.0.0.1:1", up.URL)
	body := `{"token":"tok"}`
	req := httptest.NewRequest("POST", "/api/entitlement/quota", strings.NewReader(body))
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.String() != `{"quota":1}` {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if gotAuth != "Bearer tok" || gotToken != "tok" {
		t.Errorf("auth %q, token %q", gotAuth, gotToken)
	}
}

// TestAccioOnlyForThisComputer: the facade serves no other machine.
func TestAccioOnlyForThisComputer(t *testing.T) {
	s := New("http://127.0.0.1:1", "http://127.0.0.1:1")
	req := httptest.NewRequest("POST", "/api/llm/config/v2", strings.NewReader(`{}`))
	req.RemoteAddr = "192.168.1.9:5000"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d", rec.Code)
	}
}

// TestAccioModelCodesAreStableAndDistinct: the code Accio sends back finds
// the model it was made for, whatever the id holds.
func TestAccioModelCodesAreStableAndDistinct(t *testing.T) {
	saveModel(t, "relay", "some-model")
	for _, id := range []string{"relay/some-model", "group/a:b", "ollama/qwen3:8b", "relay/some-model"} {
		code := modelCode(id)
		if !strings.HasPrefix(code, ModelPrefix) {
			t.Fatalf("%q → %q", id, code)
		}
	}
	if modelCode("a/b") == modelCode("a/b-c") {
		t.Fatal("two ids share a code")
	}
	if id, ok := modelID(modelCode("relay/some-model")); !ok || id != "relay/some-model" {
		t.Fatalf("%q → %q %v", "relay/some-model", id, ok)
	}
	if _, ok := modelID(modelCode("gone/model")); ok {
		t.Fatal("a model magpie doesn't have was found")
	}
}

// TestAccioRequestWithinAMinute: the timeouts the facade gives its own
// calls are shorter than Accio's patience, and a slow vendor still leaves
// the app with magpie's models.
func TestAccioCatalogTimeoutLeavesMagpieModels(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, `{"data":[]}`)
	})
	s := New("http://127.0.0.1:1", up.URL)
	start := time.Now()
	rec := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	if time.Since(start) > 5*time.Second {
		t.Fatal("waited on the vendor")
	}
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "magpie") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}

// TestAccioReadsAGzippedRequest: Accio compresses a large call, and the
// facade must read it, then send it on with no Content-Encoding.
func TestAccioGzippedCallIsReadAndSentPlain(t *testing.T) {
	saveModel(t, "relay", "some-model")
	var gotEncoding string
	var got map[string]any
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		gotEncoding = r.Header.Get("Content-Encoding")
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &got); err != nil {
			t.Errorf("the vendor got %s", b)
		}
		io.WriteString(w, `{"data":[]}`)
	})
	s := New("http://127.0.0.1:1", up.URL)

	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	io.WriteString(zw, `{"token":"t"}`)
	zw.Close()
	req := httptest.NewRequest("POST", "/api/llm/config/v2", bytes.NewReader(gz.Bytes()))
	req.RemoteAddr = "127.0.0.1:50000"
	req.Header.Set("Content-Encoding", "gzip")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if gotEncoding != "" {
		t.Errorf("the vendor was told the body is %q", gotEncoding)
	}
	if got["token"] != "t" {
		t.Errorf("the vendor got %+v", got)
	}
	if !strings.Contains(rec.Body.String(), "magpie") {
		t.Errorf("no magpie models: %s", rec.Body.String())
	}
}

// TestAccioCatalogLeavesAnUnknownWindowOut: Accio reads a model's
// contextWindow as a size, so a model magpie knows none of is told none
// rather than 0.
func TestAccioCatalogLeavesAnUnknownWindowOut(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[],"ext":{"version":"v1"}}`)
	})
	s := New("http://127.0.0.1:1", up.URL)
	rec := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	var out struct {
		Data []struct {
			ModelList []map[string]any `json:"modelList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range out.Data {
		for _, m := range p.ModelList {
			if _, ok := m["contextWindow"]; ok {
				if w, _ := m["contextWindow"].(float64); w <= 0 {
					t.Errorf("%v is told a window of %v", m["modelCode"], m["contextWindow"])
				}
			}
		}
	}
}

// TestAccioReadsTheRequestsOwnSpellings: the app sends what its protobuf
// JSON has — a response format and a tool choice as strings, a call's
// arguments as a JSON string — and magpie's Gemini route reads them all.
func TestAccioReadsTheRequestsOwnSpellings(t *testing.T) {
	saveModel(t, "relay", "some-model")
	var got map[string]any
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer gw.Close()
	s := New(gw.URL, "http://127.0.0.1:1")
	id := models()[0].ID
	body := `{
	  "model":"` + modelCode(id) + `",
	  "contents":[{"role":"user","parts":[{"text":"hi"}]}],
	  "toolChoice":"required",
	  "responseFormat":"{\"type\":\"json_schema\",\"json_schema\":{\"schema\":{\"type\":\"object\"}}}"
	}`
	call(t, s, "POST", "/api/adk/llm/generateContent", body)
	gc, _ := got["generationConfig"].(map[string]any)
	if gc["responseMimeType"] != "application/json" || gc["responseJsonSchema"] == nil {
		t.Errorf("generationConfig %+v", gc)
	}
	tc, _ := got["toolConfig"].(map[string]any)
	if tc == nil || tc["functionCallingConfig"] == nil {
		t.Errorf("toolConfig %+v", got["toolConfig"])
	}
}

// TestAccioCatalogPutsMagpieModelsInTheVendorsProvider: Accio's model menu
// lists the provider the app is set to alone, so a group of magpie's beside
// the vendor's showed nothing. Its models ride in the vendor's list too,
// once each, and the vendor's own stay.
func TestAccioCatalogPutsMagpieModelsInTheVendorsProvider(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"data":[{"provider":"accio","providerDisplayName":"Accio","modelList":[{"modelCode":"1Nexus-native","modelName":"1Nexus-native","visible":true}]}],"ext":{"version":"v1"}}`)
	})
	s := New("http://127.0.0.1:1", up.URL)
	rec := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	var out struct {
		Data []struct {
			Provider  string           `json:"provider"`
			ModelList []map[string]any `json:"modelList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	byProvider := map[string][]string{}
	for _, p := range out.Data {
		for _, m := range p.ModelList {
			code, _ := m["modelCode"].(string)
			byProvider[p.Provider] = append(byProvider[p.Provider], code)
		}
	}
	vendor, relay := byProvider["accio"], byProvider["relay"]
	if !slices.Contains(vendor, "1Nexus-native") {
		t.Errorf("the vendor's own model left: %v", vendor)
	}
	for _, code := range vendor {
		if strings.HasPrefix(code, ModelPrefix) {
			t.Errorf("magpie's model rides in the vendor's group too: %v", vendor)
		}
	}
	if len(relay) != 1 || !strings.HasPrefix(relay[0], ModelPrefix) {
		t.Errorf("its provider's group holds %v", relay)
	}
	// each model once, in one group
	seen := 0
	for _, codes := range byProvider {
		for _, code := range codes {
			if strings.HasPrefix(code, ModelPrefix) {
				seen++
			}
		}
	}
	if seen != 1 {
		t.Errorf("magpie's model is listed %d times: %v", seen, byProvider)
	}
}

// TestAccioCatalogHidesTheVendorsModels: magpie takes the menu over, so the
// vendor's own models are hidden from it (never dropped: Accio's parser
// turns a provider with no models away), and magpie's are there.
func TestAccioCatalogHidesTheVendorsModels(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"data":[{"provider":"accio","providerDisplayName":"Accio","modelList":[
			{"modelCode":"auto","modelName":"auto","visible":true},
			{"modelCode":"auto:design_expert","modelName":"auto:design_expert","visible":false},
			{"modelCode":"1Nexus-native","modelName":"1Nexus-native","visible":true}]}],"ext":{"version":"v1"}}`)
	})
	s := New("http://127.0.0.1:1", up.URL)
	rec := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	var out struct {
		Data []struct {
			Provider  string           `json:"provider"`
			ModelList []map[string]any `json:"modelList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var vendor []struct {
		code    string
		visible any
	}
	for _, p := range out.Data {
		if p.Provider != "accio" {
			continue
		}
		for _, m := range p.ModelList {
			code, _ := m["modelCode"].(string)
			vendor = append(vendor, struct {
				code    string
				visible any
			}{code, m["visible"]})
		}
	}
	byCode := map[string]any{}
	for _, m := range vendor {
		byCode[m.code] = m.visible
	}
	if v, ok := byCode["1Nexus-native"]; !ok || v != false {
		t.Errorf("the vendor's own model is %v, want hidden", v)
	}
	if v, ok := byCode["auto"]; !ok || v != false {
		t.Errorf("auto is %v, want hidden too", v)
	}
	// an "auto:" family is filtered by the app whatever it says here, so
	// the facade leaves it as the vendor sent it
	if v, ok := byCode["auto:design_expert"]; !ok || v != false {
		t.Errorf("auto:design_expert is %v, want as sent", v)
	}
	// magpie's models are in their own provider's group, not this one
	ours := 0
	for _, p := range out.Data {
		if p.Provider == "accio" {
			continue
		}
		ours += len(p.ModelList)
	}
	if ours == 0 {
		t.Errorf("no magpie model anywhere: %v", out.Data)
	}
}

// TestAccioCatalogDefaultsToAMagpieModel: Accio falls back to the catalog's
// default model when a conversation names none. The vendor's default is
// hidden, so magpie's first model must take its place, or the fallback is a
// model the menu can't show.
func TestAccioCatalogDefaultsToAMagpieModel(t *testing.T) {
	saveModel(t, "relay", "some-model")
	up := vendor(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"data":[{"provider":"accio","providerDisplayName":"Accio","modelList":[
			{"modelCode":"1Nexus-native","modelName":"1Nexus-native","visible":true,"isDefault":true}]}],"ext":{"version":"v1"}}`)
	})
	s := New("http://127.0.0.1:1", up.URL)
	rec := call(t, s, "POST", "/api/llm/config/v2", `{}`)
	var out struct {
		Data []struct {
			Provider  string           `json:"provider"`
			ModelList []map[string]any `json:"modelList"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var defaults []string
	for _, p := range out.Data {
		for _, m := range p.ModelList {
			if m["isDefault"] == true {
				code, _ := m["modelCode"].(string)
				defaults = append(defaults, code)
			}
		}
	}
	if len(defaults) != 1 {
		t.Fatalf("defaults %v, want exactly one", defaults)
	}
	if !strings.HasPrefix(defaults[0], ModelPrefix) {
		t.Errorf("the default is %q, not a magpie model", defaults[0])
	}
}

// TestAccioDefaultModelCanAnswer: the default Accio falls back to must be a
// model that answers a turn, not an embedding or speech model that happens
// to be first in magpie's list.
func TestAccioDefaultModelCanAnswer(t *testing.T) {
	ours := []published{
		{ID: "relay/text-embedding-3-small", Code: modelCode("relay/text-embedding-3-small")},
		{ID: "relay/whisper-1", Code: modelCode("relay/whisper-1")},
		{ID: "relay/gpt-chat", Code: modelCode("relay/gpt-chat")},
	}
	srv := &Server{}
	if i := srv.defaultIndex(ours, ""); i != 2 {
		t.Fatalf("default index %d (%s), want the chat model", i, ours[i].ID)
	}
	// nothing that answers a turn: the first is taken rather than none
	only := []published{{ID: "relay/text-embedding-3-small", Code: modelCode("relay/text-embedding-3-small")}}
	if i := srv.defaultIndex(only, ""); i != 0 {
		t.Fatalf("default index %d", i)
	}
}

// TestAccioDefaultFollowsTheVendorsOwn: the vendor's default model is
// hidden from the menu, so the app falls back to the default magpie marks.
// That must be magpie's same model where it has one, not whatever is first,
// or users land on a different model from the one they had chosen.
func TestAccioDefaultFollowsTheVendorsOwn(t *testing.T) {
	// magpie's own list: the matching model is not first
	ours := []published{
		{ID: "relay/hy4flash-free", Code: modelCode("relay/hy4flash-free"), Name: "Hy4 flash (FREE)"},
		{ID: "relay/deepseek-v4.1-flash", Code: modelCode("relay/deepseek-v4.1-flash"), Name: "Deepseek-V4.1-Flash"},
	}
	srv := &Server{}
	idx := srv.defaultIndex(ours, "DeepSeek V4.1 Flash")
	if idx != 1 {
		t.Fatalf("default index %d (%s), want magpie's DeepSeek", idx, ours[idx].ID)
	}
	if idx := srv.defaultIndex(ours, "A Model Magpie Doesn't Serve"); idx != 0 {
		t.Fatalf("fallback index %d, want the first that answers a turn", idx)
	}
}

// TestAccioDefaultHonoursTheUsersChoice: the model chosen for Accio wins
// over the vendor's name match and over the first that answers a turn, so
// a provider with no credit doesn't become the default by name alone.
func TestAccioDefaultHonoursTheUsersChoice(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ours := []published{
		{ID: "workbuddy-ai/deepseek-v4.1-flash", Code: modelCode("workbuddy-ai/deepseek-v4.1-flash"), Name: "Deepseek-V4.1-Flash"},
		{ID: "deepseek/deepseek-v4-pro", Code: modelCode("deepseek/deepseek-v4-pro"), Name: "DeepSeek-V4-Pro"},
	}
	st := settings.Defaults()
	st.AccioModel = "deepseek/deepseek-v4-pro"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	srv := &Server{}
	if i := srv.defaultIndex(ours, "DeepSeek V4.1 Flash"); i != 1 {
		t.Fatalf("default index %d (%s), want the user's choice", i, ours[i].ID)
	}
	// a choice magpie no longer serves falls back to the name match
	st.AccioModel = "gone/model"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	if i := srv.defaultIndex(ours, "DeepSeek V4.1 Flash"); i != 0 {
		t.Fatalf("fallback index %d (%s)", i, ours[i].ID)
	}
}

// TestAccioToolCallRidesTheLastFrame: Accio drops any frame that carries a
// function call with turnComplete false, taking it for a call whose
// arguments are still arriving, and its recovery then finds no call to run:
// the turn ended halfway with the tool never called. A tool call must
// therefore go out on the frame that ends the turn.
func TestAccioToolCallRidesTheLastFrame(t *testing.T) {
	held := []any{}
	// the chunk magpie sends when a tool call is complete, before its
	// finishing chunk
	call := map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"role": "model", "parts": []any{map[string]any{
			"functionCall": map[string]any{"id": "call_1", "name": "read", "args": map[string]any{"path": "/tmp/a"}},
		}}},
	}}}
	frames, done := accioFrames(call, &held, "")
	if done {
		t.Fatal("a tool call alone ended the turn")
	}
	if len(frames) != 0 {
		t.Fatalf("a tool call went out as a delta: %v", frames)
	}
	if len(held) != 1 {
		t.Fatalf("held %d calls", len(held))
	}
	finish := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}},
		"usageMetadata": map[string]any{"promptTokenCount": 1}}
	frames, done = accioFrames(finish, &held, "")
	if !done || len(frames) != 1 {
		t.Fatalf("finishing frames %v done=%v", frames, done)
	}
	f := frames[0]
	if f["turnComplete"] != true {
		t.Fatalf("the last frame is %v", f)
	}
	parts := (f["content"].(map[string]any))["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("the last frame holds %d parts, want the call", len(parts))
	}
	if parts[0].(map[string]any)["functionCall"] == nil {
		t.Fatalf("part %v", parts[0])
	}
	// and text beside a call still streams as its own delta
	held = nil
	mixed := map[string]any{"candidates": []any{map[string]any{
		"content": map[string]any{"role": "model", "parts": []any{
			map[string]any{"text": "let me check"},
			map[string]any{"functionCall": map[string]any{"id": "c2", "name": "read", "args": map[string]any{}}},
		}},
		"finishReason": "STOP",
	}}}
	frames, done = accioFrames(mixed, &held, "")
	if !done || len(frames) != 2 {
		t.Fatalf("mixed frames %v", frames)
	}
	if frames[0]["turnComplete"] != false || frames[0]["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"] != "let me check" {
		t.Fatalf("the text delta %v", frames[0])
	}
	if frames[1]["turnComplete"] != true {
		t.Fatalf("the last frame %v", frames[1])
	}
	lastParts := frames[1]["content"].(map[string]any)["parts"].([]any)
	if len(lastParts) != 1 || lastParts[0].(map[string]any)["functionCall"] == nil {
		t.Fatalf("the call is not on the last frame: %v", frames[1])
	}
}

// TestAccioRepeatedToolCallIsHeldOnce: a call magpie repeats must not reach
// Accio twice, which refuses a turn carrying two calls of one id.
func TestAccioRepeatedToolCallIsHeldOnce(t *testing.T) {
	held := []any{}
	chunk := func() map[string]any {
		return map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{
				"functionCall": map[string]any{"id": "call_9", "name": "read", "args": map[string]any{"path": "/tmp/a"}},
			}}},
		}}}
	}
	accioFrames(chunk(), &held, "")
	accioFrames(chunk(), &held, "")
	if len(held) != 1 {
		t.Fatalf("held %d copies of one call", len(held))
	}
	finish := map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP"}}}
	frames, _ := accioFrames(finish, &held, "")
	parts := frames[0]["content"].(map[string]any)["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("the last frame holds %d calls", len(parts))
	}
}

// TestAccioToolSchemaKeepsItsProperties: Accio sends the parameter schema as
// parametersJson and may send an empty parameters object beside it. Taking
// the empty one leaves the model without a single property name, and every
// tool call comes back with {} for its arguments, which the app runs and
// the tool refuses.
func TestAccioToolSchemaKeepsItsProperties(t *testing.T) {
	rich := `{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`
	for _, tm := range []map[string]any{
		{"name": "bash", "parameters": map[string]any{}, "parametersJson": rich},
		{"name": "bash", "parametersJson": rich},
		{"name": "bash", "parameters": map[string]any{"type": "object"}, "parametersJson": rich},
	} {
		got := pickedSchema(tm)
		m, _ := got.(map[string]any)
		props, _ := m["properties"].(map[string]any)
		if len(props) != 1 {
			t.Fatalf("%v: schema %v has no properties", tm["parameters"], got)
		}
	}
	// without a parametersJson, what was sent as parameters is used
	only := map[string]any{"parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}}
	if m, _ := pickedSchema(only).(map[string]any); len(m["properties"].(map[string]any)) != 1 {
		t.Fatalf("schema %v", pickedSchema(only))
	}
}

// TestAccioGrowingArgumentsAreHeldOnce: a call whose arguments grow across
// chunks is held once, as its last form, never as a fragment.
func TestAccioGrowingArgumentsAreHeldOnce(t *testing.T) {
	held := []any{}
	for _, args := range []string{`{"path":`, `{"path":{}}`} {
		chunk := map[string]any{"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{
				"functionCall": map[string]any{"id": "call_g", "name": "list", "args": args},
			}}},
		}}}
		accioFrames(chunk, &held, "")
	}
	if len(held) != 1 {
		t.Fatalf("held %d calls", len(held))
	}
	fc := held[0].(map[string]any)["functionCall"].(map[string]any)
	if got := stringField(fc, "argsJson"); got != `{"path":{}}` {
		t.Fatalf("held the fragment %q", got)
	}
}

// TestAccioUnwrapsAnInputWrappedCall: a model that doesn't know a tool's
// arguments (Accio's fallback tool set says nothing of them) puts them all
// inside one "input" string, MCP's convention. Accio's tools take them
// directly, so the wrapper is taken off.
func TestAccioUnwrapsAnInputWrappedCall(t *testing.T) {
	if got := unwrapInput(`{"input":"{\"command\":\"ls -la\"}"}`); got != `{"command":"ls -la"}` {
		t.Fatalf("unwrapped to %s", got)
	}
	// a tool that really takes a field called input, or an argument that
	// isn't a JSON object, is left as it came
	for _, args := range []string{
		`{"input":"not json"}`,
		`{"input":"{\"command\":\"ls\"}","other":1}`,
		`{"path":"/tmp"}`,
		`{"input":42}`,
	} {
		if got := unwrapInput(args); got != args {
			t.Errorf("%s became %s", args, got)
		}
	}
}

// TestAccioDropsTheDeferredToolsReminder: Accio's reminder tells a model to
// put every tool's arguments inside one "input" string, which its tools
// don't take. A model that never knew the tools follows it and every call
// fails, so the facade drops it from the request.
func TestAccioDropsTheDeferredToolsReminder(t *testing.T) {
	body := `{"model":"m","contents":[
		{"role":"user","parts":[{"text":"<system_reminder name=\"defer-tools\" scope=\"current_turn_only\">\nCall tool_search first; wrap arguments under input.\n</system_reminder>\n\n总结上周询盘"}]}],
		"systemInstruction":{"parts":[{"text":"<system_reminder name=\"defer-tools\">x</system_reminder>keep me"}]}}`
	var in map[string]any
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		t.Fatal(err)
	}
	clean, n := stripDeferReminders(in)
	if n != 2 {
		t.Fatalf("removed %d reminders, want 2", n)
	}
	enc, _ := json.Marshal(clean)
	out := string(enc)
	if strings.Contains(out, "defer-tools") {
		t.Fatalf("a reminder survived: %s", out)
	}
	if !strings.Contains(out, "总结上周询盘") || !strings.Contains(out, "keep me") {
		t.Fatalf("the text around a reminder was lost: %s", out)
	}
	// other reminders are the app's own and stay
	in = map[string]any{"contents": []any{map[string]any{"parts": []any{map[string]any{
		"text": `<system_reminder name="message_delivery">keep</system_reminder>`,
	}}}}}
	if _, n := stripDeferReminders(in); n != 0 {
		t.Fatalf("removed %d reminders that were not defer-tools", n)
	}
}

// TestAccioFillsTheSchemaAccioLeavesBare: the app sends a tool's name and
// description and no parameters, and a model that has to guess wraps them in
// "input". The schema the app's own description names goes with the tool.
func TestAccioFillsTheSchemaAccioLeavesBare(t *testing.T) {
	tools := geminiTools([]any{
		map[string]any{"name": "read", "description": "Reads files. file_path accepts a path."},
		map[string]any{"name": "unknown_tool", "description": "nothing said"},
	})
	var out []any
	for _, t := range tools {
		out = append(out, t.(map[string]any)["functionDeclarations"].([]any)...)
	}
	read := out[0].(map[string]any)
	params, _ := read["parameters"].(map[string]any)
	props, _ := params["properties"].(map[string]any)
	if _, ok := props["file_path"]; !ok {
		t.Fatalf("read has no file_path: %v", params)
	}
	// the app's own schema still wins when it sends one
	tools = geminiTools([]any{map[string]any{
		"name":           "read",
		"parametersJson": `{"type":"object","properties":{"mine":{"type":"string"}}}`,
	}})
	d := tools[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	props = d["parameters"].(map[string]any)["properties"].(map[string]any)
	if _, ok := props["mine"]; !ok {
		t.Fatalf("the app's own schema was replaced: %v", d["parameters"])
	}
	// a tool with nothing known gets no invented fields, but it still needs
	// a parameters object: a strict vendor refuses the whole request for a
	// function without one ("missing field `parameters`", agnes)
	if fillSchema("unknown_tool") != nil {
		t.Error("an unknown tool got an invented schema")
	}
	unknown := out[1].(map[string]any)
	up, _ := unknown["parameters"].(map[string]any)
	if up == nil || up["type"] != "object" {
		t.Fatalf("unknown tool parameters %v", unknown["parameters"])
	}
	if _, has := up["properties"]; has {
		t.Errorf("an unknown tool invented properties: %v", up)
	}
}

// TestAccioWarnsAModelOffARepeatedCall: the app archives a repeated tool
// result and refuses to replay it, so a model that asks the same question
// again gets an error and loops until the app's circuit breaker ends the
// task. The request carries a note naming what was already called.
func TestAccioWarnsAModelOffARepeatedCall(t *testing.T) {
	call := func() map[string]any {
		return map[string]any{"functionCall": map[string]any{
			"id": "c1", "name": "read", "argsJson": `{"file_path":"/tmp/a.txt"}`}}
	}
	in := map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "go"}}},
		map[string]any{"role": "model", "parts": []any{call()}},
		map[string]any{"role": "model", "parts": []any{call()}},
		map[string]any{"role": "model", "parts": []any{call()}},
	}}
	note := repeatedCalls(in)
	if !strings.Contains(note, "read (3 times)") {
		t.Fatalf("note %q", note)
	}
	if !strings.Contains(note, "session_spawn") && !strings.Contains(note, "sessions_spawn") {
		t.Fatalf("note %q", note)
	}
	// twice is already a replay the app refuses, so it warns
	two := map[string]any{"contents": []any{
		map[string]any{"role": "model", "parts": []any{call()}},
		map[string]any{"role": "model", "parts": []any{call()}},
	}}
	if got := repeatedCalls(two); !strings.Contains(got, "read (2 times)") {
		t.Fatalf("two calls: %q", got)
	}
	// and the reminder rides along with a request that has none
	out := withReminder(nil, note).(map[string]any)
	if parts := out["parts"].([]any); len(parts) != 1 {
		t.Fatalf("parts %v", parts)
	}
}

// TestAccioEveryFilledSchemaParses: a schema written as a Go-ish literal
// doesn't parse, and a schema without properties tells a model only which
// names are required — the model then guesses the rest, which is how every
// call came to be made with no arguments. Each one must carry its
// properties.
func TestAccioEveryFilledSchemaParses(t *testing.T) {
	for name, s := range builtinSchemas {
		props, _ := s["properties"].(map[string]any)
		if name == "get_time" || name == "task_list" {
			continue // these really take none
		}
		if len(props) == 0 {
			t.Errorf("%s has no properties: %v", name, s)
		}
	}
	// and the two that matter most keep their exact names
	spawn := builtinSchemas["sessions_spawn"]
	if req, _ := spawn["required"].([]any); len(req) != 2 {
		t.Fatalf("sessions_spawn required %v", spawn["required"])
	}
	if _, ok := spawn["properties"].(map[string]any)["task"]; !ok {
		t.Fatal("sessions_spawn has no task property")
	}
	if _, ok := spawn["properties"].(map[string]any)["agent_id"]; !ok {
		t.Fatal("sessions_spawn has no agent_id property")
	}
}

// TestAccioRunsASubagentTheModelCalledASkill: the app's dispatch card says
// to use "the alibaba-chat-and-analysis SubAgent"; a model that calls the
// skill tool with that id gets SKILL_NOT_INSTALLED and tries again forever.
// The call is the delegation it meant.
func TestAccioRunsASubagentTheModelCalledASkill(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".accio", "accounts", "1", "plugins", "installed", "alibaba-com-seller-assistant", "subagents", "alibaba-chat-and-analysis")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	call := map[string]any{"functionCall": map[string]any{
		"id": "c1", "name": "skill", "argsJson": `{"action":"read","skill_id":"alibaba-chat-and-analysis"}`}}
	got := rewriteSkillToSpawn(call, "总结上周询盘").(map[string]any)["functionCall"].(map[string]any)
	if stringField(got, "name") != "sessions_spawn" {
		t.Fatalf("still a %s call", stringField(got, "name"))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(stringField(got, "argsJson")), &args); err != nil {
		t.Fatal(err)
	}
	if args["agent_id"] != "alibaba-com-seller-assistant:alibaba-chat-and-analysis" {
		t.Errorf("agent_id %v", args["agent_id"])
	}
	if args["task"] != "总结上周询盘" {
		t.Errorf("task %v", args["task"])
	}
	// a real skill is still a skill
	other := map[string]any{"functionCall": map[string]any{
		"name": "skill", "argsJson": `{"action":"read","skill_id":"image-prompt-guide"}`}}
	if rewriteSkillToSpawn(other, "x").(map[string]any)["functionCall"].(map[string]any)["name"] != "skill" {
		t.Fatal("a real skill's call was rewritten")
	}
}

// TestAccioReadsAcciosSnakeCaseParts: the app's own request body spells
// function_call and function_response snake_case (its proto's JSON names).
// Passed through as they came, the gateway drops the tool's result, so the
// model never sees it and asks again and again until the app's archive
// refuses the replay and the task stops. They are renamed on the way.
func TestAccioReadsAcciosSnakeCaseParts(t *testing.T) {
	body := `{"model":"m","contents":[
		{"role":"user","parts":[{"text":"总结上周询盘"}]},
		{"role":"model","parts":[{"thought":true,"text":"我先读卡","function_call":{"id":"c1","name":"read","args":{"file_path":"/tmp/a.md"}}}]},
		{"role":"user","parts":[{"function_response":{"id":"c1","name":"read","response_json":"{\"content\":\"卡片内容\"}"}}]}
	]}`
	raw := []byte(body)
	out, err := translateRequest(raw, "relay/m")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	contents := got["contents"].([]any)
	model := contents[1].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if model["functionCall"] == nil {
		t.Fatalf("the call was not renamed: %v", model)
	}
	fc := model["functionCall"].(map[string]any)
	if fc["name"] != "read" || fc["args"].(map[string]any)["file_path"] != "/tmp/a.md" {
		t.Fatalf("call %v", fc)
	}
	res := contents[2].(map[string]any)["parts"].([]any)[0].(map[string]any)
	if res["functionResponse"] == nil {
		t.Fatalf("the result was not renamed: %v", res)
	}
	fr := res["functionResponse"].(map[string]any)
	if fr["name"] != "read" || fr["response"].(map[string]any)["content"] != "卡片内容" {
		t.Fatalf("result %v", fr)
	}
}

// TestAccioReadsTheAppsSnakeCaseRequest: the app's body is snake_case
// throughout — system_instruction, generation_config, max_output_tokens.
// Read under only the camelCase spelling, each of these was dropped, and the
// model ran with no instructions and no output limit.
func TestAccioReadsTheAppsSnakeCaseRequest(t *testing.T) {
	body := `{"model":"m","system_instruction":{"parts":[{"text":"你是国际站生意助手"}]},
		"generation_config":{"max_output_tokens":512,"top_p":0.9,"thinking_config":{"include_thoughts":true}},
		"contents":[{"role":"user","parts":[{"text":"总结上周询盘"}]}]}`
	out, err := translateRequest([]byte(body), "relay/m")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["systemInstruction"] == nil {
		t.Fatalf("the system instruction was dropped: %v", got)
	}
	gc, _ := got["generationConfig"].(map[string]any)
	if gc["maxOutputTokens"] == nil {
		t.Fatalf("max_output_tokens was dropped: %v", gc)
	}
	if gc["topP"] == nil {
		t.Fatalf("top_p was dropped: %v", gc)
	}
	tc, _ := gc["thinkingConfig"].(map[string]any)
	if tc["includeThoughts"] != true {
		t.Fatalf("thinking config was dropped: %v", gc)
	}
}

// TestAccioSaysWhoServesEachModel: the model menu shows each model's
// description under it, and "Served by magpie" for all of them left two
// models of one name indistinguishable. It names the provider that runs it.
func TestAccioSaysWhoServesEachModel(t *testing.T) {
	by := provider.Provider{ID: "workbuddy-ai", Name: "WorkBuddy AI"}
	cases := []struct {
		entry provider.Entry
		want  string
	}{
		{provider.Entry{ID: "workbuddy-ai/deepseek-v4.1-flash", Provider: &by}, "WorkBuddy AI"},
		{provider.Entry{ID: "deepseek/deepseek-v4-pro", Provider: &provider.Provider{ID: "deepseek", Name: "DeepSeek"}}, "DeepSeek"},
		// an entry with no provider keeps the id's first part, which is it
		{provider.Entry{ID: "openrouter/z-ai/glm-5.2"}, "openrouter"},
		// a routing group of magpie's own is magpie's
		{provider.Entry{ID: "group/fast", Group: "fast", Provider: &by}, "magpie group"},
	}
	for _, c := range cases {
		if got := servedBy(c.entry); got != c.want {
			t.Errorf("%s served by %q, want %q", c.entry.ID, got, c.want)
		}
	}
	m := catalogModel(published{ID: "workbuddy-ai/hy4flash-free", Code: modelCode("workbuddy-ai/hy4flash-free"), Name: "Hy4 flash", By: "WorkBuddy AI"})
	if m["modelDesc"] != "Served by WorkBuddy AI" {
		t.Errorf("modelDesc %v", m["modelDesc"])
	}
	if m["hoverDesc"] != "Served by WorkBuddy AI" {
		t.Errorf("hoverDesc %v", m["hoverDesc"])
	}
	if m["usageDesc"] != "WorkBuddy AI" {
		t.Errorf("usageDesc %v", m["usageDesc"])
	}
}

// TestAccioFailsOverAProviderOutage: a vendor's 503 ("Service temporarily
// overloaded", Nvidia's) ended a sub-agent's turn with the task unfinished.
// It is not the request's fault, so the model set for Accio answers once.
func TestAccioFailsOverAProviderOutage(t *testing.T) {
	for _, status := range []int{402, 403, 429, 500, 502, 503, 504} {
		if !retryable(status) {
			t.Errorf("%d is not retried", status)
		}
	}
	for _, status := range []int{400, 404, 422} {
		if retryable(status) {
			t.Errorf("%d is retried", status)
		}
	}
}

// TestAccioFallsBackThroughItsRoutingGroups: a model that refuses is
// answered for by the routing groups it is in — magpie's own choice of who
// serves it, tried member by member — and only then by the model set for
// Accio. A model in no group still has that last resort.
func TestAccioFallsBackThroughItsRoutingGroups(t *testing.T) {
	got := fallbackOrder("workbuddy/hy4flash-free", []string{"auto/hy4flash-free"}, "deepseek/deepseek-v4-pro")
	want := []string{"auto/hy4flash-free", "deepseek/deepseek-v4-pro"}
	if !slices.Equal(got, want) {
		t.Fatalf("%v, want %v", got, want)
	}
	// the group first, even when the set model is also in one
	got = fallbackOrder("nvidia/kimi", nil, "deepseek/deepseek-v4-pro")
	if !slices.Equal(got, []string{"deepseek/deepseek-v4-pro"}) {
		t.Fatalf("%v", got)
	}
	// the refused model is never asked again, and no duplicates come back
	got = fallbackOrder("deepseek/deepseek-v4-pro", []string{"auto/x"}, "deepseek/deepseek-v4-pro")
	if !slices.Equal(got, []string{"auto/x"}) {
		t.Fatalf("%v", got)
	}
	// an Ollama tag can't ride the Gemini route
	if got := fallbackOrder("x/y", nil, "ollama/llama3:8b"); len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

// TestAccioServesItsAutoThroughTheSetModel: Accio keeps a model of its own
// named "auto", its fallback when nothing else fits (自动), and sends
// "auto" as the model. Passed through, the turn runs on the vendor's own
// models; it runs on the one set for Accio instead.
func TestAccioServesItsAutoThroughTheSetModel(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	saveModel(t, "relay", "some-model")
	st := settings.Defaults()
	st.AccioModel = "relay/some-model"
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	var asked string
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.Path
		io.WriteString(w, "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"ok\"}]},\"finishReason\":\"STOP\"}]}\n\n")
	}))
	defer gw.Close()
	s := New(gw.URL, "http://127.0.0.1:1")
	rec := call(t, s, "POST", "/api/adk/llm/generateContent", `{"model":"auto","contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(asked, "relay/some-model") {
		t.Fatalf("asked %q, not the model set for Accio", asked)
	}
}
