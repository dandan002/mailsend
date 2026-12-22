package dns

import (
	"context"
	"net"
)

// Net resolves with the system's DNS.
type Net struct{ net.Resolver }

func (n *Net) LookupMXHosts(ctx context.Context, name string) ([]string, error) {
	mxs, err := n.LookupMX(ctx, name)
	hosts := make([]string, len(mxs))
	for i, m := range mxs {
		hosts[i] = m.Host
	}
	return hosts, err
}
