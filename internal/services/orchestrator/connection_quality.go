package orchestrator

import (
	"context"
	"encoding/json"
	"log"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"microserver/internal/models"
	"microserver/internal/services/cleanip"
	"microserver/internal/services/connectionquality"
	"microserver/internal/services/linkgen"
	"microserver/internal/services/secret"
	"microserver/internal/services/settings"
	"microserver/internal/services/xui"
)

type qualityInbound struct {
	key, email string
	proxied    bool
	tcp        bool
}

type qualityInventory struct {
	byTag  map[string]qualityInbound
	byPort map[int]qualityInbound
}

type qualityRouteBuilder struct {
	route models.ConnectionRoute
	email string
	login map[string]any // a single outbound containing only the designated client's credentials
}

func (o *Orchestrator) qualityInventory(ctx context.Context, s *models.Server, inbounds []xui.Inbound) qualityInventory {
	inventory := qualityInventory{map[string]qualityInbound{}, map[int]qualityInbound{}}
	if !connectionquality.Serving(s) {
		return inventory
	}
	store := connectionquality.Store{DB: o.DB}
	creds, err := store.Credentials(s.ID)
	if err != nil {
		log.Printf("quality catalog server %d: credentials unavailable: %v", s.ID, err)
		return inventory
	}
	snap, err := LoadSnapshot(o.DB)
	if err != nil {
		log.Printf("quality catalog server %d: template unavailable: %v", s.ID, err)
		return inventory
	}
	ns := o.forUpload(snap, s)
	templates := make(map[int]models.InboundTemplate, len(ns.Inbounds))
	for _, t := range ns.Inbounds {
		templates[t.Port] = t
	}
	var normalClean []models.CleanIP
	if s.CDNAddonID == 0 && s.DNSProxied {
		normalClean, _ = cleanip.Pick(o.DB, o.Settings.Int(settings.CleanIPPerLink))
	}

	isPanelJSON := o.locationPanelJSON(s)
	var panelEntries []string
	keepCatalog := false
	if isPanelJSON && s.PanelSubJSON != "" {
		jctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		published, err := getPanelJSON(jctx, s.PanelSubJSON)
		cancel()
		if err != nil {
			// A temporary subscription error must not retire all current variants.
			keepCatalog = true
		} else {
			panelEntries = filterPanelJSON(ns, published)
		}
	}

	byPanelPort := make(map[int][]string)
	for _, entry := range panelEntries {
		byPanelPort[configPort(entry)] = append(byPanelPort[configPort(entry)], entry)
	}
	epoch := connectionquality.Epoch(s)
	var routes []models.ConnectionRoute
	for _, in := range inbounds {
		if !in.Enable || in.Port < 1 || in.Port > 65535 || in.NodeID != nil && *in.NodeID > 0 {
			continue
		}
		t, managed := templates[in.Port]
		managed = managed && t.Enabled && t.Protocol == in.Protocol && strings.HasPrefix(in.Remark, ManagedPrefix)
		host, sni := LinkHost(s), ""
		proxied := s.DNSProxied && !managed
		if managed {
			host, sni = ns.target(t, host)
			proxied = t.AddonID != 0 && t.Route == models.RouteCDN || t.AddonID == 0 && t.CDN && s.DNSProxied
		}
		stream := string(in.StreamSettings)
		if strings.TrimSpace(stream) == "" && managed {
			stream = t.StreamSettings
		}
		transport := qualityTransport(in.Protocol, stream)
		tag := in.Tag
		if tag == "" {
			tag = "inbound-" + strconv.Itoa(in.Port)
		}
		ib := qualityInbound{
			key:   connectionquality.Digest(epoch, tag, strconv.Itoa(in.Port), in.Protocol, canonical(stream)),
			email: creds[in.Port], proxied: proxied, tcp: transport != "hysteria2" && transport != "quic",
		}
		builder := qualityRouteBuilder{route: models.ConnectionRoute{
			Epoch: epoch, InboundKey: ib.key, Name: firstNonEmpty(strings.TrimPrefix(in.Remark, ManagedPrefix), tag),
			Protocol: in.Protocol, Transport: transport, Port: in.Port, Credential: ib.email != "",
		}, email: ib.email}
		var selected string
		if ib.email != "" && ib.email != s.PanelClient {
			selected = qualityClientSettings(in, ib.email, time.Now())
		}
		if selected != "" {
			builder.login = qualityLinkOutbound(in.Protocol, selected, stream, host, sni, in.Port, false)
		}
		// For a PanelJSON location, the native service still appears in the
		// panel's subscription. The JSON publication may have additional hosts.
		routes = append(routes, builder.link(in, stream, selected, host, sni, qualityVariant(host, proxied && managed, false), false))
		if managed && t.Upload && t.Fragment && in.Protocol != "hysteria" && linkgen.Security(stream) == "tls" {
			routes = append(routes, builder.link(in, stream, selected, host, sni, qualityVariant(host, proxied, false)+"+fragment", true))
		}
		var clean []models.CleanIP
		if managed && proxied {
			if t.AddonID != 0 && t.CleanIPs {
				clean = ns.Clean
			} else if t.AddonID == 0 && t.CDN && t.Upload {
				clean = normalClean
			}
		}
		for _, edge := range clean {
			routes = append(routes, builder.link(in, stream, selected, edge.Address, sni, "clean", false))
			if t.Fragment && t.UploadJSON && in.Protocol != "hysteria" && linkgen.Security(stream) == "tls" {
				routes = append(routes, builder.link(in, stream, selected, edge.Address, sni, "clean+fragment", true))
			}
		}
		for _, entry := range byPanelPort[in.Port] {
			r, throughProxy, ok := builder.panelJSON(entry, s, host, proxied)
			if ok {
				routes = append(routes, r)
				ib.proxied = ib.proxied || throughProxy
			}
		}
		if keepCatalog && (s.DNSProxied || s.CDNHostname != "") {
			// We don't currently know all the entry points for this Inbound.
			ib.proxied = true
		}
		inventory.byTag[tag], inventory.byPort[in.Port] = ib, ib
	}
	if err := store.SyncCatalog(s, creds, uniqueQualityRoutes(routes), keepCatalog); err != nil {
		log.Printf("quality catalog server %d: %v", s.ID, err)
	}
	return inventory
}

