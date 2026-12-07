package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yetone/magpie/internal/accio"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/settings"
)

// TestAccioFacadeHasItsOwnOrigin: the facade listens at a root on its own
// loopback port, because Accio's persistent gateway setting takes no path.
func TestAccioFacadeHasItsOwnOrigin(t *testing.T) {
	fresh(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"data":[{"provider":"accio","providerDisplayName":"Accio","modelList":[{"modelCode":"1Nexus-native","modelName":"1Nexus-native","visible":true}]}],"ext":{"version":"v1"}}`)
	}))
	defer up.Close()
	t.Setenv("MAGPIE_ACCIO_UPSTREAM", up.URL)
	if err := provider.Save(provider.Provider{ID: "relay", Name: "Relay", Key: "k", Chat: "http://127.0.0.1:1/v1", Models: []string{"some-model"}}); err != nil {
		t.Fatal(err)
	}
	st := settings.Defaults()
	st.AccioPort = 0
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { New().serveAccio(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(5 * time.Second)
	var addr string
	for {
		accioFacade.Lock()
		if accioFacade.ln != nil {
			addr = accioFacade.ln.Addr().String()
		}
		accioFacade.Unlock()
		if addr != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the Accio listener didn't start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	req, _ := http.NewRequest("POST", "http://"+addr+"/api/llm/config/v2", strings.NewReader(`{}`))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Data []struct {
			Provider  string `json:"provider"`
			ModelList []struct {
				ModelCode string `json:"modelCode"`
				Visible   *bool  `json:"visible"`
			} `json:"modelList"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Data) != 2 || out.Data[0].Provider != "accio" || out.Data[1].Provider != "magpie" {
		t.Fatalf("providers %+v", out.Data)
	}
	if out.Data[0].ModelList[0].Visible == nil || *out.Data[0].ModelList[0].Visible {
		t.Error("the vendor's own model wasn't hidden")
	}
	if !strings.HasPrefix(out.Data[1].ModelList[0].ModelCode, accio.ModelPrefix) {
		t.Errorf("model code %q", out.Data[1].ModelList[0].ModelCode)
	}
}

// TestAccioFacadeIsThisComputersAlone: another machine is turned away by
// the facade before anything is read.
func TestAccioFacadeIsThisComputersAlone(t *testing.T) {
	fresh(t)
	req := httptest.NewRequest("POST", "/api/llm/config/v2", strings.NewReader(`{}`))
	req.RemoteAddr = "192.168.1.9:5000"
	rec := httptest.NewRecorder()
	accio.New("http://127.0.0.1:1", "http://127.0.0.1:1").ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
}

// TestAccioFacadeMovesWithItsSavedPort: a port saved by another magpie (or
// by hand) moves the facade, and it keeps serving at the new place instead
// of stopping.
func TestAccioFacadeMovesWithItsSavedPort(t *testing.T) {
	fresh(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"success":true,"data":[],"ext":{"version":"v1"}}`)
	}))
	defer up.Close()
	t.Setenv("MAGPIE_ACCIO_UPSTREAM", up.URL)
	st := settings.Defaults()
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { New().serveAccio(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	first := waitAccio(t)
	// a free port of this test's own
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	want := l.Addr().(*net.TCPAddr).Port
	l.Close()
	st = settings.Load()
	st.AccioPort = want
	if err := settings.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := AccioRelisten(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := accioListening(); got != "" && got != first {
			if got != net.JoinHostPort("127.0.0.1", strconv.Itoa(want)) {
				t.Fatalf("moved to %q, want port %d", got, want)
			}
			res, err := http.Post("http://"+got+"/api/llm/config/v2", "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Fatalf("after the move: %v", err)
			}
			res.Body.Close()
			if res.StatusCode != 200 {
				t.Fatalf("after the move: %d", res.StatusCode)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the facade stayed at %q", first)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitAccio(t *testing.T) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := accioListening(); got != "" {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatal("the Accio listener didn't start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
