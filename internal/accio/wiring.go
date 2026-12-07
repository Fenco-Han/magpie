package accio

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tidwall/gjson"
	"github.com/tidwall/jsonc"

	"github.com/yetone/magpie/internal/edit"
	"github.com/yetone/magpie/internal/settings"
)

// Accio's settings.jsonc dev block selects its environment. A pre-release
// environment reads preGatewayBaseUrl, whose normalizer accepts an origin
// alone: no path, query or fragment. That is why the facade listens on its
// own port rather than at /accio on magpie's gateway.
const (
	EnvironmentPath = "dev.environment"
	GatewayPath     = "dev.preGatewayBaseUrl"
)

// Root is Accio's data directory. Tests replace it.
var Root = func() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".accio")
}

// SettingsPath is Accio's own settings file.
func SettingsPath() string { return filepath.Join(Root(), "settings.jsonc") }

// Previous is the two dev values before magpie first wrote them, as raw
// JSON so their type and exact value survive. Present distinguishes a value
// that was absent from one that was null.
type Previous struct {
	Environment    json.RawMessage `json:"environment,omitempty"`
	EnvironmentSet bool            `json:"environmentSet"`
	Gateway        json.RawMessage `json:"gateway,omitempty"`
	GatewaySet     bool            `json:"gatewaySet"`
}

type wiringState struct {
	Previous Previous `json:"previous"`
	Origin   string   `json:"origin"`
}

var wiring struct {
	sync.Mutex
	loaded bool
	state  wiringState
}

func statePath() string { return filepath.Join(settings.Dir(), "accio-wiring.json") }

func readState() (wiringState, error) {
	b, err := os.ReadFile(statePath())
	if errors.Is(err, os.ErrNotExist) {
		return wiringState{}, nil
	}
	if err != nil {
		return wiringState{}, err
	}
	var st wiringState
	if err := json.Unmarshal(b, &st); err != nil {
		return wiringState{}, err
	}
	return st, nil
}

// Connect writes Accio's persistent gateway origin and remembers what it
// replaces. Reconnecting updates only the origin, never the saved previous
// values. A malformed or unreadable settings file is refused, not replaced.
func Connect(origin string) error {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if err := checkOrigin(origin); err != nil {
		return err
	}
	wiring.Lock()
	defer wiring.Unlock()
	st, err := readState()
	if err != nil {
		return fmt.Errorf("magpie's Accio wiring record can't be read: %w", err)
	}
	if st.Origin == "" {
		raw, err := edit.Read(SettingsPath())
		if err != nil {
			return err
		}
		st.Previous.Environment, st.Previous.EnvironmentSet = rawJSONValue(raw, EnvironmentPath)
		st.Previous.Gateway, st.Previous.GatewaySet = rawJSONValue(raw, GatewayPath)
	}
	if err := edit.SetJSON(SettingsPath(),
		edit.KV{Path: EnvironmentPath, Value: "pre"},
		edit.KV{Path: GatewayPath, Value: origin}); err != nil {
		return err
	}
	st.Origin = origin
	return saveState(st)
}

func rawJSONValue(raw []byte, path string) (json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	r := gjson.GetBytes(jsonc.ToJSON(raw), path)
	if !r.Exists() {
		return nil, false
	}
	return json.RawMessage(r.Raw), true
}

// Disconnect puts back exactly the two values magpie replaced, provided
// they still hold magpie's values. Anything the user changed since is left
// alone.
func Disconnect() error {
	wiring.Lock()
	defer wiring.Unlock()
	st, err := readState()
	if err != nil {
		return err
	}
	if st.Origin == "" {
		return nil
	}
	if err := restoreValue(EnvironmentPath, st.Previous.Environment, st.Previous.EnvironmentSet, "pre"); err != nil {
		return err
	}
	if err := restoreValue(GatewayPath, st.Previous.Gateway, st.Previous.GatewaySet, st.Origin); err != nil {
		return err
	}
	if err := os.Remove(statePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func restoreValue(path string, old json.RawMessage, existed bool, ours string) error {
	cur, ok := edit.GetJSON(SettingsPath(), path)
	if ok && cur != ours {
		return nil
	}
	if !existed {
		return edit.DelJSON(SettingsPath(), path)
	}
	return edit.SetJSON(SettingsPath(), edit.KV{Path: path, Value: old})
}

func saveState(st wiringState) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return edit.WriteAtomic(statePath(), append(b, '\n'))
}

func checkOrigin(origin string) error {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("Accio's gateway must be an HTTP origin with no path, query or credentials: %q", origin)
	}
	return nil
}

// Wired reports the origin magpie last saved into Accio. It deliberately
// doesn't guess from an unreadable settings file.
func Wired() (string, bool) {
	st, err := readState()
	return st.Origin, err == nil && st.Origin != ""
}
