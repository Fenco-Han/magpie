package accio

import (
	"fmt"
	"net"
	"strconv"

	"github.com/yetone/magpie/internal/settings"
)

// DefaultPort is the facade's loopback port. It is separate from magpie's
// gateway because Accio's persistent preGatewayBaseUrl setting accepts an
// origin alone, with no path, and the facade answers the vendor's API paths
// at its root.
const DefaultPort = 3426

// Address is the origin Accio should be given.
func Address() string {
	return "http://" + AddrOf(settings.Load())
}

// AddrOf is the listener address settings request.
func AddrOf(st settings.Settings) string {
	p := st.AccioPort
	if p == 0 || settings.CheckPort(p) != nil {
		p = DefaultPort
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(p))
}

// Listen binds the facade. If its configured port has been taken by another
// program it chooses a free one and saves it, so the address written into
// Accio is always one this process actually holds.
func Listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", AddrOf(settings.Load()))
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("Accio gateway can't find a loopback port: %w", err)
		}
	}
	p := ln.Addr().(*net.TCPAddr).Port
	st := settings.Load()
	if st.AccioPort != p {
		st.AccioPort = p
		if err := settings.Save(st); err != nil {
			ln.Close()
			return nil, fmt.Errorf("Accio gateway port couldn't be saved: %w", err)
		}
	}
	return ln, nil
}
