package accio

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/settings"
)

// wiringSandbox gives the test its own Accio and magpie files.
func wiringSandbox(t *testing.T) string {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	root := t.TempDir()
	old := Root
	Root = func() string { return root }
	t.Cleanup(func() { Root = old })
	if err := os.WriteFile(filepath.Join(root, "settings.jsonc"), []byte(`{
  // Accio's own comment must survive.
  "general": {"language": "zh"},
  "dev": {
    "environment": "prod",
    "preGatewayBaseUrl": "https://pre-phoenix-gw.alibaba-inc.com",
    "messageIdDebug": true
  }
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestAccioWiringPersistsAndRestoresOnlyItsTwoValues(t *testing.T) {
	root := wiringSandbox(t)
	if err := Connect("http://127.0.0.1:3426"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "settings.jsonc")
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "Accio's own comment must survive") || !strings.Contains(string(b), `"messageIdDebug": true`) {
		t.Fatalf("Accio's other settings changed:\n%s", b)
	}
	if got, _ := edit.GetJSON(path, EnvironmentPath); got != "pre" {
		t.Fatalf("environment %q", got)
	}
	if got, _ := edit.GetJSON(path, GatewayPath); got != "http://127.0.0.1:3426" {
		t.Fatalf("gateway %q", got)
	}
	// A port change must not replace what was there before the first write.
	if err := Connect("http://127.0.0.1:4567"); err != nil {
		t.Fatal(err)
	}
	if err := Disconnect(); err != nil {
		t.Fatal(err)
	}
	if got, _ := edit.GetJSON(path, EnvironmentPath); got != "prod" {
		t.Errorf("environment restored to %q", got)
	}
	if got, _ := edit.GetJSON(path, GatewayPath); got != "https://pre-phoenix-gw.alibaba-inc.com" {
		t.Errorf("gateway restored to %q", got)
	}
	b, _ = os.ReadFile(path)
	if !strings.Contains(string(b), "Accio's own comment must survive") {
		t.Error("the comment was lost on restore")
	}
}

func TestAccioWiringLeavesAbsentValuesAbsent(t *testing.T) {
	root := wiringSandbox(t)
	if err := os.WriteFile(filepath.Join(root, "settings.jsonc"), []byte("{\"general\":{\"language\":\"zh\"}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Connect("http://127.0.0.1:3426"); err != nil {
		t.Fatal(err)
	}
	if err := Disconnect(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "settings.jsonc"))
	if strings.Contains(string(b), "preGatewayBaseUrl") || strings.Contains(string(b), `"environment"`) {
		t.Errorf("magpie left settings it added: %s", b)
	}
}

func TestAccioWiringDoesNotOverwriteAUserChange(t *testing.T) {
	root := wiringSandbox(t)
	if err := Connect("http://127.0.0.1:3426"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "settings.jsonc")
	if err := edit.SetJSON(path, edit.KV{Path: GatewayPath, Value: "http://127.0.0.1:9999"}); err != nil {
		t.Fatal(err)
	}
	if err := Disconnect(); err != nil {
		t.Fatal(err)
	}
	if got, _ := edit.GetJSON(path, GatewayPath); got != "http://127.0.0.1:9999" {
		t.Errorf("the user's later gateway %q was overwritten", got)
	}
}

func TestAccioWiringRefusesAnUnreadableOrMalformedSettingsFile(t *testing.T) {
	root := wiringSandbox(t)
	path := filepath.Join(root, "settings.jsonc")
	before := []byte(`{"dev": not json`)
	if err := os.WriteFile(path, before, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Connect("http://127.0.0.1:3426"); err == nil {
		t.Fatal("a malformed Accio settings file was accepted")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatalf("the malformed file was replaced: %s", after)
	}
}

func TestAccioWiringRejectsAPathInThePersistentOrigin(t *testing.T) {
	wiringSandbox(t)
	if err := Connect("http://127.0.0.1:3426/accio"); err == nil {
		t.Fatal("Accio's preGatewayBaseUrl cannot carry a path")
	}
}

func TestAccioFacadeHasAnIndependentRootAndLoopbackPort(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	st := settings.Defaults()
	st.AccioPort = 4567
	if got := AddrOf(st); got != "127.0.0.1:4567" {
		t.Fatalf("address %q", got)
	}
	if got := AddrOf(settings.Defaults()); got != "127.0.0.1:3426" {
		t.Fatalf("default address %q", got)
	}
	// A facade Server is directly usable at a root path: no StripPrefix.
	s := New("http://127.0.0.1:1", "http://127.0.0.1:1")
	req := httptest.NewRequest("POST", "/api/llm/config/v2", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:5000"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("root catalog status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["data"]; !ok {
		t.Fatalf("catalog %s", rec.Body.String())
	}
}

func TestAccioListenChoosesAndSavesAFreePort(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	st := settings.Defaults()
	st.AccioPort = held.Addr().(*net.TCPAddr).Port
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	ln, err := Listen()
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := ln.Addr().(*net.TCPAddr).Port
	if got == st.AccioPort {
		t.Fatal("the occupied port was reused")
	}
	if settings.Load().AccioPort != got {
		t.Errorf("saved port %d, bound %d", settings.Load().AccioPort, got)
	}
}
