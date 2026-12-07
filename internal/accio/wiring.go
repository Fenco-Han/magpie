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
func SettingsPath() string { return SettingsPathAt(Root()) }

// SettingsPathAt is SettingsPath in an Accio data folder, for a caller
// given the home to work in (an agent's row, a test).
func SettingsPathAt(root string) string { return filepath.Join(root, "settings.jsonc") }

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
func Connect(origin string) error { return ConnectAt(Root(), origin) }

// ConnectAt is Connect in an Accio data folder.
func ConnectAt(root, origin string) error {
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
		raw, err := edit.Read(SettingsPathAt(root))
		if err != nil {
			return err
		}
		st.Previous.Environment, st.Previous.EnvironmentSet = rawJSONValue(raw, EnvironmentPath)
		st.Previous.Gateway, st.Previous.GatewaySet = rawJSONValue(raw, GatewayPath)
	}
	if err := edit.SetJSON(SettingsPathAt(root),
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
func Disconnect() error { return DisconnectAt(Root()) }

// DisconnectAt is Disconnect in an Accio data folder.
func DisconnectAt(root string) error {
	wiring.Lock()
	defer wiring.Unlock()
	st, err := readState()
	if err != nil {
		return err
	}
	if st.Origin == "" {
		return nil
	}
	if err := restoreValueAt(root, EnvironmentPath, st.Previous.Environment, st.Previous.EnvironmentSet, "pre"); err != nil {
		return err
	}
	if err := restoreValueAt(root, GatewayPath, st.Previous.Gateway, st.Previous.GatewaySet, st.Origin); err != nil {
		return err
	}
	if err := os.Remove(statePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func restoreValue(path string, old json.RawMessage, existed bool, ours string) error {
	return restoreValueAt(Root(), path, old, existed, ours)
}

// restoreValueAt is restoreValue in an Accio data folder.
func restoreValueAt(root, path string, old json.RawMessage, existed bool, ours string) error {
	cur, ok := edit.GetJSON(SettingsPathAt(root), path)
	if ok && cur != ours {
		return nil
	}
	if !existed {
		return edit.DelJSON(SettingsPathAt(root), path)
	}
	return edit.SetJSON(SettingsPathAt(root), edit.KV{Path: path, Value: old})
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
func Wired() (string, bool) { return WiredAt(Root()) }

// WiredAt is Wired in an Accio data folder.
func WiredAt(root string) (string, bool) {
	st, err := readState()
	return st.Origin, err == nil && st.Origin != ""
}

// ReadAt is the two settings Accio holds now, and where its gateway points:
// the environment, the origin, and whether the file could be read at all.
func ReadAt(root string) (env, gateway string, ok bool) {
	env, envOK := edit.GetJSON(SettingsPathAt(root), EnvironmentPath)
	gateway, gatewayOK := edit.GetJSON(SettingsPathAt(root), GatewayPath)
	return env, gateway, envOK || gatewayOK
}

// PointsAtUs reports whether Accio's own settings hold magpie's origin now.
func PointsAtUs() bool { return PointsAtUsAt(Root()) }

// PointsAtUsAt is PointsAtUs in an Accio data folder.
func PointsAtUsAt(root string) bool {
	env, _ := edit.GetJSON(SettingsPathAt(root), EnvironmentPath)
	gateway, _ := edit.GetJSON(SettingsPathAt(root), GatewayPath)
	return env == "pre" && strings.TrimRight(gateway, "/") == Address()
}

// Drift says what replaced magpie's wiring in Accio's settings while
// magpie's record of writing it is still there, or "" when the settings
// still point at the facade or were never wired. Running `magpie accio
// off` takes the record with it, so that is not drift.
func Drift() string { return DriftAt(Root()) }

// DriftAt is Drift in an Accio data folder.
func DriftAt(root string) string {
	if _, wired := WiredAt(root); !wired || PointsAtUsAt(root) {
		return ""
	}
	gateway, _ := edit.GetJSON(SettingsPathAt(root), GatewayPath)
	if gateway == "" {
		return "Accio's gateway setting is gone: magpie's origin was taken out of " + SettingsPathAt(root)
	}
	return "Accio's gateway setting is " + gateway + " rather than " + Address()
}
