package gateway

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/accio"
	"github.com/yetone/magpie/internal/settings"
)

// The Accio gateway: Accio Work takes one origin for its model catalog,
// sub-agent routing and model calls. Its persistent preGatewayBaseUrl
// setting accepts no path, so the facade has a loopback port of its own
// instead of a path under magpie's gateway. Everything it doesn't answer is
// proxied to Accio's real gateway (MAGPIE_ACCIO_UPSTREAM names another).

var accioFacade struct {
	sync.Mutex
	srv     *http.Server
	ln      net.Listener
	gateway string
	// move asks serveAccio for a fresh listener after the saved port or
	// magpie's own address changed. Buffered and sent without blocking, so
	// a second change while it moves isn't lost: the loop binds what
	// settings say at the top of each turn.
	move chan struct{}
}

// serveAccio runs beside the gateway, with its listener following the
// facade port in settings. It keeps serving across a move; only ctx ends it.
func (s *Server) serveAccio(ctx context.Context) {
	accioFacade.Lock()
	if accioFacade.move == nil {
		accioFacade.move = make(chan struct{}, 1)
	}
	move := accioFacade.move
	accioFacade.Unlock()
	for {
		ln, err := accio.Listen()
		if err != nil {
			log.Printf("accio: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
				continue
			}
		}
		facade := accio.New(URL(), "")
		srv := &http.Server{Handler: facade, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 5 * time.Minute}
		accioFacade.Lock()
		accioFacade.srv, accioFacade.ln, accioFacade.gateway = srv, ln, URL()
		accioFacade.Unlock()
		log.Printf("accio: gateway on http://%s", ln.Addr())
		// Accio's persisted origin follows the port actually bound: a port
		// taken while magpie was away would otherwise leave Accio pointed
		// at nothing. Only a wired Accio is touched.
		if _, on := accio.Wired(); on {
			if err := accio.Connect("http://" + ln.Addr().String()); err != nil {
				log.Printf("accio: its settings weren't updated to %s: %v", ln.Addr(), err)
			}
		}
		errCh := make(chan error, 1)
		go func() { errCh <- srv.Serve(ln) }()
		moved := false
		select {
		case <-ctx.Done():
		case <-move:
			moved = true
		case err := <-errCh:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("accio: %v", err)
			}
			errCh = nil
		}
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(c)
		cancel()
		if errCh != nil {
			<-errCh
		}
		accioFacade.Lock()
		accioFacade.srv, accioFacade.ln, accioFacade.gateway = nil, nil, ""
		accioFacade.Unlock()
		if !moved {
			if ctx.Err() != nil {
				return
			}
			// a listener that failed on its own: try again shortly rather
			// than leave Accio without a gateway
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
}

// AccioRelisten asks serveAccio to bind the port and address settings now
// say, after a change made outside this process. A healthy listener already
// at that place is left alone.
func AccioRelisten() error {
	accioFacade.Lock()
	defer accioFacade.Unlock()
	if accioFacade.ln == nil || accioFacade.move == nil {
		return nil
	}
	if accioFacade.ln.Addr().String() == accio.AddrOf(settings.Load()) && accioFacade.gateway == URL() {
		return nil
	}
	select {
	case accioFacade.move <- struct{}{}:
	default: // a move is already pending
	}
	return nil
}

// accioListening is where the facade listens now, "" while it doesn't.
func accioListening() string {
	accioFacade.Lock()
	defer accioFacade.Unlock()
	if accioFacade.ln == nil {
		return ""
	}
	return accioFacade.ln.Addr().String()
}

func accioReset() {
	accioFacade.Lock()
	defer accioFacade.Unlock()
	if accioFacade.srv != nil {
		_ = accioFacade.srv.Close()
	}
	accioFacade.srv, accioFacade.ln, accioFacade.gateway = nil, nil, ""
}
