// Package accio makes magpie look like the model gateway Accio Work talks to.
//
// Accio takes one base URL for everything it asks its vendor's gateway:
// the model catalog (POST /api/llm/config/v2), the sub-agent routing policy
// (/api/llm/subAgent/routing) and inference
// (/api/adk/llm/generateContent?sg_k=…). The desktop app reads that base
// from GATEWAY_BASE_URL.
//
// A Server proxies every path it does not own to the real gateway, so
// sign-in, native models, uploads and Accio's other tools keep working.
// It answers the catalog with the real one plus a "magpie" provider, adds
// a routing rule that makes a sub-agent inherit a magpie parent, and serves
// inference for a magpie model by translating Accio's Gemini-shaped request
// to magpie's own Gemini endpoint and its SSE back to Accio's frames.
package accio

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/catalog"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// ModelPrefix starts every model code the facade publishes. Accio decides
// how to shape a request by the model's prefix; 1Nexus is its Gemini
// family, which is the shape its request already has.
const ModelPrefix = "1Nexus-magpie-"

// DefaultUpstream is Accio's production gateway.
const DefaultUpstream = "https://phoenix-gw.alibaba.com"

// Server is the facade. It is safe for concurrent use.
type Server struct {
	// GatewayURL is magpie's own base URL, where translation sends the
	// Gemini request.
	GatewayURL string
	// Upstream is the real Accio gateway the facade proxies to.
	Upstream *url.URL
	// Client makes the calls to Upstream and to GatewayURL.
	Client *http.Client
	// Proxy forwards everything the facade doesn't answer itself.
	Proxy *httputil.ReverseProxy

	// Now is time.Now, for tests.
	Now func() time.Time
}

// New builds the facade. gatewayURL is magpie's base URL; upstream is
// Accio's real gateway, "" for MAGPIE_ACCIO_UPSTREAM or the production one.
func New(gatewayURL, upstream string) *Server {
	if upstream == "" {
		upstream = os.Getenv("MAGPIE_ACCIO_UPSTREAM")
	}
	if upstream == "" {
		upstream = DefaultUpstream
	}
	u, err := url.Parse(upstream)
	if err != nil || u.Scheme == "" || u.Host == "" {
		u, _ = url.Parse(DefaultUpstream)
	}
	s := &Server{
		GatewayURL: strings.TrimRight(gatewayURL, "/"),
		Upstream:   u,
		Now:        time.Now,
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ForceAttemptHTTP2 = true
	s.Client = &http.Client{Transport: transport}
	s.Proxy = &httputil.ReverseProxy{
		Director:      s.direct,
		FlushInterval: -1, // a tool's output reaches Accio as it arrives
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			writeJSON(w, http.StatusBadGateway, map[string]any{
				"success": false,
				"code":    "502",
				"message": "magpie could not reach Accio's gateway: " + err.Error(),
			})
		},
	}
	return s
}

// ServeHTTP answers Accio's gateway paths.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The facade is for the app on this computer. It holds no magpie
	// secret, but its inference path serves magpie's models without a key,
	// and its proxy carries whatever the caller sends to the vendor.
	if !loopback(r.RemoteAddr) {
		http.Error(w, "the Accio gateway facade is for this computer only", http.StatusForbidden)
		return
	}
	switch r.URL.Path {
	case "/api/llm/config", "/api/llm/config/v2":
		if r.Method == http.MethodPost || r.Method == http.MethodGet {
			s.catalog(w, r)
			return
		}
	case "/api/llm/subAgent/routing":
		if r.Method == http.MethodGet || r.Method == http.MethodPost {
			s.routing(w, r)
			return
		}
	case "/api/adk/llm/generateContent":
		if r.Method == http.MethodPost {
			s.inference(w, r)
			return
		}
	case FlagPath:
		// the only flag magpie answers for itself: see flags.go
		if r.Method == http.MethodPost {
			s.flags(w, r)
			return
		}
	}
	s.Proxy.ServeHTTP(w, r)
}

// direct rewrites a proxied request to the real gateway.
func (s *Server) direct(r *http.Request) {
	r.URL.Scheme = s.Upstream.Scheme
	r.URL.Host = s.Upstream.Host
	r.URL.Path = joinPath(s.Upstream.Path, r.URL.Path)
	r.Host = s.Upstream.Host
}