func uniqueQualityRoutes(routes []models.ConnectionRoute) []models.ConnectionRoute {
	seen := make(map[string]bool, len(routes))
	out := routes[:0]
	for _, r := range routes {
		if !seen[r.Key] {
			out = append(out, r)
			seen[r.Key] = true
		}
	}
	return out
}

func qualityTransport(protocol, stream string) string {
	if protocol == "hysteria" {
		return "hysteria2"
	}
	var cfg struct{ Network string }
	_ = json.Unmarshal([]byte(stream), &cfg)
	return firstNonEmpty(cfg.Network, "tcp")
}

func qualityVariant(host string, proxied, clean bool) string {
	if clean {
		return "clean"
	}
	ip, err := netip.ParseAddr(host)
	switch {
	case proxied && err == nil && ip.Is6():
		return "cdn+ipv6"
	case proxied:
		return "cdn"
	case err == nil && ip.Is6():
		return "ipv6"
	default:
		return "direct"
	}
}

func qualityClientSettings(in xui.Inbound, email string, now time.Time) string {
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(in.Settings), &settings) != nil {
		return ""
	}
	var clients []json.RawMessage
	if json.Unmarshal(settings["clients"], &clients) != nil {
		return ""
	}
	for _, raw := range clients {
		var c struct {
			Email, ID, Password, Auth string
			Enable                    *bool
			ExpiryTime                int64
		}
		if json.Unmarshal(raw, &c) != nil || c.Email != email ||
			c.Enable != nil && !*c.Enable || c.ExpiryTime > 0 && c.ExpiryTime <= now.UnixMilli() {
			continue
		}
		var credential string
		switch in.Protocol {
		case "vless", "vmess":
			credential = c.ID
		case "shadowsocks", "trojan":
			credential = c.Password
		case "hysteria":
			credential = firstNonEmpty(c.Auth, c.Password)
		}
		if credential == "" {
			return ""
		}
		settings["clients"], _ = json.Marshal([]json.RawMessage{raw})
		data, _ := json.Marshal(settings)
		return string(data)
	}
	return ""
}

func qualityLinkOutbound(protocol, settings, stream, host, sni string, port int, frag bool) map[string]any {
	if host == "" || settings == "" {
		return nil
	}
	links, err := linkgen.LinksVia(protocol, settings, stream, host, sni, port, "quality")
	if err != nil || len(links) != 1 {
		return nil
	}
	out, _, _, err := linkgen.OutboundFromLink(links[0].URL, "proxy", linkgen.JSONOptions{Fragment: frag})
	if err != nil {
		return nil
	}
	return out
}

func (b qualityRouteBuilder) link(in xui.Inbound, stream, settings, host, sni, variant string, frag bool) models.ConnectionRoute {
	out := qualityLinkOutbound(in.Protocol, settings, stream, host, sni, in.Port, frag)
	var outbounds []map[string]any
	if out != nil {
		outbounds = []map[string]any{out}
		if frag {
			outbounds = append(outbounds, linkgen.FragmentOutbound())
		}
	}
	return b.build(host, variant, sni, outbounds)
}

func (b qualityRouteBuilder) build(host, variant, detail string, outbounds []map[string]any) models.ConnectionRoute {
	r := b.route
	r.Destination, r.Variant = host, variant
	r.Key = connectionquality.Digest(r.InboundKey, variant, host, detail)
	switch {
	case b.email == "":
		r.Issue = "no_credential"
	case b.login == nil:
		r.Issue = "credential_unavailable"
	case len(outbounds) == 0:
		r.Issue = "unsupported_config"
	default:
		cfg, _ := json.Marshal(outbounds)
		r.Config = secret.String(cfg)
	}
	r.Version = connectionquality.Digest(r.Epoch, r.Key, string(r.Config), r.Issue, b.email)
	return r
}
