package dns

import (
	"context"
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// A record that's just been added is found by asking the domain's own name server, whatever the system remembers.
func TestAsksTheDomainsOwnServers(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if q.Unpack(buf[:n]) != nil {
				continue
			}
			a := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true, Authoritative: true}, Questions: q.Questions}
			h := dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Type: q.Questions[0].Type, Class: dnsmessage.ClassINET, TTL: 60}
			switch q.Questions[0].Type {
			case dnsmessage.TypeTXT:
				a.Answers = []dnsmessage.Resource{{Header: h, Body: &dnsmessage.TXTResource{TXT: []string{"one", "two"}}}}
			case dnsmessage.TypeMX:
				a.Answers = []dnsmessage.Resource{{Header: h, Body: &dnsmessage.MXResource{Pref: 10, MX: dnsmessage.MustNewName("mail.acme.test.")}}}
			}
			out, _ := a.Pack()
			pc.WriteTo(out, from)
		}
	}()
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	n := &Net{port: port, zones: map[string]zone{
		"agents.acme.test": {name: "agents.acme.test", found: time.Now()},
		"acme.test":        {name: "acme.test", servers: []string{"127.0.0.1"}, found: time.Now()},
	}}
	ctx := context.Background()
	if z, servers := n.Zone(ctx, "_mailsend.agents.acme.test"); z != "acme.test" || len(servers) != 1 {
		t.Errorf("zone %s %v", z, servers)
	}
	if got, err := n.LookupTXT(ctx, "_mailsend.agents.acme.test"); err != nil || len(got) != 1 || got[0] != "onetwo" {
		t.Errorf("TXT %v %v", got, err)
	}
	if got, err := n.LookupMXHosts(ctx, "agents.acme.test"); err != nil || len(got) != 1 || got[0] != "mail.acme.test." {
		t.Errorf("MX %v %v", got, err)
	}
	if name, _ := Provider([]string{"ada.ns.cloudflare.com."}); name != "Cloudflare" {
		t.Errorf("provider %q", name)
	}
}