// loopback says r comes from this computer. An empty address is an
// in-process call, as tests and httptest make.
func loopback(addr string) bool {
	if addr == "" {
		return true
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func joinPath(base, p string) string {
	if base == "" {
		return p
	}
	if p == "" {
		return base
	}
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(p, "/")
}

// body reads a request body, gunzipping it when Accio compressed it. The
// facade never forwards this body itself except for the calls it rewrites;
// a proxy passes the original stream through.
func body(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	var rd io.Reader = r.Body
	if compressed(r) {
		gz, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, err
		}
		defer gz.Close()
		rd = gz
	}
	return io.ReadAll(io.LimitReader(rd, 64<<20))
}

// compressed says the request's body is gzipped. Accio's model client
// compresses a large request, and a body read here is the plain one: a
// call sent on with it carries no Content-Encoding.
func compressed(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("Content-Encoding")), "gzip")
}

// plainBody takes the encoding off a request whose body was read here.
func plainBody(h http.Header) {
	h.Del("Content-Encoding")
	h.Del("Content-Length")
}

// result is one whole answer from the real gateway.
type result struct {
	status int
	header http.Header
	body   []byte
}

// fetch sends r's method and headers to the real gateway with body and
// reads the whole answer. The catalog and routing calls are small, and
// both have to be read before they can be changed. Conditional headers go:
// a 304 would leave nothing to add magpie's models to.
func (s *Server) fetch(r *http.Request, b []byte, timeout time.Duration) (*result, error) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, joinPath(s.Upstream.String(), r.URL.Path), bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	copyHeaders(req.Header, r.Header)
	if compressed(r) {
		plainBody(req.Header)
	}
	req.Header.Del("Accept-Encoding")
	req.Header.Del("If-None-Match")
	req.Header.Del("If-Modified-Since")
	req.Host = s.Upstream.Host
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	return &result{status: resp.StatusCode, header: resp.Header.Clone(), body: out}, nil
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		switch http.CanonicalHeaderKey(k) {
		case "Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
			"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// writeJSON writes v as JSON.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- the models the facade publishes ---------------------------------------

// published is one magpie model as Accio sees it.
type published struct {
	ID   string // magpie's own id, provider/model or group/<id>
	Code string // what Accio sends back
	Name string
	// By is the provider that serves it, as magpie names it there
	// ("WorkBuddy", "DeepSeek"), and "magpie" for a routing group of
	// magpie's own: the app shows it under each model, so two models of
	// one name can be told apart by who runs them.
	By string
	// Provider is "By"'s id, which is the id of the group its models are
	// listed under: "deepseek", "workbuddy-ai", or "magpie" for a group of
	// magpie's own routing.
	Provider string
}

// modelCode is the code Accio sees for a magpie model id. It is a hash so
// an id with a colon (an Ollama tag) or a slash (a group) can't change how
// Accio parses the endpoint, and it is stable across restarts.
func modelCode(id string) string {
	sum := sha256.Sum256([]byte(id))
	return ModelPrefix + hex.EncodeToString(sum[:8])
}

func modelID(code string) (string, bool) {
	if !strings.HasPrefix(code, ModelPrefix) {
		return "", false
	}
	shown, _ := provider.CatalogFor("accio")
	for _, e := range shown {
		if modelCode(e.ID) == code {
			return e.ID, true
		}
	}
	return "", false
}

// models lists what magpie offers Accio. A model code collision would be a
// hash collision; one in 2^64 is not worth a second lookup, and two models
// would have the same code only if their ids hashed alike.
// servedBy is the provider a model's entry says runs it, from that
// provider's own name; a routing group of magpie's is magpie's own.
func servedBy(e provider.Entry) string {
	if strings.HasPrefix(e.ID, "group/") {
		return "magpie group"
	}
	if e.Provider != nil {
		if e.Provider.Name != "" {
			return e.Provider.Name
		}
		if e.Provider.ID != "" {
			return e.Provider.ID
		}
	}
	// provider/model: the id's own first part says who serves it
	if id, _, ok := strings.Cut(e.ID, "/"); ok && id != "" {
		return id
	}
	return "magpie"
}

// servedByID is the id of the provider that serves a model, which groups
// its entries in the app's menu; a routing group of magpie's is magpie's.
func servedByID(e provider.Entry) string {
	if strings.HasPrefix(e.ID, "group/") {
		return "magpie"
	}
	if e.Provider != nil && e.Provider.ID != "" {
		return e.Provider.ID
	}
	if id, _, ok := strings.Cut(e.ID, "/"); ok && id != "" {
		return id
	}
	return "magpie"
}

// trimProvider drops a model name's leading provider name, so the prefix
// doesn't say it twice: DeepSeek's "DeepSeek-V4-Pro" is "V4-Pro".
func trimProvider(provider, name string) string {
	flat := func(s string) string {
		return strings.ToLower(strings.NewReplacer(" ", "", "-", "", "_", "").Replace(s))
	}
	p, n := flat(provider), flat(name)
	if p == "" || !strings.HasPrefix(n, p) || len(n) == len(p) {
		return name
	}
	// cut at the same place in the original, by runes the flat form kept
	kept, i := 0, 0
	for i = 0; i < len(name) && kept < len(p); i++ {
		if strings.ContainsRune(" -_", rune(name[i])) {
			continue
		}
		kept++
	}
	rest := strings.TrimLeft(name[i:], " -_")
	if rest == "" {
		return name
	}
	return rest
}

func models() []published {
	shown, _ := provider.CatalogFor("accio")
	out := make([]published, 0, len(shown))
	for _, e := range shown {
		if e.ID == "" {
			continue
		}
		name := e.Name
		if name == "" {
			name = e.ID
		}
		// the app's menu draws text alone — no icon field, no provider logo
		// map — so the provider that runs a model leads its name, which
		// reads as a group in a list the app flattens. A name that already
		// begins with the provider's keeps it once ("DeepSeek · V4-Pro").
		name = servedBy(e) + " · " + trimProvider(servedBy(e), name)
		out = append(out, published{ID: e.ID, Code: modelCode(e.ID), Name: name, By: servedBy(e), Provider: servedByID(e)})
	}
	return out
}

// ---- catalog ---------------------------------------------------------------

// catalog answers Accio's model list: the real one, with magpie's models.
func (s *Server) catalog(w http.ResponseWriter, r *http.Request) {
	b, err := body(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "code": "400", "message": "could not read the request: " + err.Error()})
		return
	}
	res, err := s.fetch(r, b, 20*time.Second)
	root := map[string]any{}
	if err == nil && res.status == http.StatusOK {
		if len(res.body) > 0 {
			_ = json.Unmarshal(res.body, &root)
		}
	}
	if root == nil {
		root = map[string]any{}
	}
	s.addModels(root)
	etag := catalogETag(root)
	w.Header().Set("ETag", etag)
	if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, root)
}

