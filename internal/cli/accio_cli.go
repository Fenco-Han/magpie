package cli

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/yetone/magpie/internal/accio"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// accioUsage is what `magpie accio` takes.
const accioUsage = "usage: magpie accio [on|off|url|status|model [<id>|auto]]\n" +
	"\n" +
	"  on      write magpie's gateway origin into Accio's settings (the default)\n" +
	"  off     put back the two Accio settings magpie replaced\n" +
	"  url     the gateway origin Accio is given\n" +
	"  status  whether Accio is configured for magpie\n" +
	"  model   the model Accio starts a conversation on; <id> sets it, auto\n" +
	"          follows Accio's own default by name again\n" +
	"\n" +
	"  Open Accio normally afterwards. Its model menu lists magpie's models;\n" +
	"  a sub-agent inherits its parent's. Restart Accio after changing this.\n"

// accioCmd persists the facade's origin in Accio's own settings.jsonc.
// Accio accepts no path in preGatewayBaseUrl, so the facade listens on a
// loopback port of its own (internal/accio). No environment injection or
// special launch is needed once this has been written.
func accioCmd(args []string) error {
	cmd := "on"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "url":
		fmt.Println(accio.Address())
		return nil
	case "model":
		return accioModelCmd(args[1:])
	case "status":
		origin, on := accio.Wired()
		if !on {
			fmt.Println("Accio is on its own gateway")
			return nil
		}
		fmt.Println("Accio is configured for magpie:", origin)
		return nil
	case "off":
		if err := accio.Disconnect(); err != nil {
			return err
		}
		fmt.Println(green.Render("✓"), "Accio's previous gateway settings restored; restart Accio")
		return nil
	case "on":
	default:
		return errors.New(accioUsage)
	}
	origin := accio.Address()
	client := &http.Client{Timeout: 3 * time.Second}
	res, err := client.Get(origin + "/api/llm/subAgent/routing")
	if err != nil {
		return fmt.Errorf("magpie's Accio gateway isn't answering at %s: start magpie first (%w)", origin, err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("magpie's Accio gateway at %s answered %s", origin, res.Status)
	}
	if err := accio.Connect(origin); err != nil {
		return err
	}
	fmt.Println(green.Render("✓"), "Accio configured for magpie:", origin)
	fmt.Println(muted.Render("  restart Accio once; after that open it normally"))
	return nil
}

// accioModelCmd reads or sets the model Accio's catalog marks as its
// default: the one a conversation with no model of its own runs on. The
// default matters, because a weak or out-of-credit model breaks an agent's
// tool calls halfway through a task.
func accioModelCmd(args []string) error {
	if len(args) == 0 {
		st := settings.Load()
		if st.AccioModel != "" {
			fmt.Println("Accio's default model:", st.AccioModel)
			return nil
		}
		fmt.Println("Accio follows its own default model by name; use `magpie accio model <id>` to choose one")
		return nil
	}
	want := args[0]
	st, err := settings.LoadChecked()
	if err != nil {
		return err
	}
	switch want {
	case "auto", "off", "-":
		st.AccioModel = ""
		if err := settings.Save(st); err != nil {
			return err
		}
		fmt.Println(green.Render("✓"), "Accio follows its own default model again; restart Accio")
		return nil
	}
	shown, _ := provider.CatalogFor("accio")
	found := ""
	for _, e := range shown {
		if e.ID == want {
			found = e.ID
			break
		}
	}
	if found == "" {
		return fmt.Errorf("magpie serves no model %q: `magpie models` lists them", want)
	}
	st.AccioModel = found
	if err := settings.Save(st); err != nil {
		return err
	}
	fmt.Println(green.Render("✓"), "Accio's default model is", found, "· restart Accio")
	return nil
}
