package agent

// Accio Work (Accio by Alibaba.com) takes its model catalog, sub-agent
// routing and model calls from one origin, which it keeps in its own
// settings.jsonc (dev.environment and dev.preGatewayBaseUrl). internal/accio
// writes that origin and keeps what it replaced, and this row is that
// wiring on the Agents page: one field, magpie or nothing, as T3 Code's
// provider field is. Accio has no model field of its own — the model is
// picked in Accio's menu, from the catalog the facade publishes.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/yetone/magpie/internal/accio"
)

// accioApp is the bundle Accio Work is installed as, on a Mac.
var accioBundle = []string{"Accio.app", "Accio Work.app"}

// noticeAccioRestart is shown after the row changes: the app reads its
// gateway, and its model list, as it starts.
var noticeAccioRestart = newNotice("Restart {agent} to pick magpie up: it reads its gateway as it starts")

func accioAgent(home string) *Agent {
	dir := filepath.Join(home, ".accio")
	return &Agent{
		ID: "accio", Name: "Accio", Icon: "accio-color", Aliases: []string{"accio-work"},
		// the facade's own calls say so, which is how Routing and Usage
		// draw them with Accio's mark
		UA:     []string{"magpie-accio"},
		Dir:    dir,
		Path:   filepath.Join(dir, "settings.jsonc"),
		detect: func() bool { return accioHere(home) },
		// Accio reads its gateway as it starts, so a change reaches it then
		Notice: func() string { return noticeAccioRestart.say("agent", "Accio") },
		// its model menu is the catalog the facade publishes, which is
		// magpie's models, so the row offers which of them to give it
		ListsModels: true,
		Unwire:      func() error { return accio.DisconnectAt(dir) },
		Fields: []Field{{
			Key: "provider", Label: "provider",
			// magpie's block being there is "connected", as T3's provider
			// instance is: a URL rewritten by something else is Drift's,
			// and setting it again puts magpie's back
			Get: func() string {
				if _, ok := accio.WiredAt(dir); ok {
					return magpieID
				}
				return ""
			},
			Set: func(v string) error {
				if v == "" {
					return accio.DisconnectAt(dir)
				}
				return accio.ConnectAt(dir, accio.Address())
			},
			Options: func(map[string]string) []Option {
				return []Option{{Value: magpieID, Label: "magpie", Icon: "magpie",
					Note: "Accio's model menu lists magpie's models alone; a sub-agent runs on its parent's"}}
			},
		}},
		// something rewrote the origin magpie wrote: the row says so rather
		// than reading as connected while Accio talks to another gateway. A
		// relay in front of the facade is still magpie, as one in front of
		// the gateway is for every other agent.
		Check: func() string {
			if accio.PointsAtUsAt(dir) {
				return ""
			}
			env, gatewayURL, _ := accio.ReadAt(dir)
			if env == "pre" && gatewayURL != "" && reachesMagpie(gatewayURL, accio.Address()) {
				return ""
			}
			return accio.DriftAt(dir)
		},
	}
}

// accioHere says whether Accio Work is installed: its bundle on a Mac,
// else the data folder it leaves behind.
func accioHere(home string) bool {
	if runtime.GOOS == "darwin" {
		for _, root := range []string{"/Applications", filepath.Join(home, "Applications")} {
			for _, name := range accioBundle {
				if _, err := os.Stat(filepath.Join(root, name)); err == nil {
					return true
				}
			}
		}
	}
	_, err := os.Stat(filepath.Join(home, ".accio"))
	return err == nil
}

// accioRestartName is what a restart notice names, its bundle without .app.
func accioRestartName(home string) string {
	for _, name := range accioBundle {
		if _, err := os.Stat(filepath.Join("/Applications", name)); err == nil {
			return strings.TrimSuffix(name, ".app")
		}
	}
	return "Accio"
}