// addModels makes an Accio catalog magpie's: the vendor's own models are
// kept (Accio needs them to read its own answers, and for the parts of the
// app that aren't a model call) but hidden from the model menu, and every
// model magpie serves is offered instead. The catalog's version changes
// with them, so Accio asks again.
// vendorStandIn is the model magpie published to stand in for Accio's own
// default (the one matched by name), remembered so a call to it can be
// served by the model the user chose instead — Accio's plugin hooks keep
// asking for that stand-in long after a better model was chosen, and when
// its provider has no credit left every such call is a 429 first.
var vendorStandIn struct {
	sync.Mutex
	code string
}

func setVendorStandIn(code string) {
	vendorStandIn.Lock()
	vendorStandIn.code = code
	vendorStandIn.Unlock()
}

func vendorStandInCode() string {
	vendorStandIn.Lock()
	defer vendorStandIn.Unlock()
	return vendorStandIn.code
}

func (s *Server) addModels(root map[string]any) {
	now := s.Now()
	ours := models()
	providers, _ := root["data"].([]any)
	kept := providers[:0]
	vendorDefault := ""
	for _, p := range providers {
		pm, _ := p.(map[string]any)
		if pm == nil {
			kept = append(kept, p)
			continue
		}
		if strings.EqualFold(stringField(pm, "provider"), "magpie") {
			continue
		}
		// hidden, not dropped: Accio reads its own models' entries for
		// what they say of a reply, and a provider it knows of with no
		// models is turned away by its parser (Cm).
		ml, _ := pm["modelList"].([]any)
		for _, m := range ml {
			mm, _ := m.(map[string]any)
			if mm == nil {
				continue
			}
			// the vendor's default, remembered before it is hidden: magpie
			// offers the same model when it serves one, so a conversation
			// that names no model runs on what the user had, not on
			// whatever happens to be first
			if mm["isDefault"] == true && vendorDefault == "" {
				vendorDefault = stringField(mm, "modelDisplayName")
			}
			// "auto" is Accio's own pick among the vendor's models; an
			// "auto:" family is filtered by the app whatever it says
			// here, so it is left as it is
			if strings.HasPrefix(stringField(mm, "modelCode"), "auto:") {
				continue
			}
			mm["visible"] = false
			// the vendor's default is hidden too: ours takes its place
			// below, so a conversation with no model of its own lands on
			// one magpie serves rather than a hidden vendor model
			mm["isDefault"] = false
		}
		kept = append(kept, pm)
	}
	// Magpie's models go in one provider group each, named for the provider
	// that runs them, so the app's menu groups them by provider (DeepSeek,
	// WorkBuddy AI, agnes…). A single group of magpie's held them all
	// before, and a second copy beside the vendor's listed each twice.
	if len(ours) > 0 {
		groups := map[string][]any{}
		names := map[string]string{}
		var order []string
		for _, m := range ours {
			if _, seen := groups[m.Provider]; !seen {
				order = append(order, m.Provider)
				names[m.Provider] = m.By
			}
			groups[m.Provider] = append(groups[m.Provider], catalogModel(m))
		}
		// one default, magpie's own: Accio falls back to a default model
		// when a conversation names none, and the vendor's was hidden
		if di := s.defaultIndex(ours, vendorDefault); di >= 0 && di < len(ours) {
			def := ours[di]
			for _, m := range groups[def.Provider] {
				mm, _ := m.(map[string]any)
				if mm != nil && stringField(mm, "modelCode") == def.Code {
					mm["isDefault"] = true
				}
			}
			// and the vendor default's own stand-in id — not the chosen
			// default — so a call still aimed at the old one is answered
			// by the model the user set (inference.go)
			if bi := byDisplayName(ours, vendorDefault); bi >= 0 {
				setVendorStandIn(ours[bi].Code)
			}
		}
		for _, id := range order {
			kept = append(kept, map[string]any{
				"provider":            id,
				"providerDisplayName": names[id],
				"modelList":           groups[id],
			})
		}
	}
	root["data"] = kept
	root["success"] = true
	root["code"] = "200"
	root["message"] = "0"

	ext, _ := root["ext"].(map[string]any)
	if ext == nil {
		ext = map[string]any{}
		root["ext"] = ext
	}
	version := catalogVersion(ext, ours)
	ext["version"] = version
	ext["serverTime"] = now.UnixMilli()
	ext["nextChangeAt"] = now.Add(5 * time.Minute).UnixMilli()
	ext["ttlSeconds"] = 300
	ext["labelList"] = addLabels(ext["labelList"], ours)
}

