package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/connectionquality"
	"microserver/internal/services/xui"
)

func TestConnectionInventoryPublishedRoutes(t *testing.T) {
	o, _, _, _, account, _ := setup(t)
	loc := models.Location{Note: "published JSON", ProviderAccountID: account.ID, PanelJSON: true}
	if err := o.DB.Create(&loc).Error; err != nil {
		t.Fatal(err)
	}
	// The panel's subscription has production credentials and a second public
	// address for this inbound. A probe must receive the dedicated identity.
	sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[
		  {"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"vnext":[{"address":"2001:db8::1","port":443,"users":[{"id":"production-only","email":"production"}]}]},"streamSettings":{"network":"tcp"}}]},
		  {"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"vnext":[{"address":"cdn.example.test","port":443,"users":[{"id":"production-only"}]}]},"streamSettings":{"network":"ws","security":"tls","tlsSettings":{"serverName":"cdn.example.test"},"wsSettings":{"path":"/edge"},"sockopt":{"dialerProxy":"f"}}},{"tag":"f","protocol":"freedom","settings":{"fragment":{"packets":"tlshello","length":"100-200","interval":"10-20"}}}]},
		  {"outbounds":[{"tag":"proxy","protocol":"vless","settings":{"vnext":[{"address":"198.51.100.40","port":443,"users":[{"id":"production-only"}]}]},"streamSettings":{"network":"ws","security":"tls","tlsSettings":{"serverName":"cdn.example.test"},"wsSettings":{"path":"/edge"}}}]}
		]`)
	}))
	defer sub.Close()

	node := &models.Server{
		Name: "pilot", Status: models.ServerActive, ProviderAccountID: account.ID, LocationID: loc.ID, XUIPort: 2121,
		IPv4: "203.0.113.50", IPv6: "2001:db8::1", Hostname: "origin.example.test", CDNHostname: "cdn.example.test",
		PanelSubJSON: sub.URL,
	}
	if err := o.DB.Create(node).Error; err != nil {
		t.Fatal(err)
	}
	store := connectionquality.Store{DB: o.DB}
	for port, e := range map[int]string{443: "probe-tcp", 8443: "probe-hy"} {
		if err := store.SetCredential(node.ID, port, e); err != nil {
			t.Fatal(err)
		}
	}
	inventory := o.qualityInventory(context.Background(), node, []xui.Inbound{
		{Port: 443, Protocol: "vless", Tag: "inbound-443", Enable: true, Remark: ManagedPrefix + "Core",
			Settings:       `{"clients":[{"email":"other","id":"other-account"},{"email":"probe-tcp","id":"probe-account"}],"decryption":"none"}`,
			StreamSettings: `{"network":"tcp","security":"none"}`},
		{Port: 8443, Protocol: "hysteria", Tag: "inbound-8443", Enable: true, Remark: "Hysteria",
			Settings:       `{"version":2,"clients":[{"email":"probe-hy","auth":"probe-hy-auth"}]}`,
			StreamSettings: `{"network":"hysteria","security":"tls"}`},
	})
	tcp := inventory.byTag["inbound-443"]
	hy := inventory.byTag["inbound-8443"]
	if !tcp.proxied || hy.tcp {
		t.Fatalf("wrong coverage for CDN or Hysteria: %+v %+v", tcp, hy)
	}
	var routes []models.ConnectionRoute
	if err := o.DB.Where("server_id = ? AND current", node.ID).Find(&routes).Error; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range routes {
		if r.Issue != "" || r.Config == "" {
			t.Fatalf("route %s %s has issue %q", r.Protocol, r.Variant, r.Issue)
		}
		seen[r.Protocol+"/"+r.Variant] = true
		if strings.Contains(string(r.Config), "production-only") || strings.Contains(string(r.Config), "other-account") {
			t.Fatal("published account reached the test worker")
		}
		if r.Protocol == "vless" && !strings.Contains(string(r.Config), "probe-account") {
			t.Fatal("dedicated account was not substituted")
		}
		if strings.Contains(r.Variant, "+fragment") && !strings.Contains(string(r.Config), "tlshello") {
			t.Fatal("fragment dependency was not preserved")
		}
	}
	for _, want := range []string{"vless/direct", "vless/ipv6+panel_json", "vless/cdn+fragment+panel_json", "vless/clean+panel_json", "hysteria/direct"} {
		if !seen[want] {
			t.Errorf("missing route %s; got %v", want, seen)
		}
	}

	at := time.Now().UTC()
	o.Geo = qualityGeoFixture{}
	if err := o.recordQualityAccepted(node.ID, inventory, []seenIP{
		{IP: "198.51.100.20", Tag: "inbound-443", Email: "someone", Conns: 12, Last: at},
		{IP: "198.51.100.20", Tag: "inbound-443", Email: "probe-tcp", Conns: 99, Last: at},
		{IP: "198.51.100.20", Tag: "inbound-8443", Email: "someone", Conns: 5, Last: at},
	}); err != nil {
		t.Fatal(err)
	}
	report, err := store.Report(node, time.Hour, at, connectionquality.QualityPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Passive) != 2 {
		t.Fatalf("expected both inbound histories: %+v", report.Passive)
	}
	for _, sample := range report.Passive {
		switch sample.InboundKey {
		case tcp.key:
			if sample.ASN != 0 || sample.Accepted != 12 {
				t.Fatalf("CDN was attributed to an untrusted peer or included test traffic: %+v", sample)
			}
		case hy.key:
			if sample.ASN != 4242 || sample.Accepted != 5 {
				t.Fatalf("wrong ISP on direct path: %+v", sample)
			}
		}
	}
	raw, err := json.Marshal(report)
	if err != nil || strings.Contains(string(raw), "probe-account") || strings.Contains(string(raw), "198.51.100.20") {
		t.Fatal("report exposes a client IP or credential")
	}
}

type qualityGeoFixture struct{}

func (qualityGeoFixture) Lookup(string) (models.IPGeo, bool) {
	return models.IPGeo{ASN: 4242, ISP: "fixture"}, true
}
