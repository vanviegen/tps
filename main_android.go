package main

import (
	"context"
	"errors"
	"net"
	"os"
	"strings"
)

// Go's own DNS resolver reads /etc/resolv.conf, which Android lacks, and
// without cgo there is no asking the system instead: the app keeps the
// current network's DNS servers in the file TPS_DNS names (see android/).
func init() {
	file := os.Getenv("TPS_DNS")
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		data, _ := os.ReadFile(file)
		servers := strings.Fields(string(data))
		if len(servers) == 0 {
			return nil, errors.New("no network")
		}
		var d net.Dialer
		return d.DialContext(ctx, network, net.JoinHostPort(servers[0], "53"))
	}}
}