// defaultIndex is the model Accio starts a conversation on when it names
// none: the one the user chose for Accio, else the vendor's own default
// when magpie serves that model, else the first that answers a turn, else
// the first there is. A model made for embeddings, speech and the like
// can't answer a turn, so it is never a guess.
func (s *Server) defaultIndex(ours []published, vendorDefault string) int {
	if want := settings.Load().AccioModel; want != "" {
		for i, m := range ours {
			if m.ID == want {
				return i
			}
		}
	}
	if vendorDefault != "" {
		if i := byDisplayName(ours, vendorDefault); i >= 0 {
			return i
		}
	}
	for i, m := range ours {
		if catalog.ServesOf(m.ID) == "" {
			return i
		}
	}
	return 0
}

// byDisplayName is the model whose name is the same word as name, ignoring
// case, spaces and punctuation ("DeepSeek V4.1 Flash" is
// "Deepseek-V4.1-Flash"), -1 when there is none. Two matches are no match:
// guessing between them is worse than the fallback.
func byDisplayName(ours []published, name string) int {
	want := nameKey(name)
	if want == "" {
		return -1
	}
	found := -1
	for i, m := range ours {
		if nameKey(m.Name) != want {
			continue
		}
		if found >= 0 {
			return -1
		}
		found = i
	}
	return found
}

