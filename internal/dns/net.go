package dns

import (
	"context"
	"net"
	"strings"
	"sync"
	"time"
)

// Net looks records up at the domain's own name servers first. The system's resolver may remember for half an hour that
// a record wasn't there, which is no good to someone who's just added it. It's still asked when that finds nothing, for
// networks that block other DNS servers, and for records that are aliases.
type Net struct {
	system net.Resolver
	mu     sync.Mutex
	zones  map[string]zone
	// port is 53, except in tests.
	port string
}

type zone struct {
	name    string
	servers []string
	found   time.Time
}

func (n *Net) LookupTXT(ctx context.Context, name string) ([]string, error) {
	if r := n.direct(ctx, name); r != nil {
		quick, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if found, err := r.LookupTXT(quick, dot(name)); err == nil && len(found) > 0 {
			return found, nil
		}
	}
	return n.system.LookupTXT(ctx, name)
}

func (n *Net) LookupMXHosts(ctx context.Context, name string) ([]string, error) {
	var mxs []*net.MX
	var err error
	if r := n.direct(ctx, name); r != nil {
		quick, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		mxs, _ = r.LookupMX(quick, dot(name))
	}
	if len(mxs) == 0 {
		mxs, err = n.system.LookupMX(ctx, name)
	}
	hosts := make([]string, len(mxs))
	for i, m := range mxs {
		hosts[i] = m.Host
	}
	return hosts, err
}

func (n *Net) LookupHost(ctx context.Context, name string) ([]string, error) {
	if r := n.direct(ctx, name); r != nil {
		quick, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		if found, err := r.LookupHost(quick, dot(name)); err == nil && len(found) > 0 {
			return found, nil
		}
	}
	return n.system.LookupHost(ctx, name)
}

// dot keeps the machine's search domains out of it.
func dot(name string) string { return strings.TrimSuffix(name, ".") + "." }

// direct is a resolver that asks the name servers in charge of a name, or nil when they can't be found.
func (n *Net) direct(ctx context.Context, name string) *net.Resolver {
	_, servers := n.Zone(ctx, name)
	if len(servers) == 0 {
		return nil
	}
	port := n.port
	if port == "" {
		port = "53"
	}
	next := 0
	var mu sync.Mutex
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		mu.Lock()
		server := servers[next%len(servers)]
		next++
		mu.Unlock()
		return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, net.JoinHostPort(strings.TrimSuffix(server, "."), port))
	}}
}

// Zone finds the domain whose name servers are in charge of a name: acme.com for agents.acme.com, usually.
func (n *Net) Zone(ctx context.Context, name string) (string, []string) {
	labels := strings.Split(strings.ToLower(strings.TrimSuffix(name, ".")), ".")
	for i := 0; i+1 < len(labels); i++ {
		candidate := strings.Join(labels[i:], ".")
		if strings.HasPrefix(candidate, "_") {
			continue
		}
		n.mu.Lock()
		z, ok := n.zones[candidate]
		n.mu.Unlock()
		if !ok || time.Since(z.found) > 5*time.Minute {
			quick, cancel := context.WithTimeout(ctx, 4*time.Second)
			ns, _ := n.system.LookupNS(quick, candidate+".")
			cancel()
			z = zone{name: candidate, found: time.Now()}
			for _, s := range ns {
				z.servers = append(z.servers, s.Host)
			}
			n.mu.Lock()
			if n.zones == nil || len(n.zones) > 1000 {
				n.zones = map[string]zone{}
			}
			n.zones[candidate] = z
			n.mu.Unlock()
		}
		if len(z.servers) > 0 {
			return z.name, z.servers
		}
	}
	return "", nil
}

// Provider is who runs a domain's DNS, going by its name servers, and where to change it.
func Provider(servers []string) (name, url string) {
	for _, p := range []struct{ in, name, url string }{
		{".ns.cloudflare.com", "Cloudflare", "https://dash.cloudflare.com"},
		{".awsdns-", "Amazon Route 53", "https://console.aws.amazon.com/route53/v2/hostedzones"},
		{".domaincontrol.com", "GoDaddy", "https://dcc.godaddy.com"},
		{".registrar-servers.com", "Namecheap", "https://ap.www.namecheap.com"},
		{".googledomains.com", "Google Cloud or Squarespace", ""},
		{".digitalocean.com", "DigitalOcean", "https://cloud.digitalocean.com/networking/domains"},
		{".vercel-dns.com", "Vercel", "https://vercel.com/dashboard/domains"},
		{".porkbun.com", "Porkbun", "https://porkbun.com/account/domainsSpeedy"},
		{".gandi.net", "Gandi", "https://admin.gandi.net"},
		{".azure-dns.", "Azure DNS", "https://portal.azure.com"},
		{".hetzner.", "Hetzner", ""},
		{".ovh.net", "OVH", ""},
	} {
		for _, s := range servers {
			if strings.Contains(strings.ToLower(s), p.in) {
				return p.name, p.url
			}
		}
	}
	return "", ""
}