// nameKey is a display name reduced to the letters and digits it is made
// of, lower-cased.
func nameKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 0x7f {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func catalogModel(m published) map[string]any {
	e := entryFor(m.ID)
	efforts := e.Efforts
	if len(efforts) == 0 {
		efforts = nil
	}
	var defaultEffort any
	if e.DefaultEffort != "" {
		defaultEffort = e.DefaultEffort
	}
	out := map[string]any{
		"modelDisplayName":       m.Name,
		"modelCode":              m.Code,
		"modelName":              m.Code,
		"multimodal":             e.Images,
		"visible":                true,
		"reasoningEfforts":       efforts,
		"defaultReasoningEffort": defaultEffort,
		"isDefault":              false,
		"modelDesc":              "Served by " + m.By,
		"hoverDesc":              "Served by " + m.By,
		"usageLevel":             0,
		"usageDesc":              m.By,
		"freeUse":                true,
		// the app derives a multiplier from usageLevel when none is given
		// (level 0 reads as x0.5, a discount magpie never gave): magpie's
		// models are billed by their own providers, so the multiple is the
		// neutral one, and the provider is what usageDesc says
		"usageMultiple":     1,
		"effectiveMultiple": 1,
		"discountList":      nil,
		"locked":            nil,
	}
	// a window magpie doesn't know is left out, as the vendor's own list
	// leaves a model's out: Accio then uses its own fallback, where a 0
	// would be read as a window of none
	if e.Context > 0 {
		out["contextWindow"] = e.Context
	}
	return out
}

func entryFor(id string) provider.Entry {
	shown, _ := provider.CatalogFor("accio")
	for _, e := range shown {
		if e.ID == id {
			return e
		}
	}
	return provider.Entry{ID: id}
}

func catalogVersion(ext map[string]any, ours []published) string {
	sum := sha256.New()
	for _, m := range ours {
		io.WriteString(sum, m.Code)
		io.WriteString(sum, "\x00")
	}
	base := stringField(ext, "version")
	tag := hex.EncodeToString(sum.Sum(nil)[:6])
	if base == "" {
		return "magpie-" + tag
	}
	if strings.Contains(base, "-magpie-") {
		base = base[:strings.Index(base, "-magpie-")]
	}
	return base + "-magpie-" + tag
}

func addLabels(v any, ours []published) []any {
	list, _ := v.([]any)
	seen := map[string]bool{}
	for _, item := range list {
		if m, _ := item.(map[string]any); m != nil {
			seen[stringField(m, "targetModelCode")] = true
		}
	}
	for _, m := range ours {
		if seen[m.Code] {
			continue
		}
		list = append(list, map[string]any{
			"labelKey":        "llm.model.name." + m.Code,
			"displayName":     m.Name,
			"targetModelCode": m.Code,
			"usageMultiple":   nil,
		})
	}
	return list
}

func catalogETag(root map[string]any) string {
	ext, _ := root["ext"].(map[string]any)
	v := stringField(ext, "version")
	if v == "" {
		v = fmt.Sprint(root["version"])
	}
	return `W/"` + v + `"`
}

func etagMatches(header, etag string) bool {
	for _, v := range strings.Split(header, ",") {
		if strings.TrimSpace(v) == etag {
			return true
		}
	}
	return false
}

// ---- sub-agent routing -----------------------------------------------------

// routing answers Accio's sub-agent policy: the real one, with a rule that
// makes every sub-agent inherit a magpie parent. Accio's fixed rules for
// CAD modellers and the like stay; they only match a native parent.
func (s *Server) routing(w http.ResponseWriter, r *http.Request) {
	b, err := body(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "code": "400", "message": "could not read the request: " + err.Error()})
		return
	}
	res, err := s.fetch(r, b, 15*time.Second)
	root := map[string]any{}
	if err == nil && res.status == http.StatusOK && len(res.body) > 0 {
		_ = json.Unmarshal(res.body, &root)
	}
	policy, _ := root["policy"].(map[string]any)
	if policy == nil {
		if _, ok := root["ruleList"]; ok {
			policy = root
		} else {
			policy = map[string]any{"ruleList": []any{}, "defaultAction": map[string]any{"type": "inherit_parent"}}
		}
	}
	ours := models()
	if len(ours) > 0 {
		ruleList, _ := policy["ruleList"].([]any)
		codes := make([]any, 0, len(ours))
		for _, m := range ours {
			codes = append(codes, m.Code)
		}
		rule := map[string]any{
			"id":       "magpie-custom-inherit",
			"priority": 900000,
			"match": map[string]any{
				"parentModelCodeList":   codes,
				"subAgentIdList":        nil,
				"excludeSubAgentIdList": nil,
			},
			"action": map[string]any{"type": "inherit_parent"},
		}
		policy["ruleList"] = append([]any{rule}, ruleList...)
	}
	if _, ok := policy["defaultAction"]; !ok {
		policy["defaultAction"] = map[string]any{"type": "inherit_parent"}
	}
	policy["version"] = routingVersion(stringField(policy, "version"), ours)
	if _, ok := root["policy"]; !ok {
		root = map[string]any{"policy": policy}
	} else {
		root["policy"] = policy
	}
	writeJSON(w, http.StatusOK, root)
}

func routingVersion(base string, ours []published) string {
	sum := sha256.New()
	sum.Write([]byte("subagent-routing-v1"))
	for _, m := range ours {
		io.WriteString(sum, m.Code)
		io.WriteString(sum, "\x00")
	}
	if base == "" {
		base = "magpie-1"
	}
	if i := strings.Index(base, "-magpie-"); i >= 0 {
		base = base[:i]
	}
	return base + "-magpie-" + hex.EncodeToString(sum.Sum(nil)[:6])
}

// ---- helpers ---------------------------------------------------------------

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}
